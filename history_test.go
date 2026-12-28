package main

import (
	"errors"
	"slices"
	"testing"
)

func TestTagGoesBack(t *testing.T) {
	t.Run("no health check", func(t *testing.T) {
		f := fakeHost(digestA, "")
		a := newAgent(t, f)
		moveTag(t, a, digestA)
		moveTag(t, a, digestB)
		if a = start(t, a); a.state.Last.Action != "healthy" {
			t.Fatalf("last %+v, want B healthy", a.state.Last)
		}
		// Everything is unhealthy now, so a check of A would bring B back.
		f.tag, f.fail = manifestA, map[string]error{"/bin/sh": errors.New("dependency down")}
		a = start(t, start(t, start(t, a)))
		if f.status != status(digestA, "", digestB, false) || a.state.Rejected != "" {
			t.Errorf("status %s rejected %q, want to stay on A", f.status, a.state.Rejected)
		}

		f.fail = nil
		moveTag(t, a, digestB)
		if a.state.Intent == nil || !a.state.Intent.Check {
			t.Errorf("intent %+v, want a health check of B", a.state.Intent)
		}
	})

	t.Run("an unknown image counts as new", func(t *testing.T) {
		f := fakeHost(digestB, "")
		f.tag = manifestA
		if a := start(t, newAgent(t, f)); a.state.Intent == nil || !a.state.Intent.Check {
			t.Errorf("intent %+v, want a health check", a.state.Intent)
		}
	})
}

func TestFailedImageIsCheckedAgain(t *testing.T) {
	f := fakeHost(digestA, "")
	f.tag = manifestB
	a := start(t, newAgent(t, f))
	f.fail = map[string]error{"/bin/sh": errors.New("unhealthy")}
	a = start(t, a)
	if a.state.Rejected != digestB {
		t.Fatalf("rejected %q, want B", a.state.Rejected)
	}
	f.fail = nil
	moveTag(t, a, digestC)
	a = start(t, a)
	moveTag(t, a, digestB)
	if i := a.state.Intent; i == nil || i.Digest != digestB || !i.Check {
		t.Fatalf("intent %+v, want a health check of B", i)
	}
	a = start(t, a)
	moveTag(t, a, digestC)
	if i := a.state.Intent; i == nil || i.Digest != digestC || i.Check {
		t.Errorf("intent %+v, want a roll back to C without a check", i)
	}
}

func TestHistory(t *testing.T) {
	const a, b, c = "a", "b", "c"
	for _, tt := range []struct {
		name  string
		state state
		moves []move
		want  []string
	}{
		{"new images", state{History: []string{a}}, []move{{To: b}, {To: c}}, []string{a, b, c}},
		{"roll back", state{History: []string{a, b, c}}, []move{{To: b, RollBack: true}}, []string{a, b}},
		{"roll back over two images", state{History: []string{a, b, c}}, []move{{To: a, RollBack: true}}, []string{a}},
		{"first run on the booted image", state{}, []move{{To: "booted"}}, []string{"booted"}},
		{"first run on another image", state{}, []move{{To: a}}, []string{"booted", a}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.state.remember("booted")
			for _, m := range tt.moves {
				tt.state.visit(m)
			}
			if !slices.Equal(tt.state.History, tt.want) {
				t.Errorf("history %q, want %q", tt.state.History, tt.want)
			}
		})
	}

	var s state
	s.remember(a)
	for i := range 3 * maxHistory {
		s.visit(move{To: string(rune('b' + i))})
	}
	if len(s.History) != maxHistory {
		t.Errorf("%d entries, want %d", len(s.History), maxHistory)
	}
}
