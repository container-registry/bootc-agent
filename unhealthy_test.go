package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// unhealthyHost is booted into the new image B, and B fails its health check.
func unhealthyHost(t *testing.T, digestB, rollback, tag string) (*agent, *fakeRunner) {
	t.Helper()
	f := &fakeRunner{
		tag: tag, status: status(digestB, "", rollback, false),
		fail: map[string]error{"/bin/sh": errors.New("unhealthy")},
	}
	a := newAgent(t, f)
	a.bootc.apply, a.retryInterval, a.lookupInterval = true, time.Hour, time.Hour
	a.state.Target = move{To: digestB}
	a.state.Intent = &intent{Digest: digestB, Check: true}
	if err := a.saveState(); err != nil {
		t.Fatal(err)
	}
	return a, f
}

// hostCommands leaves out the health checks.
func hostCommands(f *fakeRunner) []string {
	return slices.DeleteFunc(slices.Clone(f.calls), func(c string) bool { return strings.HasPrefix(c, "/bin/sh") })
}

// moves also leaves out the reboot that follows a switch.
func moves(f *fakeRunner) []string {
	return slices.DeleteFunc(hostCommands(f), func(c string) bool { return c == rebootCall })
}

func TestUnhealthyHostTakesFix(t *testing.T) {
	fix := "bootc switch --quiet " + repo + "@" + digestC
	for _, problem := range []string{"empty rollback slot", "rollback fails", "state not writable"} {
		t.Run(problem, func(t *testing.T) {
			rollback := digestA
			if problem == "empty rollback slot" {
				rollback = ""
			}
			a, f := unhealthyHost(t, digestB, rollback, manifestB)
			switch problem {
			case "rollback fails":
				f.fail["bootc rollback"] = errors.New("busy")
			case "state not writable":
				a.statePath = filepath.Join(os.DevNull, "state.json")
			}
			a.checkInterval = time.Millisecond
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			f.onCall = func(command string) {
				if command == fix {
					stop()
				}
			}
			lookups := 0
			f.onLookup = func() {
				if lookups++; lookups == 3 {
					f.tag = manifestC
				}
			}
			if err := a.follow(ctx); err != nil {
				t.Fatal(err)
			}
			if got := moves(f); len(got) == 0 || got[len(got)-1] != fix {
				t.Errorf("calls %q, want the last one to be %q", got, fix)
			}
		})
	}
}

func TestUnhealthyHostTriesRollbackAgain(t *testing.T) {
	for name, tag := range map[string]string{"tag on the unhealthy image": manifestB, "registry down": ""} {
		t.Run(name, func(t *testing.T) {
			a, f := unhealthyHost(t, digestB, digestA, tag)
			f.fail["bootc rollback"] = errors.New("busy")
			a.retryInterval, a.lookupInterval = time.Millisecond, time.Millisecond
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			f.onCall = func(string) {
				if len(hostCommands(f)) == 3 {
					delete(f.fail, "bootc rollback")
					stop()
				}
			}
			if err := a.follow(ctx); err != nil {
				t.Fatal(err)
			}
			got := savedState(t, a)
			if n := len(hostCommands(f)); n != 3 || got.Rejected != digestB || got.Intent == nil || got.Intent.Digest != digestA {
				t.Errorf("%d tries, rejected %q, intent %+v, want 3 and a roll back to A", n, got.Rejected, got.Intent)
			}
		})
	}
}

func TestUnhealthyHostEndsRetryWithoutRollback(t *testing.T) {
	for _, tt := range []struct {
		name, status string
		apply        bool
	}{
		{"rolled back by hand", status(digestB, "", digestA, true), false},
		{"rollback slot is gone", status(digestB, "", "", false), false},
		{"rollback slot is gone with apply", status(digestB, "", "", false), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a, f := unhealthyHost(t, digestB, digestA, manifestB)
			f.fail["bootc rollback"] = errors.New("busy")
			a.bootc.apply, a.retryInterval = tt.apply, 50*time.Millisecond
			ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			f.onCall = func(command string) {
				if strings.HasPrefix(command, "bootc rollback") {
					f.status = tt.status
				}
			}
			lookups := 0
			f.onLookup = func() { lookups++ }
			if err := a.follow(ctx); err != nil {
				t.Fatal(err)
			}
			// One read at the start and one when the retry is due. On a slow machine it can be due at the start.
			if got := savedState(t, a); lookups < 1 || lookups > 2 || got.Retry != nil || got.Rejected != digestB || len(hostCommands(f)) != 1 {
				t.Errorf("%d reads of the tag, retry %+v, rejected %q, calls %q, want at most 2 reads and no retry", lookups, got.Retry, got.Rejected, hostCommands(f))
			}
		})
	}
}

func TestUnhealthyImageRecovers(t *testing.T) {
	a, f := unhealthyHost(t, digestB, "", manifestB)
	a = start(t, a)
	if a.state.Rejected != digestB || a.state.Last.Action != "failed" {
		t.Fatalf("rejected %q last %+v, want B marked", a.state.Rejected, a.state.Last)
	}
	f.fail = nil
	if a = start(t, a); a.state.Rejected != "" || a.state.Intent != nil || a.state.Last.Action != "healthy" {
		t.Errorf("rejected %q intent %+v last %+v, want B healthy", a.state.Rejected, a.state.Intent, a.state.Last)
	}
}

func TestStateNeedsToBeSavedOnHealthyHost(t *testing.T) {
	f := &fakeRunner{status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	a.statePath = filepath.Join(os.DevNull, "state.json")
	moveTag(t, a, digestB)
	if _, err := os.Stat(a.statePath); err == nil || len(f.calls) != 0 {
		t.Errorf("calls %q, want none without a saved intent", f.calls)
	}
}

func TestHealthRollbackWithoutEffect(t *testing.T) {
	const back = "bootc rollback --apply"

	t.Run("bounded", func(t *testing.T) {
		// The command succeeds, but the host boots B again.
		a, f := unhealthyHost(t, digestB, digestA, manifestB)
		for i := range 6 {
			a = start(t, a)
			if want := min(i+1, maxRollbacks); len(hostCommands(f)) != want {
				t.Fatalf("start %d: calls %q, want %d", i+1, hostCommands(f), want)
			}
		}
		if a.state.Last.Action != "not_booted" || a.state.Rejected != digestB || a.state.Intent != nil {
			t.Errorf("last %+v rejected %q intent %+v, want to wait on B", a.state.Last, a.state.Rejected, a.state.Intent)
		}
		// The rollbacks of B must not hold the host back from a fix.
		f.tag = manifestC
		if a = start(t, a); a.state.Held != "" || !strings.Contains(moves(f)[len(moves(f))-1], digestC) {
			t.Errorf("held %q calls %q, want a switch to C", a.state.Held, f.calls)
		}
	})

	t.Run("second one works", func(t *testing.T) {
		a, f := unhealthyHost(t, digestB, digestA, manifestB)
		a = start(t, start(t, a))
		f.status = status(digestA, "", digestB, false)
		a = start(t, a)
		if want := []string{back, back}; !slices.Equal(hostCommands(f), want) || a.state.Last.Action != "rolled_back" || a.state.Intent != nil {
			t.Errorf("calls %q last %+v", hostCommands(f), a.state.Last)
		}
	})

	t.Run("a fix goes first", func(t *testing.T) {
		a, f := unhealthyHost(t, digestB, digestA, manifestB)
		a = start(t, a)
		f.tag = manifestC
		start(t, a)
		if got := moves(f); len(got) != 2 || !strings.Contains(got[1], digestC) {
			t.Errorf("calls %q, want a switch to C", got)
		}
	})
}
