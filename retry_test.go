package main

import (
	"context"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestFailedMoveIsTriedAgain(t *testing.T) {
	f := failingPull(status(digestA, "", "", false), manifestB)
	a := newAgent(t, f)
	a.bootc.apply, a.retryInterval = true, time.Millisecond
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	f.onCall = func(string) {
		if len(f.calls) == 6 {
			f.fail, f.status = nil, status(digestA, digestB, "", false)
			time.AfterFunc(100*time.Millisecond, stop)
		}
	}
	if err := a.follow(ctx); err != nil {
		t.Fatal(err)
	}
	got := savedState(t, a)
	if len(moves(f)) != 6 || got.Last.Action != "switched" || got.Retry != nil {
		t.Errorf("%d tries, last %+v, retry %+v, want 6 and switched", len(moves(f)), got.Last, got.Retry)
	}
	if len(got.Reboots) != 1 || got.Held != "" {
		t.Errorf("reboots %v held %q, want only the last try to count", got.Reboots, got.Held)
	}
}

func TestRetrySurvivesRestart(t *testing.T) {
	f := failingPull(status(digestB, "", "", false), manifestA)
	a := newAgent(t, f)
	a.retryInterval = time.Hour
	a.state.Target, a.state.History = move{To: digestB}, []string{digestA, digestB}
	if err := a.checkTag(t.Context()); err != nil {
		t.Fatal(err)
	}
	a = start(t, a)
	if r := a.state.Retry; len(f.calls) != 1 || r == nil || r.Tries != 1 || r.Digest != digestA {
		t.Fatalf("%d tries, retry %+v, want the second one to wait", len(f.calls), r)
	}

	a.state.Retry.At = time.Now().Add(-time.Second)
	if err := a.saveState(); err != nil {
		t.Fatal(err)
	}
	a = start(t, a)
	if r := a.state.Retry; len(f.calls) != 2 || r == nil || r.Tries != 2 {
		t.Fatalf("%d tries, retry %+v, want 2", len(f.calls), r)
	}
	f.fail = nil
	a = start(t, a)
	if len(f.calls) != 3 || a.state.Retry != nil || a.state.Intent == nil || a.state.Intent.Check {
		t.Errorf("%d tries, retry %+v, intent %+v, want a roll back without a health check", len(f.calls), a.state.Retry, a.state.Intent)
	}
}

func TestRetryEnds(t *testing.T) {
	onA := status(digestA, "", "", false)
	for _, tt := range []struct {
		name, tag, status, held, rejected string
		wantCall                          string
	}{
		{"tag on another image", manifestC, onA, "", "", digestC},
		{"image rejected", manifestB, onA, "", digestB, ""},
		{"host held", manifestB, onA, "too many reboots", "", ""},
		{"host has the image", manifestB, status(digestB, "", digestA, false), "", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRunner{tag: tt.tag, status: tt.status}
			a := newAgent(t, f)
			a.bootc.apply = true
			a.state = state{
				Target: move{To: digestB}, Held: tt.held, HeldFor: digestB, Rejected: tt.rejected,
				Retry: &retry{Digest: digestB, Tries: 3},
			}
			if err := a.checkTag(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tt.wantCall == "" && len(moves(f)) != 0 || tt.wantCall != "" && (len(moves(f)) != 1 || !strings.Contains(f.calls[0], tt.wantCall)) {
				t.Errorf("calls %q, want %q", moves(f), tt.wantCall)
			}
			if got := savedState(t, a); got.Retry != nil || got.Held != tt.held {
				t.Errorf("retry %+v held %q, want none and %q", got.Retry, got.Held, tt.held)
			}
		})
	}
}

func TestReleaseTriesAtOnce(t *testing.T) {
	f := failingPull(status(digestA, "", "", false), manifestB)
	a := newAgent(t, f)
	a.retryInterval = time.Hour
	if err := a.checkTag(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	release := make(chan os.Signal, 1)
	release <- syscall.SIGUSR1
	a.release = release
	if err := a.follow(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 {
		t.Errorf("%d tries, want one more after the release", len(f.calls))
	}
}

func TestReleaseGivesAFailedImageNoNewTry(t *testing.T) {
	f := &fakeRunner{status: status(digestA, "", digestB, false), tag: manifestB}
	a := newAgent(t, f)
	a.bootc.apply = true
	a.state.Target, a.state.Rejected = move{To: digestB}, digestB
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	release := make(chan os.Signal, 2)
	release <- syscall.SIGUSR1
	release <- syscall.SIGUSR1
	a.release = release
	reads := 0
	// The third read comes after the check of the first release is over.
	f.onLookup = func() {
		if reads++; reads == 3 {
			stop()
		}
	}
	if err := a.follow(ctx); err != nil {
		t.Fatal(err)
	}
	if reads != 3 || len(f.calls) != 0 || a.state.Rejected != digestB {
		t.Errorf("%d reads of the tag, calls %q, rejected %q, want the host left alone", reads, f.calls, a.state.Rejected)
	}
}

func TestBackoff(t *testing.T) {
	for i, minutes := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		want := minutes * time.Minute
		if got := backoff(time.Minute, i+1); got != want {
			t.Errorf("try %d: %s, want %s", i+1, got, want)
		}
		if got := jitter(want); got > want || got < want*3/4 {
			t.Errorf("jitter(%s) = %s", want, got)
		}
	}
	if got := backoff(time.Minute, 1000); got != maxRetryDelay {
		t.Errorf("try 1000: %s", got)
	}
}

func TestRetryAfterClockChange(t *testing.T) {
	for ahead, wantDue := range map[time.Duration]bool{-time.Hour: true, 10 * time.Minute: false, 24 * time.Hour: true} {
		r := retry{At: time.Now().Add(ahead)}
		if due := r.wait() == 0; due != wantDue {
			t.Errorf("%s ahead: due = %t, want %t", ahead, due, wantDue)
		}
	}
}
