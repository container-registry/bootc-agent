package main

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

const (
	maxBody = 1 << 20
	// logPause is the time between two lines about the same kind of refused request.
	logPause = 10 * time.Minute
)

// webhookHandler asks for a check of the tag if a request names it. The tag in the registry decides, not the request.
func webhookHandler(secret string, img image, wake chan<- struct{}) http.Handler {
	var refused, other logLimit
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(secret)) != 1 {
			refused.warn(time.Now(), "webhook refused, wrong secret in the Authorization header", "from", r.RemoteAddr)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			http.Error(w, "unreadable body", http.StatusBadRequest)
			return
		}
		var payload any
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, "the body is not JSON", http.StatusBadRequest)
			return
		}
		if !img.namedIn(payload) {
			other.warn(time.Now(), "webhook ignored, it does not name this repository and tag", "repository", img.Repository, "tag", img.Tag)
			_, _ = io.WriteString(w, "ignored\n")
			return
		}
		select {
		case wake <- struct{}{}:
			slog.Info("webhook received, checking the tag")
		default:
			// A check that has not started yet also covers this request.
		}
		w.WriteHeader(http.StatusAccepted)
	})
	return mux
}

// namedIn looks for the repository and the tag among all values, since each registry has its own payload.
func (i image) namedIn(payload any) bool {
	var repository, tag bool
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, value := range v {
				walk(value)
			}
		case []any:
			for _, value := range v {
				walk(value)
			}
		case string:
			full := v == i.name()+":"+i.Tag
			repository = repository || full || v == i.Repository || v == i.name()
			tag = tag || full || v == i.Tag
		}
	}
	walk(payload)
	return repository && tag
}

// logLimit keeps requests that others can send at will from filling the journal.
type logLimit struct {
	mu      sync.Mutex
	last    time.Time
	skipped int
}

func (l *logLimit) warn(now time.Time, message string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() && now.Sub(l.last) < logPause {
		l.skipped++
		return
	}
	slog.Warn(message, append(args, "not_logged", l.skipped)...)
	l.last, l.skipped = now, 0
}
