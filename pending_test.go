package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const rebootCall = "systemctl reboot"

func TestStagedImageIsFinished(t *testing.T) {
	switchB := "bootc switch --quiet " + repo + "@" + digestB
	setup := func(t *testing.T) (*agent, *fakeRunner) {
		f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
		a := newAgent(t, f)
		a.bootc.apply = true
		return a, f
	}
	staged := status(digestA, digestB, "", false)
	checked := func(t *testing.T, a *agent, reboots int) {
		t.Helper()
		got := savedState(t, a)
		if got.Intent == nil || got.Intent.Digest != digestB || !got.Intent.Check || len(got.Reboots) != reboots {
			t.Errorf("intent %+v reboots %v, want a health check of B and %d", got.Intent, got.Reboots, reboots)
		}
	}

	t.Run("reboot failed, same agent", func(t *testing.T) {
		a, f := setup(t)
		f.fail = map[string]error{rebootCall: errors.New("reboot failed")}
		f.onCall = func(string) { f.status = staged }
		moveTag(t, a, digestB)
		checked(t, a, 0)
		f.fail, a.state.Retry = nil, nil
		if err := a.checkTag(t.Context()); err != nil {
			t.Fatal(err)
		}
		if want := []string{switchB, rebootCall, rebootCall}; !slices.Equal(f.calls, want) {
			t.Errorf("calls %q, want %q", f.calls, want)
		}
		checked(t, a, 1)
	})

	t.Run("agent stopped before the reboot", func(t *testing.T) {
		a, f := setup(t)
		f.status = staged
		a.state.Intent = &intent{Digest: digestB, Check: true}
		if err := a.saveState(); err != nil {
			t.Fatal(err)
		}
		a = start(t, a)
		if !slices.Equal(f.calls, []string{rebootCall}) {
			t.Errorf("calls %q, want a reboot", f.calls)
		}
		checked(t, a, 1)
	})

	t.Run("reboot fails again", func(t *testing.T) {
		a, f := setup(t)
		f.status, f.fail = staged, map[string]error{rebootCall: errors.New("no bus")}
		moveTag(t, a, digestB)
		checked(t, a, 0)
		if a.state.Retry == nil || a.state.Last.Action != "failed" {
			t.Errorf("retry %+v last %+v, want another try", a.state.Retry, a.state.Last)
		}
	})

	t.Run("held", func(t *testing.T) {
		a, f := setup(t)
		f.status = staged
		now := time.Now()
		a.state.Reboots = []time.Time{now, now, now}
		if err := a.checkTag(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(f.calls) != 0 || a.state.Held == "" {
			t.Errorf("calls %q held %q, want a hold", f.calls, a.state.Held)
		}
		checked(t, a, 3)
	})

	t.Run("roll back drops it", func(t *testing.T) {
		a, f := setup(t)
		f.tag, f.status = manifestA, status(digestA, digestB, "", false)
		f.onCall = func(string) { f.status = status(digestA, "", "", false) }
		a.state.Intent = &intent{Digest: digestB, Check: true}
		if err := a.saveState(); err != nil {
			t.Fatal(err)
		}
		if a = start(t, a); !slices.Equal(f.calls, []string{"ostree admin undeploy 0"}) || a.state.Intent != nil {
			t.Errorf("calls %q intent %+v, want B dropped", f.calls, a.state.Intent)
		}
	})

	t.Run("queued roll back gets no health check", func(t *testing.T) {
		a, f := setup(t)
		f.status = status(digestA, "", digestB, true)
		a.state.Target, a.state.History = move{To: digestA}, []string{digestB, digestA}
		moveTag(t, a, digestB)
		if !slices.Equal(f.calls, []string{rebootCall}) || a.state.Intent == nil || a.state.Intent.Check {
			t.Errorf("calls %q intent %+v, want a reboot without a check", f.calls, a.state.Intent)
		}
	})

	t.Run("without apply it waits", func(t *testing.T) {
		a, f := setup(t)
		a.bootc.apply, f.status = false, staged
		moveTag(t, a, digestB)
		if start(t, a); len(f.calls) != 0 {
			t.Errorf("calls %q, want none", f.calls)
		}
	})
}

func TestOneRebootWhileTheHostGoesDown(t *testing.T) {
	for _, tt := range []struct {
		name  string
		grace time.Duration
		again bool
	}{{"reboot under way", time.Hour, false}, {"reboot never came", 20 * time.Millisecond, true}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
			a := newAgent(t, f)
			a.bootc.apply, a.rebootGrace, a.checkInterval = true, tt.grace, time.Millisecond
			ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			f.onCall = func(string) {
				f.status = status(digestA, digestB, "", false)
				if len(f.calls) == 3 {
					stop()
				}
			}
			if err := a.follow(ctx); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(f.calls[0], "bootc switch") || (len(f.calls) == 3) != tt.again {
				t.Errorf("calls %q, want a second reboot: %t", f.calls, tt.again)
			}
		})
	}
}

func TestQueuedHealthRollbackIsFinished(t *testing.T) {
	queued := status(digestB, "", digestA, true)

	t.Run("reboot failed", func(t *testing.T) {
		a, f := unhealthyHost(t, digestB, digestA, manifestB)
		f.fail["bootc rollback"] = errors.New("reboot failed")
		f.onCall = func(command string) {
			if command == "bootc rollback --apply" {
				f.status = queued
			}
		}
		if err := a.settle(t.Context()); err != nil {
			t.Fatal(err)
		}
		a.state.Retry.At = time.Time{}
		if err := a.checkTag(t.Context()); err != nil {
			t.Fatal(err)
		}
		if want := []string{"bootc rollback --apply", rebootCall}; !slices.Equal(hostCommands(f), want) {
			t.Errorf("calls %q, want %q", hostCommands(f), want)
		}
	})

	for name, tag := range map[string]string{"agent stopped": manifestB, "agent stopped, registry down": ""} {
		t.Run(name, func(t *testing.T) {
			a, f := unhealthyHost(t, digestB, digestA, tag)
			f.status = queued
			a.state.Rejected = digestB
			a.state.Intent = &intent{Digest: digestA, OnHost: true, Rejected: digestB, Reason: "bad"}
			if err := a.settle(t.Context()); err != nil {
				t.Fatal(err)
			}
			_ = a.checkTag(t.Context())
			if !slices.Equal(f.calls, []string{rebootCall}) || a.state.Intent == nil || a.state.Intent.Rejected != digestB {
				t.Errorf("calls %q intent %+v, want the reboot", f.calls, a.state.Intent)
			}
		})
	}
}
