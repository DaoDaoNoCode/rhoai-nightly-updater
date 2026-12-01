package cluster

import (
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Models' prerequisites depend on how the model is reached: through a
// gateway they add Connectivity Link and its Kuadrant CR; through MaaS
// Connectivity Link alone (the MaaS tab makes the Kuadrant CR), listed even
// on a fresh cluster whose KServe names nothing yet; inside the cluster
// only, neither.
func TestPrerequisites_ModelsPlanDependsOnTheExposure(t *testing.T) {
	pc := newPrereqCluster(t)
	pc.sim.packages["rhcl-operator"] = rhclFakePackage()
	pc.putPackage("rhcl-operator")
	for _, tc := range []struct {
		exposure       string
		rhcl, kuadrant bool
	}{{"", false, false}, {serving.ExposureInternal, false, false}, {serving.ExposureMaaS, true, false}, {serving.ExposureDefault, true, true}, {serving.ExposureGateway, true, true}} {
		st, err := GetPrerequisitesStatusFor(pc.c, tc.exposure)
		if err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(st.Features["models"].SetupPlan, "\n")
		ids := []string{}
		for _, p := range st.Features["models"].Parts {
			ids = append(ids, p.ID)
		}
		parts := strings.Join(ids, ",")
		if rhcl := strings.Contains(plan, "Install Red Hat Connectivity Link") && strings.Contains(parts, "rhcl"); rhcl != tc.rhcl {
			t.Errorf("%q: Connectivity Link: plan %q parts %v", tc.exposure, plan, ids)
		}
		if kuadrant := strings.Contains(plan, "Create the Kuadrant CR kuadrant-system/kuadrant") && strings.Contains(parts, "rhcl,kuadrant"); kuadrant != tc.kuadrant {
			t.Errorf("%q: Kuadrant: plan %q parts %v", tc.exposure, plan, ids)
		}
		// Only Models changes.
		if p := st.Features["pipelines"].SetupPlan; strings.Contains(strings.Join(p, " "), "Connectivity") {
			t.Errorf("pipelines plan: %v", p)
		}
	}
	if msg := ValidatePrerequisitesRequest(types.PrerequisitesRequest{Feature: "pipelines", Exposure: serving.ExposureDefault}); msg == "" {
		t.Error("an exposure for pipelines was accepted")
	}
	if msg := ValidatePrerequisitesRequest(types.PrerequisitesRequest{Feature: "models", Exposure: "everywhere"}); msg == "" {
		t.Error("an unknown exposure was accepted")
	}
}

// A KServe that names Connectivity Link as missing (RHOAI 3.7 does for any
// LLMInferenceService) gets it planned for a model reached through MaaS or
// a gateway; one reached inside the cluster does not use it (a note).
func TestPrerequisites_ModelsPlanAddsWhatKServeNames(t *testing.T) {
	pc := newPrereqCluster(t)
	pc.sim.packages["rhcl-operator"] = rhclFakePackage()
	pc.putPackage("rhcl-operator")
	pc.f.putJSON(tDSC, `{"spec":{"components":{"kserve":{"managementState":"Managed"}}},
		"status":{"conditions":[{"type":"KserveLLMInferenceServiceDependencies","status":"False","reason":"PreConditionFailed","message":"Red Hat Connectivity Link not installed"}]}}`)
	for exposure, rhcl := range map[string]bool{serving.ExposureInternal: false, "": false, serving.ExposureMaaS: true, serving.ExposureDefault: true} {
		st, err := GetPrerequisitesStatusFor(pc.c, exposure)
		if err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(st.Features["models"].SetupPlan, "\n")
		if strings.Contains(plan, "Install Red Hat Connectivity Link") != rhcl || strings.Contains(plan, "Kuadrant") != (exposure == serving.ExposureDefault) {
			t.Errorf("%q: plan %q", exposure, plan)
		}
	}
}

// Set up with a gateway exposure installs Connectivity Link after
// cert-manager, then creates the Kuadrant CR once its API is served.
func TestPrerequisites_ModelsThroughAGatewayInstallsConnectivityLink(t *testing.T) {
	pc := newPrereqCluster(t)
	pc.sim.packages["rhcl-operator"] = rhclFakePackage()
	pc.putPackage("rhcl-operator")
	prev := pc.sim.onInstalled
	pc.sim.onInstalled = func(pkg, ns, from, to string) {
		prev(pkg, ns, from, to)
		if pkg == "rhcl-operator" {
			pc.f.groups = map[string]string{"/apis/kuadrant.io": kuadrantGroupDoc}
			installKuadrantCRDLocked(pc.f)
		}
	}
	pc.f.fail["GET /apis/kuadrant.io/v1/kuadrants"] = 404
	var events []UpdateStepEvent
	res, err := RunPrerequisites(pc.c, types.PrerequisitesRequest{Feature: "models", Exposure: serving.ExposureDefault}, func(e UpdateStepEvent) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success {
		t.Fatalf("setup: %+v (%s)", res, finalSteps(events))
	}
	if got := finalSteps(events); !strings.Contains(got, "cert-manager=success rhcl=success kuadrant=success ready=success") {
		t.Errorf("steps: %s", got)
	}
	if !pc.f.has("/apis/kuadrant.io/v1beta1/namespaces/kuadrant-system/kuadrants/kuadrant") {
		t.Error("no Kuadrant CR")
	}
}
