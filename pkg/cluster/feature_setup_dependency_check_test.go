package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/features"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// kserveAwaitingMsg is what RHOAI's operator reports, with reason
// AwaitingReadiness, while the KServe module has not reported its
// dependency check yet (opendatahub-operator modules_controller_actions.go,
// mirrorSubmoduleConditions).
const kserveAwaitingMsg = "Submodule is enabled (Managed) but the module operator has not reported its status yet"

// onDependencyRead calls step on each read of the DataScienceCluster once
// cert-manager is installed (n counts them from 1), under the fake's lock,
// after KServe's check in the fake (kserveChecks) set the condition from
// pc.depMissing (without a reason): step may change the condition this
// read returns, and pc.depMissing for the next reads.
func onDependencyRead(pc *prereqCluster, step func(n int, cond map[string]any)) {
	prev := pc.f.beforeServe
	n := 0
	pc.f.beforeServe = func(method, path string) {
		prev(method, path)
		if method != http.MethodGet || !strings.Contains(path, "/datascienceclusters") {
			return
		}
		pc.f.mu.Lock()
		defer pc.f.mu.Unlock()
		if !pc.certIn {
			return
		}
		n++
		k, _ := parseFakePath(tDSC)
		status := ensureMap(pc.f.objects[k], "status")
		conds, _ := status["conditions"].([]any)
		for _, c := range conds {
			if m, _ := c.(map[string]any); m["type"] == serving.LLMDependenciesCondition {
				delete(m, "reason")
				step(n, m)
			}
		}
	}
}

// prereqRunners run Models' Set up for a model reached through MaaS (which
// installs Connectivity Link when KServe names it) on its own (the tab)
// and as a set (a recipe).
var prereqRunners = []struct {
	name string
	run  func(t *testing.T, pc *prereqCluster) (*types.OperationResponse, []UpdateStepEvent)
}{
	{"single", func(t *testing.T, pc *prereqCluster) (*types.OperationResponse, []UpdateStepEvent) {
		t.Helper()
		var events []UpdateStepEvent
		res, err := RunPrerequisites(pc.c, types.PrerequisitesRequest{Feature: "models", Exposure: serving.ExposureMaaS}, func(e UpdateStepEvent) { events = append(events, e) })
		if err != nil {
			t.Fatalf("RunPrerequisites: %v", err)
		}
		return res, events
	}},
	{"set", func(t *testing.T, pc *prereqCluster) (*types.OperationResponse, []UpdateStepEvent) {
		t.Helper()
		return runPrereqSet(t, pc.c, []features.SetItem{{Feature: "models", Exposure: serving.ExposureMaaS}})
	}},
}

const modelsSetUp = "What Models needs on the cluster is set up."

// KServe's dependency check reports that it has not run yet (reason
// AwaitingReadiness) for two reads after KServe is ready, then names
// Connectivity Link: Set up waits for the check, installs what it names,
// and only then says it is set up.
func TestPrerequisites_WaitsForKServesDependencyCheck(t *testing.T) {
	for _, tc := range prereqRunners {
		t.Run(tc.name, func(t *testing.T) {
			pc := newPrereqCluster(t)
			pc.sim.packages["rhcl-operator"] = rhclFakePackage()
			pc.putPackage("rhcl-operator")
			pc.depMissing = "Red Hat Connectivity Link not installed"
			prev := pc.sim.onInstalled
			pc.sim.onInstalled = func(pkg, ns, from, to string) {
				prev(pkg, ns, from, to)
				if pkg == "rhcl-operator" {
					pc.depMissing = ""
				}
			}
			onDependencyRead(pc, func(n int, cond map[string]any) {
				if n <= 2 {
					cond["status"], cond["reason"], cond["message"] = "False", "AwaitingReadiness", kserveAwaitingMsg
				}
			})
			res, events := tc.run(t, pc)
			if !res.Success || res.Message != modelsSetUp {
				t.Fatalf("setup: %+v (%s)", res, finalSteps(events))
			}
			installed, checking := false, false
			for _, e := range events {
				installed = installed || (e.Step == "rhcl" && e.Status == "success")
				checking = checking || (e.Step == "ready" && strings.Contains(e.Message, "KServe has not finished checking what it needs yet"))
			}
			if !installed || !checking {
				t.Fatalf("installed %v, waited for the check %v: %+v", installed, checking, events)
			}
		})
	}
}

