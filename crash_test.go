package main

import (
	"context"
	"slices"
	"testing"
	"time"
)

// crashingHost goes down in each health check of B. The agent of the next boot starts from what is on disk.
func crashingHost(t *testing.T, a *agent, f *fakeRunner, bootID string) *agent {
	t.Helper()
	next := newAgent(t, f)
	next.statePath, next.bootc.apply, next.bootID = a.statePath, true, bootID
	next.healthTimeout, next.retryInterval, next.lookupInterval = time.Hour, time.Hour, time.Hour
	next.loadState()
	ctx, down := context.WithCancel(t.Context())
	defer down()
	onCall := f.onCall
	defer func() { f.onCall = onCall }()
	f.onCall = func(string) { down() }
	_ = next.settle(ctx)
	return next
}

func TestCrashDuringHealthCheck(t *testing.T) {
	const check, back = "/bin/sh -c check", "bootc rollback --apply"

	t.Run("each boot goes down", func(t *testing.T) {
		a, f := unhealthyHost(t, digestB, digestA, manifestB)
		for _, boot := range []string{"1", "2", "3", "4"} {
			a = crashingHost(t, a, f, boot)
		}
		if want := []string{check, check, check, back}; !slices.Equal(f.calls, want) {
			t.Fatalf("calls %q, want %q", f.calls, want)
		}
		f.status = status(digestA, "", digestB, false)
		if a = start(t, a); a.state.Rejected != digestB || a.state.Last.Action != "rolled_back" || len(hostCommands(f)) != 1 {
			t.Errorf("rejected %q last %+v calls %q, want to stay on A", a.state.Rejected, a.state.Last, hostCommands(f))
		}
	})

	t.Run("only the agent restarts", func(t *testing.T) {
		a, f := unhealthyHost(t, digestB, digestA, manifestB)
		for range 6 {
			a = crashingHost(t, a, f, "1")
		}
		if len(f.calls) != 6 || len(hostCommands(f)) != 0 || a.state.Intent.Checks != 1 {
			t.Errorf("calls %q checks %d, want 6 checks that count as one", f.calls, a.state.Intent.Checks)
		}
	})

	t.Run("a check with a result starts a new count", func(t *testing.T) {
		a, f := unhealthyHost(t, digestB, "", manifestB)
		a = crashingHost(t, a, f, "1")
		a = start(t, a)
		if i := a.state.Intent; i == nil || i.Checks != 0 || i.Rejected != digestB {
			t.Errorf("intent %+v, want B marked and no count", i)
		}
	})

	t.Run("empty rollback slot, a fix is taken", func(t *testing.T) {
		a, f := unhealthyHost(t, digestB, "", manifestB)
		for _, boot := range []string{"1", "2", "3", "4", "5"} {
			a = crashingHost(t, a, f, boot)
		}
		if len(f.calls) != maxChecks || a.state.Rejected != digestB {
			t.Fatalf("calls %q rejected %q, want %d checks and B marked", f.calls, a.state.Rejected, maxChecks)
		}
		f.tag = manifestC
		if err := a.checkTag(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := moves(f); len(got) != 1 || got[0] != "bootc switch --quiet "+repo+"@"+digestC {
			t.Errorf("calls %q, want a switch to C", got)
		}
	})
}
