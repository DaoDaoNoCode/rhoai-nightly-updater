package cluster

import (
	"encoding/json"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/catalog"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/registry"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// liveRHOAI37Channels are the rhods-operator channels of the FBC image that
// Fetch latest offered as rhoai-3.7 on a fresh ROSA cluster (2026-12-02):
// the only 3.7 head is 3.7.0-ea.1, on beta, although the tag has no "-ea".
var liveRHOAI37Channels = []struct{ name, head string }{
	{"3.2-exception-support", "rhods-operator.3.2.1"},
	{"alpha", "rhods-operator.2.25.13"},
	{"beta", "rhods-operator.3.7.0-ea.1"},
	{"embedded", "rhods-operator.2.21.1"},
	{"eus-2.16", "rhods-operator.2.16.5"},
	{"eus-2.25", "rhods-operator.2.25.13"},
	{"eus-2.8", "rhods-operator.2.8.5"},
	{"eus-3.5", "rhods-operator.3.5.4"},
	{"fast", "rhods-operator.2.25.13"},
	{"fast-3.x", "rhods-operator.3.3.1"},
	{"stable", "rhods-operator.2.25.13"},
	{"stable-2.10", "rhods-operator.2.10.3"},
	{"stable-2.16", "rhods-operator.2.16.5"},
	{"stable-2.19", "rhods-operator.2.19.4"},
	{"stable-2.22", "rhods-operator.2.22.3"},
	{"stable-2.25", "rhods-operator.2.25.13"},
	{"stable-2.8", "rhods-operator.2.8.5"},
	{"stable-3.3", "rhods-operator.3.3.7"},
	{"stable-3.4", "rhods-operator.3.4.6"},
	{"stable-3.5", "rhods-operator.3.5.4"},
	{"stable-3.x", "rhods-operator.3.5.4"},
	{"support-required-upgrade", "rhods-operator.3.3.7"},
	{"support-required-upgrade-3.5", "rhods-operator.3.5.4"},
}

const fbcRHOAI37 = "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.7@sha256:9e1e118f0000000000000000000000000000000000000000000000000000000"

func channelList(entries ...struct{ name, head string }) []any {
	out := make([]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{"name": e.name, "currentCSV": e.head})
	}
	return out
}

func bundleList(names ...string) []registry.FBCBundle {
	out := make([]registry.FBCBundle, 0, len(names))
	for _, n := range names {
		out = append(out, registry.FBCBundle{Name: n})
	}
	return out
}

// The tag's "-ea" does not have to be its CSV's: a rhoai-3.7 image whose
// only 3.7 bundle is 3.7.0-ea.1 installs that bundle from beta.
func TestBestChannelGATagWithOnlyEABundle(t *testing.T) {
	channel, err := catalog.BestChannel(channelList(liveRHOAI37Channels...), fbcRHOAI37)
	if err != nil || channel != "beta" {
		t.Fatalf("channel=%q, error=%v, want beta", channel, err)
	}
}

// When the catalog has a bundle of the tag's own EA number, it wins over the
// other bundles of the release; when it has none, the best bundle of the
// release is taken; another major.minor is never picked.
func TestBestChannelPrefersTagEAWithinRelease(t *testing.T) {
	both := channelList(
		struct{ name, head string }{"beta", "rhods-operator.3.7.0-ea.2"},
		struct{ name, head string }{"stable-3.x", "rhods-operator.3.7.0"},
		struct{ name, head string }{"stable-3.5", "rhods-operator.3.5.4"},
		struct{ name, head string }{"fast", "rhods-operator.3.8.0-ea.1"},
	)
	for _, tc := range []struct{ tag, want string }{
		{"rhoai-3.7", "stable-3.x"},
		{"rhoai-3.7-ea.2", "beta"},
		{"rhoai-3.7-ea.1", "stable-3.x"},
		{"rhoai-3.7-ea", "stable-3.x"},
		{"rhoai-3.5", "stable-3.5"},
		{"rhoai-3.6", ""},
		{"rhoai-3.6-ea.1", ""},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			channel, err := catalog.BestChannel(both, "quay.io/rhoai/rhoai-fbc-fragment:"+tc.tag+"@sha256:abc")
			if err != nil || channel != tc.want {
				t.Fatalf("channel=%q, error=%v, want %q", channel, err, tc.want)
			}
		})
	}
}

