package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// commandTimeout bounds each command, a pull included.
const commandTimeout = time.Hour

// killDelay bounds the wait for a child that keeps the output open after its command has ended.
const killDelay = 5 * time.Second

// runner executes a command and returns its stdout.
type runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// A command can leave children, so it gets a process group that can be killed as a whole.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd) }
	cmd.WaitDelay = killDelay
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The command itself succeeded, only a child kept the output open.
		err = nil
	}
	if err != nil {
		if cmd.Process != nil {
			_ = killGroup(cmd)
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("timed out: %w", err)
		}
		return nil, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func killGroup(cmd *exec.Cmd) error {
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// deployment is one slot of `bootc status --json`.
type deployment struct {
	Image *struct {
		Image struct {
			Image     string `json:"image"`
			Transport string `json:"transport"`
		} `json:"image"`
		ImageDigest string `json:"imageDigest"`
	} `json:"image"`
	// Composefs is nil on hosts with the ostree backend.
	Composefs *struct {
		Verity string `json:"verity"`
	} `json:"composefs"`
}

// is also checks the pinned reference, in case bootc reports a platform digest for an index.
func (d *deployment) is(digest string) bool {
	return d != nil && d.Image != nil &&
		(d.Image.ImageDigest == digest || strings.HasSuffix(d.Image.Image.Image, "@"+digest))
}

func (d *deployment) digest() string {
	if d == nil || d.Image == nil {
		return ""
	}
	return d.Image.ImageDigest
}

type hostStatus struct {
	Staged         *deployment `json:"staged"`
	Booted         *deployment `json:"booted"`
	Rollback       *deployment `json:"rollback"`
	RollbackQueued bool        `json:"rollbackQueued"`
}

// next returns the deployment that the next boot will use.
func (s hostStatus) next() *deployment {
	switch {
	case s.Staged != nil:
		return s.Staged
	case s.RollbackQueued:
		return s.Rollback
	default:
		return s.Booted
	}
}

type bootc struct {
	run              runner
	apply            bool
	dryRun           bool
	enforceSigpolicy bool
}

func (b *bootc) status(ctx context.Context) (hostStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	out, err := b.run.Run(ctx, "bootc", "status", "--json")
	if err != nil {
		return hostStatus{}, err
	}
	var host struct {
		Status hostStatus `json:"status"`
	}
	if err := json.Unmarshal(out, &host); err != nil {
		return hostStatus{}, fmt.Errorf("decode bootc status: %w", err)
	}
	if host.Status.Booted == nil || host.Status.Booted.Image == nil {
		return hostStatus{}, errors.New("host is not booted from a bootc image")
	}
	return host.Status, nil
}

// switchTo only stages the image, the reboot is a step of its own.
func (b *bootc) switchTo(ctx context.Context, ref string) error {
	args := []string{"switch", "--quiet"}
	if b.enforceSigpolicy {
		args = append(args, "--enforce-container-sigpolicy")
	}
	return b.exec(ctx, "bootc", append(args, ref)...)
}

func (b *bootc) rollback(ctx context.Context) error {
	return b.change(ctx, "rollback")
}

// dropStaged removes the staged image, so the next boot uses what is already installed.
func (b *bootc) dropStaged(ctx context.Context, staged *deployment) error {
	if staged.Composefs == nil {
		// bootc has no command for this on ostree, where the staged deployment is always number 0.
		return b.exec(ctx, "ostree", "admin", "undeploy", "0")
	}
	return b.exec(ctx, "bootc", "delete-deployment", staged.Composefs.Verity)
}

// reboot is for a next boot that is already set up, where bootc has nothing to apply.
func (b *bootc) reboot(ctx context.Context) error {
	return b.exec(ctx, "systemctl", "reboot")
}

func (b *bootc) change(ctx context.Context, args ...string) error {
	if b.apply {
		args = append(args, "--apply")
	}
	return b.exec(ctx, "bootc", args...)
}

func (b *bootc) exec(ctx context.Context, name string, args ...string) error {
	command := name + " " + strings.Join(args, " ")
	if b.dryRun {
		slog.Info("dry run, command skipped", "command", command)
		return nil
	}
	slog.Info("running", "command", command)
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	_, err := b.run.Run(ctx, name, args...)
	return err
}
