package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// maxRollbacks bounds the rollbacks from one unhealthy image that do not take the host off it.
const maxRollbacks = 3

// maxChecks bounds the boots in which a health check may start without a result.
const maxChecks = 3

// errNoResult stands for a machine that went down in each health check of the image.
var errNoResult = errors.New("health check: the host went down during the check")

// checkHealth counts the check before it starts, since a machine that resets cannot do it later.
func (a *agent) checkHealth(ctx context.Context) error {
	i := a.state.Intent
	if i.CheckBoot == "" || i.CheckBoot != a.bootID {
		if i.Checks >= maxChecks {
			return fmt.Errorf("%w in %d boots", errNoResult, i.Checks)
		}
		i.Checks, i.CheckBoot = i.Checks+1, a.bootID
		if err := a.saveState(); err != nil {
			slog.Error("save state, a reset during the health check is not counted", "error", err)
		}
	}
	return a.waitHealthy(ctx)
}

// onUnhealthy reports whether the booted image failed its health check and the host has not left it.
func (a *agent) onUnhealthy(st hostStatus) bool {
	i := a.state.Intent
	return i != nil && i.Rejected != "" && st.Booted.is(i.Rejected)
}

// rollBack leaves the unhealthy image named in the intent. A failure is planned again and never stops the agent.
func (a *agent) rollBack(ctx context.Context, st hostStatus) {
	bad, reason := a.state.Intent.Rejected, errors.New(a.state.Intent.Reason)
	if st.Rollback == nil {
		a.state.Retry = nil
		a.report(bad, "failed", errors.Join(reason, errors.New("no rollback deployment, waiting for another image")))
		return
	}
	back := intent{
		Digest: st.Rollback.digest(), OnHost: true, Rejected: bad, Reason: reason.Error(),
		NoEffect: a.state.Intent.NoEffect,
	}
	// This one is counted but never held, so the host does not stay on an unhealthy image.
	action, err := a.reboot(ctx, "rolled_back", back, func(ctx context.Context) error {
		switch {
		case !st.RollbackQueued:
			return a.bootc.rollback(ctx)
		case a.bootc.apply:
			return a.bootc.reboot(ctx)
		default:
			return nil
		}
	})
	if err != nil {
		reason = errors.Join(reason, err)
	}
	a.finish(move{To: bad}, action, reason)
}

// leaveUnhealthy finishes or repeats a rollback that did not get through, when it is due.
func (a *agent) leaveUnhealthy(ctx context.Context, st hostStatus) {
	if !a.onUnhealthy(st) {
		return
	}
	if r := a.state.Retry; r != nil && r.wait() > 0 {
		return
	}
	if st.Rollback == nil || !a.rebootAsked.IsZero() || st.RollbackQueued && !a.bootc.apply {
		// A due retry that stays would fire again at once.
		a.state.Retry = nil
		return
	}
	slog.Info("trying the rollback from the unhealthy image again", "digest", a.state.Intent.Rejected)
	a.rollBack(ctx, st)
}

// leaveWithoutTag is for a registry that does not answer, where no newer decision can be seen.
func (a *agent) leaveWithoutTag(ctx context.Context) {
	if i := a.state.Intent; i == nil || i.Rejected == "" {
		return
	}
	st, err := a.bootc.status(ctx)
	if err != nil {
		slog.Error("read the host status", "error", err)
		return
	}
	a.leaveUnhealthy(ctx, st)
}
