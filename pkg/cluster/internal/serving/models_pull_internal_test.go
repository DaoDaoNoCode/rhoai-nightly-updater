package serving

import (
	"encoding/json"
	"slices"
	"strings"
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
		// The MCO fills a narrower entry with its parent's mirrors only
		// while it has no mirror of its own, of either kind
		// (runtime-utils registries.go :331-345): a narrower tag rule
		// leaves a digest pull without the broader digest rule's mirror.
		{"a narrower tag rule hides a broader digest rule", image, []pullMirror{
			rule("IDMS", "registry.redhat.io", true, "old.example.com"),
			rule("ITMS", "registry.redhat.io/rhoai", false, "quay.io/rhoai"),
		}, nil},
		{"the narrower tag rule serves a tag pull", "registry.redhat.io/rhoai/odh-x:3.7", []pullMirror{
			rule("IDMS", "registry.redhat.io", true, "old.example.com"),
			rule("ITMS", "registry.redhat.io/rhoai", false, "quay.io/rhoai"),
		}, []string{"quay.io/rhoai/odh-x"}},
		// The nodes merge IDMS and ICSP entries of one source.
		{"IDMS and ICSP at one source", image, []pullMirror{
			rule("IDMS", "registry.redhat.io/rhoai", true, "quay.io/rhoai"),
			rule("ICSP", "registry.redhat.io/rhoai", true, "mirror.example.com/rhoai"),
		}, []string{"quay.io/rhoai/odh-x", "mirror.example.com/rhoai/odh-x"}},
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

// A mirror location counts as tried only when a recognized field of the
// pull's message names that whole repository; a message in no recognized
// form is inconclusive.
func TestUntriedPullMirrors(t *testing.T) {
	quay := pullMirror{kind: "ImageDigestMirrorSet", name: "q", locations: []string{"quay.io/rhoai/odh-x"}}
	both := pullMirror{kind: "ImageDigestMirrorSet", name: "b", locations: []string{"quay.io/rhoai/odh-x", "m.example.com/odh-x"}}
	triedVia := func(mirror string) string {
		return "initializing source docker://registry.redhat.io/rhoai/odh-x@sha256:a: (Mirrors also failed: [" + mirror + "/odh-x@sha256:a: reading manifest sha256:a in " + mirror + "/odh-x: manifest unknown]): registry.redhat.io/rhoai/odh-x@sha256:a: reading manifest sha256:a in registry.redhat.io/rhoai/odh-x: manifest unknown"
	}
	for _, tc := range []struct {
		name       string
		mirror     pullMirror
		msg        string
		untried    int
		conclusive bool
	}{
		{"source only", quay, "initializing source docker://registry.redhat.io/rhoai/odh-x@sha256:a: reading manifest sha256:a in registry.redhat.io/rhoai/odh-x: manifest unknown", 1, true},
		{"mirror tried", quay, triedVia("quay.io/rhoai"), 0, true},
		{"a host that ends like the mirror's is another host", quay, triedVia("notquay.io/rhoai"), 1, true},
		{"one of two mirrors tried", both, triedVia("quay.io/rhoai"), 1, true},
		{"the mirror alone tried (NeverContactSource)", quay, "initializing source docker://registry.redhat.io/rhoai/odh-x@sha256:a: reading manifest sha256:a in quay.io/rhoai/odh-x: manifest unknown", 0, true},
		{"an unknown form", quay, "manifest unknown", 0, false},
	} {
		untried, conclusive := untriedPullMirrors([]pullMirror{tc.mirror}, tc.msg)
		if len(untried) != tc.untried || conclusive != tc.conclusive {
			t.Errorf("%s: %d untried, conclusive %v", tc.name, len(untried), conclusive)
		}
	}
}

// A pull waited on for a mirror does not hide a terminal problem of a pod
// after it: the pods are classified before the result is chosen.
func TestDescribeModelPods_ATerminalProblemBeatsAMirrorWait(t *testing.T) {
	pod := func(status string) ModelPod {
		var p ModelPod
		if err := json.Unmarshal([]byte(`{"metadata":{"name":"p"},"status":`+status+`}`), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mirrored := pod(`{"initContainerStatuses":[{"name":"storage-initializer","image":"registry.redhat.io/rhoai/odh-x@sha256:a","state":{"waiting":{"reason":"ErrImagePull","message":"reading manifest sha256:a in registry.redhat.io/rhoai/odh-x: manifest unknown"}}}]}`)
	crashing := pod(`{"containerStatuses":[{"name":"main","state":{"waiting":{"reason":"CrashLoopBackOff"}}}]}`)
	rules := []pullMirror{{kind: "ImageDigestMirrorSet", name: "q", source: "registry.redhat.io/rhoai", mirrors: []string{"quay.io/rhoai"}, digest: true}}
	waitable := func(pr *modelProgress) {
		if untried, ok := untriedPullMirrors(pullMirrorsServing(rules, pr.image), pr.pullMessage); ok && len(untried) > 0 {
			pr.Problem, pr.mirrorNote = "", "mirror"
		}
	}
	if got := describeModelPods([]ModelPod{mirrored, crashing}, nil, waitable); !strings.Contains(got.Problem, "keeps crashing") {
		t.Errorf("the crash loop is hidden: %+v", got)
	}
	if got := describeModelPods([]ModelPod{mirrored}, nil, waitable); got.Problem != "" || got.PullFailure == "" || got.mirrorNote == "" {
		t.Errorf("alone, the mirror pull is waited on: %+v", got)
	}
}
