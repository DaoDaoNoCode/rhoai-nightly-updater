package cluster

import (
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Seen live (recipe-e2e5): after Connectivity Link was uninstalled (its
// Subscription and CSV deleted), OLM left the kuadrant.io CRDs, so its API
// was still served, and the refusal said "Red Hat Connectivity Link is
// installed, but it has no Kuadrant CR". Installed is what OLM says (a
// CSV), as the Models prerequisites read it; the served API alone is CRDs
// left behind. With its Kuadrant CR left too, nothing enforces the
// gateway's AuthPolicy either: a model is not routed through it.
func TestModelsSetup_ConnectivityLinkUninstalledWithItsAPIsLeft(t *testing.T) {
	for name, keepCR := range map[string]bool{"no Kuadrant CR": false, "its Kuadrant CR left": true} {
		t.Run(name, func(t *testing.T) {
			mc := newModelsCluster(t)
			if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true}); !res.Success {
				t.Fatalf("gateway: %+v", res)
			}
			mc.f.deleteObject(testRHCLCSV)
			if !keepCR {
				mc.f.deleteObject("/apis/kuadrant.io/v1beta1/namespaces/kuadrant-system/kuadrants/kuadrant")
			}
			if ex := exposures(t, mc, ""); ex.AuthReady {
				t.Error("authentication reads as ready without Connectivity Link's operator")
			}
			res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj"})
			if res.Success || res.ErrorCode != "prerequisites" {
				t.Fatalf("setup through the gateway: %+v", res)
			}
			if strings.Contains(res.Message, "Connectivity Link is installed") ||
				!strings.Contains(res.Message, "Red Hat Connectivity Link is not installed (its APIs remain from an earlier install)") ||
				!strings.Contains(res.Message, "Set up the Models prerequisites") {
				t.Fatalf("message %q", res.Message)
			}
			if mc.f.has(testModelPath) {
				t.Fatal("a model was created")
			}
		})
	}
}
