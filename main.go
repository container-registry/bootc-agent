// Command bootc-agent keeps a bootc host on the image its registry tag points to.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	secretEnv     = "BOOTC_AGENT_SECRET"
	defaultListen = ":9180"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// exitWrongSettings is EX_CONFIG of sysexits. A panic exits with 2, so 2 cannot tell the two apart.
const exitWrongSettings = 78

type config struct {
	image, healthCmd                         string
	listen, tlsCert, tlsKey                  string
	secret                                   string
	statePath                                string
	healthTimeout                            time.Duration
	checkInterval, maxDelay                  time.Duration
	pullStallTimeout                         time.Duration
	apply, dryRun, enforceSigs, registryHTTP bool
	version                                  bool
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
	f.StringVar(&c.listen, "listen", getenv("BOOTC_AGENT_LISTEN"), "listen address for webhooks, "+defaultListen+" if only "+secretEnv+" is set")
	f.StringVar(&c.tlsCert, "tls-cert", getenv("BOOTC_AGENT_TLS_CERT"), "TLS certificate file for webhooks")
	f.StringVar(&c.tlsKey, "tls-key", getenv("BOOTC_AGENT_TLS_KEY"), "TLS key file for webhooks")
	f.StringVar(&c.image, "image", getenv("BOOTC_AGENT_IMAGE"), "image to follow: registry/repository:tag")
	f.StringVar(&c.healthCmd, "health-cmd", getenv("BOOTC_AGENT_HEALTH_CMD"), "shell command that must pass after an update")
	f.DurationVar(&c.healthTimeout, "health-timeout", envDuration("BOOTC_AGENT_HEALTH_TIMEOUT", "5m"), "how long the health command may keep failing")
	f.DurationVar(&c.checkInterval, "check-interval", envDuration("BOOTC_AGENT_CHECK_INTERVAL", "15m"), "how often to read the tag")
	f.DurationVar(&c.maxDelay, "max-delay", envDuration("BOOTC_AGENT_MAX_DELAY", "0"), "longest random pause before a pull and before a reboot, 0 turns it off")
	f.DurationVar(&c.pullStallTimeout, "pull-stall-timeout", envDuration("BOOTC_AGENT_PULL_STALL_TIMEOUT", "5m"), "end a pull that makes no progress for this long, 0 turns it off")
	f.StringVar(&c.statePath, "state", cmp.Or(getenv("BOOTC_AGENT_STATE"), "/var/lib/bootc-agent/state.json"), "state file")
	f.BoolVar(&c.apply, "apply", envBool("BOOTC_AGENT_APPLY"), "reboot into the new image at once")
	f.BoolVar(&c.dryRun, "dry-run", envBool("BOOTC_AGENT_DRY_RUN"), "log bootc changes instead of running them")
	f.BoolVar(&c.enforceSigs, "enforce-sigpolicy", envBool("BOOTC_AGENT_ENFORCE_SIGPOLICY"), "require a signature policy on switch")
	f.BoolVar(&c.registryHTTP, "registry-http", envBool("BOOTC_AGENT_REGISTRY_HTTP"), "the registry has no TLS, so send the HEAD request over http")
	f.BoolVar(&c.version, "version", false, "print the version and exit")
	if err := f.Parse(args); err != nil {
		return c, err
	}
	if f.NArg() > 0 {
		envErr = errors.Join(envErr, fmt.Errorf("unexpected argument %q, a boolean flag needs the form -flag=false", f.Arg(0)))
	}
	c.secret = getenv(secretEnv)
	if c.secret == "" && (c.listen != "" || c.tlsCert != "" || c.tlsKey != "") {
		envErr = errors.Join(envErr, errors.New("a listener needs "+secretEnv))
	}
	if (c.tlsCert == "") != (c.tlsKey == "") {
		envErr = errors.Join(envErr, errors.New("tls-cert and tls-key go together"))
	}
	if c.checkInterval <= 0 {
		envErr = errors.Join(envErr, errors.New("check-interval must be more than 0"))
	}
	if c.maxDelay < 0 {
		envErr = errors.Join(envErr, errors.New("max-delay must not be negative"))
	}
	if c.pullStallTimeout < 0 {
		envErr = errors.Join(envErr, errors.New("pull-stall-timeout must not be negative"))
	}
	if c.healthTimeout <= 0 {
		envErr = errors.Join(envErr, errors.New("health-timeout must be more than 0"))
	}
	return c, envErr
}

// summary is what the start line shows, without the secret and the text of the health command.
func (c config) summary() []any {
	healthCmd := "set"
	if c.healthCmd == "" {
		healthCmd = "not set"
	}
	stall := c.pullStallTimeout.String()
	if c.pullStallTimeout == 0 {
		stall = "off"
	}
	address := cmp.Or(c.listen, defaultListen)
	if c.secret == "" {
		address = "off"
	}
	return []any{
		"version", version, "webhook_address", address, "image", c.image, "apply", c.apply, "dry_run", c.dryRun,
		"health_cmd", healthCmd, "health_timeout", c.healthTimeout.String(), "check_interval", c.checkInterval.String(), "max_delay", c.maxDelay.String(),
		"pull_stall_timeout", stall,
	}
}

// readBootID returns "" if the kernel does not tell, then each start of the agent counts as a boot.
func readBootID() string {
	id, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		slog.Warn("read the boot id", "error", err)
	}
	return strings.TrimSpace(string(id))
}

func run(ctx context.Context, c config, release <-chan os.Signal) error {
	img, err := parseImage(c.image)
	if err != nil {
		return err
	}
	a := &agent{
		image:          img,
		head:           newHeadReader(img, c.registryHTTP),
		bootc:          &bootc{run: execRunner{}, pull: execRunner{stallTimeout: c.pullStallTimeout}, apply: c.apply, dryRun: c.dryRun, enforceSigpolicy: c.enforceSigs},
		run:            execRunner{},
		healthCmd:      c.healthCmd,
		healthTimeout:  c.healthTimeout,
		healthInterval: 10 * time.Second,
		lookupInterval: 30 * time.Second,
		retryInterval:  time.Minute,
		checkInterval:  c.checkInterval,
		rebootGrace:    10 * time.Minute,
		maxDelay:       c.maxDelay,
		statePath:      c.statePath,
		bootID:         readBootID(),
		release:        release,
	}
	a.loadState()

	slog.Info("started", c.summary()...)
	// Without a secret no port is opened and only the timer reads the tag.
	if c.secret == "" {
		return a.follow(ctx)
	}
	wake := make(chan struct{}, 1)
	a.wake = wake
	srv := &http.Server{
		Addr:              cmp.Or(c.listen, defaultListen),
		Handler:           webhookHandler(c.secret, img, wake),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	defer srv.Close()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go func() {
		if c.tlsCert != "" {
			stop(srv.ListenAndServeTLS(c.tlsCert, c.tlsKey))
			return
		}
		stop(srv.ListenAndServe())
	}()
	err = a.follow(ctx)
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return fmt.Errorf("webhook listener: %w", cause)
	}
	return err
}

func main() {
	c, err := parseConfig(os.Args[1:], os.Getenv)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	// Child processes do not need the secret.
	_ = os.Unsetenv(secretEnv)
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
	// One waiting request is enough, more would do the same.
	release := make(chan os.Signal, 1)
	signal.Notify(release, syscall.SIGUSR1)
	err = run(ctx, c, release)
	if err != nil {
		slog.Error("bootc-agent stopped", "error", err)
		os.Exit(1)
	}
}
