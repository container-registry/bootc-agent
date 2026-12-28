package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"time"
)

const lookupTimeout = time.Minute

var (
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

	imageTypes = []string{"application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json"}
	indexTypes = []string{"application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json"}
)

// tagged is what the followed tag points to in the registry.
type tagged struct {
	digest string
	// images are the platform images if the tag points to an index.
	images []string
}

func (t tagged) has(d *deployment) bool {
	return d.is(t.digest) || slices.ContainsFunc(t.images, d.is)
}

// readManifest uses skopeo, which bootc needs for its own pulls, so registry settings and login are the same.
func readManifest(ctx context.Context, run runner, img image) (tagged, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	args := []string{"inspect", "--raw"}
	if file := authFile(); file != "" {
		args = append(args, "--authfile", file)
	}
	manifest, err := run.Run(ctx, "skopeo", append(args, "docker://"+img.name()+":"+img.Tag)...)
	if err != nil {
		return tagged{}, err
	}
	images, err := parseManifest(manifest)
	if err != nil {
		return tagged{}, fmt.Errorf("manifest of %s:%s: %w", img.name(), img.Tag, err)
	}
	return tagged{digest: fmt.Sprintf("sha256:%x", sha256.Sum256(manifest)), images: images}, nil
}

// parseManifest returns the platform images of an index. A proxy can answer with other JSON, which must not count as an image.
func parseManifest(data []byte) ([]string, error) {
	type descriptor struct {
		Digest string `json:"digest"`
	}
	var m struct {
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		Config        descriptor   `json:"config"`
		Layers        []descriptor `json:"layers"`
		Manifests     []descriptor `json:"manifests"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m.SchemaVersion != 2 {
		return nil, fmt.Errorf("not an image manifest, schemaVersion is %d", m.SchemaVersion)
	}
	isIndex := slices.Contains(indexTypes, m.MediaType)
	switch {
	case m.MediaType == "":
		// OCI allows a manifest without mediaType.
		isIndex = m.Manifests != nil
	case !isIndex && !slices.Contains(imageTypes, m.MediaType):
		return nil, fmt.Errorf("not an image manifest, mediaType is %q", m.MediaType)
	}
	parts := m.Manifests
	if !isIndex {
		if len(m.Layers) == 0 {
			return nil, errors.New("not an image manifest, it has no layers")
		}
		parts = append(m.Layers, m.Config)
	}
	var digests []string
	for _, part := range parts {
		if !digestPattern.MatchString(part.Digest) {
			return nil, fmt.Errorf("not an image manifest, invalid digest %q", part.Digest)
		}
		digests = append(digests, part.Digest)
	}
	switch {
	case len(digests) == 0:
		return nil, errors.New("not an image manifest, the index is empty")
	case !isIndex:
		return nil, nil
	}
	return digests, nil
}

// authFile returns the registry login that bootc uses, in the same order.
func authFile() string {
	for _, path := range []string{"/run/ostree/auth.json", "/etc/ostree/auth.json", "/usr/lib/ostree/auth.json"} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			return path
		}
	}
	return ""
}