// A model reached inside the cluster does not use Connectivity Link (live
// on RHOAI 3.7.0-ea.1: Ready and answering with it removed): when KServe
// names it, Set up installs nothing for it, does not wait for it, and ends
// set up with a note; the tab reads ready, its part with the same note. A
// set (a recipe without an exposure) alike.
func TestPrerequisites_InternalModelsDoNotInstallConnectivityLink(t *testing.T) {
	for _, items := range [][]features.SetItem{nil, {{Feature: "models", Exposure: serving.ExposureInternal}}, {{Feature: "models"}}} {
		pc := newPrereqCluster(t)
		pc.sim.packages["rhcl-operator"] = rhclFakePackage()
		pc.putPackage("rhcl-operator")
		pc.depMissing = "Red Hat Connectivity Link not installed"
		var res *types.OperationResponse
		var events []UpdateStepEvent
		if items == nil {
			res, events = runPrereqs(t, pc.c, "models")
		} else {
			res, events = runPrereqSet(t, pc.c, items)
		}
		note := "KServe reports Red Hat Connectivity Link not installed; models reached inside the cluster do not use it, and Set up for a gateway (or the MaaS tab) installs it."
		if !res.Success || res.Message != modelsSetUp+" "+note {
			t.Fatalf("%v: setup: %+v (%s)", items, res, finalSteps(events))
		}
		for _, e := range events {
			if e.Step == "rhcl" {
				t.Fatalf("%v: Connectivity Link step %+v", items, e)
			}
		}
		st := prereqStatus(t, pc.c, "models")
		if !st.Ready {
			t.Fatalf("%v: not ready: %+v", items, st)
		}
		if p := dependenciesPart(st); p == nil || p.State != "ready" || p.Message != note {
			t.Errorf("%v: part %+v", items, p)
		}
	}
}

// A dependency check that does not run within the wait fails it, closed:
// never "set up", and no instruction to install something KServe did not
// name.
func TestPrerequisites_KServeThatNeverChecksIsNotReady(t *testing.T) {
	for _, tc := range prereqRunners {
		t.Run(tc.name, func(t *testing.T) {
			pc := newPrereqCluster(t)
			onDependencyRead(pc, func(_ int, cond map[string]any) {
				cond["status"], cond["reason"], cond["message"] = "False", "AwaitingReadiness", kserveAwaitingMsg
			})
			res, events := tc.run(t, pc)
			if res.Success || res.ErrorCode != "not_ready" || !strings.Contains(res.Message, "(KServe has not finished checking what it needs yet)") || strings.Contains(res.Message, "still reports missing") {
				t.Fatalf("setup: %+v (%s)", res, finalSteps(events))
			}
		})
	}
}

// KServe's check names what this tool does not install on the wait's last
// read, then turns True before the read that plans what it names: the
// result follows the newer read (no note).
func TestPrerequisites_ResultFollowsTheLatestDependencyRead(t *testing.T) {
	for _, tc := range prereqRunners {
		t.Run(tc.name, func(t *testing.T) {
			pc := newPrereqCluster(t)
			pc.depMissing = "Some Operator not installed"
			onDependencyRead(pc, func(n int, cond map[string]any) {
				if n >= 2 {
					pc.depMissing = ""
					cond["status"], cond["message"] = "True", ""
				}
			})
			if res, events := tc.run(t, pc); !res.Success || res.Message != modelsSetUp {
				t.Fatalf("setup: %+v (%s)", res, finalSteps(events))
			}
		})
	}
}

