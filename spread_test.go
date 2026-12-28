package main

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDelay(t *testing.T) {
	pull := "bootc switch --quiet " + repo + "@" + digestB
	const back = "bootc rollback --apply"
	run := func(t *testing.T, a *agent, f *fakeRunner, limit time.Duration) {
		t.Helper()
		a.bootc.apply, a.lookupInterval, a.rebootGrace = true, time.Hour, time.Hour
		onCall := f.onCall
		f.onCall = func(command string) {
			if command == pull {
				f.status = status(digestA, digestB, "", false)
			}
			if onCall != nil {
				onCall(command)
			}
		}
		// A shutdown cancels the context, it has no deadline.
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		time.AfterFunc(limit, stop)
		if err := a.follow(ctx); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("pull and reboot come after a wait", func(t *testing.T) {
		f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
		a := newAgent(t, f)
		a.maxDelay = time.Millisecond
		lookups := 0
		f.onLookup = func() { lookups++ }
		run(t, a, f, 200*time.Millisecond)
		if want := []string{pull, rebootCall}; !slices.Equal(f.calls, want) || lookups != 3 {
			t.Errorf("calls %q after %d reads of the tag, want %q and 3", f.calls, lookups, want)
		}
	})

	// The random pause is up to the longest possible one, so nothing may happen within the test.
	for name, tt := range map[string]struct{ status, tag string }{
		"before the pull":      {status(digestA, "", "", false), manifestB},
		"before the reboot":    {status(digestA, digestB, "", false), manifestB},
		"before a roll back":   {status(digestB, "", digestA, false), manifestA},
		"queued, not rebooted": {status(digestA, "", digestB, true), manifestB},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeRunner{tag: tt.tag, status: tt.status}
			a := newAgent(t, f)
			// Each restart ends the wait and starts a new one, and none of them is a reboot.
			for range maxReboots + 2 {
				next := newAgent(t, f)
				next.statePath, next.maxDelay = a.statePath, math.MaxInt64
				next.loadState()
				run(t, next, f, 20*time.Millisecond)
				a = next
			}
			got := savedState(t, a)
			if len(f.calls) != 0 || len(got.Reboots) != 0 || got.Unproven != 0 || got.Held != "" || got.Intent == nil || got.Last.Action != "started" {
				t.Errorf("calls %q reboots %v held %q intent %+v last %+v, want to wait",
					f.calls, got.Reboots, got.Held, got.Intent, got.Last)
			}
		})
	}

	t.Run("the tag moves back during the wait", func(t *testing.T) {
		for _, step := range []string{"pull", "reboot"} {
			f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
			a := newAgent(t, f)
			a.maxDelay = time.Millisecond
			lookups := 0
			f.onLookup = func() {
				lookups++
				if step == "pull" && lookups == 2 || step == "reboot" && lookups == 3 {
					f.tag = manifestA
				}
			}
			run(t, a, f, 100*time.Millisecond)
			var want []string
			if step == "reboot" {
				want = []string{pull}
			}
			if !slices.Equal(f.calls, want) || a.state.Last.Action != "superseded" {
				t.Errorf("%s: calls %q last %+v, want %q and superseded", step, f.calls, a.state.Last, want)
			}
		}
	})

	t.Run("an unhealthy host does not wait", func(t *testing.T) {
		a, f := unhealthyHost(t, digestB, digestA, manifestB)
		a.maxDelay = 1000 * time.Hour
		run(t, a, f, 200*time.Millisecond)
		if got := hostCommands(f); !slices.Equal(got, []string{back}) {
			t.Errorf("calls %q, want %q", got, back)
		}
		a, f = unhealthyHost(t, digestB, "", manifestA)
		a.maxDelay = 1000 * time.Hour
		run(t, a, f, 200*time.Millisecond)
		if got := hostCommands(f); len(got) != 2 || !strings.Contains(got[0], digestA) || got[1] != rebootCall {
			t.Errorf("calls %q, want a switch to A and a reboot", got)
		}
	})
}
