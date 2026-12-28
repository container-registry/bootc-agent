package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// start runs a new agent on the saved state, as after a boot, until the tag check is done.
func start(t *testing.T, old *agent) *agent {
	t.Helper()
	a := newAgent(t, old.run.(*fakeRunner))
	a.statePath, a.bootc.apply = old.statePath, old.bootc.apply
	a.loadState()
	if err := errors.Join(a.settle(t.Context()), a.checkTag(t.Context())); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestCheckTag(t *testing.T) {
	index := `{"schemaVersion":2,"manifests":[{"digest":"` + digestC + `"},{"digest":"` + digestA + `"}]}`
	tests := []struct {
		name, tag, status string
		wantCalls         []string
		wantTarget        string
	}{
		{"already booted", manifestB, status(digestB, "", digestA, false), nil, digestB},
		{"waits for the reboot", manifestB, status(digestA, digestB, "", false), nil, digestB},
		{
			"not on the host", manifestB, status(digestA, "", digestC, false),
			[]string{"bootc switch --quiet " + repo + "@" + digestB},
			digestB,
		},
		{"in the rollback slot", manifestB, status(digestA, "", digestB, false), []string{"bootc rollback"}, digestB},
		{"platform image of the index is booted", index, status(digestA, "", "", false), nil, digestOf(index)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRunner{status: tt.status, tag: tt.tag}
			a := newAgent(t, f)
			a.state.Last = &result{Action: "healthy"}
			if err := a.checkTag(t.Context()); err != nil {
				t.Fatal(err)
			}
			got := savedState(t, a)
			if !slices.Equal(f.calls, tt.wantCalls) || got.Target.To != tt.wantTarget {
				t.Errorf("calls %q target %q, want %q %q", f.calls, got.Target.To, tt.wantCalls, tt.wantTarget)
			}
			if len(tt.wantCalls) == 0 && got.Last.Action != "healthy" {
				t.Errorf("last = %+v, want it kept", got.Last)
			}
			if len(tt.wantCalls) > 0 && (got.Intent == nil || !got.Intent.Check) {
				t.Errorf("intent = %+v, last = %+v", got.Intent, got.Last)
			}
		})
	}
}

func TestCheckTagLeavesRejectedImage(t *testing.T) {
	newImage := &intent{Digest: digestB, Check: true}

	t.Run("unhealthy", func(t *testing.T) {
		f := fakeHost(digestB, digestA)
		f.tag, f.fail = manifestB, map[string]error{"/bin/sh": errors.New("unhealthy")}
		a := newAgent(t, f)
		a.state.Intent = newImage
		if err := a.saveState(); err != nil {
			t.Fatal(err)
		}
		a = start(t, start(t, a))
		if f.status != status(digestA, "", digestB, false) || a.state.Last.Action != "rolled_back" {
			t.Fatalf("status %s, last %+v, want to stay on A", f.status, a.state.Last)
		}

		// Only a tag that left the failed image may bring it back.
		moveTag(t, a, digestB)
		if f.status != status(digestA, "", digestB, false) || a.state.Rejected != digestB {
			t.Fatalf("status %s, rejected %q, want to stay on A", f.status, a.state.Rejected)
		}
		moveTag(t, a, digestA)
		moveTag(t, a, digestB)
		if f.status != status(digestB, "", digestA, false) || a.state.Rejected != "" {
			t.Errorf("status %s, rejected %q, want B again", f.status, a.state.Rejected)
		}
	})

	t.Run("did not boot", func(t *testing.T) {
		f := &fakeRunner{tag: manifestB, status: status(digestA, "", digestB, false)}
		a := newAgent(t, f)
		a.state.Intent = newImage
		if err := a.saveState(); err != nil {
			t.Fatal(err)
		}
		if a = start(t, a); len(f.calls) != 0 || a.state.Last.Action != "not_booted" {
			t.Errorf("calls = %q, last = %+v", f.calls, a.state.Last)
		}
	})

	t.Run("switch cut off by a shutdown", func(t *testing.T) {
		f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
		a := newAgent(t, f)
		a.state.Intent = newImage
		if err := a.saveState(); err != nil {
			t.Fatal(err)
		}
		if start(t, a); len(f.calls) != 1 {
			t.Errorf("calls = %q, want another try", f.calls)
		}
	})
}

