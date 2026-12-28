package main

import (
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
		wantErr string
	}{
		{"good", []string{"-apply=false", "-check-interval", "1m"}, ""},
		{"value after a boolean flag", []string{"-apply", "false", "-dry-run"}, `"false"`},
		{"stray argument at the end", []string{"-apply", "now"}, `"now"`},
		{"no interval", []string{"-check-interval=0"}, "check-interval"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseConfig(tt.args, func(string) string { return "" })
			if (err != nil) != (tt.wantErr != "") || err != nil && !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseImage(t *testing.T) {
	for ref, want := range map[string]image{
		"registry.example.com:8443/os/team/base:stable": {"registry.example.com:8443", "os/team/base", "stable"},
		"registry.example.com/base:stable":              {"registry.example.com", "base", "stable"},
	} {
		if got, err := parseImage(ref); err != nil || got != want {
			t.Errorf("%s: got %+v, %v", ref, got, err)
		}
	}
	for _, bad := range []string{"", "base:stable", "registry.example.com/os/base", "h/os/base@" + digestA, "h/os/base:a:b", "h/os:5000/base:a", "h/os/base:-a"} {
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
