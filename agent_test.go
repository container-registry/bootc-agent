package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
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

type fakeRunner struct {
	status string
	// tag is the manifest the tag points to.
	tag    string
	fail   map[string]error
	calls  []string
	onCall func(command string)
	// onLookup runs before each read of the tag.
	onLookup func()
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	command := strings.Join(append([]string{name}, args...), " ")
	if command == "bootc status --json" {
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
	return &agent{image: img, bootc: &bootc{run: f}, run: f, lookupInterval: time.Millisecond, checkInterval: time.Millisecond}
}

func TestTagMovesHost(t *testing.T) {
	index := `{"schemaVersion":2,"manifests":[{"digest":"` + digestC + `"},{"digest":"` + digestA + `"}]}`
	pull := func(digest string) string { return "bootc switch --quiet " + repo + "@" + digest }
	const reboot, drop = "systemctl reboot", "ostree admin undeploy 0"
	for _, tt := range []struct {
		name, tag, status string
		// want are the commands with apply, later those without.
		want, later []string
		// after is the status once the staged image is gone.
		after string
	}{
		{"new image", manifestB, status(digestA, "", "", false), []string{pull(digestB), reboot}, []string{pull(digestB)}, ""},
		{"booted image", manifestA, status(digestA, "", digestB, false), nil, nil, ""},
		{"platform image of the index is booted", index, status(digestA, "", "", false), nil, nil, ""},
		{"staged image", manifestB, status(digestA, digestB, "", false), []string{reboot}, nil, ""},
		{"new image over a staged one", manifestC, status(digestA, digestB, "", false), []string{pull(digestC), reboot}, []string{pull(digestC)}, ""},
		{"new image over a queued rollback", manifestC, status(digestA, "", digestB, true), []string{pull(digestC), reboot}, []string{pull(digestC)}, ""},
		{"image in the rollback slot", manifestB, status(digestA, "", digestB, false), []string{"bootc rollback --apply"}, []string{"bootc rollback"}, ""},
		{"queued rollback", manifestB, status(digestA, "", digestB, true), []string{reboot}, nil, ""},
		{
			"booted image with a queued rollback", manifestA, status(digestA, "", digestB, true),
			[]string{"bootc rollback --apply"},
			[]string{"bootc rollback"},
			"",
		},
		{"booted image with another one staged", manifestA, status(digestA, digestB, "", false), []string{drop}, []string{drop}, status(digestA, "", "", false)},
		{"queued rollback under a staged image", manifestB, status(digestA, digestC, digestB, true), []string{drop, reboot}, []string{drop}, status(digestA, "", digestB, true)},
	} {
		for apply, want := range map[bool][]string{true: tt.want, false: tt.later} {
			f := &fakeRunner{tag: tt.tag, status: tt.status}
			f.onCall = func(command string) {
				if command == drop {
					f.status = tt.after
				}
			}
			a := newAgent(t, f)
			a.bootc.apply = apply
			if err := a.checkTag(t.Context()); err != nil || !slices.Equal(f.calls, want) {
				t.Errorf("%s, apply %t: calls %q err %v, want %q", tt.name, apply, f.calls, err, want)
			}
		}
	}
}

func TestStagedImageThatStays(t *testing.T) {
	composefs := strings.Replace(status(digestA, digestB, "", false), `"staged":{`, `"staged":{"composefs":{"verity":"f00d"},`, 1)
	f := &fakeRunner{tag: manifestA, status: composefs}
	if err := newAgent(t, f).checkTag(t.Context()); err == nil || !slices.Equal(f.calls, []string{"bootc delete-deployment f00d"}) {
		t.Errorf("calls %q err %v, want one try and an error", f.calls, err)
	}
}

func TestRefusesOtherRepository(t *testing.T) {
	for _, ref := range []string{"quay.io/other/os:stable", repo + "-debug:stable"} {
		f := &fakeRunner{tag: manifestB, status: `{"status":{"booted":` + slot(ref, digestA) + `}}`}
		if err := newAgent(t, f).checkTag(t.Context()); err == nil || len(f.calls) != 0 {
			t.Errorf("%s: calls %q err %v, want an error", ref, f.calls, err)
		}
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	for _, before := range []string{status(digestA, "", "", false), status(digestB, digestA, "", false)} {
		f := &fakeRunner{tag: manifestB, status: before}
		a := newAgent(t, f)
		a.bootc.apply, a.bootc.dryRun = true, true
		if err := a.checkTag(t.Context()); err != nil || len(f.calls) != 0 {
			t.Errorf("calls %q err %v, want none", f.calls, err)
		}
	}
}

func TestDryRunShowsRebootAfterUnstage(t *testing.T) {
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	defer slog.SetDefault(old)

	f := &fakeRunner{tag: manifestB, status: status(digestA, digestC, digestB, true)}
	a := newAgent(t, f)
	a.bootc.apply, a.bootc.dryRun = true, true
	if err := a.checkTag(t.Context()); err != nil || len(f.calls) != 0 {
		t.Errorf("calls %q err %v, want none", f.calls, err)
	}
	for _, command := range []string{"ostree admin undeploy 0", "systemctl reboot"} {
		if !strings.Contains(out.String(), command) {
			t.Errorf("%q is missing in the log:\n%s", command, out.String())
		}
	}
}

func TestFollow(t *testing.T) {
	f := &fakeRunner{status: status(digestA, "", "", false), fail: map[string]error{"bootc switch": errors.New("pull failed")}}
	a := newAgent(t, f)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	lookups := 0
	f.onLookup = func() {
		switch lookups++; lookups {
		case 3: // The registry was down until now.
			f.tag = manifestA
		case 5:
			f.tag = manifestB
		}
	}
	f.onCall = func(string) {
		if len(f.calls) == 2 {
			stop()
		}
	}
	if err := a.follow(ctx); err != nil {
		t.Fatal(err)
	}
	if want := "bootc switch --quiet " + repo + "@" + digestB; !slices.Equal(f.calls, []string{want, want}) {
		t.Errorf("calls %q, want two tries of %q", f.calls, want)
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
