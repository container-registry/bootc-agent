package main

import (
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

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
