package main

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// image is the tag the host follows, for example registry.example.com/os/base:stable.
type image struct {
	Registry   string
	Repository string
	Tag        string
}

// tagPattern is what a registry allows as a tag.
var tagPattern = regexp.MustCompile(`^\w[\w.-]{0,127}$`)

func parseImage(ref string) (image, error) {
	registry, rest, _ := strings.Cut(ref, "/")
	repository, tag, _ := strings.Cut(rest, ":")
	if registry == "" || repository == "" || !tagPattern.MatchString(tag) || strings.ContainsAny(ref, "@ ") {
		return image{}, fmt.Errorf("image %q: want registry/repository:tag", ref)
	}
	return image{Registry: registry, Repository: repository, Tag: tag}, nil
}

func (i image) name() string { return i.Registry + "/" + i.Repository }

// tracks reports whether the deployment comes from this repository, under any tag or digest.
func (i image) tracks(d *deployment) bool {
	ref := d.Image.Image
	rest, ok := strings.CutPrefix(ref.Image, i.name())
	return ok && ref.Transport == "registry" && (rest == "" || rest[0] == ':' || rest[0] == '@')
}

type agent struct {
	image image
	bootc *bootc
	run   runner
	// lookupInterval is the pause after a check that failed.
	lookupInterval time.Duration
	// checkInterval is the time between two reads of the tag.
	checkInterval time.Duration
}

// follow keeps the host on the image of the tag.
func (a *agent) follow(ctx context.Context) error {
	for {
		wait := a.checkInterval
		if err := a.checkTag(ctx); err != nil && ctx.Err() == nil {
			wait = min(wait, a.lookupInterval)
			slog.Warn("tag check failed, trying again", "after", wait, "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// checkTag moves the host to the image the tag points to now.
func (a *agent) checkTag(ctx context.Context) error {
	want, err := readManifest(ctx, a.run, a.image)
	if err != nil {
		return err
	}
	st, err := a.bootc.status(ctx)
	if err != nil {
		return err
	}
	if want.has(st.Booted) && want.has(st.next()) {
		slog.Info("the host follows the tag", "digest", want.digest)
		return nil
	}
	if !a.image.tracks(st.Booted) {
		return fmt.Errorf("host is booted from %s, not from %s", st.Booted.Image.Image.Image, a.image.name())
	}
	return a.moveTo(ctx, st, want)
}

func (a *agent) moveTo(ctx context.Context, st hostStatus, want tagged) error {
	slog.Info("host", "booted", st.Booted.digest(), "staged", st.Staged.digest(),
		"rollback", st.Rollback.digest(), "rollback_queued", st.RollbackQueued)
	switch {
	case want.has(st.next()):
		return a.reboot(ctx, want.digest)
	// bootc refuses to switch to an image the host already has, so only the staged one has to go.
	case st.Staged != nil && (want.has(st.Booted) || st.RollbackQueued && want.has(st.Rollback)):
		if err := a.bootc.dropStaged(ctx, st.Staged); err != nil {
			return err
		}
		after := st
		after.Staged = nil
		if !a.bootc.dryRun {
			var err error
			if after, err = a.bootc.status(ctx); err != nil {
				return err
			}
		}
		if after.Staged != nil {
			return fmt.Errorf("%s is still staged", after.Staged.digest())
		}
		if want.has(after.Booted) && want.has(after.next()) {
			return nil
		}
		return a.moveTo(ctx, after, want)
	// A second `bootc rollback` cancels a queued one, so the booted image stays.
	case st.Staged == nil && st.RollbackQueued && want.has(st.Booted), !st.RollbackQueued && want.has(st.Rollback):
		return a.bootc.rollback(ctx)
	}
	if err := a.bootc.switchTo(ctx, a.image.name()+"@"+want.digest); err != nil {
		return err
	}
	return a.reboot(ctx, want.digest)
}

// reboot boots the image that is set up, or leaves that to the next reboot by hand.
func (a *agent) reboot(ctx context.Context, digest string) error {
	if !a.bootc.apply {
		slog.Info("the image waits for the next reboot", "digest", digest)
		return nil
	}
	return a.bootc.reboot(ctx)
}
