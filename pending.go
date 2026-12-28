package main

import (
	"cmp"
	"context"
	"fmt"
	"time"
)

// waitsForBoot reports whether the image is set up for the next boot but not booted.
func (a *agent) waitsForBoot(st hostStatus, digest string) bool {
	return a.bootc.apply && a.image.tracks(st.Booted) && st.next().is(digest) && !st.Booted.is(digest)
}

// rebootMissing is waitsForBoot without a reboot under way, since a host that goes down needs no second one.
func (a *agent) rebootMissing(st hostStatus, digest string) bool {
	return a.rebootAsked.IsZero() && a.waitsForBoot(st, digest)
}

// finishReboot reboots into an image that is already set up, for example after a failed reboot.
func (a *agent) finishReboot(ctx context.Context, st hostStatus, target move, want intent) (string, error) {
	want.Check = !target.RollBack
	// The first decision about this image stays.
	if i := a.state.Intent; i != nil && i.Digest == target.To {
		want = *i
	}
	// The image boots at the next reboot by hand too, so the intent stays whatever happens here.
	if err := a.held(st, target); err != nil {
		a.state.Intent = &want
		return "held", err
	}
	leaving := a.onUnhealthy(st)
	return a.change(ctx, "rebooting", want, func(ctx context.Context) error {
		return a.rebootInto(ctx, target.To, leaving, false, a.bootc.reboot)
	})
}

// held returns an error if another reboot would be a loop. An unhealthy image may always be left.
func (a *agent) held(st hostStatus, target move) error {
	if !a.bootc.apply || a.onUnhealthy(st) || !a.state.hold(time.Now()) {
		return nil
	}
	a.state.HeldFor = cmp.Or(a.state.HeldFor, target.To)
	if a.state.Held == heldForTime {
		return fmt.Errorf("%s, waiting until %s", heldForTime, a.state.holdEnd().Format(time.RFC3339))
	}
	return fmt.Errorf("%s, waiting until the tag moves or a release", a.state.Held)
}

// holdEnd is when there are fewer than maxReboots within rebootWindow again.
func (s *state) holdEnd() time.Time {
	if len(s.Reboots) < maxReboots {
		return time.Time{}
	}
	return s.Reboots[len(s.Reboots)-maxReboots].Add(rebootWindow)
}

// holdTimer fires when a hold for too many reboots in a short time is over.
func (a *agent) holdTimer() <-chan time.Time {
	if a.state.Held != heldForTime {
		return nil
	}
	return time.After(time.Until(a.state.holdEnd()))
}

// rebootTimer fires if a requested reboot takes too long.
func (a *agent) rebootTimer() <-chan time.Time {
	if a.rebootAsked.IsZero() || a.rebootGrace == 0 {
		return nil
	}
	return time.After(time.Until(a.rebootAsked.Add(a.rebootGrace)))
}
