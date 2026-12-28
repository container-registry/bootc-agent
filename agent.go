package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	// More reboots than maxReboots are a loop, within rebootWindow or with no healthy result in between.
	maxReboots   = 3
	rebootWindow = 30 * time.Minute
)

// errTagMoved stops a move whose image is no longer on the tag.
var errTagMoved = errors.New("the tag moved to another image")

// image is the tag the host follows, for example registry.example.com/os/base:stable.
type image struct {
	Registry   string
	Repository string
	Tag        string
}

// The patterns follow the grammar for image references that skopeo uses.
var (
	hostPattern = regexp.MustCompile(`^` + hostLabel + `(\.` + hostLabel + `)*(:\d+)?$`)
	pathPattern = regexp.MustCompile(`^` + pathPart + `(/` + pathPart + `)*$`)
	tagPattern  = regexp.MustCompile(`^\w[\w.-]{0,127}$`)
)

const (
	maxName   = 255
	hostLabel = `[[:alnum:]]([[:alnum:]-]*[[:alnum:]])?`
	pathPart  = `[a-z\d]+((\.|_|__|-+)[a-z\d]+)*`
)

func parseImage(ref string) (image, error) {
	registry, rest, _ := strings.Cut(ref, "/")
	repository, tag, _ := strings.Cut(rest, ":")
	if !hostPattern.MatchString(registry) || !pathPattern.MatchString(repository) || !tagPattern.MatchString(tag) {
		return image{}, fmt.Errorf("image %q: want registry/repository:tag", ref)
	}
	img := image{Registry: registry, Repository: repository, Tag: tag}
	if len(img.name()) > maxName {
		return image{}, fmt.Errorf("image %q: the name has more than %d characters", ref, maxName)
	}
	return img, nil
}

func (i image) name() string { return i.Registry + "/" + i.Repository }

// tracks reports whether the deployment comes from this repository, under any tag or digest.
func (i image) tracks(d *deployment) bool {
	ref := d.Image.Image
	rest, ok := strings.CutPrefix(ref.Image, i.name())
	return ok && ref.Transport == "registry" && (rest == "" || rest[0] == ':' || rest[0] == '@')
}

type result struct {
	Time   time.Time `json:"time"`
	Digest string    `json:"digest"`
	Action string    `json:"action"`
	Error  string    `json:"error,omitempty"`
}

// move is a step of the tag to another image.
type move struct {
	To string `json:"to"`
	// RollBack is set if the tag went back to an image it had before, so the image gets no health check.
	RollBack bool `json:"roll_back,omitempty"`
}

