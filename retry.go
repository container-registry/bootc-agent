package main

import (
	"log/slog"
	"math/rand/v2"
	"time"
)

// maxRetryDelay caps the pause between two tries of a failed move.
const maxRetryDelay = 30 * time.Minute

// retry is a failed move that is due again at a later time.
type retry struct {
	Digest string    `json:"digest"`
	Tries  int       `json:"tries"`
	At     time.Time `json:"at"`
}

// wait returns the time until the next try. More than the longest pause means that the clock was set back.
func (r *retry) wait() time.Duration {
	if d := time.Until(r.At); d > 0 && d <= maxRetryDelay {
		return d
	}
	return 0
}

// backoff doubles the pause after each try, up to the cap.
func backoff(first time.Duration, tries int) time.Duration {
	return min(first<<min(tries-1, 10), maxRetryDelay)
}

// jitter takes up to a quarter off, so hosts that follow one tag do not all come at once.
func jitter(d time.Duration) time.Duration {
	return d - rand.N(d/4+1)
}

// finish reports a move and plans the next try if it failed. Any other outcome needs none.
func (a *agent) finish(target move, action string, err error) {
	last := a.state.Retry
	a.state.Retry = nil
	if action == "failed" {
		next := &retry{Digest: target.To, Tries: 1}
		if last != nil && last.Digest == target.To {
			next.Tries = last.Tries + 1
		}
		delay := jitter(backoff(a.retryInterval, next.Tries))
		next.At = time.Now().UTC().Add(delay)
		a.state.Retry = next
		slog.Warn("move failed, trying again", "digest", target.To, "tries", next.Tries, "after", delay.Round(time.Second), "error", err)
	}
	a.report(target.To, action, err)
}

// retryTimer fires when the failed move is due, or never if there is none.
func (a *agent) retryTimer() <-chan time.Time {
	if a.state.Retry == nil {
		return nil
	}
	return time.After(a.state.Retry.wait())
}
