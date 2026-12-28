package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

const headTimeout = 15 * time.Second

var (
	errUnauthorized = errors.New("the registry refused the request")
	challengeParam  = regexp.MustCompile(`(\w+)="([^"]*)"`)
)

// headReader reads the digest of a tag with a HEAD request, which is cheap and which registries do not count as a pull.
type headReader struct {
	image image
	// plainHTTP is for a registry without TLS.
	plainHTTP bool
	client    *http.Client
	authFile  func() string
	// token is used until the registry refuses it.
	token string
}

func newHeadReader(img image, plainHTTP bool) *headReader {
	return &headReader{
		image: img, plainHTTP: plainHTTP, authFile: authFile,
		client: &http.Client{
			Timeout: headTimeout,
			// A redirect could take the login or the token to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (h *headReader) scheme() string {
	if h.plainHTTP {
		return "http"
	}
	return "https"
}

func (h *headReader) digest(ctx context.Context) (string, error) {
	digest, challenge, err := h.head(ctx)
	if !errors.Is(err, errUnauthorized) {
		return digest, err
	}
	h.token = ""
	if h.token, err = h.newToken(ctx, challenge); err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	digest, _, err = h.head(ctx)
	return digest, err
}

func (h *headReader) head(ctx context.Context) (digest, challenge string, err error) {
	host := h.image.Registry
	if host == "docker.io" {
		// This name serves no images.
		host = "registry-1.docker.io"
	}
	target := url.URL{Scheme: h.scheme(), Host: host, Path: "/v2/" + h.image.Repository + "/manifests/" + h.image.Tag}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target.String(), nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", strings.Join(append(imageTypes[:len(imageTypes):len(imageTypes)], indexTypes...), ", "))
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return "", resp.Header.Get("WWW-Authenticate"), errUnauthorized
	default:
		return "", "", fmt.Errorf("the registry answered %s", resp.Status)
	}
	if digest = resp.Header.Get("Docker-Content-Digest"); !digestPattern.MatchString(digest) {
		return "", "", errors.New("the registry sent no digest")
	}
	return digest, "", nil
}

// newToken asks the realm of the challenge for a token. The login goes there. Over https it can be on another host or port.
func (h *headReader) newToken(ctx context.Context, challenge string) (string, error) {
	kind, rest, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(kind, "Bearer") {
		return "", errors.New("the registry does not use bearer tokens")
	}
	params := map[string]string{}
	for _, m := range challengeParam.FindAllStringSubmatch(rest, -1) {
		params[m[1]] = m[2]
	}
	realm, err := url.Parse(params["realm"])
	if err != nil {
		return "", errors.New("the realm is not a URL")
	}
	if realm.Scheme != h.scheme() {
		return "", fmt.Errorf("the realm does not use %s like the registry, its scheme is %q", h.scheme(), realm.Scheme)
	}
	// Without TLS anybody on the way can name another realm.
	if h.plainHTTP && !strings.EqualFold(hostPort(realm.Host, realm.Scheme), hostPort(h.image.Registry, realm.Scheme)) {
		return "", fmt.Errorf("the realm is on another host, %q", realm.Host)
	}
	query := realm.Query()
	query.Set("service", params["service"])
	query.Set("scope", "repository:"+h.image.Repository+":pull")
	target := url.URL{Scheme: realm.Scheme, Host: realm.Host, Path: realm.Path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", err
	}
	login, err := h.login()
	if err != nil {
		return "", err
	}
	if login != "" {
		req.Header.Set("Authorization", "Basic "+login)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the token service answered %s", resp.Status)
	}
	var answer struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&answer); err != nil {
		return "", err
	}
	if answer.Token == "" {
		answer.Token = answer.AccessToken
	}
	if answer.Token == "" {
		return "", errors.New("the answer has no token")
	}
	return answer.Token, nil
}

// hostPort adds the port that the scheme implies.
func hostPort(host, scheme string) string {
	if (&url.URL{Host: host}).Port() != "" {
		return host
	}
	if scheme == "http" {
		return host + ":80"
	}
	return host + ":443"
}

// login returns the encoded login for the image, or "" if the file has none. The most specific entry counts, as for bootc.
func (h *headReader) login() (string, error) {
	path := h.authFile()
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var file struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	for key := h.image.name(); ; {
		if entry, ok := file.Auths[key]; ok {
			return entry.Auth, nil
		}
		i := strings.LastIndexByte(key, '/')
		if i < 0 {
			return "", nil
		}
		key = key[:i]
	}
}

// readTag gets the manifest only if the tag left the image that was read last, since a registry can count each GET as a pull.
func (a *agent) readTag(ctx context.Context) (tagged, error) {
	if a.head != nil && a.seen.digest != "" {
		digest, err := a.head.digest(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			slog.Warn("the tag could not be read with HEAD, reading the manifest", "error", err)
		case err == nil && digest == a.seen.digest:
			return a.seen, nil
		}
	}
	want, err := readManifest(ctx, a.run, a.image)
	if err == nil {
		a.seen = want
	}
	return want, err
}
