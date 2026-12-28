package main

import (
	"slices"
	"strings"
	"testing"
)

func TestLookupNeedsManifest(t *testing.T) {
	part := func(name string) string { return `"` + name + `":[{"digest":"` + digestA + `"}]` }
	conf := `"config":{"digest":"` + digestB + `"}`
	const oci, docker = "application/vnd.oci.image.", "application/vnd.docker.distribution.manifest."
	typed := func(mediaType, rest string) string {
		return `{"schemaVersion":2,"mediaType":"` + mediaType + `",` + rest + `}`
	}
	for _, tt := range []struct {
		name, answer string
		wantErr      bool
	}{
		{"OCI image", typed(oci+"manifest.v1+json", conf+","+part("layers")), false},
		{"OCI index", typed(oci+"index.v1+json", part("manifests")), false},
		{"Docker image", typed(docker+"v2+json", conf+","+part("layers")), false},
		{"Docker list", typed(docker+"list.v2+json", part("manifests")), false},
		{"image without mediaType", manifestA, false},
		{"index without mediaType", `{"schemaVersion":2,` + part("manifests") + `}`, false},
		{"HTML", "<html>", true},
		{"proxy answer", `{"status":"maintenance"}`, true},
		{"empty object", `{}`, true},
		{"null", `null`, true},
		{"registry error", `{"errors":[{"code":"UNAVAILABLE"}]}`, true},
		{"old schema", `{"schemaVersion":1,` + part("layers") + `}`, true},
		{"only a version", `{"schemaVersion":2}`, true},
		{"other type", typed("application/json", conf+","+part("layers")), true},
		{"no config", `{"schemaVersion":2,` + part("layers") + `}`, true},
		{"no layers", `{"schemaVersion":2,` + conf + `}`, true},
		{"empty index", `{"schemaVersion":2,"manifests":[]}`, true},
		{"index without digests", `{"schemaVersion":2,"manifests":[{}]}`, true},
	} {
		got, err := readManifest(t.Context(), &fakeRunner{tag: tt.answer}, image{"h", "os/base", "stable"})
		if (err != nil) != tt.wantErr {
			t.Errorf("%s: err = %v, want an error: %t", tt.name, err, tt.wantErr)
		}
		if tt.wantErr {
			continue
		}
		var images []string
		if strings.Contains(tt.answer, `"manifests"`) {
			images = []string{digestA}
		}
		if got.digest != digestOf(tt.answer) || !slices.Equal(got.images, images) {
			t.Errorf("%s: got %+v, want digest %s and images %q", tt.name, got, digestOf(tt.answer), images)
		}
	}
}
