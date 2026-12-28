package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const repo = "registry.example.com/os/base"

var (
	manifestA, digestA = testImage("a")
	manifestB, digestB = testImage("b")
	manifestC, digestC = testImage("c")
)

// manifestOf returns a different image manifest for each letter from a to f.
func manifestOf(letter string) string {
	digest := "sha256:" + strings.Repeat(letter, 64)
	return fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":%q},"layers":[{"digest":%q}]}`, digest, digest)
}

func digestOf(manifest string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(manifest)))
}

func testImage(letter string) (manifest, digest string) {
	manifest = manifestOf(letter)
	return manifest, digestOf(manifest)
}

// moveTag points the tag to the image and lets the agent check it.
func moveTag(t *testing.T, a *agent, digest string) {
	t.Helper()
	a.run.(*fakeRunner).tag = map[string]string{digestA: manifestA, digestB: manifestB, digestC: manifestC}[digest]
	if err := a.checkTag(t.Context()); err != nil {
		t.Fatal(err)
	}
}

type fakeRunner struct {
	status string
	// tag is the manifest the tag points to.
	tag    string
	fail   map[string]error
	calls  []string
	onCall func(command string)
	// onLookup runs before each read of the tag.
	onLookup func()
	// onStatus runs before each read of the host status, with their number.
	onStatus func(reads int)
	reads    int
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	command := strings.Join(append([]string{name}, args...), " ")
	if command == "bootc status --json" {
		if f.reads++; f.onStatus != nil {
			f.onStatus(f.reads)
		}
		return []byte(f.status), nil
	}
	if strings.HasPrefix(command, "skopeo inspect --raw ") {
		if f.onLookup != nil {
			f.onLookup()
		}
		if f.tag == "" {
			return nil, errors.New("registry not reachable")
		}
		return []byte(f.tag), nil
	}
	f.calls = append(f.calls, command)
	if f.onCall != nil {
		f.onCall(command)
	}
	for prefix, err := range f.fail {
		if strings.HasPrefix(command, prefix) {
			return nil, err
		}
	}
	return nil, nil
}

func slot(ref, digest string) string {
	if digest == "" {
		return "null"
	}
	return fmt.Sprintf(`{"image":{"image":{"image":%q,"transport":"registry"},"imageDigest":%q}}`, ref, digest)
}

func status(booted, staged, rollback string, queued bool) string {
	return fmt.Sprintf(`{"kind":"BootcHost","status":{"booted":%s,"staged":%s,"rollback":%s,"rollbackQueued":%t}}`,
		slot(repo+":stable", booted), slot(repo+":stable", staged), slot(repo+":stable", rollback), queued)
}

func newAgent(t *testing.T, f *fakeRunner) *agent {
	t.Helper()
	img, err := parseImage(repo + ":stable")
	if err != nil {
		t.Fatal(err)
	}
	return &agent{
		image: img, bootc: &bootc{run: f, pull: f}, run: f,
		healthCmd: "check", healthTimeout: 20 * time.Millisecond, healthInterval: time.Millisecond, checkInterval: time.Hour,
		statePath: filepath.Join(t.TempDir(), "state.json"),
	}
}

func failingPull(status, tag string) *fakeRunner {
	return &fakeRunner{status: status, tag: tag, fail: map[string]error{"bootc switch": errors.New("pull failed")}}
}

func savedState(t *testing.T, a *agent) state {
	t.Helper()
	data, err := os.ReadFile(a.statePath)
	if err != nil {
		t.Fatal(err)
	}
	var s state
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTagMovesHost(t *testing.T) {
	switchTo := func(digest string) []string { return []string{"bootc switch --quiet " + repo + "@" + digest} }
	tests := []struct {
		name, digest, status string
		// rollBack is set if the tag had the image before.
		rollBack              bool
		wantCalls             []string
		wantAction, wantCheck string
	}{
		{"new image", digestB, status(digestA, "", "", false), false, switchTo(digestB), "switched", digestB},
		{"booted image", digestA, status(digestA, "", digestB, false), false, nil, "", ""},
		{"staged image", digestB, status(digestA, digestB, "", false), false, nil, "", ""},
		{"new image over a staged one", digestC, status(digestA, digestB, "", false), false, switchTo(digestC), "switched", digestC},
		{
			"booted image with rollback queued", digestB, status(digestB, "", digestA, true), false,
			[]string{"bootc rollback"},
			"rolled_back", "",
		},
		{"image in the rollback slot", digestB, status(digestA, "", digestB, false), false, []string{"bootc rollback"}, "rolled_back", digestB},
		{"roll back to the rollback slot", digestA, status(digestB, "", digestA, false), true, []string{"bootc rollback"}, "rolled_back", ""},
		{"roll back that is already queued", digestA, status(digestB, "", digestA, true), true, nil, "", ""},
		{"roll back to an image not on the host", digestA, status(digestB, "", digestC, false), true, switchTo(digestA), "switched", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRunner{status: tt.status}
			a := newAgent(t, f)
			if tt.rollBack {
				a.state.Target, a.state.History = move{To: digestB}, []string{digestA, digestB}
			}
			moveTag(t, a, tt.digest)
			if !slices.Equal(f.calls, tt.wantCalls) {
				t.Errorf("calls = %q, want %q", f.calls, tt.wantCalls)
			}
			got := savedState(t, a)
			check, action := "", ""
			if got.Intent != nil && got.Intent.Check {
				check = got.Intent.Digest
			}
			if got.Last != nil {
				action = got.Last.Action
			}
			if action != tt.wantAction || check != tt.wantCheck {
				t.Errorf("action %q check %q, want %q %q", action, check, tt.wantAction, tt.wantCheck)
			}
			if moved := len(tt.wantCalls) > 0; moved != (got.Intent != nil) {
				t.Errorf("intent = %+v, want one only after a command", got.Intent)
			}
		})
	}
}

