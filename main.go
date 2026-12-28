// Command bootc-agent keeps a bootc host on the image its registry tag points to.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// exitWrongSettings is EX_CONFIG of sysexits. A panic exits with 2, so 2 cannot tell the two apart.
const exitWrongSettings = 78

type config struct {
	image                      string
	checkInterval              time.Duration
	apply, dryRun, enforceSigs bool
	version                    bool
}

func parseConfig(args []string, getenv func(string) string) (config, error) {
	var c config
	var envErr error
	envBool := func(key string) bool {
		v, err := strconv.ParseBool(cmp.Or(getenv(key), "false"))
		if err != nil {
			envErr = errors.Join(envErr, fmt.Errorf("%s: %w", key, err))
		}
		return v
	}
	envDuration := func(key, fallback string) time.Duration {
		v, err := time.ParseDuration(cmp.Or(getenv(key), fallback))
		if err != nil {
			envErr = errors.Join(envErr, fmt.Errorf("%s: %w", key, err))
		}
		return v
	}

	f := flag.NewFlagSet("bootc-agent", flag.ContinueOnError)
	f.StringVar(&c.image, "image", getenv("BOOTC_AGENT_IMAGE"), "image to follow: registry/repository:tag")
	f.DurationVar(&c.checkInterval, "check-interval", envDuration("BOOTC_AGENT_CHECK_INTERVAL", "15m"), "how often to read the tag")
	f.BoolVar(&c.apply, "apply", envBool("BOOTC_AGENT_APPLY"), "reboot into the new image at once")
	f.BoolVar(&c.dryRun, "dry-run", envBool("BOOTC_AGENT_DRY_RUN"), "log bootc changes instead of running them")
	f.BoolVar(&c.enforceSigs, "enforce-sigpolicy", envBool("BOOTC_AGENT_ENFORCE_SIGPOLICY"), "require a signature policy on switch")
	f.BoolVar(&c.version, "version", false, "print the version and exit")
	if err := f.Parse(args); err != nil {
		return c, err
	}
	if f.NArg() > 0 {
		envErr = errors.Join(envErr, fmt.Errorf("unexpected argument %q, a boolean flag needs the form -flag=false", f.Arg(0)))
	}
	if c.checkInterval <= 0 {
		envErr = errors.Join(envErr, errors.New("check-interval must be more than 0"))
	}
	return c, envErr
}

// summary is what the start line shows.
func (c config) summary() []any {
	return []any{"version", version, "image", c.image, "apply", c.apply, "dry_run", c.dryRun, "check_interval", c.checkInterval.String()}
}

func run(ctx context.Context, c config) error {
	img, err := parseImage(c.image)
	if err != nil {
		return err
	}
	a := &agent{
		image:          img,
		bootc:          &bootc{run: execRunner{}, apply: c.apply, dryRun: c.dryRun, enforceSigpolicy: c.enforceSigs},
		run:            execRunner{},
		lookupInterval: 30 * time.Second,
		checkInterval:  c.checkInterval,
	}
	slog.Info("started", c.summary()...)
	return a.follow(ctx)
}

func main() {
	c, err := parseConfig(os.Args[1:], os.Getenv)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if c.version {
		fmt.Println(version)
		return
	}
	if err == nil {
		_, err = parseImage(c.image)
	}
	if err != nil {
		slog.Error("wrong settings", "error", err)
		os.Exit(exitWrongSettings)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err = run(ctx, c)
	if err != nil {
		slog.Error("bootc-agent stopped", "error", err)
		os.Exit(1)
	}
}
