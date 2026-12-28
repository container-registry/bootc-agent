package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const stallHelperEnv = "STALL_TEST_HELPER"

// TestStallHelper is no test, it is the command that the tests below run.
func TestStallHelper(t *testing.T) {
	mode := os.Getenv(stallHelperEnv)
	if mode == "" {
		t.Skip("only runs as a child process")
	}
	switch mode {
	case "hang":
		// Like the hung pull: a read from a connection on which nothing comes.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Read(make([]byte, 1))
	case "stray":
		// Like skopeo in the hung pull: real data first, then 8 bytes now and then without end.
		f, err := os.Create(filepath.Join(t.TempDir(), "layer"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(make([]byte, 1<<20)); err != nil {
			t.Fatal(err)
		}
		in, out, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		for buf := make([]byte, 8); ; time.Sleep(400 * time.Millisecond) {
			if _, err := out.Write(buf); err != nil {
				t.Fatal(err)
			}
			if _, err := in.Read(buf); err != nil {
				t.Fatal(err)
			}
		}
	case "slow":
		f, err := os.Create(filepath.Join(t.TempDir(), "layer"))
		if err != nil {
			t.Fatal(err)
		}
		for range 15 {
			time.Sleep(200 * time.Millisecond)
			if _, err := f.Write(make([]byte, 32<<10)); err != nil {
				t.Fatal(err)
			}
		}
	case "busy":
		for begin := time.Now(); time.Since(begin) < 3*time.Second; {
		}
	}
	os.Exit(0)
}

func helper(mode string) string {
	// With -race a program sleeps 1 second at its end, as long as the timeout here.
	return "GORACE=atexit_sleep_ms=0 " + stallHelperEnv + "=" + mode + " exec " + os.Args[0] + " -test.run=^TestStallHelper$"
}

func waitGone(t *testing.T, pidFile string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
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
}

func TestStalledCommandIsEnded(t *testing.T) {
	pid := `echo $$ > "$PIDFILE"; `
	for name, command := range map[string]string{
		"command":              pid + helper("hang"),
		"child":                `sh -c '` + pid + helper("hang") + `'; true`,
		"child in its session": `setsid sh -c '` + pid + helper("hang") + `' & wait`,
		"stray bytes":          pid + helper("stray"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "pid")
			ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
			defer stop()
			begin := time.Now()
			_, err := execRunner{stallTimeout: time.Second}.Run(ctx, "/bin/sh", "-c", "export PIDFILE="+pidFile+"; "+command)
			if took := time.Since(begin); took > 5*time.Second {
				t.Errorf("ended after %s, want about 1s after the last real progress", took)
			}
			if !errors.Is(err, errStalled) || interrupted(t.Context(), err) {
				t.Errorf("err = %v, want a stall that counts as failed", err)
			}
			waitGone(t, pidFile)
		})
	}
}

func TestStallCountsAlsoAfterExitZero(t *testing.T) {
	// The shell ends well at once, its child hangs and keeps the output open.
	_, err := execRunner{stallTimeout: time.Second}.Run(t.Context(), "/bin/sh", "-c", "sleep 30 & true")
	if !errors.Is(err, errStalled) {
		t.Errorf("err = %v, want a stall that counts as failed", err)
	}
}

func TestMovingCommandIsLeftAlone(t *testing.T) {
	for _, mode := range []string{"slow", "busy"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			begin := time.Now()
			_, err := execRunner{stallTimeout: time.Second}.Run(t.Context(), "/bin/sh", "-c", helper(mode))
			if took := time.Since(begin); err != nil || took < 2*time.Second {
				t.Errorf("err = %v after %s, want it to run to its end", err, took)
			}
		})
	}
}

// pullRunner notes the pull like the fake and then runs a real command in its place.
type pullRunner struct {
	*fakeRunner
	command string
}

func (p pullRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if out, err := p.fakeRunner.Run(ctx, name, args...); err != nil {
		return out, err
	}
	return execRunner{stallTimeout: 500 * time.Millisecond}.Run(ctx, "/bin/sh", "-c", p.command)
}