func TestRollBackWhileStaged(t *testing.T) {
	composefs := func(status string) string {
		return strings.Replace(status, `"staged":{`, `"staged":{"composefs":{"verity":"f00d"},`, 1)
	}
	const drop = "bootc delete-deployment f00d"
	booted := status(digestA, "", "", false)
	tests := []struct {
		name, before, after string
		fail                map[string]error
		wantCalls           []string
		wantAction          string
		wantIntent          string
	}{
		{"composefs", composefs(status(digestA, digestB, "", false)), booted, nil, []string{drop}, "unstaged", ""},
		{
			"ostree", status(digestA, digestB, "", false), booted, nil,
			[]string{"ostree admin undeploy 0"},
			"unstaged", "",
		},
		{
			"rollback was queued before", composefs(status(digestA, digestB, digestC, true)), status(digestA, "", digestC, true), nil,
			[]string{drop, "bootc rollback --apply"},
			"rolled_back", digestA,
		},
		{
			"staged over a queued rollback to the target", composefs(status(digestC, digestB, digestA, true)),
			status(digestC, "", digestA, true), nil,
			[]string{drop, "systemctl reboot"},
			"unstaged", digestA,
		},
		{
			"still staged", composefs(status(digestA, digestB, "", false)), composefs(status(digestA, digestB, "", false)), nil,
			[]string{drop},
			"failed", digestB,
		},
		{
			"command fails", composefs(status(digestA, digestB, "", false)), composefs(status(digestA, digestB, "", false)),
			map[string]error{drop: errors.New("busy")},
			[]string{drop},
			"failed", digestB,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRunner{status: tt.before, fail: tt.fail}
			f.onCall = func(string) { f.status = tt.after }
			a := newAgent(t, f)
			a.bootc.apply = true
			a.state.Intent = &intent{Digest: digestB, Check: true}
			moveTag(t, a, digestA)
			got := savedState(t, a)
			digest := ""
			if got.Intent != nil {
				digest = got.Intent.Digest
			}
			if !slices.Equal(f.calls, tt.wantCalls) || got.Last.Action != tt.wantAction || digest != tt.wantIntent {
				t.Errorf("calls %q action %q intent %q, want %q %q %q",
					f.calls, got.Last.Action, digest, tt.wantCalls, tt.wantAction, tt.wantIntent)
			}
		})
	}
}

func TestQueuedRollbackWhileStaged(t *testing.T) {
	const drop = "ostree admin undeploy 0"
	for _, apply := range []bool{false, true} {
		f := &fakeRunner{status: status(digestA, digestC, digestB, true)}
		f.onCall = func(string) { f.status = status(digestA, "", digestB, true) }
		a := newAgent(t, f)
		a.bootc.apply = apply
		moveTag(t, a, digestB)
		want := []string{drop}
		if apply {
			want = append(want, "systemctl reboot")
		}
		if !slices.Equal(f.calls, want) {
			t.Errorf("apply %t: calls = %q, want %q", apply, f.calls, want)
		}
		if got := savedState(t, a).Intent; got == nil || got.Digest != digestB || !got.Check {
			t.Errorf("apply %t: intent = %+v, want a health check of B", apply, got)
		}
	}
}

func TestRefusesOtherRepository(t *testing.T) {
	for _, ref := range []string{"quay.io/other/os:stable", repo + "-debug:stable"} {
		f := &fakeRunner{status: `{"status":{"booted":` + slot(ref, digestA) + `}}`}
		a := newAgent(t, f)
		moveTag(t, a, digestB)
		if len(f.calls) != 0 || a.state.Last.Action != "refused" {
			t.Errorf("%s: calls %q, action %q", ref, f.calls, a.state.Last.Action)
		}
	}
}