func TestLookupNeedsManifest(t *testing.T) {
	part := func(name string) string { return `"` + name + `":[{"digest":"` + digestA + `"}]` }
	conf := `"config":{"digest":"` + digestB + `"}`
	const oci, docker = "application/vnd.oci.image.", "application/vnd.docker.distribution.manifest."
	typed := func(mediaType, rest string) string {
		return `{"schemaVersion":2,"mediaType":"` + mediaType + `",` + rest + `}`
	}
	for _, tt := range []struct {
		name, answer string
		wantErr      bool
	}{
		{"OCI image", typed(oci+"manifest.v1+json", conf+","+part("layers")), false},
		{"OCI index", typed(oci+"index.v1+json", part("manifests")), false},
		{"Docker image", typed(docker+"v2+json", conf+","+part("layers")), false},
		{"Docker list", typed(docker+"list.v2+json", part("manifests")), false},
		{"image without mediaType", manifestA, false},
		{"index without mediaType", `{"schemaVersion":2,` + part("manifests") + `}`, false},
		{"HTML", "<html>", true},
		{"proxy answer", `{"status":"maintenance"}`, true},
		{"empty object", `{}`, true},
		{"null", `null`, true},
		{"registry error", `{"errors":[{"code":"UNAVAILABLE"}]}`, true},
		{"old schema", `{"schemaVersion":1,` + part("layers") + `}`, true},
		{"only a version", `{"schemaVersion":2}`, true},
		{"other type", typed("application/json", conf+","+part("layers")), true},
		{"no config", `{"schemaVersion":2,` + part("layers") + `}`, true},
		{"no layers", `{"schemaVersion":2,` + conf + `}`, true},
		{"empty index", `{"schemaVersion":2,"manifests":[]}`, true},
		{"index without digests", `{"schemaVersion":2,"manifests":[{}]}`, true},
	} {
		got, err := readManifest(t.Context(), &fakeRunner{tag: tt.answer}, image{"h", "os/base", "stable"})
		if (err != nil) != tt.wantErr {
			t.Errorf("%s: err = %v, want an error: %t", tt.name, err, tt.wantErr)
		}
		if tt.wantErr {
			continue
		}
		var images []string
		if strings.Contains(tt.answer, `"manifests"`) {
			images = []string{digestA}
		}
		if got.digest != digestOf(tt.answer) || !slices.Equal(got.images, images) {
			t.Errorf("%s: got %+v, want digest %s and images %q", tt.name, got, digestOf(tt.answer), images)
		}
	}
}

func TestProxyAnswerMovesNothing(t *testing.T) {
	f := &fakeRunner{tag: `{"status":"maintenance"}`, status: status(digestA, "", digestB, false)}
	a := newAgent(t, f)
	a.state.Target, a.state.Rejected, a.state.Held = move{To: digestB}, digestB, "too many reboots"
	if err := a.checkTag(t.Context()); err == nil {
		t.Error("want an error, so the tag is read again")
	}
	if len(f.calls) != 0 || a.state.Rejected != digestB || a.state.Held == "" || a.state.Target.To != digestB {
		t.Errorf("calls %q state %+v, want nothing changed", f.calls, a.state)
	}
}

func TestRebootLoopIsHeld(t *testing.T) {
	t.Run("staged image lost at every shutdown", func(t *testing.T) {
		f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
		a := newAgent(t, f)
		a.bootc.apply = true
		for range 6 {
			a = start(t, a)
		}
		if len(moves(f)) != 3 || a.state.Last.Action != "held" {
			t.Fatalf("%d reboots, last %+v, want 3 and held", len(moves(f)), a.state.Last)
		}
		f.tag = ""
		moveTag(t, a, digestC)
		if len(moves(f)) != 4 || a.state.Last.Action != "switched" {
			t.Errorf("%d reboots, last %+v, want another image to move the host", len(moves(f)), a.state.Last)
		}
	})

	t.Run("two images that follow two tags", func(t *testing.T) {
		f := fakeHost(digestA, digestB)
		a := newAgent(t, f)
		a.bootc.apply = true
		for range 8 {
			// The /etc of A names the tag of B and the other way round.
			f.tag = manifestA
			if f.status == status(digestA, "", digestB, false) {
				f.tag = manifestB
			}
			a = start(t, a)
		}
		if len(moves(f)) != 3 || a.state.Last.Action != "held" {
			t.Errorf("%d reboots, last %+v, want 3 and held", len(moves(f)), a.state.Last)
		}
	})
}

