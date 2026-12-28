package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSaveStateSyncsDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may open every directory")
	}
	a := newAgent(t, nil)
	a.bootc = &bootc{}
	dir := filepath.Dir(a.statePath)
	if err := a.saveState(); err != nil {
		t.Fatal(err)
	}
	// Files can be renamed in such a directory, but it cannot be opened for the sync.
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()
	if err := a.saveState(); err == nil {
		t.Error("want an error if the directory is not synced")
	}
}

func TestStateDirectoryIsCreated(t *testing.T) {
	f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	a.statePath = filepath.Join(t.TempDir(), "lib", "bootc-agent", "state.json")
	if err := a.checkTag(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := savedState(t, a); len(f.calls) != 1 || got.Target.To != digestB {
		t.Errorf("calls %q target %q, want the host moved to B", f.calls, got.Target.To)
	}
}

func TestUnreadableStateIsPutAside(t *testing.T) {
	for name, content := range map[string]string{
		"empty": "", "cut off": `{"rejected":"x","target":{"to":`, "other type": `{"history":"none"}`, "directory": "",
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeRunner{tag: manifestB, status: status(digestA, "", "", false)}
			a := newAgent(t, f)
			var err error
			if name == "directory" {
				err = os.Mkdir(a.statePath, 0o700)
			} else {
				err = os.WriteFile(a.statePath, []byte(content), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			a = start(t, a)
			if len(f.calls) != 1 || !strings.Contains(f.calls[0], digestB) {
				t.Errorf("calls %q, want the host to follow the tag", f.calls)
			}
			if got := savedState(t, a); got.Rejected != "" || !slices.Equal(got.History, []string{digestA, digestB}) {
				t.Errorf("state %+v, want a fresh one from the booted image", got)
			}
			files, err := filepath.Glob(a.statePath + ".unreadable-*Z")
			if err != nil || len(files) != 1 {
				t.Fatalf("files %q, want the old one kept", files)
			}
			if data, err := os.ReadFile(files[0]); name != "directory" && (err != nil || string(data) != content) {
				t.Errorf("content %q error %v, want %q", data, err, content)
			}
			// The next start reads the new file.
			if a = start(t, a); a.state.Target.To != digestB {
				t.Errorf("target %+v, want B", a.state.Target)
			}
		})
	}
}

func TestUnreadableStateThatCannotBeMoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write to every directory")
	}
	a := newAgent(t, &fakeRunner{})
	dir := filepath.Dir(a.statePath)
	if err := os.WriteFile(a.statePath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()
	if a.loadState(); a.state.Target.To != "" || a.state.Intent != nil {
		t.Errorf("state %+v, want an empty one", a.state)
	}
}
