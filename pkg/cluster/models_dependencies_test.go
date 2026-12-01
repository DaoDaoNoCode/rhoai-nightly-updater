package cluster

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// depCase is one state of KServe's dependency check
// (KserveLLMInferenceServiceDependencies) that stays as it is while the
// setups run.
type depCase struct {
	name, status, reason, msg string
	// blocks are the exposures for which a model setup stops and Set up
	// what Models needs does not end set up.
	blocks []string
}

var allExposures = []string{serving.ExposureInternal, "", serving.ExposureDefault, serving.ExposureGateway, serving.ExposureMaaS}

// depCases: Connectivity Link named (Set up installs it only for a gateway
// or MaaS), cert-manager named (installed for every exposure), an operator
// this tool does not install, the check not run yet, and the check met.
var depCases = []depCase{
	{name: "rhcl", status: "False", msg: "Red Hat Connectivity Link not installed", blocks: []string{serving.ExposureDefault, serving.ExposureGateway, serving.ExposureMaaS}},
	{name: "cert-manager", status: "False", msg: "cert-manager operator not installed", blocks: allExposures},
	{name: "unknown", status: "False", msg: "LeaderWorkerSet operator not installed"},
	{name: "awaiting", status: "False", reason: "AwaitingReadiness", msg: kserveAwaitingMsg, blocks: allExposures},
	{name: "true", status: "True"},
}

func (d depCase) blocksFor(exposure string) bool {
	for _, e := range d.blocks {
		if e == exposure {
			return true
		}
	}
	return false
}

// dscJSON is a DataScienceCluster with KServe Managed and Ready and the
// dependency check in state d.
func (d depCase) dscJSON() string {
	return `{"spec":{"components":{"kserve":{"managementState":"Managed"}}},
		"status":{"conditions":[{"type":"kserveReady","status":"True"},
		{"type":"KserveLLMInferenceServiceDependencies","status":"` + d.status + `","reason":"` + d.reason + `","message":"` + d.msg + `"}]}}`
}

// keep makes the prerequisites fake's KServe keep reporting d once
// cert-manager is installed (a check that never changes).
func (d depCase) keep(pc *prereqCluster) {
	pc.depMissing = d.msg
	if d.status == "True" {
		pc.depMissing = ""
	}
	if d.reason != "" {
		onDependencyRead(pc, func(_ int, cond map[string]any) {
			cond["status"], cond["reason"], cond["message"] = d.status, d.reason, d.msg
		})
	}
}

// The tab (the Models status's block and the prerequisites' dependency
// part), Set up what Models needs and a model setup decide alike for every
// exposure: a model setup stops exactly when Set up for that exposure has
// something of what KServe names to install and wait for, or KServe has not
// checked yet; otherwise both go on, with the same note. The tab's own
// block (no exposure chosen) is what stops every exposure.
func TestModelsDependencies_TabSetupAndModelSetupAgree(t *testing.T) {
	for _, dc := range depCases {
		for _, exposure := range allExposures {
			t.Run(dc.name+"/"+exposure, func(t *testing.T) {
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
				pc.f.mu.Lock()
				pc.f.fail["GET /apis/kuadrant.io/v1/kuadrants"] = http.StatusNotFound
				pc.f.mu.Unlock()
				pc.f.putJSON(tDSC, dc.dscJSON())
				dc.keep(pc)
				want := dc.blocksFor(exposure)

				dsc, err := rhoai.ReadFirstDSC(pc.c)
				if err != nil {
					t.Fatal(err)
				}
				block, _ := serving.ModelsBlock(dsc, exposure)
				if (block != nil) != want {
					t.Errorf("model setup: block %+v, want a block %v", block, want)
				}
				tab := serving.ModelsStatus(pc.c, dsc, nil, nil, errors.New("not listed"), nil).Blocked
				if every := len(dc.blocks) == len(allExposures); (tab != nil) != every {
					t.Errorf("tab: block %+v, want a block %v", tab, every)
				}
				st, err := GetPrerequisitesStatusFor(pc.c, exposure)
				if err != nil {
					t.Fatal(err)
				}
				part := dependenciesPart(st.Features["models"])
				if part == nil || (part.State == "waiting") != want {
					t.Fatalf("tab's part %+v, want waiting %v", part, want)
				}

				var events []UpdateStepEvent
				res, err := RunPrerequisites(pc.c, types.PrerequisitesRequest{Feature: "models", Exposure: exposure}, func(e UpdateStepEvent) { events = append(events, e) })
				if err != nil {
					t.Fatal(err)
				}
				if res.Success == want {
					t.Fatalf("Set up: %+v (%s), want set up %v", res, finalSteps(events), !want)
				}
				if want {
					return
				}
				note := strings.TrimSpace(strings.TrimPrefix(res.Message, modelsSetUp))
				if dc.status == "True" {
					if note != "" || part.State != "ready" {
						t.Errorf("met: Set up %q, part %+v", res.Message, part)
					}
					return
				}
				if note == "" || part.Message != note {
					t.Errorf("Set up's note %q, the tab's %q", note, part.Message)
				}
			})
		}
	}
}

