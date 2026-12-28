package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTagMovesDuringPull(t *testing.T) {
	pull := func(digest string) string { return "bootc switch --quiet " + repo + "@" + digest }
	const drop = "ostree admin undeploy 0"
	for _, tt := range []struct {
		name, tag string
		wantCalls []string
		wantCheck bool
	}{
		{"tag stays", manifestB, []string{pull(digestB), rebootCall}, true},
		{"tag went back", manifestA, []string{pull(digestB), drop}, false},
		{"tag moved on", manifestC, []string{pull(digestB), pull(digestC), rebootCall}, true},
		{"registry down after the pull", "", []string{pull(digestB), rebootCall}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
			a := newAgent(t, f)
			a.bootc.apply, a.lookupInterval, a.rebootGrace = true, time.Millisecond, time.Hour
			a.state.Target, a.state.History = move{To: digestA}, []string{digestA}
			readAfterPull := false
			f.onLookup = func() { readAfterPull = readAfterPull || len(f.calls) == 1 }
			f.onCall = func(command string) {
				switch {
				case command == drop:
					f.status = status(digestA, "", "", false)
				case command == pull(digestB):
					f.tag = tt.tag
					fallthrough
				case strings.HasPrefix(command, "bootc switch"):
					_, digest, _ := strings.Cut(command, "@")
					f.status = status(digestA, digest, "", false)
				}
			}
			ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			if err := a.follow(ctx); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.calls, tt.wantCalls) {
				t.Errorf("calls %q, want %q", f.calls, tt.wantCalls)
			}
			if !readAfterPull {
				t.Error("the tag was not read between the pull and the next command")
			}
			got := savedState(t, a)
			if check := got.Intent != nil && got.Intent.Check; check != tt.wantCheck {
				t.Errorf("intent %+v, want a health check: %t", got.Intent, tt.wantCheck)
			}
			reboots := 0
			if tt.wantCheck {
				reboots = 1
			}
			if len(got.Reboots) != reboots {
				t.Errorf("reboots %v, want %d", got.Reboots, reboots)
			}
		})
	}
}