func TestReleaseEndsHold(t *testing.T) {
	f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	a.bootc.apply = true
	for range 4 {
		a = start(t, a)
	}
	if a.state.Held == "" || len(moves(f)) != 3 {
		t.Fatalf("held %q after %d reboots, want a hold after 3", a.state.Held, len(moves(f)))
	}

	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	// The registry is down at first, so the release has to be on disk before the check gets through.
	f.tag, a.lookupInterval = "", time.Millisecond
	release := make(chan os.Signal, 1)
	release <- syscall.SIGUSR1
	a.release = release
	time.AfterFunc(100*time.Millisecond, stop)
	if err := a.follow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := savedState(t, a); got.Held != "" || len(got.Reboots) != 0 {
		t.Errorf("on disk: held %q, reboots %v, want none", got.Held, got.Reboots)
	}

	f.tag = manifestB
	a = start(t, a)
	if want := "bootc switch --quiet " + repo + "@" + digestB; len(moves(f)) != 4 || moves(f)[3] != want {
		t.Errorf("calls = %q, want a fourth %q", moves(f), want)
	}
	if len(a.state.Reboots) != 1 {
		t.Errorf("reboots = %v, want the count to start again", a.state.Reboots)
	}

	// With the registry up, the release itself leads to the move.
	a.state.Held, a.state.HeldFor = "too many reboots", digestB
	release <- syscall.SIGUSR1
	a.release = release
	f.onCall = func(string) { stop() }
	ctx, stop = context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if a.state.Intent = nil; a.follow(ctx) != nil || len(moves(f)) != 5 {
		t.Errorf("%d reboots, want the release to move the host", len(moves(f)))
	}
}

func TestHold(t *testing.T) {
	now := time.Now()
	recent, old := now.Add(-29*time.Minute), now.Add(-31*time.Minute)
	for _, tt := range []struct {
		name  string
		state state
		want  bool
	}{
		{"two recent", state{Reboots: []time.Time{old, recent, recent}}, false},
		{"three recent", state{Reboots: []time.Time{recent, recent, recent}}, true},
		{"held before", state{Held: "too many reboots", Reboots: []time.Time{old, old, old}}, true},
	} {
		if got := tt.state.hold(now); got != tt.want {
			t.Errorf("%s: hold = %t, want %t", tt.name, got, tt.want)
		}
	}
}

func TestHoldForManyRebootsEnds(t *testing.T) {
	// A good image, a bad one and the way back were 3 reboots, and the fix comes before the 30 minutes are over.
	f := &fakeRunner{tag: manifestC, status: status(digestA, "", digestB, false)}
	a := newAgent(t, f)
	a.bootc.apply = true
	first := time.Now().Add(300*time.Millisecond - rebootWindow)
	a.state.Reboots = []time.Time{first, first.Add(time.Minute), first.Add(2 * time.Minute)}
	a.state.Target, a.state.Rejected = move{To: digestB}, digestB
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	f.onCall = func(command string) {
		if len(a.state.Reboots) != 0 && time.Since(first) < rebootWindow {
			t.Error("moved before the time is over")
		}
		if command == rebootCall {
			stop()
		}
	}
	if err := a.follow(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{"bootc switch --quiet " + repo + "@" + digestC, rebootCall}; !slices.Equal(f.calls, want) {
		t.Errorf("calls %q held %q, want the fix", f.calls, a.state.Held)
	}
}

func TestHoldWithoutHealthyResultStays(t *testing.T) {
	f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	a.bootc.apply = true
	old := time.Now().Add(-2 * rebootWindow)
	a.state.Target, a.state.Unproven = move{To: digestB}, maxReboots
	for range 2 {
		a.state.Reboots = []time.Time{old, old, old}
		if err := a.checkTag(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.calls) != 0 || a.state.Held == "" || a.holdTimer() != nil {
		t.Errorf("calls %q held %q, want a hold that stays", f.calls, a.state.Held)
	}
}

func TestFailedMoveIsNoReboot(t *testing.T) {
	f := &fakeRunner{
		tag: manifestB, status: status(digestA, "", "", false),
		fail: map[string]error{"bootc switch": errors.New("pull failed")},
	}
	a := newAgent(t, f)
	a.bootc.apply = true
	for range 5 {
		a = start(t, a)
	}
	if len(f.calls) != 5 || len(a.state.Reboots) != 0 {
		t.Errorf("%d tries, reboots %v, want 5 and none", len(f.calls), a.state.Reboots)
	}
}

func TestCheckEndsHoldForAnotherImage(t *testing.T) {
	const held = "too many reboots"
	for _, tt := range []struct {
		name, tag, heldFor, rejected string
		wantCalls                    int
		wantHeld                     string
	}{
		{"tag on another image", manifestC, digestB, "", 1, ""},
		{"tag still on the same image", manifestB, digestB, "", 0, held},
		{"tag on an image that failed", manifestC, digestB, digestC, 0, held},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRunner{tag: tt.tag, status: status(digestA, "", "", false)}
			a := newAgent(t, f)
			a.bootc.apply = true
			now := time.Now()
			a.state = state{
				Held: held, HeldFor: tt.heldFor, Rejected: tt.rejected,
				Target: move{To: digestB}, Reboots: []time.Time{now, now, now},
			}
			if err := a.saveState(); err != nil {
				t.Fatal(err)
			}
			a = start(t, a)
			if len(moves(f)) != tt.wantCalls || a.state.Held != tt.wantHeld {
				t.Errorf("calls %q held %q, want %d and %q", f.calls, a.state.Held, tt.wantCalls, tt.wantHeld)
			}
		})
	}

	// The new image gets 3 reboots of its own.
	f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	a.bootc.apply = true
	for range 5 {
		a = start(t, a)
	}
	f.tag = manifestC
	for range 5 {
		a = start(t, a)
	}
	if len(moves(f)) != 6 || a.state.Held == "" || a.state.HeldFor != digestC {
		t.Errorf("%d reboots, held %q for %q, want 6 and a hold for C", len(moves(f)), a.state.Held, a.state.HeldFor)
	}
}