// A model setup follows the same rule: the admin's (inside the cluster and
// through the default gateway, which this setup sets up) and a project
// user's (always inside the cluster). One that goes on shows the note; a
// project user's names neither the operator nor KServe's message (the
// ServiceAccount's read). The note never says the model will work.
func TestModelsSetup_FollowsKServesDependencyCheck(t *testing.T) {
	for _, dc := range depCases {
		t.Run(dc.name, func(t *testing.T) {
			for _, run := range []struct {
				exposure string
				req      types.ModelsRequest
			}{
				{serving.ExposureInternal, types.ModelsRequest{Action: "setup", Project: "proj", Exposure: serving.ExposureInternal}},
				{serving.ExposureDefault, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"}},
			} {
				mc := newModelsCluster(t)
				mc.f.putJSON("/apis/datasciencecluster.opendatahub.io/v2/datascienceclusters/default-dsc", dc.dscJSON())
				res, events := runModels(t, mc.c, run.req)
				checkModelDependencyOutcome(t, "admin "+run.exposure, dc, dc.blocksFor(run.exposure), res, events, mc)
			}
			mc := newModelsCluster(t)
			mc.f.putJSON("/apis/datasciencecluster.opendatahub.io/v2/datascienceclusters/default-dsc", dc.dscJSON())
			res, events := runProjectModelForTest(t, projectModelUser(mc), types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: "qwen35-0-8b"})
			checkModelDependencyOutcome(t, "project", dc, dc.blocksFor(serving.ExposureInternal), res, events, mc)
			for _, m := range append(eventMessages(events, "check"), res.Message) {
				if dc.status == "False" && dc.reason == "" && strings.Contains(m, dc.msg) {
					t.Errorf("project: KServe's message reached the project user: %q", m)
				}
			}
		})
	}
}

func checkModelDependencyOutcome(t *testing.T, who string, dc depCase, want bool, res *types.OperationResponse, events []UpdateStepEvent, mc *modelsCluster) {
	t.Helper()
	if want {
		if res.Success || res.ErrorCode != "prerequisites" {
			t.Errorf("%s: %+v, want a refusal", who, res)
			return
		}
		switch {
		case dc.reason != "":
			if !strings.HasPrefix(res.Message, serving.KServeStartingWords) {
				t.Errorf("%s: %q", who, res.Message)
			}
		case !strings.Contains(res.Message, "Set up what Models needs"):
			t.Errorf("%s: %q does not point to Set up what Models needs", who, res.Message)
		}
		if m := mc.f.mutations(); len(m) != 0 {
			t.Errorf("%s: wrote %v", who, m)
		}
		return
	}
	if !res.Success {
		t.Errorf("%s: %+v (%s), want it set up", who, res, finalSteps(events))
		return
	}
	checked := ""
	for _, e := range events {
		if e.Step == "check" && e.Status == "success" {
			checked = e.Message
		}
	}
	if dc.status == "True" {
		if strings.Contains(checked, "KServe reports") {
			t.Errorf("%s: note on a met check: %q", who, checked)
		}
		return
	}
	if !strings.Contains(checked, "KServe reports") {
		t.Errorf("%s: no note in %q", who, checked)
	}
	if dc.name == "unknown" && !strings.Contains(checked, "does not block on") {
		t.Errorf("%s: %q does not say that this tool does not block on it", who, checked)
	}
	for _, claim := range []string{"will work", "works without", "can serve"} {
		if strings.Contains(checked, claim) {
			t.Errorf("%s: %q claims %q", who, checked, claim)
		}
	}
}
