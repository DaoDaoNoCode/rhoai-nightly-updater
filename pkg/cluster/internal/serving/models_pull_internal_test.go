package serving

import (
	"slices"
	"testing"
)

// The rules a node uses for a pull: the most specific covering source with
// a real mirror, of the pull's kind (digest: IDMS, ICSP; tag: ITMS), with
// the image's path below the source appended to each mirror.
func TestPullMirrorsServing(t *testing.T) {
	const image = "registry.redhat.io/rhoai/odh-x@sha256:a"
	rule := func(kind, source string, digest bool, mirrors ...string) pullMirror {
		return pullMirror{kind: kind, name: kind + "-" + source, source: source, mirrors: mirrors, digest: digest}
	}
	for _, tc := range []struct {
		name  string
		image string
		rules []pullMirror
		want  []string
	}{
		{"none", image, nil, nil},
		{"other repository", image, []pullMirror{rule("IDMS", "registry.redhat.io/rhaii", true, "quay.io/rhaii")}, nil},
		{"the namespace", image, []pullMirror{rule("IDMS", "registry.redhat.io/rhoai", true, "quay.io/rhoai")}, []string{"quay.io/rhoai/odh-x"}},
		{"the registry, two mirrors", image, []pullMirror{rule("ICSP", "registry.redhat.io", true, "m1.example.com/redhat", "m2.example.com")}, []string{"m1.example.com/redhat/rhoai/odh-x", "m2.example.com/rhoai/odh-x"}},
		{"a wildcard", image, []pullMirror{rule("IDMS", "*.redhat.io", true, "mirror.local/redhat")}, []string{"mirror.local/redhat/rhoai/odh-x"}},
		{"only the most specific", image, []pullMirror{
			rule("IDMS", "registry.redhat.io", true, "old.example.com"),
			rule("IDMS", "registry.redhat.io/rhoai", true, "quay.io/rhoai"),
		}, []string{"quay.io/rhoai/odh-x"}},
		{"a source repeated as its mirror is no mirror", image, []pullMirror{
			rule("IDMS", "registry.redhat.io", true, "old.example.com"),
			rule("IDMS", "registry.redhat.io/rhoai", true, "registry.redhat.io/rhoai"),
		}, []string{"old.example.com/rhoai/odh-x"}},
		{"a tag mirror for a digest pull", image, []pullMirror{rule("ITMS", "registry.redhat.io/rhoai", false, "quay.io/rhoai")}, nil},
		{"a tag mirror for a tag pull", "registry.redhat.io/rhoai/odh-x:3.7", []pullMirror{rule("ITMS", "registry.redhat.io/rhoai", false, "quay.io/rhoai")}, []string{"quay.io/rhoai/odh-x"}},
	} {
		var got []string
		for _, r := range pullMirrorsServing(tc.rules, tc.image) {
			got = append(got, r.locations...)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A mirror location the pull's message names was tried by the node.
func TestUntriedPullMirrors(t *testing.T) {
	quay := pullMirror{kind: "ImageDigestMirrorSet", name: "q", locations: []string{"quay.io/rhoai/odh-x"}}
	both := pullMirror{kind: "ImageDigestMirrorSet", name: "b", locations: []string{"quay.io/rhoai/odh-x", "m.example.com/odh-x"}}
	sourceOnly := "initializing source docker://registry.redhat.io/rhoai/odh-x@sha256:a: reading manifest sha256:a in registry.redhat.io/rhoai/odh-x: manifest unknown"
	triedQuay := "initializing source docker://registry.redhat.io/rhoai/odh-x@sha256:a: (Mirrors also failed: [quay.io/rhoai/odh-x@sha256:a: reading manifest sha256:a in quay.io/rhoai/odh-x: manifest unknown]): registry.redhat.io/rhoai/odh-x@sha256:a: reading manifest sha256:a in registry.redhat.io/rhoai/odh-x: manifest unknown"
	if got := untriedPullMirrors([]pullMirror{quay}, sourceOnly); len(got) != 1 {
		t.Errorf("source only: %v", got)
	}
	if got := untriedPullMirrors([]pullMirror{quay}, triedQuay); len(got) != 0 {
		t.Errorf("mirror tried: %v", got)
	}
	// A mirror added to the source's entry that the node does not have yet.
	if got := untriedPullMirrors([]pullMirror{both}, triedQuay); len(got) != 1 {
		t.Errorf("one of two mirrors tried: %v", got)
	}
}
