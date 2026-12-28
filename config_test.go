package main

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestConfigMistakes(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		timeout string
		wantErr string
	}{
		{"good", []string{"-apply=false", "-check-interval", "1m", "-health-timeout", "1m"}, "", ""},
		{"value after a boolean flag", []string{"-apply", "false", "-dry-run"}, "", `"false"`},
		{"stray argument at the end", []string{"-apply", "now"}, "", `"now"`},
		{"listener without a secret", []string{"-listen", ":9180"}, "", "listener"},
		{"certificate without a secret", []string{"-tls-cert", "a", "-tls-key", "b"}, "", "listener"},
		{"no interval", []string{"-check-interval=0"}, "", "check-interval"},
		{"timeout 0", nil, "0", "health-timeout"},
		{"negative delay", []string{"-max-delay=-1s"}, "", "max-delay"},
		{"negative stall timeout", []string{"-pull-stall-timeout=-1s"}, "", "pull-stall-timeout"},
		{"negative timeout", nil, "-5m", "health-timeout"},
		{"negative timeout flag", []string{"-health-timeout=-1s"}, "", "health-timeout"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{"BOOTC_AGENT_HEALTH_TIMEOUT": tt.timeout}
			_, err := parseConfig(tt.args, func(k string) string { return env[k] })
			if (err != nil) != (tt.wantErr != "") || err != nil && !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestStartLine(t *testing.T) {
	for _, tt := range []struct {
		config config
		want   []string
	}{
		{
			config{apply: true, healthCmd: "curl -u admin:pw localhost", healthTimeout: 5 * time.Minute, checkInterval: 15 * time.Minute, maxDelay: time.Hour, pullStallTimeout: 5 * time.Minute, secret: "s3cret"},
			[]string{"webhook_address=:9180", "apply=true", "health_cmd=set", "health_timeout=5m0s", "check_interval=15m0s", "max_delay=1h0m0s", "pull_stall_timeout=5m0s"},
		},
		{config{healthTimeout: time.Minute}, []string{"webhook_address=off", "apply=false", `health_cmd="not set"`, "health_timeout=1m0s", "max_delay=0s", "pull_stall_timeout=off"}},
	} {
		var out bytes.Buffer
		slog.New(slog.NewTextHandler(&out, nil)).Info("started", tt.config.summary()...)
		for _, want := range tt.want {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s has no %s", out.String(), want)
			}
		}
		if strings.Contains(out.String(), "s3cret") || strings.Contains(out.String(), "admin:pw") {
			t.Errorf("%s shows a secret", out.String())
		}
	}
}

func TestParseImage(t *testing.T) {
	for ref, want := range map[string]image{
		"registry.example.com:8443/os/team/base:stable":    {"registry.example.com:8443", "os/team/base", "stable"},
		"registry.example.com/base:stable":                 {"registry.example.com", "base", "stable"},
		"Registry-1.example.com/o-s/te__am/ba.se_1:Stable": {"Registry-1.example.com", "o-s/te__am/ba.se_1", "Stable"},
		"h/" + strings.Repeat("a", 253) + ":a":             {"h", strings.Repeat("a", 253), "a"},
	} {
		if got, err := parseImage(ref); err != nil || got != want {
			t.Errorf("%s: got %+v, %v", ref, got, err)
		}
	}
	for _, bad := range []string{
		"", "base:stable", "registry.example.com/os/base", "h/os/base@" + digestA, "h/os/base:a:b", "h/os:5000/base:a", "h/os/base:-a", "h/OS/base:a", "h//base:a",
		"h/os/base/:a", "h/os/-base:a", "h/os/ba___se:a", "h/os/b se:a", "h_x!/base:a", "-h/base:a", "h..x/base:a", "h:port/base:a", "h:/base:a", "https://h/base:a",
		"h/" + strings.Repeat("a", 254) + ":a",
	} {
		if _, err := parseImage(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestParseConfig(t *testing.T) {
	env := map[string]string{"BOOTC_AGENT_IMAGE": "h/os/base:a", "BOOTC_AGENT_APPLY": "true"}
	c, err := parseConfig([]string{"-image", "h/os/base:b"}, func(k string) string { return env[k] })
	if err != nil || c.image != "h/os/base:b" || !c.apply || c.checkInterval != 15*time.Minute {
		t.Errorf("config = %+v, err = %v", c, err)
	}
	for value, want := range map[string]time.Duration{"1h": time.Hour, "-1m": -1, "often": -1} {
		env["BOOTC_AGENT_CHECK_INTERVAL"] = value
		c, err := parseConfig(nil, func(k string) string { return env[k] })
		if (err != nil) != (want < 0) || err == nil && c.checkInterval != want {
			t.Errorf("check interval %q: %s, err = %v", value, c.checkInterval, err)
		}
	}
	delete(env, "BOOTC_AGENT_CHECK_INTERVAL")
	env["BOOTC_AGENT_APPLY"] = "maybe"
	if _, err := parseConfig(nil, func(k string) string { return env[k] }); err == nil {
		t.Error("want an error for a bad boolean")
	}
}

func TestWrongImageIsAWrongSetting(t *testing.T) {
	if os.Getenv("BOOTC_AGENT_TEST_MAIN") != "" {
		os.Args = os.Args[:1]
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWrongImageIsAWrongSetting$")
	cmd.Env = append(os.Environ(), "BOOTC_AGENT_TEST_MAIN=1", "BOOTC_AGENT_IMAGE=registry.example.com/os/base")
	if out, err := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 78 || !strings.Contains(string(out), "wrong settings") {
		t.Errorf("err = %v, want exit code 78, a panic has 2:\n%s", err, out)
	}
}