// No bundle of the tag's major.minor: no channel matches, whatever the EA.
func TestBestChannelNoBundleOfTheRelease(t *testing.T) {
	var without []struct{ name, head string }
	for _, c := range liveRHOAI37Channels {
		if c.name != "beta" {
			without = append(without, c)
		}
	}
	for _, image := range []string{fbcRHOAI37, "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.7-ea.1@sha256:abc"} {
		channel, err := catalog.BestChannel(channelList(without...), image)
		if err != nil || channel != "" {
			t.Fatalf("%s: channel=%q, error=%v, want none", image, channel, err)
		}
	}
}

func TestFindMatchingBundleGATagWithOnlyEABundle(t *testing.T) {
	var names []string
	for _, c := range liveRHOAI37Channels {
		names = append(names, c.head)
	}
	bundle := registry.FindMatchingBundle(bundleList(names...), registry.TagFromRef(fbcRHOAI37))
	if bundle == nil || bundle.Name != "rhods-operator.3.7.0-ea.1" {
		t.Fatalf("bundle=%+v, want rhods-operator.3.7.0-ea.1", bundle)
	}
}

func TestFindMatchingBundlePrefersTagEAWithinRelease(t *testing.T) {
	bundles := bundleList(
		"rhods-operator.3.7.0-ea.1",
		"rhods-operator.3.7.0-ea.2",
		"rhods-operator.3.7.0",
		"rhods-operator.3.5.4",
		"rhods-operator.3.8.0-ea.1",
	)
	for _, tc := range []struct{ tag, want string }{
		{"rhoai-3.7", "rhods-operator.3.7.0"},
		{"rhoai-3.7-ea.2", "rhods-operator.3.7.0-ea.2"},
		{"rhoai-3.7-ea.1", "rhods-operator.3.7.0-ea.1"},
		{"rhoai-3.7-ea.3", "rhods-operator.3.7.0"},
		{"rhoai-3.5-ea.1", "rhods-operator.3.5.4"},
		{"rhoai-3.6", ""},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			bundle := registry.FindMatchingBundle(bundles, tc.tag)
			got := ""
			if bundle != nil {
				got = bundle.Name
			}
			if got != tc.want {
				t.Fatalf("bundle=%q, want %q", got, tc.want)
			}
		})
	}
	if bundle := registry.FindMatchingBundle(bundleList("rhods-operator.3.5.4", "rhods-operator.3.8.0-ea.1"), "rhoai-3.7"); bundle != nil {
		t.Fatalf("no 3.7 bundle: got %+v, want nil", bundle)
	}
}

// The bundle the dry run and Build Explorer read from the image is the same
// release's bundle, not the catalog's highest one.
func TestParseFBCContentGATagWithOnlyEABundle(t *testing.T) {
	content := []byte(`{"schema":"olm.bundle","name":"rhods-operator.3.8.0-ea.1","relatedImages":[{"name":"a","image":"quay.io/rhoai/a@sha256:1"}]}
{"schema":"olm.bundle","name":"rhods-operator.3.7.0-ea.1","relatedImages":[{"name":"b","image":"quay.io/rhoai/b@sha256:2"}]}
{"schema":"olm.bundle","name":"rhods-operator.3.5.4","relatedImages":[{"name":"c","image":"quay.io/rhoai/c@sha256:3"}]}
`)
	if _, name := registry.ParseFBCContent(content, "rhoai-3.7"); name != "rhods-operator.3.7.0-ea.1" {
		t.Fatalf("bundle=%q, want rhods-operator.3.7.0-ea.1", name)
	}
}

// The catalog check Update and Install run on the image (the step that
// refused the live rhoai-3.7 build) accepts it, with beta's head as the
// target; a later Update of the same release is not a downgrade.
func TestPreflightReinstallGATagWithOnlyEABundle(t *testing.T) {
	channels, _ := json.Marshal(channelList(liveRHOAI37Channels...))
	target, err := catalog.PreflightReinstall(verificationCatalogServer(t, "READY", string(channels)), fbcRHOAI37, "")
	if err != nil || target.Channel != "beta" || target.HeadCSV != "rhods-operator.3.7.0-ea.1" {
		t.Fatalf("target=%+v, error=%v", target, err)
	}
	installed := types.CSVInfo{Name: "rhods-operator.v3.7.0-ea.1", Version: "3.7.0-ea.1"}
	for _, head := range []string{target.HeadCSV, "rhods-operator.3.7.0-ea.2", "rhods-operator.3.7.0", ""} {
		if blocked, _ := operator.DowngradeCheck(installed, registry.TagFromRef(fbcRHOAI37), head); blocked != "" {
			t.Fatalf("head %q: blocked=%q", head, blocked)
		}
	}
}
