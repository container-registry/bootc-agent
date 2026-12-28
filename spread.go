package main

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"
)

// pause waits a random time, so the hosts of one tag do not all pull or reboot at once.
// It reads the tag again after a wait or if a pull went before.
func (a *agent) pause(ctx context.Context, step, digest string, leaving, pulled bool) error {
	// A host on an unhealthy image should leave it soon.
	if a.maxDelay <= 0 || leaving || a.bootc.dryRun {
		if pulled {
			return a.stillOnTag(ctx, digest)
		}
		return nil
	}
	wait := rand.N(a.maxDelay + 1)
	slog.Info("waiting before the next step", "step", step, "digest", digest, "after", wait.Round(time.Second))
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
	}
	return a.stillOnTag(ctx, digest)
}