func TestMoveWithoutEffectIsNoFailedImage(t *testing.T) {
	onB := status(digestB, "", digestA, false)
	for name, before := range map[string]string{
		"staged image not dropped": status(digestA, digestB, "", false),
		"rollback did nothing":     onB,
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeRunner{tag: manifestA, status: before}
			a := newAgent(t, f)
			a.bootc.apply = true
			moveTag(t, a, digestA)
			f.status, f.calls = onB, nil
			a = start(t, a)
			if want := []string{"bootc rollback --apply"}; !slices.Equal(f.calls, want) || a.state.Rejected != "" {
				t.Errorf("calls %q rejected %q, want %q and none", f.calls, a.state.Rejected, want)
			}
		})
	}
}

func TestUnhealthyImageStaysRejected(t *testing.T) {
	// The rollback command succeeds, but the host boots B again.
	f := &fakeRunner{tag: manifestB, status: status(digestB, "", digestA, false), fail: map[string]error{"/bin/sh": errors.New("unhealthy")}}
	a := newAgent(t, f)
	a.state.Intent = &intent{Digest: digestB, Check: true}
	if err := a.saveState(); err != nil {
		t.Fatal(err)
	}
	for range maxRollbacks + 1 {
		a = start(t, a)
	}
	if a.state.Rejected != digestB || a.state.Last.Action != "not_booted" {
		t.Errorf("rejected %q, last %+v, want B rejected", a.state.Rejected, a.state.Last)
	}
}

func TestTagIsReadOnATimer(t *testing.T) {
	const held = "too many reboots"
	// The tag moves at the fifth read.
	for _, tt := range []struct {
		name, first, then, held string
		interval                time.Duration
		pullFails               bool
		wantCall, wantHeld      string
	}{
		{"moved tag", manifestA, manifestB, "", time.Millisecond, false, digestB, ""},
		{"held, same tag", manifestB, manifestB, held, time.Millisecond, false, "", held},
		{"held, moved tag", manifestB, manifestC, held, time.Millisecond, false, digestC, ""},
		{"failed move keeps its pause", manifestB, manifestB, "", time.Millisecond, true, digestB, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeRunner{tag: tt.first, status: status(digestA, "", "", false)}
			if tt.pullFails {
				f.fail = map[string]error{"bootc switch": errors.New("pull failed")}
			}
			a := newAgent(t, f)
			a.bootc.apply, a.checkInterval, a.retryInterval, a.lookupInterval = true, tt.interval, time.Hour, time.Hour
			if tt.held != "" {
				a.state.Held, a.state.HeldFor, a.state.Target = tt.held, digestB, move{To: digestB}
			}
			f.onCall = func(command string) {
				if _, digest, ok := strings.Cut(command, "@"); ok && !tt.pullFails {
					f.status = status(digestA, strings.Fields(digest)[0], "", false)
				}
			}
			lookups := 0
			f.onLookup = func() {
				if lookups++; lookups == 5 {
					f.tag = tt.then
				}
			}
			ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			if err := a.follow(ctx); err != nil {
				t.Fatal(err)
			}
			var want []string
			if tt.wantCall != "" {
				want = []string{"bootc switch --quiet " + repo + "@" + tt.wantCall}
				if !tt.pullFails {
					want = append(want, rebootCall)
				}
			}
			if !slices.Equal(f.calls, want) || a.state.Held != tt.wantHeld {
				t.Errorf("calls %q held %q, want %q %q", f.calls, a.state.Held, want, tt.wantHeld)
			}
		})
	}
}

func TestRetryLineShowsTheRealWait(t *testing.T) {
	a := newAgent(t, &fakeRunner{status: status(digestA, "", "", false)})
	a.checkInterval, a.lookupInterval = time.Millisecond, time.Hour
	out := captureLog(t)
	a.tryCheck(t.Context())
	if !strings.Contains(out.String(), "after=1ms") {
		t.Errorf("log %q, want the shorter check interval", out)
	}
}
