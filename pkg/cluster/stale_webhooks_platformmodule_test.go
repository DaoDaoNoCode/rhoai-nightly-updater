package cluster

import (
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
)

// RHOAI 3.7: a module's PlatformModule applies its operator's resources and
// owns them as controller (opendatahub-operator PR 4362); the framework's
// deploy action labels what the chart leaves unlabelled
// platform.opendatahub.io/part-of=<lower-case kind of its instance>, so
// "platformmodule" (odh-platform-utilities framework/v0.6.0
// controller/actions/deploy action_deploy.go deploy and resolveFieldOwner).
// The PlatformModule applies them whether the module's CR exists or not,
// or removes them when the module is removed, and the tool cannot read
// PlatformModules to tell which; so such a configuration is reported with
// that producer and never deleted automatically.
func TestStaleWebhookScan_PlatformModuleOwnedIsNeverDeletable(t *testing.T) {
	gone := []string{"redhat-ods-applications/gone-ray-webhook"}
	for _, tc := range []struct {
		name string
		cfg  whFixture
	}{
		{"labelled platformmodule", whFixture{name: "ray-pm-webhook", kind: "m", labels: map[string]string{"platform.opendatahub.io/part-of": "platformmodule"}, platformModule: "ray", services: gone}},
		{"labelled with the module, its CR gone", whFixture{name: "ray-pm-webhook", kind: "m", labels: map[string]string{"platform.opendatahub.io/part-of": "ray"}, platformModule: "ray", services: gone}},
		{"no label", whFixture{name: "ray-pm-webhook", kind: "m", platformModule: "ray", services: gone}},
		{"labelled platformmodule, no owner", whFixture{name: "ray-pm-webhook", kind: "m", labels: map[string]string{"platform.opendatahub.io/part-of": "platformmodule"}, services: gone}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFakeAPI(t)
			serveWebhooks(f, []whFixture{tc.cfg}, "Succeeded", nil, map[string]bool{"Ray": false})
			v, ok := verdictsByName(components.ScanStaleWebhooks(c))["ray-pm-webhook"]
			if !ok || v.Deletable || !strings.Contains(v.Reason, "PlatformModule") || !strings.Contains(v.Reason, "applies it, or removes it when the module is removed") {
				t.Fatalf("verdict = %+v", v)
			}
			if tc.cfg.platformModule != "" && !strings.Contains(v.Reason, "PlatformModule ray") {
				t.Fatalf("reason does not name the owner: %q", v.Reason)
			}
			assertWrites(t, f)
		})
	}
}
