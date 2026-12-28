package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	procDir = "/proc"
	// maxStallPoll is the longest time between two looks at a running pull.
	maxStallPoll = 10 * time.Second
	// clockTick is the unit of CPU time in /proc, fixed at 100 per second for programs.
	clockTick = time.Second / 100
	// minMoved is the least that counts as progress: a hung skopeo still read 8 bytes every 2 minutes, a pull at 1700 kbit/s moves 1 MB in 5 seconds.
	minMoved = 64 << 10
)

var errStalled = errors.New("no progress")

// activity is what a command and its child processes have done so far.
type activity struct {
	// io holds the bytes read and written by each process.
	io  map[int]int64
	cpu time.Duration
	// onDisk is set while a thread waits for the disk, where a long sync counts no bytes.
	onDisk bool
}

// movedSince ignores a few bytes and CPU time up to idleCPU, since a hung program still runs its timers.
// Both add up while last stays the same, so slow and steady work counts.
func (a activity) movedSince(last activity, idleCPU time.Duration) bool {
	if a.onDisk || a.cpu-last.cpu > idleCPU || len(a.io) != len(last.io) {
		return true
	}
	var moved int64
	for pid, bytes := range a.io {
		before, ok := last.io[pid]
		if !ok {
			return true
		}
		moved += bytes - before
	}
	return moved >= minMoved
}

// watchStall calls stalled once nothing moved for the limit. It counts its own looks, so a paused machine is no stall.
func watchStall(ctx context.Context, leader int, limit time.Duration, stalled func(pids []int)) {
	poll := min(max(limit/10, time.Millisecond), maxStallPoll)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	last, err := readActivity(procDir, leader)
	var idle time.Duration
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var now activity
		if err == nil {
			now, err = readActivity(procDir, leader)
		}
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("the progress of the pull cannot be read, only the limit for each command applies", "limit", commandTimeout, "error", err)
			}
			return
		}
		if now.movedSince(last, limit/100) {
			last, idle = now, 0
			continue
		}
		if idle += poll; idle >= limit {
			stalled(slices.Collect(maps.Keys(now.io)))
			return
		}
	}
}

type process struct {
	parent, group int
	state         string
	cpu           time.Duration
}

// readActivity covers the process group of the leader and all its descendants, also those in other groups.
func readActivity(proc string, leader int) (activity, error) {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return activity{}, err
	}
	all := map[int]process{}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		p, err := readStat(filepath.Join(proc, entry.Name(), "stat"))
		if gone(err) {
			continue
		}
		if err != nil {
			return activity{}, err
		}
		all[pid] = p
	}
	act := activity{io: map[int]int64{}}
	for pid, p := range all {
		if p.state == "Z" || !belongs(all, pid, leader) {
			continue
		}
		dir := filepath.Join(proc, strconv.Itoa(pid))
		bytes, err := readIO(filepath.Join(dir, "io"))
		if gone(err) {
			continue
		}
		if err != nil {
			return activity{}, err
		}
		act.io[pid] = bytes
		act.cpu += p.cpu
		threads, _ := filepath.Glob(filepath.Join(dir, "task", "*", "stat"))
		for _, thread := range threads {
			if t, err := readStat(thread); err == nil && t.state == "D" {
				act.onDisk = true
			}
		}
	}
	return act, nil
}

func belongs(all map[int]process, pid, leader int) bool {
	// The bound guards against a loop, because the processes are not read at one moment.
	for range len(all) {
		p, ok := all[pid]
		if !ok {
			return false
		}
		if pid == leader || p.group == leader {
			return true
		}
		pid = p.parent
	}
	return false
}

// readIO adds up the byte counters and leaves out the number of calls.
func readIO(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var sum int64
	found := false
	for line := range strings.Lines(string(data)) {
		name, value, _ := strings.Cut(line, ":")
		switch name {
		case "rchar", "wchar", "read_bytes", "write_bytes":
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("%s: %w", path, err)
			}
			sum += n
			found = found || name == "rchar"
		}
	}
	if !found {
		return 0, fmt.Errorf("%s: unexpected format", path)
	}
	return sum, nil
}

func readStat(path string) (process, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return process{}, err
	}
	// The name in parentheses can hold spaces and parentheses itself.
	fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	if len(fields) < 13 {
		return process{}, fmt.Errorf("%s: unexpected format", path)
	}
	var n [4]int
	for i, field := range []int{1, 2, 11, 12} {
		if n[i], err = strconv.Atoi(fields[field]); err != nil {
			return process{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	return process{state: fields[0], parent: n[0], group: n[1], cpu: time.Duration(n[2]+n[3]) * clockTick}, nil
}

// gone reports whether the process ended before it was read.
func gone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}