func TestStalledPullIsTriedAgain(t *testing.T) {
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	defer slog.SetDefault(old)

	f := &fakeRunner{status: status(digestA, "", "", false), tag: manifestB}
	a := newAgent(t, f)
	a.bootc.apply, a.retryInterval = true, time.Hour
	a.bootc.pull = pullRunner{f, helper("hang")}
	if err := a.checkTag(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := savedState(t, a)
	if got.Last.Action != "failed" || got.Retry == nil || got.Retry.Tries != 1 || got.Retry.wait() == 0 || got.Intent != nil || len(got.Reboots) != 0 {
		t.Errorf("last %+v, retry %+v, intent %+v, reboots %v, want a planned retry only", got.Last, got.Retry, got.Intent, got.Reboots)
	}
	if n := strings.Count(out.String(), "no progress, ending the command"); n != 1 {
		t.Errorf("%d lines about the stall, want 1:\n%s", n, out.String())
	}
}

func TestReloadDuringStalledPullIsKept(t *testing.T) {
	f := &fakeRunner{status: status(digestA, "", "", false), tag: manifestB}
	a := newAgent(t, f)
	a.retryInterval = time.Hour
	a.bootc.pull = pullRunner{f, helper("hang")}
	release := make(chan os.Signal, 1)
	a.release = release
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	f.onCall = func(string) {
		if len(f.calls) == 2 {
			stop()
			return
		}
		release <- syscall.SIGUSR1
	}
	if err := a.follow(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 || !strings.HasSuffix(f.calls[1], digestB) {
		t.Errorf("calls %q, want a second pull of B", f.calls)
	}
}

func TestReadActivity(t *testing.T) {
	proc := t.TempDir()
	add := func(pid, parent, group int, state, io string) {
		dir := filepath.Join(proc, strconv.Itoa(pid))
		stat := strconv.Itoa(pid) + " (a) b) " + state + " " + strconv.Itoa(parent) + " " + strconv.Itoa(group) + " 0 0 0 0 0 0 0 0 100 50 0 0"
		if err := os.MkdirAll(filepath.Join(dir, "task", "1"), 0o755); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{"stat": stat, "task/1/stat": stat, "io": io} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func() activity {
		t.Helper()
		act, err := readActivity(proc, 10)
		if err != nil {
			t.Fatal(err)
		}
		return act
	}
	add(1, 0, 1, "D", "other")
	add(10, 1, 10, "S", "rchar: 1")
	add(11, 10, 11, "S", "rchar: 2")
	add(12, 11, 12, "S", "rchar: 3")
	add(13, 1, 10, "S", "rchar: 4")
	add(14, 10, 10, "Z", "")
	first := read()
	if pids := slices.Sorted(maps.Keys(first.io)); !slices.Equal(pids, []int{10, 11, 12, 13}) || first.cpu != 6*time.Second || first.onDisk {
		t.Fatalf("activity %+v of %v, want the group and all descendants", first, pids)
	}
	if read().movedSince(first, 0) {
		t.Error("nothing changed, want no progress")
	}
	add(12, 11, 12, "S", "rchar: 1000003")
	if !read().movedSince(first, 0) {
		t.Error("a grandchild read data, want progress")
	}
	add(12, 11, 12, "D", "rchar: 3")
	if !read().movedSince(first, 0) {
		t.Error("a grandchild waits for the disk, want progress")
	}
	add(15, 12, 12, "S", "rchar: 0")
	add(12, 11, 12, "S", "rchar: 3")
	if !read().movedSince(first, 0) {
		t.Error("a process started, want progress")
	}
	add(15, 12, 12, "Z", "")
	add(12, 11, 12, "S", "wchar: 3")
	if _, err := readActivity(proc, 10); err == nil {
		t.Error("no count of read bytes, want an error and no guess")
	}
	if err := errors.Join(os.Remove(filepath.Join(proc, "12", "io")), os.Mkdir(filepath.Join(proc, "12", "io"), 0o755)); err != nil {
		t.Fatal(err)
	}
	if _, err := readActivity(proc, 10); err == nil {
		t.Error("unreadable counters, want an error and no guess")
	}
}

// TestSlowestPull uses rates seen on a real host and rates between them, one look every 10 seconds for 5 minutes.
func TestSlowestPull(t *testing.T) {
	const looks = 30
	for name, tc := range map[string]struct {
		everyLooks, bytes int
		want              bool
	}{
		"hung, 8 bytes every 2 minutes":      {12, 8, false},
		"hung, 1 KiB every 2 minutes":        {12, 1 << 10, false},
		"1700 kbit/s":                        {1, 2_100_000, true},
		"a hundredth of 1700 kbit/s":         {1, 21_000, true},
		"4 KiB for each look, adds up":       {1, 4 << 10, true},
		"100 KiB once a minute, with pauses": {6, 100 << 10, true},
	} {
		t.Run(name, func(t *testing.T) {
			proc := t.TempDir()
			dir := filepath.Join(proc, "10")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			look := func(rchar int) activity {
				t.Helper()
				for file, data := range map[string]string{
					"stat": "10 (skopeo) S 1 10 0 0 0 0 0 0 0 0 0 0 0 0",
					"io":   "rchar: " + strconv.Itoa(rchar) + "\nwchar: 0\nsyscr: " + strconv.Itoa(rchar) + "\n",
				} {
					if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				act, err := readActivity(proc, 10)
				if err != nil {
					t.Fatal(err)
				}
				return act
			}
			start, moved := look(88313832), false
			for i := 1; i <= looks; i++ {
				moved = moved || look(88313832+i/tc.everyLooks*tc.bytes).movedSince(start, time.Second)
			}
			if moved != tc.want {
				t.Errorf("moved = %v within one timeout, want %v", moved, tc.want)
			}
		})
	}
}
