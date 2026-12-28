package main

import (
	"testing"
	"time"
)

func TestChildLeftBehind(t *testing.T) {
	for command, wantErr := range map[string]bool{"sleep 30 & true": false, "sleep 30 & false": true} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			begin := time.Now()
			_, err := execRunner{}.Run(t.Context(), "/bin/sh", "-c", command)
			if took := time.Since(begin); (err != nil) != wantErr || took > 2*killDelay {
				t.Errorf("err = %v after %s, want error %t within %s", err, took, wantErr, 2*killDelay)
			}
		})
	}
}