// fakeHost keeps the status in step with the commands, as a host that reboots at once.
func fakeHost(booted, rollback string) *fakeRunner {
	f := &fakeRunner{status: status(booted, "", rollback, false)}
	f.onCall = func(command string) {
		if !strings.HasPrefix(command, "bootc ") {
			return
		}
		if _, digest, ok := strings.Cut(command, "@"); ok {
			booted, rollback = digest, booted
		} else {
			booted, rollback = rollback, booted
		}
		f.status = status(booted, "", rollback, false)
	}
	return f
}

func TestSwitchFailure(t *testing.T) {
	f := &fakeRunner{status: status(digestA, "", "", false), fail: map[string]error{"bootc switch": errors.New("pull failed")}}
	a := newAgent(t, f)
	moveTag(t, a, digestB)
	got := savedState(t, a)
	if got.Intent != nil || got.Last.Action != "failed" || got.Last.Error != "pull failed" {
		t.Errorf("state = %+v, last = %+v", got, got.Last)
	}
}

func TestIntentIsSavedBeforeReboot(t *testing.T) {
	f := &fakeRunner{status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	a.bootc.apply = true
	f.onCall = func(string) {
		got := savedState(t, a)
		if got.Intent == nil || got.Intent.Digest != digestB || !got.Intent.Check || got.Last.Action != "started" {
			t.Errorf("on disk: intent %+v, last %+v", got.Intent, got.Last)
		}
	}
	moveTag(t, a, digestB)
	if len(f.calls) != 2 || f.calls[1] != rebootCall {
		t.Errorf("calls = %q, want a switch and a reboot", f.calls)
	}
}

func TestFailedStatusAtTheStartIsTriedAgain(t *testing.T) {
	f := &fakeRunner{tag: manifestB, status: "cut off"}
	a := newAgent(t, f)
	a.lookupInterval = time.Millisecond
	a.state.Intent = &intent{Digest: digestB, Check: true}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	f.onStatus = func(reads int) {
		if reads == 3 {
			f.status = status(digestB, "", digestA, false)
		}
	}
	f.onLookup = stop
	if err := a.follow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := a.state; got.Intent != nil || got.Last == nil || got.Last.Action != "healthy" {
		t.Errorf("intent %+v last %+v, want the health check done", got.Intent, got.Last)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	f := &fakeRunner{status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	a.bootc.dryRun = true
	moveTag(t, a, digestB)
	if len(f.calls) != 0 {
		t.Errorf("calls = %q, want none", f.calls)
	}
	if _, err := os.Stat(a.statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state file: %v, want it absent", err)
	}
}

func TestDryRunShowsEveryCheck(t *testing.T) {
	for name, tt := range map[string]struct {
		before string
		want   []string
	}{
		"new image":                          {status(digestA, "", "", false), []string{"bootc switch", "systemctl reboot"}},
		"queued rollback under a staged one": {status(digestA, digestC, digestB, true), []string{"ostree admin undeploy 0", "systemctl reboot"}},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
			defer slog.SetDefault(old)
			f := &fakeRunner{status: tt.before}
			a := newAgent(t, f)
			a.bootc.apply, a.bootc.dryRun = true, true
			// No reboot happens, so none may count for the limit.
			const checks = maxReboots + 1
			for range checks {
				moveTag(t, a, digestB)
			}
			for _, command := range tt.want {
				if n := strings.Count(out.String(), command); n != checks {
					t.Errorf("%q is logged %d times in %d checks", command, n, checks)
				}
			}
			if len(f.calls) != 0 {
				t.Errorf("calls %q, want none", f.calls)
			}
		})
	}
}

func TestSettle(t *testing.T) {
	unhealthy := map[string]error{"/bin/sh": errors.New("exit status 1")}
	newImage := intent{Digest: digestB, Check: true}
	rolledBack := intent{Digest: digestB}
	rejected := intent{Digest: digestB, Rejected: digestC, Reason: "health check: exit status 1"}
	tests := []struct {
		name, status string
		intent       intent
		fail         map[string]error
		wantRollback bool
		want         result
		wantIntent   string
	}{
		{
			"new image, healthy", status(digestB, "", digestA, false), newImage, nil, false,
			result{Digest: digestB, Action: "healthy"},
			"",
		},
		{
			"new image, unhealthy", status(digestB, "", digestA, false), newImage, unhealthy, true,
			result{Digest: digestB, Action: "rolled_back", Error: "health check: exit status 1"},
			digestA,
		},
		{
			"new image, unhealthy, rollback already queued", status(digestB, "", digestA, true), newImage, unhealthy, false,
			result{Digest: digestB, Action: "rolled_back", Error: "health check: exit status 1"},
			digestA,
		},
		{"new image, still staged", status(digestA, digestB, "", false), newImage, unhealthy, false, result{}, digestB},
		{"new image, rollback still queued", status(digestA, "", digestB, true), newImage, unhealthy, false, result{}, digestB},
		{
			"new image, never booted", status(digestA, "", digestB, false), newImage, unhealthy, false,
			result{Digest: digestB, Action: "not_booted", Error: "host is booted from " + digestA},
			"",
		},
		{
			"tag went back", status(digestB, "", digestA, false), rolledBack, unhealthy, false,
			result{Digest: digestB, Action: "booted"},
			"",
		},
		{
			"rolled back by the health check", status(digestB, "", digestC, false), rejected, unhealthy, false,
			result{Digest: digestC, Action: "rolled_back", Error: "health check: exit status 1"},
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRunner{status: tt.status, fail: tt.fail}
			before := newAgent(t, f)
			before.state.Intent = &tt.intent
			if err := before.saveState(); err != nil {
				t.Fatal(err)
			}
			a := newAgent(t, f)
			a.statePath = before.statePath
			a.loadState()
			if err := a.settle(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(f.calls, "bootc rollback"); got != tt.wantRollback {
				t.Errorf("rollback = %t, want %t", got, tt.wantRollback)
			}
			saved := savedState(t, a)
			var got result
			if saved.Last != nil {
				got = *saved.Last
				got.Time = time.Time{}
			}
			wanted := ""
			if saved.Intent != nil {
				wanted = saved.Intent.Digest
			}
			if got != tt.want || wanted != tt.wantIntent {
				t.Errorf("last %+v intent %q, want %+v %q", got, wanted, tt.want, tt.wantIntent)
			}
		})
	}
}

func TestSettleKeepsIntentWhenRollbackFails(t *testing.T) {
	f := &fakeRunner{
		status: status(digestB, "", digestA, false),
		fail:   map[string]error{"/bin/sh": errors.New("unhealthy"), "bootc rollback": errors.New("busy")},
	}
	a := newAgent(t, f)
	a.state.Intent = &intent{Digest: digestB, Check: true}
	if err := a.settle(t.Context()); err != nil {
		t.Errorf("err = %v, want the agent to go on", err)
	}
	if got := savedState(t, a); got.Intent == nil || got.Intent.Digest != digestB || got.Last.Action != "failed" {
		t.Errorf("intent = %+v, last = %+v", got.Intent, got.Last)
	}
}

func TestShutdownKeepsIntent(t *testing.T) {
	_, killed := execRunner{}.Run(t.Context(), "/bin/sh", "-c", "kill -TERM $$")
	for name, commandErr := range map[string]error{"bootc killed": killed, "agent stopped": errors.New("any")} {
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false), fail: map[string]error{"bootc switch": commandErr}}
			if name == "agent stopped" {
				f.onCall = func(string) { stop() }
			}
			a := newAgent(t, f)
			if err := a.checkTag(ctx); err != nil {
				t.Fatal(err)
			}
			got := savedState(t, a)
			if got.Intent == nil || got.Intent.Digest != digestB || got.Last.Action != "started" {
				t.Errorf("intent = %+v, last = %+v", got.Intent, got.Last)
			}
		})
	}
}

func TestHealthCheckRetries(t *testing.T) {
	f := &fakeRunner{fail: map[string]error{"/bin/sh": errors.New("starting")}}
	a := newAgent(t, f)
	a.healthTimeout = 10 * time.Second
	f.onCall = func(string) {
		if len(f.calls) == 3 {
			f.fail = nil
		}
	}
	if err := a.waitHealthy(t.Context()); err != nil || len(f.calls) != 3 {
		t.Errorf("err = %v after %d calls", err, len(f.calls))
	}
}

func TestIndexDigestMatchesPinnedReference(t *testing.T) {
	f := &fakeRunner{status: `{"status":{"booted":` + slot(repo+"@"+digestB, digestC) + `}}`}
	st, err := (&bootc{run: f}).status(t.Context())
	if err != nil || !st.Booted.is(digestB) {
		t.Errorf("err = %v, booted = %+v", err, st.Booted)
	}
}

func TestStatusNeedsBootcHost(t *testing.T) {
	f := &fakeRunner{status: `{"status":{"booted":null}}`}
	if _, err := (&bootc{run: f}).status(t.Context()); err == nil {
		t.Error("want an error on a host without a booted image")
	}
}
