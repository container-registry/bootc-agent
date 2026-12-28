package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func post(h http.Handler, secret, body string) int {
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	req.Header.Set("Authorization", secret)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestWebhook(t *testing.T) {
	const good = `{"repository":"os/base","tag":"stable"}`
	img := image{Registry: "registry.example.com", Repository: "os/base", Tag: "stable"}
	for _, tt := range []struct {
		name, secret, body string
		wantCode           int
		wantCheck          bool
		wantLog            string
	}{
		{"plain body", "s3cret", good, http.StatusAccepted, true, "checking the tag"},
		{"Harbor push", "s3cret", `{"type":"PUSH_ARTIFACT","occur_at":1766600000,"operator":"admin","event_data":{
			"resources":[{"digest":"sha256:1","tag":"stable","resource_url":"registry.example.com/os/base:stable"}],
			"repository":{"name":"base","namespace":"os","repo_full_name":"os/base","repo_type":"private"}}}`, http.StatusAccepted, true, "checking the tag"},
		{
			"distribution notification", "s3cret", `{"events":[{"action":"push","target":{"repository":"os/base","tag":"stable"}}]}`,
			http.StatusAccepted, true, "checking the tag",
		},
		{"list of tags", "s3cret", `{"docker_url":"registry.example.com/os/base","updated_tags":["old","stable"]}`, http.StatusAccepted, true, "checking the tag"},
		{"full reference only", "s3cret", `{"image":"registry.example.com/os/base:stable"}`, http.StatusAccepted, true, "checking the tag"},
		{"other repository", "s3cret", `{"repository":"os/other","tag":"stable"}`, http.StatusOK, false, "does not name"},
		{"other tag", "s3cret", `{"repository":"os/base","tag":"testing"}`, http.StatusOK, false, "does not name"},
		{"no names", "s3cret", `[1,null,true]`, http.StatusOK, false, "does not name"},
		{"wrong secret", "wr0ng", good, http.StatusUnauthorized, false, "wrong secret"},
		{"no secret", "", good, http.StatusUnauthorized, false, "wrong secret"},
		{"not JSON", "s3cret", "hello", http.StatusBadRequest, false, ""},
		{"too large", "s3cret", strings.Repeat(" ", maxBody+1), http.StatusBadRequest, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := captureLog(t)
			wake := make(chan struct{}, 1)
			h := webhookHandler("s3cret", img, wake)
			for range 20 {
				if code := post(h, tt.secret, tt.body); code != tt.wantCode {
					t.Fatalf("code %d, want %d", code, tt.wantCode)
				}
			}
			if (len(wake) == 1) != tt.wantCheck {
				t.Errorf("%d checks asked for, want one: %t", len(wake), tt.wantCheck)
			}
			lines := 1
			if tt.wantLog == "" {
				lines = 0
			}
			if strings.Count(out.String(), "\n") != lines || !strings.Contains(out.String(), tt.wantLog) {
				t.Errorf("log %q, want %d line with %q", out, lines, tt.wantLog)
			}
			for _, secret := range []string{"s3cret", "wr0ng", "admin"} {
				if strings.Contains(out.String(), secret) {
					t.Errorf("%s shows %q", out, secret)
				}
			}
		})
	}
}

func TestLogLimit(t *testing.T) {
	out := captureLog(t)
	var l logLimit
	now := time.Now()
	for i := range 5 {
		l.warn(now.Add(time.Duration(i)*time.Second), "first")
	}
	l.warn(now.Add(logPause), "second")
	if got := strings.Count(out.String(), "\n"); got != 2 || !strings.Contains(out.String(), "not_logged=4") {
		t.Errorf("%d lines, want 2 and a count of 4:\n%s", got, out)
	}
}

func TestWebhookLeadsToACheck(t *testing.T) {
	f := &fakeRunner{tag: manifestA, status: status(digestA, "", "", false)}
	a := newAgent(t, f)
	wake := make(chan struct{}, 1)
	a.wake = wake
	h := webhookHandler("s3cret", a.image, wake)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	f.onCall = func(string) { stop() }
	f.onLookup = func() {
		if f.tag == manifestA {
			// The tag moves right after this read.
			time.AfterFunc(10*time.Millisecond, func() { post(h, "s3cret", `{"repository":"os/base","tag":"stable"}`) })
			f.onLookup = func() { f.tag = manifestB }
		}
	}
	if err := a.follow(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{"bootc switch --quiet " + repo + "@" + digestB}; !slices.Equal(f.calls, want) {
		t.Errorf("calls %q, want %q", f.calls, want)
	}
}

func TestWebhookDoesNotRetryAFailedImage(t *testing.T) {
	f := &fakeRunner{tag: manifestB, status: status(digestA, "", digestB, false)}
	a := newAgent(t, f)
	a.state.Target, a.state.Rejected = move{To: digestB}, digestB
	wake := make(chan struct{}, 1)
	wake <- struct{}{}
	a.wake = wake
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	if err := a.follow(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 || len(wake) != 0 || a.state.Rejected != digestB {
		t.Errorf("calls %q, %d requests left, rejected %q, want B left alone", f.calls, len(wake), a.state.Rejected)
	}
}

// listening returns the addresses of the TCP ports this process has open.
func listening(t *testing.T) []string {
	t.Helper()
	inodes := map[string]bool{}
	fds, err := filepath.Glob("/proc/self/fd/*")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if link, err := os.Readlink(fd); err == nil && strings.HasPrefix(link, "socket:[") {
			inodes[strings.Trim(link, "socket:[]")] = true
		}
	}
	var open []string
	for _, table := range []string{"/proc/self/net/tcp", "/proc/self/net/tcp6"} {
		data, err := os.ReadFile(table)
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(data)) {
			// Field 3 is the state, 0A stands for LISTEN.
			if f := strings.Fields(line); len(f) > 9 && f[3] == "0A" && inodes[f[9]] {
				open = append(open, f[1])
			}
		}
	}
	return open
}

func TestNoSecretMeansNoListener(t *testing.T) {
	for secret, want := range map[string]int{"": 0, "s3cret": 1} {
		c := config{
			image: "127.0.0.1:1/os/base:stable", statePath: filepath.Join(t.TempDir(), "state.json"),
			checkInterval: time.Hour, secret: secret,
		}
		if secret != "" {
			c.listen = "127.0.0.1:0"
		}
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- run(ctx, c, nil) }()
		var open []string
		for range 50 {
			if open = listening(t); len(open) > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		stop()
		if err := <-done; err != nil || len(open) != want {
			t.Errorf("secret %q: ports %q err %v, want %d open", secret, open, err, want)
		}
	}
}

func TestBusyPortStopsTheAgent(t *testing.T) {
	busy := httptest.NewServer(http.NotFoundHandler())
	defer busy.Close()
	c := config{
		image: "127.0.0.1:1/os/base:stable", statePath: filepath.Join(t.TempDir(), "state.json"),
		checkInterval: time.Hour, secret: "s3cret", listen: busy.Listener.Addr().String(),
	}
	if err := run(t.Context(), c, nil); err == nil || !strings.Contains(err.Error(), "webhook listener") {
		t.Errorf("err %v, want the listener named", err)
	}
}
