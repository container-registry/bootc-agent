package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPulledImageWaitsWhenRebootIsNotCounted(t *testing.T) {
	f := &fakeRunner{status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	a.bootc.apply, a.retryInterval = true, time.Hour
	good := a.statePath
	f.onCall = func(command string) {
		if strings.HasPrefix(command, "bootc switch") {
			f.status = status(digestA, digestB, "", false)
			// The pull filled the disk.
			a.statePath = good + "/missing/state.json"
		}
	}
	moveTag(t, a, digestB)
	if len(f.calls) != 1 || a.state.Retry == nil || len(a.state.Reboots) != 0 {
		t.Errorf("calls %q retry %+v reboots %v, want no reboot and another try", f.calls, a.state.Retry, a.state.Reboots)
	}
	if i := a.state.Intent; i == nil || !i.Check {
		t.Errorf("intent %+v, want the health check kept", i)
	}
}

func TestFailedRebootIsNotCounted(t *testing.T) {
	f := &fakeRunner{status: status(digestA, "", "", false), fail: map[string]error{rebootCall: errors.New("no bus")}}
	a := newAgent(t, f)
	a.bootc.apply = true
	moveTag(t, a, digestB)
	if got := savedState(t, a); len(got.Reboots) != 0 || got.Last.Action != "failed" || !a.rebootAsked.IsZero() {
		t.Errorf("reboots %v last %+v, want a failed move", got.Reboots, got.Last)
	}
}