// intent is the deployment the host should boot next, saved before the command that may reboot it.
type intent struct {
	Digest string `json:"digest"`
	// Check asks for the health check after the boot.
	Check bool `json:"check,omitempty"`
	// OnHost is set if no switch was needed, so the image in the rollback slot later is no sign of a failed boot.
	OnHost bool `json:"on_host,omitempty"`
	// Rejected is the image that failed its health check, with the reason.
	Rejected string `json:"rejected,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// NoEffect counts the rollbacks from Rejected after which the host booted it again.
	NoEffect int `json:"no_effect,omitempty"`
	// Checks counts the boots in which the health check started and did not end, CheckBoot is the last of them.
	Checks    int    `json:"checks,omitempty"`
	CheckBoot string `json:"check_boot,omitempty"`
}

// state survives the reboot between a change and its result.
type state struct {
	Target move    `json:"target"`
	Intent *intent `json:"intent,omitempty"`
	Last   *result `json:"last,omitempty"`
	// Rejected failed its health check or did not boot, so it is not tried again while the tag stays on it.
	Rejected string `json:"rejected,omitempty"`
	// Reboots are the recent ones this agent asked for.
	Reboots []time.Time `json:"reboots,omitempty"`
	// Unproven counts the own reboots since the last healthy result, however long they take.
	Unproven int `json:"unproven_reboots,omitempty"`
	// Held is why the agent stopped moving the host. heldForTime ends by itself, others when the tag moves or with a release.
	Held string `json:"held,omitempty"`
	// HeldFor is the image that caused the hold, so it cannot end the hold itself.
	HeldFor string `json:"held_for,omitempty"`
	// Retry is the last move if it failed.
	Retry *retry `json:"retry,omitempty"`
	// History are the images the tag had, oldest first, without those it was rolled back from.
	History []string `json:"history,omitempty"`
}

// heldForTime is a hold that ends when the oldest of these reboots leaves rebootWindow.
const heldForTime = "too many reboots in a short time"

// hold reports whether another reboot would be a loop.
func (s *state) hold(now time.Time) bool {
	s.Reboots = slices.DeleteFunc(s.Reboots, func(t time.Time) bool { return now.Sub(t) >= rebootWindow })
	switch {
	case s.Unproven >= maxReboots:
		s.Held = "too many reboots"
	case s.Held != "" && s.Held != heldForTime:
	case len(s.Reboots) >= maxReboots:
		s.Held = heldForTime
	default:
		s.Held, s.HeldFor = "", ""
	}
	return s.Held != ""
}

func (s *state) endHold() { s.Held, s.HeldFor, s.Reboots, s.Unproven = "", "", nil, 0 }

// countReboot counts a reboot before it is asked for and returns how to take it back.
func (s *state) countReboot() (undo func()) {
	reboots, unproven := s.Reboots, s.Unproven
	s.Reboots, s.Unproven = append(slices.Clone(reboots), time.Now().UTC()), unproven+1
	return func() { s.Reboots, s.Unproven = reboots, unproven }
}

type agent struct {
	image image
	// head reads the digest of the tag without its manifest, nil for never.
	head *headReader
	// seen is what the tag pointed to at the last read of its manifest.
	seen           tagged
	bootc          *bootc
	run            runner
	healthCmd      string
	healthTimeout  time.Duration
	healthInterval time.Duration
	lookupInterval time.Duration
	// checkInterval is the time between two reads of the tag.
	checkInterval time.Duration
	// retryInterval is the pause after the first failed move.
	retryInterval time.Duration
	// rebootGrace is how long a requested reboot may take before it is requested again.
	rebootGrace time.Duration
	// maxDelay is the longest random pause before a pull and before a reboot, 0 for none.
	maxDelay time.Duration
	// rebootAsked is set while a requested reboot has not happened yet.
	rebootAsked time.Time
	// recheck asks for a check of the tag soon, because it moved during a pull.
	recheck   bool
	statePath string
	// bootID differs after each boot, so a restart of the agent is no reset of the machine.
	bootID string
	// release delivers a local request to end the hold.
	release <-chan os.Signal
	// wake delivers a request to check the tag now, nil without a webhook.
	wake  <-chan struct{}
	state state
}

// loadState starts empty if the file cannot be used, since an agent that exits would leave the host without updates.
func (a *agent) loadState() {
	data, err := os.ReadFile(a.statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var saved state
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err == nil {
		a.state = saved
		return
	}
	aside := a.statePath + ".unreadable-" + time.Now().UTC().Format("20060102T150405Z")
	if a.bootc.dryRun {
		aside = ""
	} else if moveErr := os.Rename(a.statePath, aside); moveErr != nil {
		aside, err = "", errors.Join(err, moveErr)
	}
	slog.Error("STATE FILE UNREADABLE, starting from the booted image. A failed image is no longer marked and a planned health check is lost",
		"file", a.statePath, "moved_to", aside, "error", err)
}

func (a *agent) saveState() error {
	if a.bootc.dryRun {
		return nil
	}
	data, err := json.Marshal(a.state)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.statePath), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(a.statePath), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	// The reboot can follow at once, so the state has to be on disk before the rename.
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), a.statePath); err != nil {
		return err
	}
	return syncDir(filepath.Dir(a.statePath))
}

// syncDir makes a rename in the directory survive a power loss.
func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// report logs the outcome, which is also kept in the state file.
func (a *agent) report(digest, action string, err error) {
	res := &result{Time: time.Now().UTC(), Digest: digest, Action: action}
	if err != nil {
		res.Error = err.Error()
		slog.Error("result", "digest", digest, "action", action, "error", err)
	} else {
		slog.Info("result", "digest", digest, "action", action)
	}
	a.state.Last = res
	if err := a.saveState(); err != nil {
		slog.Error("save state", "error", err)
	}
}

// follow settles the last change and then keeps the host on the image of the tag.
func (a *agent) follow(ctx context.Context) error {
	for err := a.settle(ctx); err != nil && ctx.Err() == nil; err = a.settle(ctx) {
		slog.Warn("the last change could not be settled, trying again", "after", a.lookupInterval, "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(a.lookupInterval):
		}
	}
	check := a.tryCheck(ctx)
	timer := a.checkTimer()
	for {
		if check == nil && a.recheck {
			check = time.After(a.lookupInterval)
		}
		a.recheck = false
		// A planned check also covers a retry that is due.
		var retry <-chan time.Time
		if check == nil {
			retry = a.retryTimer()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-check:
			check = a.tryCheck(ctx)
		case <-a.wake:
			check = a.tryCheck(ctx)
		case <-retry:
			check = a.tryCheck(ctx)
		case <-timer:
			check = a.tryCheck(ctx)
			timer = a.checkTimer()
		case <-a.holdTimer():
			if !a.state.hold(time.Now()) {
				slog.Info("the hold is over, checking the tag")
				check = a.tryCheck(ctx)
			}
		case <-a.rebootTimer():
			slog.Warn("the host did not reboot, checking again", "after", a.rebootGrace)
			a.rebootAsked = time.Time{}
			check = a.tryCheck(ctx)
		case <-a.release:
			slog.Info("released, checking the tag", "held", a.state.Held)
			a.state.endHold()
			a.rebootAsked = time.Time{}
			if a.state.Retry != nil {
				a.state.Retry.At = time.Time{}
			}
			// The release has to survive a restart while the registry does not answer.
			if err := a.saveState(); err != nil {
				slog.Error("save state", "error", err)
			}
			check = a.tryCheck(ctx)
		}
	}
}

// checkTimer returns the time for the next regular check.
func (a *agent) checkTimer() <-chan time.Time {
	return time.After(jitter(a.checkInterval))
}

// tryCheck returns the time for the next try, or nil if none is needed.
func (a *agent) tryCheck(ctx context.Context) <-chan time.Time {
	err := a.checkTag(ctx)
	if err == nil || ctx.Err() != nil {
		return nil
	}
	// The regular check can come first.
	slog.Warn("tag check failed, trying again", "after", min(a.lookupInterval, a.checkInterval), "error", err)
	return time.After(a.lookupInterval)
}

// checkTag moves the host to the image the tag points to now.
func (a *agent) checkTag(ctx context.Context) error {
	want, err := a.readTag(ctx)
	if err != nil {
		a.leaveWithoutTag(ctx)
		return err
	}
	st, err := a.bootc.status(ctx)
	if err != nil {
		return err
	}
	return a.followTag(ctx, st, want)
}

// followTag moves the host to the image of the tag.
func (a *agent) followTag(ctx context.Context, st hostStatus, want tagged) error {
	// An image that failed here does not end the hold.
	if a.state.Held != "" && want.digest != a.state.HeldFor && want.digest != a.state.Rejected {
		slog.Info("the tag moved to another image, the hold ends", "held", a.state.Held, "digest", want.digest)
		a.state.endHold()
	}
	a.state.remember(st.Booted.digest())
	if a.state.Target.To != want.digest {
		back := a.state.Target.To != "" && slices.Contains(a.state.History, want.digest)
		// Another image gets its own tries, as after a hold.
		a.state.Unproven = 0
		a.state.Target = move{To: want.digest, RollBack: back}
		a.state.visit(a.state.Target)
	}
	if want.digest == a.state.Rejected {
		slog.Warn("the tag points to an image that failed here, waiting until it moves", "digest", want.digest)
		if a.onUnhealthy(st) {
			a.leaveUnhealthy(ctx, st)
		} else {
			a.state.Retry = nil
		}
		return a.saveState()
	}
	a.state.Rejected = ""
	if want.has(st.next()) && !a.rebootMissing(st, want.digest) {
		slog.Info("the host follows the tag", "digest", want.digest)
		a.state.Retry = nil
		// A roll back to the booted image also ends a health check that failed or is still due.
		if i := a.state.Intent; i != nil && (!st.next().is(i.Digest) || a.state.Target.RollBack && st.Booted.is(want.digest)) {
			a.state.Intent = nil
		}
		return a.saveState()
	}
	target := a.state.Target
	if r := a.state.Retry; r != nil && r.Digest == want.digest {
		if wait := r.wait(); wait > 0 {
			slog.Info("the failed move is not due yet", "digest", r.Digest, "tries", r.Tries, "after", wait.Round(time.Second))
			return a.saveState()
		}
		slog.Info("trying the failed move again", "digest", r.Digest, "tries", r.Tries)
	}
	action, err := a.moveTo(ctx, st, target)
	a.finish(target, action, err)
	return nil
}

func (a *agent) moveTo(ctx context.Context, st hostStatus, target move) (string, error) {
	slog.Info("host", "booted", st.Booted.digest(), "staged", st.Staged.digest(),
		"rollback", st.Rollback.digest(), "rollback_queued", st.RollbackQueued)
	if !a.image.tracks(st.Booted) {
		return "refused", fmt.Errorf("host is booted from %s, not from %s", st.Booted.Image.Image.Image, a.image.name())
	}
	want := intent{Digest: target.To, OnHost: st.Booted.is(target.To) || st.Rollback.is(target.To)}
	if a.rebootMissing(st, target.To) {
		return a.finishReboot(ctx, st, target, want)
	}
	if err := a.held(st, target); err != nil {
		return "held", err
	}

	// bootc refuses to switch to an image the host already has, so only the staged one has to go.
	if st.Staged != nil && (st.Booted.is(target.To) || st.RollbackQueued && st.Rollback.is(target.To)) {
		want.Check = !st.Booted.is(target.To) && !target.RollBack
		return a.unstage(ctx, st, target, want)
	}
	// A second `bootc rollback` cancels a queued one, so the booted image stays.
	leaving := a.onUnhealthy(st)
	rollback := func(ctx context.Context) error {
		return a.rebootInto(ctx, target.To, leaving, false, a.bootc.rollback)
	}
	if st.Staged == nil && st.RollbackQueued && st.Booted.is(target.To) {
		return a.change(ctx, "rolled_back", want, rollback)
	}

	// An image the tag went back to gets no health check, otherwise two bad images would swap forever.
	want.Check = !target.RollBack
	// bootc refuses to switch to an image that is already in the rollback slot.
	if !st.RollbackQueued && st.Rollback.is(target.To) {
		return a.change(ctx, "rolled_back", want, rollback)
	}
	return a.change(ctx, "switched", want, func(ctx context.Context) error {
		if err := a.pause(ctx, "pull", target.To, leaving, false); err != nil {
			return err
		}
		if err := a.bootc.switchTo(ctx, a.image.name()+"@"+target.To); err != nil || !a.bootc.apply {
			return err
		}
		return a.rebootInto(ctx, target.To, leaving, true, a.bootc.reboot)
	})
}

// rebootInto runs the command that reboots into the image, unless the tag moved away during a delay or the pull.
func (a *agent) rebootInto(ctx context.Context, digest string, leaving, pulled bool, command func(context.Context) error) error {
	if !a.bootc.apply {
		return command(ctx)
	}
	if err := a.pause(ctx, "reboot", digest, leaving, pulled); err != nil {
		return err
	}
	if a.bootc.dryRun {
		return command(ctx)
	}
	undo := a.state.countReboot()
	// Without a saved count only an unhealthy image may be left, as in change.
	if err := a.saveState(); err != nil && !leaving {
		undo()
		return fmt.Errorf("save state: %w", err)
	}
	err := command(ctx)
	if err != nil && !interrupted(ctx, err) {
		undo()
		return err
	}
	a.rebootAsked = time.Now()
	return err
}

// stillOnTag returns errTagMoved if the tag shows another image. A tag that cannot be read does not stop the move.
func (a *agent) stillOnTag(ctx context.Context, digest string) error {
	want, err := a.readTag(ctx)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		slog.Warn("the tag could not be read again, going on", "digest", digest, "error", err)
	case want.digest != digest:
		slog.Warn("the tag moved in the meantime, this image is dropped", "digest", digest, "tag", want.digest)
		return errTagMoved
	}
	return nil
}

// unstage drops the staged image and then checks that the next boot uses the target.
func (a *agent) unstage(ctx context.Context, st hostStatus, target move, want intent) (string, error) {
	previous, leaving := a.state.Intent, a.onUnhealthy(st)
	action, err := a.change(ctx, "unstaged", want, func(ctx context.Context) error {
		return a.bootc.dropStaged(ctx, st.Staged)
	})
	if err != nil || action != "unstaged" {
		return action, err
	}
	if a.bootc.dryRun {
		st.Staged = nil
	} else if st, err = a.bootc.status(ctx); err != nil {
		return "failed", err
	}
	if st.Staged != nil {
		a.state.Intent = previous
		return "failed", fmt.Errorf("%s is still staged", st.Staged.digest())
	}
	if !st.next().is(target.To) {
		return a.moveTo(ctx, st, target)
	}
	if st.Booted.is(target.To) {
		a.state.Intent = nil
		return action, nil
	}
	if !a.bootc.apply {
		return action, nil
	}
	return a.change(ctx, action, want, func(ctx context.Context) error {
		return a.rebootInto(ctx, target.To, leaving, false, a.bootc.reboot)
	})
}

// reboot is a change that also reboots the host with apply, which counts even if a shutdown cuts it off.
func (a *agent) reboot(ctx context.Context, action string, want intent, command func(context.Context) error) (string, error) {
	undo := func() {}
	if a.bootc.apply {
		undo = a.state.countReboot()
	}
	action, err := a.change(ctx, action, want, command)
	if err != nil {
		undo()
	} else if a.bootc.apply && !a.bootc.dryRun {
		a.rebootAsked = time.Now()
	}
	return action, err
}

// change saves the intent first, because the command may reboot the host before it returns.
func (a *agent) change(ctx context.Context, action string, want intent, command func(context.Context) error) (string, error) {
	previous := a.state.Intent
	a.state.Intent = &want
	a.state.Last = &result{Time: time.Now().UTC(), Digest: want.Digest, Action: "started"}
	if err := a.saveState(); err != nil {
		// The tag may still move a host off an unhealthy image. The agent's own rollback could loop without a saved count.
		if previous == nil || previous.Rejected == "" || want.Rejected != "" {
			a.state.Intent = previous
			return "failed", fmt.Errorf("save state: %w", err)
		}
		slog.Error("state not saved, leaving the unhealthy image without it", "digest", want.Digest, "error", err)
	}
	err := command(ctx)
	if err != nil && interrupted(ctx, err) {
		slog.Info("command interrupted, the next start settles it", "digest", want.Digest, "error", err)
		return "started", nil
	}
	if err != nil {
		// If only the reboot failed, the image can still boot later and needs its health check then.
		if st, statusErr := a.bootc.status(ctx); statusErr != nil || !a.waitsForBoot(st, want.Digest) {
			a.state.Intent = previous
		}
		if errors.Is(err, errTagMoved) {
			a.recheck = true
			return "superseded", nil
		}
		return "failed", err
	}
	return action, nil
}

// interrupted reports whether a shutdown ended the command, which is how `--apply` can look from here.
func interrupted(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.Canceled) {
		return true
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && status.Signal() == syscall.SIGTERM
}

// settle runs at start: it compares the saved intent with the booted image and records the outcome.
func (a *agent) settle(ctx context.Context) error {
	if a.state.Intent == nil {
		return nil
	}
	want := *a.state.Intent
	st, err := a.bootc.status(ctx)
	if err != nil {
		return err
	}
	switch {
	case st.Booted.is(want.Digest) && want.Check:
		return a.verify(ctx, st, want.Digest)
	case st.Booted.is(want.Digest) && want.Rejected != "":
		a.state.Intent = nil
		a.report(want.Rejected, "rolled_back", errors.New(want.Reason))
	case st.Booted.is(want.Digest):
		a.state.Intent = nil
		a.report(want.Digest, "booted", nil)
	case st.next().is(want.Digest):
		slog.Info("waiting for the reboot", "digest", want.Digest)
	case a.onUnhealthy(st) && want.NoEffect+1 < maxRollbacks:
		slog.Warn("the rollback had no effect, trying it again", "digest", want.Rejected, "tries", want.NoEffect+1)
		want.NoEffect++
		// The next check repeats it, unless the tag has a better image by now.
		a.state.Intent = &want
		if err := a.saveState(); err != nil {
			slog.Error("save state", "error", err)
		}
	default:
		if a.onUnhealthy(st) {
			// These reboots end here, so they must not hold the host back from a fix.
			a.state.Reboots, a.state.Unproven = nil, 0
		}
		a.state.Intent = nil
		// A new image that is on the host but did not boot would lead to a reboot loop.
		if st.Rollback.is(want.Digest) && !want.OnHost {
			a.state.reject(want.Digest)
		}
		a.report(want.Digest, "not_booted", fmt.Errorf("host is booted from %s", st.Booted.digest()))
	}
	return nil
}

// verify checks the health of a new image that was just booted and rolls back if it fails.
func (a *agent) verify(ctx context.Context, st hostStatus, digest string) error {
	healthErr := a.checkHealth(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if healthErr == nil {
		a.state.Intent, a.state.Retry, a.state.Unproven = nil, nil, 0
		a.state.accept(digest)
		a.report(digest, "healthy", nil)
		return nil
	}
	slog.Error("health check failed, rolling back", "digest", digest, "error", healthErr)
	a.state.reject(digest)
	failed := *a.state.Intent
	failed.Rejected, failed.Reason = digest, healthErr.Error()
	if !errors.Is(healthErr, errNoResult) {
		failed.Checks, failed.CheckBoot = 0, ""
	}
	a.state.Intent = &failed
	a.rollBack(ctx, st)
	return nil
}

// waitHealthy repeats the health command until it passes or the timeout ends.
func (a *agent) waitHealthy(ctx context.Context) error {
	if a.healthCmd == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, a.healthTimeout)
	defer cancel()
	for {
		_, err := a.run.Run(ctx, "/bin/sh", "-c", a.healthCmd)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("health check: %w", err)
		case <-time.After(a.healthInterval):
		}
	}
}