// An install that KServe names once it runs, and that the API server
// refuses, says that only it was not installed: what Set up did before
// (KServe turned on, cert-manager installed) stays.
func TestPrerequisites_ALateDryRunRefusalKeepsWhatWasSetUp(t *testing.T) {
	pc := newPrereqCluster(t)
	pc.sim.packages["rhcl-operator"] = rhclFakePackage()
	pc.putPackage("rhcl-operator")
	pc.depMissing = "Red Hat Connectivity Link not installed"
	// Its namespace exists, so its dry run starts with its OperatorGroup.
	pc.f.putJSON("/api/v1/namespaces/"+serving.RHCLOperator.Namespace, `{"metadata":{"name":"`+serving.RHCLOperator.Namespace+`"}}`)
	pc.f.mu.Lock()
	pc.f.failDryRun["POST /apis/operators.coreos.com/v1/namespaces/"+serving.RHCLOperator.Namespace+"/operatorgroups"] = http.StatusForbidden
	pc.f.mu.Unlock()
	res, events := prereqRunners[0].run(t, pc)
	if res.Success || !strings.Contains(res.Message, "Red Hat Connectivity Link was not installed; what was set up before stays.") || strings.Contains(res.Message, "Nothing was changed") {
		t.Fatalf("setup: %+v (%s)", res, finalSteps(events))
	}
	if componentState(pc.f, "kserve") != "Managed" || !pc.certIn {
		t.Errorf("what was set up before: kserve %s, cert-manager installed %v", componentState(pc.f, "kserve"), pc.certIn)
	}
}

// The formats KServe's dependency check has used, from its source: the
// rhods-operator kserve component (rhoai-3.4) joins the names with " and "
// in "Warning: %s not installed, LLMInferenceService cannot be used"; the
// KServe module (red-hat-data-services/kserve rhoai-3.6 and rhoai-3.7,
// kserve-module dependencies.go and status.go) reports "<name> not
// installed" for each, sorted and joined with "; ".
func TestParseMissingDependencies_KServeSourceFormats(t *testing.T) {
	for msg, want := range map[string]string{
		"Warning: Red Hat Connectivity Link and cert-manager operator not installed, LLMInferenceService cannot be used": "Red Hat Connectivity Link|cert-manager operator",
		"Red Hat Connectivity Link not installed; cert-manager operator not installed":                                   "Red Hat Connectivity Link|cert-manager operator",
	} {
		if got := strings.Join(components.ParseMissingDependencies(msg), "|"); got != want {
			t.Errorf("ParseMissingDependencies(%q) = %q, want %q", msg, got, want)
		}
	}
}

// dependenciesPart is the part for KServe's dependency check, nil when
// there is none.
func dependenciesPart(st types.FeaturePrerequisites) *types.MaaSPart {
	for i := range st.Parts {
		if st.Parts[i].ID == "dependencies" {
			return &st.Parts[i]
		}
	}
	return nil
}

// A plan that refuses once KServe names Connectivity Link (here: it runs
// outside OperatorHub), after Set up turned KServe on and installed
// cert-manager, says that what KServe names was not installed and that
// what was set up before stays, not that nothing was changed.
func TestPrerequisites_ALatePlanRefusalKeepsWhatWasSetUp(t *testing.T) {
	for _, tc := range prereqRunners {
		t.Run(tc.name, func(t *testing.T) {
			pc := newPrereqCluster(t)
			pc.sim.packages["rhcl-operator"] = rhclFakePackage()
			pc.putPackage("rhcl-operator")
			pc.depMissing = "Red Hat Connectivity Link not installed"
			pc.f.mu.Lock()
			pc.f.groups = map[string]string{"/apis/kuadrant.io": kuadrantGroupDoc}
			pc.f.mu.Unlock()
			pc.f.putJSON("/apis/apps/v1/namespaces/kuadrant-system/deployments/"+serving.KuadrantController, `{}`)
			res, events := tc.run(t, pc)
			if res.Success || !strings.Contains(res.Message, "without being installed from OperatorHub") ||
				!strings.HasSuffix(res.Message, "What KServe names was not installed; what was set up before stays.") || strings.Contains(res.Message, "Nothing was changed") {
				t.Fatalf("setup: %+v (%s)", res, finalSteps(events))
			}
			if componentState(pc.f, "kserve") != "Managed" || !pc.certIn {
				t.Errorf("what was set up before: kserve %s, cert-manager installed %v", componentState(pc.f, "kserve"), pc.certIn)
			}
		})
	}
}
