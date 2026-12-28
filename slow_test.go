package main

import (
	"errors"
	"testing"
	"time"
)

// slowStart is a start 11 minutes after the last one.
func slowStart(t *testing.T, a *agent) *agent {
	t.Helper()
	for i := range a.state.Reboots {
		a.state.Reboots[i] = a.state.Reboots[i].Add(-11 * time.Minute)
	}
	if err := a.saveState(); err != nil {
		t.Fatal(err)
	}
	return start(t, a)
}

func TestSlowRebootLoopIsHeld(t *testing.T) {
	// The staged image is lost at every shutdown.
	f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	a.bootc.apply = true
	for range 10 {
		a = slowStart(t, a)
	}
	if len(moves(f)) != maxReboots || a.state.Last.Action != "held" {
		t.Errorf("%d reboots, last %+v, want %d and held", len(moves(f)), a.state.Last, maxReboots)
	}
}

func TestUnprovenRebootsStartAgain(t *testing.T) {
	manifests := []string{manifestB, manifestC, manifestOf("d"), manifestOf("e"), manifestOf("f")}

	t.Run("healthy images", func(t *testing.T) {
		f := fakeHost(digestA, "")
		a := newAgent(t, f)
		a.bootc.apply = true
		for _, f.tag = range manifests {
			// The second start is the boot into the new image.
			a = slowStart(t, slowStart(t, a))
			if a.state.Held != "" || a.state.Unproven != 0 || a.state.Last.Action != "healthy" {
				t.Fatalf("held %q count %d last %+v, want each image to pass", a.state.Held, a.state.Unproven, a.state.Last)
			}
		}
	})

	t.Run("bad images pushed one after the other", func(t *testing.T) {
		f := fakeHost(digestA, "")
		f.fail = map[string]error{"/bin/sh": errors.New("unhealthy")}
		a := newAgent(t, f)
		a.bootc.apply = true
		for i, tag := range manifests {
			f.tag = tag
			a = slowStart(t, slowStart(t, slowStart(t, a)))
			if want := 2 * (i + 1); a.state.Held != "" || len(moves(f)) != want || a.state.Rejected != digestOf(tag) {
				t.Fatalf("held %q after %d moves, want %d and no hold", a.state.Held, len(moves(f)), want)
			}
		}
	})

	t.Run("the tag goes back image by image", func(t *testing.T) {
		f := fakeHost(digestOf(manifests[4]), "")
		a := newAgent(t, f)
		a.bootc.apply = true
		for _, tag := range manifests {
			a.state.History = append(a.state.History, digestOf(tag))
		}
		a.state.Target = move{To: digestOf(manifests[4])}
		for i := 3; i >= 0; i-- {
			f.tag = manifests[i]
			a = slowStart(t, slowStart(t, a))
			if a.state.Held != "" || len(moves(f)) != 4-i || a.state.Last.Action != "booted" {
				t.Fatalf("held %q after %d moves, last %+v, want no hold", a.state.Held, len(moves(f)), a.state.Last)
			}
		}
	})
}
