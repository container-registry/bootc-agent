package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestTimeoutEndsHungCheck(t *testing.T) {
	for _, tt := range []struct {
		name, command string
		limit         time.Duration
	}{
		{"child in front", `sh -c 'echo $$ > "$PIDFILE"; exec sleep 30'; true`, killDelay},
		{"child in the background", `sleep 30 & echo $! > "$PIDFILE"; wait`, killDelay},
		{"child in its own session", `setsid sleep 30; true`, 2 * killDelay},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "pid")
			a := newAgent(t, nil)
			a.run, a.healthTimeout = execRunner{}, 500*time.Millisecond
			a.healthCmd = "PIDFILE=" + pidFile + "; export PIDFILE; " + tt.command
			begin := time.Now()
			err := a.waitHealthy(t.Context())
			if took := time.Since(begin); err == nil || took > tt.limit {
				t.Errorf("err = %v after %s, want an error within %s", err, took, tt.limit)
			}
			data, err := os.ReadFile(pidFile)
			if err != nil {
				return
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			for range 100 {
				if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Errorf("child %d still runs", pid)
		})
	}
}

func TestChildLeftBehind(t *testing.T) {
	for command, wantErr := range map[string]bool{"sleep 30 & echo $!": false, "sleep 30 & false": true} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			begin := time.Now()
			out, err := execRunner{}.Run(t.Context(), "/bin/sh", "-c", command)
			// The agent leaves the child of a command that succeeded, so the test ends it.
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(out))); pid > 0 {
				defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
			}
			if took := time.Since(begin); (err != nil) != wantErr || took > 2*killDelay {
				t.Errorf("err = %v after %s, want error %t within %s", err, took, wantErr, 2*killDelay)
			}
		})
	}
}
