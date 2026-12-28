package main

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testLogin = "robot:s3cret"

// fakeRegistry asks for a bearer token and notes each request with its kind of login.
type fakeRegistry struct {
	*httptest.Server
	digest string
	// realm replaces the realm of the challenge, redirect the answer to a HEAD.
	realm, redirect string
	expired         bool
	requests        []string
}

func newRegistry(t *testing.T, plain bool) *fakeRegistry {
	t.Helper()
	r := &fakeRegistry{digest: digestA}
	serve := httptest.NewTLSServer
	if plain {
		serve = httptest.NewServer
	}
	r.Server = serve(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		kind, value, _ := strings.Cut(req.Header.Get("Authorization"), " ")
		r.requests = append(r.requests, strings.TrimSpace(req.Method+" "+req.URL.Path+" "+kind))
		if req.URL.Path == "/service/token" {
			if value != base64.StdEncoding.EncodeToString([]byte(testLogin)) || req.URL.Query().Get("scope") != "repository:os/base:pull" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprint(w, `{"token":"good"}`)
			return
		}
		if r.redirect != "" {
			http.Redirect(w, req, r.redirect, http.StatusTemporaryRedirect)
			return
		}
		if value != "good" || r.expired {
			r.expired = false
			realm := r.realm
			if realm == "" {
				realm = r.URL + "/service/token"
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+realm+`",service="registry",scope="repository:os/base:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Docker-Content-Digest", r.digest)
	}))
	t.Cleanup(r.Close)
	return r
}

// headAgent follows A, whose manifest it has read once.
func headAgent(t *testing.T, r *fakeRegistry, plain bool) (*agent, *int) {
	t.Helper()
	_, host, _ := strings.Cut(r.URL, "://")
	reads := 0
	f := &fakeRunner{tag: manifestA, status: status(digestA, "", "", false), onLookup: func() { reads++ }}
	a := newAgent(t, f)
	a.head = newHeadReader(image{Registry: host, Repository: "os/base", Tag: "stable"}, plain)
	a.head.client.Transport = r.Client().Transport
	file := filepath.Join(t.TempDir(), "auth.json")
	auth := base64.StdEncoding.EncodeToString([]byte(testLogin))
	if err := os.WriteFile(file, fmt.Appendf(nil, `{"auths":{%q:{"auth":%q},"other.example.com":{"auth":"b3RoZXI="}}}`, host, auth), 0o600); err != nil {
		t.Fatal(err)
	}
	a.head.authFile = func() string { return file }
	if _, err := a.readTag(t.Context()); err != nil || reads != 1 || len(r.requests) != 0 {
		t.Fatalf("err %v, %d reads, requests %q, want one read of the manifest", err, reads, r.requests)
	}
	return a, &reads
}

func TestHeadSavesTheManifestRead(t *testing.T) {
	const head, token = "HEAD /v2/os/base/manifests/stable", "GET /service/token Basic"
	for name, plain := range map[string]bool{"https": false, "http": true} {
		t.Run(name, func(t *testing.T) {
			r := newRegistry(t, plain)
			a, reads := headAgent(t, r, plain)
			for range 3 {
				if want, err := a.readTag(t.Context()); err != nil || want.digest != digestA {
					t.Fatalf("digest %s err %v", want.digest, err)
				}
			}
			// The token is asked for once and then kept.
			if want := []string{head, token, head + " Bearer", head + " Bearer", head + " Bearer"}; *reads != 1 || !slices.Equal(r.requests, want) {
				t.Errorf("%d reads of the manifest, requests %q, want 1 and %q", *reads, r.requests, want)
			}

			r.requests, r.expired = nil, true
			if _, err := a.readTag(t.Context()); err != nil || *reads != 1 || !slices.Equal(r.requests, []string{head + " Bearer", token, head + " Bearer"}) {
				t.Errorf("%d reads, requests %q err %v, want a new token", *reads, r.requests, err)
			}

			r.digest = digestB
			a.run.(*fakeRunner).tag = manifestB
			for range 2 {
				if want, err := a.readTag(t.Context()); err != nil || want.digest != digestB || *reads != 2 {
					t.Errorf("digest %s err %v, %d reads, want B and one more read", want.digest, err, *reads)
				}
			}
		})
	}
}

func TestHeadFailureReadsTheManifest(t *testing.T) {
	other := newRegistry(t, false)
	plainOther := newRegistry(t, true)
	for _, tt := range []struct {
		name  string
		setup func(r *fakeRegistry, h *headReader)
		want  string
	}{
		{"realm without TLS", func(r *fakeRegistry, _ *headReader) { r.realm = plainOther.URL + "/service/token" }, "https"},
		{"redirect", func(r *fakeRegistry, _ *headReader) { r.redirect = other.URL + "/v2/os/base/manifests/stable" }, "307"},
		{"wrong login", func(_ *fakeRegistry, h *headReader) { h.authFile = func() string { return "" } }, "401"},
		{"no digest", func(r *fakeRegistry, _ *headReader) { r.digest = "" }, "no digest"},
		{"registry down", func(r *fakeRegistry, _ *headReader) { r.Close() }, "refused"},
		{"registry has no TLS", func(_ *fakeRegistry, h *headReader) { h.image.Registry = strings.TrimPrefix(plainOther.URL, "http://") }, "HTTPS"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRegistry(t, false)
			a, reads := headAgent(t, r, false)
			tt.setup(r, a.head)
			out := captureLog(t)
			want, err := a.readTag(t.Context())
			if err != nil || want.digest != digestA || *reads != 2 {
				t.Errorf("digest %s err %v, %d reads, want the manifest read instead", want.digest, err, *reads)
			}
			if n := strings.Count(out.String(), "\n"); n != 1 || !strings.Contains(out.String(), tt.want) || strings.Contains(out.String(), "s3cret") {
				t.Errorf("log %q, want one line with %q", out, tt.want)
			}
			if len(other.requests) != 0 || len(plainOther.requests) != 0 {
				t.Errorf("requests to another host: %q %q", other.requests, plainOther.requests)
			}
			if tt.want != "401" && slices.Contains(r.requests, "GET /service/token Basic") && tt.want != "no digest" {
				t.Errorf("requests %q, want no login sent", r.requests)
			}
		})
	}
}

func TestTokenServiceOnAnotherHost(t *testing.T) {
	const head = "HEAD /v2/os/base/manifests/stable"
	r, tokens := newRegistry(t, false), newRegistry(t, false)
	r.realm = tokens.URL + "/service/token"
	a, reads := headAgent(t, r, false)
	for range 2 {
		if want, err := a.readTag(t.Context()); err != nil || want.digest != digestA {
			t.Fatalf("digest %s err %v", want.digest, err)
		}
	}
	if *reads != 1 || !slices.Equal(tokens.requests, []string{"GET /service/token Basic"}) || !slices.Equal(r.requests, []string{head, head + " Bearer", head + " Bearer"}) {
		t.Errorf("%d reads of the manifest, token service %q, registry %q, want one token and no read", *reads, tokens.requests, r.requests)
	}

	// A token service that refuses the login must not stop the updates.
	a.head.token, a.head.authFile = "", func() string { return "" }
	if want, err := a.readTag(t.Context()); err != nil || want.digest != digestA || *reads != 2 {
		t.Errorf("digest %s err %v, %d reads, want the manifest read instead", want.digest, err, *reads)
	}
}

func TestDockerHubHost(t *testing.T) {
	h := newHeadReader(image{Registry: "docker.io", Repository: "os/base", Tag: "stable"}, false)
	h.authFile = func() string { return "" }
	got := ""
	h.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		got = r.URL.Host
		return nil, http.ErrServerClosed
	})
	if _, err := h.digest(t.Context()); err == nil || got != "registry-1.docker.io" {
		t.Errorf("asked %q (%v), want the registry of Docker Hub", got, err)
	}
}

func TestLoginOfTheImage(t *testing.T) {
	file := filepath.Join(t.TempDir(), "auth.json")
	h := newHeadReader(image{Registry: "h:8443", Repository: "os/base", Tag: "stable"}, false)
	h.authFile = func() string { return file }
	for content, want := range map[string]string{
		`{"auths":{"h:8443":{"auth":"a"},"h:8443/os":{"auth":"b"},"h:8443/os/base":{"auth":"c"}}}`: "c",
		`{"auths":{"h:8443":{"auth":"a"},"h:8443/os":{"auth":"b"}}}`:                               "b",
		`{"auths":{"h:8443":{"auth":"a"},"h":{"auth":"b"}}}`:                                       "a",
		`{"auths":{"h":{"auth":"b"},"h:8443/os/base2":{"auth":"b"}}}`:                              "",
	} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := h.login(); err != nil || got != want {
			t.Errorf("%s: login %q err %v, want %q", content, got, err, want)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWhereTheLoginGoes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(file, []byte(`{"auths":{"registry.example.com":{"auth":"a"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		realm string
		plain bool
		want  string
	}{
		{"https://registry.example.com/token", false, "registry.example.com"},
		{"https://registry.example.com:443/token", false, "registry.example.com:443"},
		// Over https another port is allowed like another host.
		{"https://registry.example.com:8443/token", false, "registry.example.com:8443"},
		{"https://auth.example.com/token", false, "auth.example.com"},
		{"http://registry.example.com/token", false, ""},
		{"http://auth.example.com/token", false, ""},
		{"http://registry.example.com/token", true, "registry.example.com"},
		// Port 443 is another server than the registry on port 80.
		{"https://registry.example.com/token", true, ""},
		{"http://registry.example.com:443/token", true, ""},
		{"http://auth.example.com/token", true, ""},
	} {
		h := newHeadReader(image{Registry: "registry.example.com", Repository: "os/base", Tag: "stable"}, tt.plain)
		h.authFile = func() string { return file }
		got := ""
		h.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			got = r.URL.Host
			return nil, http.ErrServerClosed
		})
		if _, err := h.newToken(t.Context(), `Bearer realm="`+tt.realm+`"`); err == nil || got != tt.want {
			t.Errorf("realm %s, registry without TLS %t: login sent to %q, want %q (%v)", tt.realm, tt.plain, got, tt.want, err)
		}
	}
}
