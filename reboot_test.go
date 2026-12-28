package main

import (
	"errors"
	"strings"
	"testing"
)

func TestPulledImageWaitsWhenRebootIsNotCounted(t *testing.T) {
	f := &fakeRunner{status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	a.bootc.apply = true
	good := a.statePath
	f.onCall = func(command string) {
		if strings.HasPrefix(command, "bootc switch") {
			f.status = status(digestA, digestB, "", false)
			// The pull filled the disk.
			a.statePath = good + "/missing/state.json"
		}
	}
	moveTag(t, a, digestB)
	if len(f.calls) != 1 || a.state.Last.Action != "failed" || len(a.state.Reboots) != 0 {
		t.Errorf("calls %q last %+v reboots %v, want no reboot and a failed move", f.calls, a.state.Last, a.state.Reboots)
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
