package cluster

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// platformModuleDeployment is a module operator as RHOAI 3.7 deploys it
// (opendatahub-operator PR 4362): owned by PlatformModule <module>
// (config.opendatahub.io/v1alpha2, controller and blockOwnerDeletion, as
// SetControllerReference sets them), not by the Platform. Live (3.7
// nightly, 2026-12-14): all 13 module operators, among them
// redhat-ods-applications/dashboard-operator owned by PlatformModule
// dashboard.
func platformModuleDeployment(name, sa, module string, controller bool) map[string]any {
	d := platformDeployment(name, sa, "config.opendatahub.io/v1alpha2", "PlatformModule", module)
	ref := d["metadata"].(map[string]any)["ownerReferences"].([]any)[0].(map[string]any)
	ref["uid"], ref["controller"], ref["blockOwnerDeletion"] = "pm-"+module, controller, true
	return d
}

// newLive37ModuleOperatorWorld is the live 3.6 RBAC with every module
// operator owned by its PlatformModule, as on 3.7.
func newLive37ModuleOperatorWorld() *moduleOperatorWorld {
	w := newLive36ModuleOperatorWorld()
	for _, o := range live36Operators {
		w.dropDeployment(o.Deployment)
		w.deployments = append(w.deployments, platformModuleDeployment(o.Deployment, o.ServiceAccount, o.Module, true))
	}
	return w
}

func TestModuleOperatorFinderPlatformModuleOwners(t *testing.T) {
	f, c := newFakeAPI(t)
	serveLive36Kinds(f)
	newLive37ModuleOperatorWorld().serve(f)
	serveInstalledOperatorOwningKueue(f)
	finder := components.NewModuleOperatorFinder(c, nil)
	for _, o := range live36Operators {
		cr := "default-" + o.Module
		if o.Module == "mcplifecycleoperator" {
			cr = "default"
		}
		op, why, err := finder.Find(o.Module, cr)
		if err != nil || op == nil || op.Name != o.Deployment || op.RHOAI || op.Detached || op.Owner != "PlatformModule "+o.Module {
			t.Errorf("%s: op %+v, why %q, err %v", o.Module, op, why, err)
			continue
		}
		if !strings.Contains(op.Via, "owned by PlatformModule "+o.Module) || !strings.Contains(op.Via, o.Plural+"/finalizers") {
			t.Errorf("%s via %q", o.Module, op.Via)
		}
	}
}

// Only the controller reference counts: a PlatformModule reference left
// after controller ownership moved on does not make a Deployment the
// operator (opendatahub-operator platformmodules
// deletePlatformModuleResources: stale tracker references exist).
func TestModuleOperatorFinderPlatformModuleReferenceMustBeTheController(t *testing.T) {
	f, c := newFakeAPI(t)
	serveLive36Kinds(f)
	serveInstalledOperatorOwningKueue(f)
	w := newLive37ModuleOperatorWorld()
	o := liveOperator("trustyai")
	w.dropDeployment(o.Deployment)
	w.deployments = append(w.deployments, platformModuleDeployment(o.Deployment, o.ServiceAccount, o.Module, false))
	w.serve(f)
	op, why, err := components.NewModuleOperatorFinder(c, nil).Find("trustyai", "default-trustyai")
	if err != nil || op != nil || !strings.Contains(why, "no Deployment owned by the Platform runs as it") {
		t.Fatalf("op %+v, why %q, err %v", op, why, err)
	}
}

// The Diagnostics restart of a module operator (the cause the Components
// page and the DataScienceCluster check name) finds the PlatformModule-owned
// operator.
func TestDSCCheck_RestartFindsPlatformModuleOwnedOperator(t *testing.T) {
	w := newDSCWorld(t, liveMissingPrereqs()[:2])
	newLive37ModuleOperatorWorld().serve(w.f)
	w.installedCSV(time.Hour)
	w.f.json("GET", jobSetOperandPath, 200, `{"metadata":{"name":"cluster"}}`)
	w.trainerCR([]dcond{{"type": "Ready", "status": "False", "reason": "Error", "message": msgTrainerJobSet, "lastTransitionTime": ago(time.Hour)}}, 3, 3)
	out := diagnostics.CheckDataScienceCluster(w.c)
	b, ok := problemsByID(out)["module-operator-backoff-trainer"]
	if !ok || !b.AutoFixable || b.AutoFixAction != "restart-module-operator:trainer" ||
		strings.Join(b.AffectedObjects, ",") != "Deployment redhat-ods-applications/trainer-operator-controller-manager" {
		t.Fatalf("problems = %v, backoff = %+v", ids(out), b)
	}
	assertWrites(t, w.f)
}

// The DataScienceCluster's hard reset deletes the DSC: an operator its
// PlatformModule owns is not collected with it (the Platform owns the
// PlatformModule), so it is waited for as on 3.6, not refused as unknown.
func TestHardResetOperatorsPlatformModuleOwned(t *testing.T) {
	f, c := newFakeAPI(t)
	serveLive36Kinds(f)
	serveInstalledOperatorOwningKueue(f)
	newLive37ModuleOperatorWorld().serve(f)
	for _, o := range live36Operators {
		f.obj(componentsV1+o.Plural, map[string]any{"items": []any{}})
	}
	f.obj(componentsV1+"kueues", map[string]any{"items": []any{}})
	f.obj(componentsV1+"newmodules", map[string]any{"items": []any{}})
	o := liveOperator("ray")
	f.obj(componentsV1+o.Plural, map[string]any{"items": []any{map[string]any{"metadata": map[string]any{"name": "default-ray", "ownerReferences": []any{map[string]any{"apiVersion": "datasciencecluster.opendatahub.io/v2", "kind": "DataScienceCluster", "name": "default-dsc", "uid": "dsc-uid", "controller": true}}}}}})
	f.obj("/apis/apps/v1/namespaces/"+liveAppsNS+"/deployments/"+o.Deployment, map[string]any{"metadata": map[string]any{"name": o.Deployment, "uid": "ray-op-uid"}})
	ops, refusal, err := dsc.HardResetOperators(c, "dsc-uid")
	if err != nil || refusal != "" || len(ops) != 1 || ops[0].Name != o.Deployment || ops[0].UID != "ray-op-uid" {
		t.Fatalf("ops=%+v refusal=%q err=%v", ops, refusal, err)
	}
}

// servePlatformModulesAPI serves API discovery of config.opendatahub.io as
// on RHOAI 3.7 (live, 3.7.0-ea.1: oc api-resources lists platformmodules,
// cluster-scoped, kind PlatformModule, at v1alpha2 next to platforms), or
// with platforms only (served false: RHOAI 3.6).
func servePlatformModulesAPI(f *fakeAPI, served bool) {
	f.json("GET", "/apis/config.opendatahub.io", 200,
		`{"kind":"APIGroup","name":"config.opendatahub.io","versions":[{"groupVersion":"config.opendatahub.io/v1alpha2","version":"v1alpha2"}],"preferredVersion":{"groupVersion":"config.opendatahub.io/v1alpha2","version":"v1alpha2"}}`)
	res := []any{map[string]any{"name": "platforms", "kind": "Platform", "namespaced": false}}
	if served {
		res = append(res, map[string]any{"name": "platformmodules", "kind": "PlatformModule", "namespaced": false})
	}
	f.obj("/apis/config.opendatahub.io/v1alpha2", map[string]any{"resources": res})
}

// Whether the cluster deploys its module operators through PlatformModules
// comes from API discovery, not from other Deployments: on a 3.7 cluster
// where only the dashboard module is Managed (or mid-upgrade), no other
// Deployment has a PlatformModule controller, and the detached dashboard
// operator is still on a PlatformModule cluster.
func TestModuleOperatorFinderPlatformModuleClusterFromDiscovery(t *testing.T) {
	for _, served := range []bool{false, true} {
		t.Run(map[bool]string{false: "3.6", true: "3.7"}[served], func(t *testing.T) {
			f, c := newFakeAPI(t)
			serveLive36Kinds(f)
			serveInstalledOperatorOwningKueue(f)
			w := newLive36ModuleOperatorWorld()
			o := liveOperator("dashboard")
			w.dropDeployment(o.Deployment)
			d := platformDeployment(o.Deployment, o.ServiceAccount, "", "", "")
			d["metadata"].(map[string]any)["annotations"] = map[string]any{components.ManagedAnnotation: "false"}
			w.deployments = append(w.deployments, d)
			w.serve(f)
			servePlatformModulesAPI(f, served)
			op, why, err := components.NewModuleOperatorFinder(c, nil).Find("dashboard", "default-dashboard")
			if err != nil || op == nil || !op.Detached || op.PlatformModuleCluster != served {
				t.Fatalf("op %+v, why %q, err %v", op, why, err)
			}
		})
	}
}

// A discovery read that fails does not fail Find (the operations that do
// not depend on it go on): the operator carries the error, and only the
// decisions that need the answer refuse. A Deployment with a PlatformModule
// controller answers it anyway.
func TestModuleOperatorFinderPlatformModuleDiscoveryFails(t *testing.T) {
	for _, sibling := range []bool{false, true} {
		t.Run(map[bool]string{false: "no other sign", true: "a PlatformModule-owned sibling"}[sibling], func(t *testing.T) {
			f, c := newFakeAPI(t)
			serveLive36Kinds(f)
			serveInstalledOperatorOwningKueue(f)
			w := newLive36ModuleOperatorWorld()
			if sibling {
				o := liveOperator("workbenches")
				w.dropDeployment(o.Deployment)
				w.deployments = append(w.deployments, platformModuleDeployment(o.Deployment, o.ServiceAccount, o.Module, true))
			}
			w.serve(f)
			f.status("GET", "/apis/config.opendatahub.io", 503, "ServiceUnavailable")
			op, why, err := components.NewModuleOperatorFinder(c, nil).Find("dashboard", "default-dashboard")
			if err != nil || op == nil || op.Owner != "Platform default" {
				t.Fatalf("op %+v, why %q, err %v", op, why, err)
			}
			if sibling != op.PlatformModuleCluster || sibling != (op.PlatformModuleClusterErr == nil) {
				t.Fatalf("flag %v, err %v", op.PlatformModuleCluster, op.PlatformModuleClusterErr)
			}
			if !sibling && !strings.Contains(op.PlatformModuleClusterErr.Error(), "config.opendatahub.io") {
				t.Fatalf("err %v", op.PlatformModuleClusterErr)
			}
		})
	}
}

// PlatformModulesServed answers from discovery, and says it cannot tell
// (an error) when a document it found does not read as one.
func TestPlatformModulesServed(t *testing.T) {
	group := func(versions ...string) string {
		var vs []any
		for _, v := range versions {
			vs = append(vs, map[string]any{"groupVersion": "config.opendatahub.io/" + v, "version": v})
		}
		b, _ := json.Marshal(map[string]any{"kind": "APIGroup", "name": "config.opendatahub.io", "versions": vs, "preferredVersion": map[string]any{"version": versions[0]}})
		return string(b)
	}
	resources := func(names ...string) string {
		var rs []any
		for _, n := range names {
			rs = append(rs, map[string]any{"name": n})
		}
		b, _ := json.Marshal(map[string]any{"kind": "APIResourceList", "resources": rs})
		return string(b)
	}
	for _, tc := range []struct {
		name    string
		routes  map[string]string // path -> body ("" = 404)
		served  bool
		wantErr string
	}{
		{"served", map[string]string{"": group("v1alpha2"), "/v1alpha2": resources("platforms", "platformmodules")}, true, ""},
		{"group not served", map[string]string{}, false, ""},
		{"group without platformmodules", map[string]string{"": group("v1alpha2"), "/v1alpha2": resources("platforms")}, false, ""},
		{"in an older version only", map[string]string{"": group("v1alpha2", "v1alpha1"), "/v1alpha2": resources("platforms"), "/v1alpha1": resources("platforms", "platformmodules")}, true, ""},
		{"a listed version not served", map[string]string{"": group("v1alpha2", "v1alpha1"), "/v1alpha1": resources("platforms")}, false, ""},
		{"group body not JSON", map[string]string{"": "<html>proxy</html>"}, false, "config.opendatahub.io"},
		{"group lists no version", map[string]string{"": `{"kind":"APIGroup","name":"config.opendatahub.io","versions":[]}`}, false, "no version"},
		{"version body not JSON", map[string]string{"": group("v1alpha2"), "/v1alpha2": "<html>proxy</html>"}, false, "config.opendatahub.io/v1alpha2"},
		{"version body without resources", map[string]string{"": group("v1alpha2"), "/v1alpha2": `{"kind":"APIResourceList"}`}, false, "no resources"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFakeAPI(t)
			for suffix, body := range tc.routes {
				f.json("GET", "/apis/config.opendatahub.io"+suffix, 200, body)
			}
			served, err := rhoai.PlatformModulesServed(c)
			switch {
			case tc.wantErr == "" && (err != nil || served != tc.served):
				t.Fatalf("served=%v err=%v", served, err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr) || served):
				t.Fatalf("served=%v err=%v, want an error with %q", served, err, tc.wantErr)
			}
		})
	}
}

// The hard reset with a detached operator when discovery fails: whether
// its PlatformModule would delete it is unknown, so it refuses; an operator
// its Platform owns does not need the answer.
func TestHardResetOperatorsWhenPlatformModuleDiscoveryFails(t *testing.T) {
	for _, detached := range []bool{false, true} {
		t.Run(map[bool]string{false: "owned", true: "detached"}[detached], func(t *testing.T) {
			f, c := newFakeAPI(t)
			serveLive36Kinds(f)
			serveInstalledOperatorOwningKueue(f)
			w := newLive36ModuleOperatorWorld()
			o := liveOperator("ray")
			if detached {
				w.dropDeployment(o.Deployment)
				d := platformDeployment(o.Deployment, o.ServiceAccount, "", "", "")
				d["metadata"].(map[string]any)["annotations"] = map[string]any{components.ManagedAnnotation: "false"}
				w.deployments = append(w.deployments, d)
			}
			w.serve(f)
			f.status("GET", "/apis/config.opendatahub.io", 503, "ServiceUnavailable")
			for _, m := range live36Operators {
				f.obj(componentsV1+m.Plural, map[string]any{"items": []any{}})
			}
			f.obj(componentsV1+"kueues", map[string]any{"items": []any{}})
			f.obj(componentsV1+"newmodules", map[string]any{"items": []any{}})
			f.obj(componentsV1+o.Plural, map[string]any{"items": []any{map[string]any{"metadata": map[string]any{"name": "default-ray", "ownerReferences": []any{map[string]any{"apiVersion": "datasciencecluster.opendatahub.io/v2", "kind": "DataScienceCluster", "name": "default-dsc", "uid": "dsc-uid", "controller": true}}}}}})
			f.obj("/apis/apps/v1/namespaces/"+liveAppsNS+"/deployments/"+o.Deployment, map[string]any{"metadata": map[string]any{"name": o.Deployment, "uid": "ray-op-uid"}})
			ops, refusal, err := dsc.HardResetOperators(c, "dsc-uid")
			if !detached {
				if err != nil || refusal != "" || len(ops) != 1 {
					t.Fatalf("ops=%+v refusal=%q err=%v", ops, refusal, err)
				}
				return
			}
			if err != nil || len(ops) != 0 || !strings.Contains(refusal, "Ray default-ray: its operator "+liveAppsNS+"/"+o.Deployment+" has no owner, and the tool cannot tell whether") {
				t.Fatalf("ops=%+v refusal=%q err=%v", ops, refusal, err)
			}
		})
	}
}

// The owner is the controller reference first (metav1.GetControllerOf): a
// stale Platform reference listed before the PlatformModule's controller
// reference does not name the owner.
func TestModuleOperatorFinderPrefersTheControllerReference(t *testing.T) {
	f, c := newFakeAPI(t)
	serveLive36Kinds(f)
	serveInstalledOperatorOwningKueue(f)
	w := newLive37ModuleOperatorWorld()
	o := liveOperator("ray")
	w.dropDeployment(o.Deployment)
	d := platformModuleDeployment(o.Deployment, o.ServiceAccount, o.Module, true)
	meta := d["metadata"].(map[string]any)
	meta["ownerReferences"] = append([]any{map[string]any{"apiVersion": "config.opendatahub.io/v1alpha1", "kind": "Platform", "name": "default", "uid": "p1"}}, meta["ownerReferences"].([]any)...)
	w.deployments = append(w.deployments, d)
	w.serve(f)
	op, why, err := components.NewModuleOperatorFinder(c, nil).Find("ray", "default-ray")
	if err != nil || op == nil || op.Owner != "PlatformModule ray" {
		t.Fatalf("op %+v, why %q, err %v", op, why, err)
	}
}

// On a PlatformModule cluster an opted-out (or otherwise unowned) module
// operator is never deleted by its PlatformModule when its module goes
// (rhods-operator rhoai-3.7 platformmodules deletePlatformModuleResources
// keeps objects with opendatahub.io/managed: "false" and skips objects it
// is not the controller of), so the hard reset would delete the DSC and
// then wait until it timed out: it refuses before any change and says how
// to remove the opt-out. Where the Platform deploys the operators (3.6),
// disabling the module still deletes it, and the reset waits for it.
func TestHardResetOperatorsDetachedOperator(t *testing.T) {
	for _, pmCluster := range []bool{false, true} {
		t.Run(map[bool]string{false: "3.6", true: "3.7"}[pmCluster], func(t *testing.T) {
			f, c := newFakeAPI(t)
			serveLive36Kinds(f)
			serveInstalledOperatorOwningKueue(f)
			w := newLive36ModuleOperatorWorld()
			if pmCluster {
				w = newLive37ModuleOperatorWorld()
			}
			o := liveOperator("ray")
			w.dropDeployment(o.Deployment)
			d := platformDeployment(o.Deployment, o.ServiceAccount, "", "", "")
			d["metadata"].(map[string]any)["annotations"] = map[string]any{components.ManagedAnnotation: "false"}
			w.deployments = append(w.deployments, d)
			w.serve(f)
			servePlatformModulesAPI(f, pmCluster)
			for _, m := range live36Operators {
				f.obj(componentsV1+m.Plural, map[string]any{"items": []any{}})
			}
			f.obj(componentsV1+"kueues", map[string]any{"items": []any{}})
			f.obj(componentsV1+"newmodules", map[string]any{"items": []any{}})
			f.obj(componentsV1+o.Plural, map[string]any{"items": []any{map[string]any{"metadata": map[string]any{"name": "default-ray", "ownerReferences": []any{map[string]any{"apiVersion": "datasciencecluster.opendatahub.io/v2", "kind": "DataScienceCluster", "name": "default-dsc", "uid": "dsc-uid", "controller": true}}}}}})
			f.obj("/apis/apps/v1/namespaces/"+liveAppsNS+"/deployments/"+o.Deployment, map[string]any{"metadata": map[string]any{"name": o.Deployment, "uid": "ray-op-uid"}})
			ops, refusal, err := dsc.HardResetOperators(c, "dsc-uid")
			if !pmCluster {
				if err != nil || refusal != "" || len(ops) != 1 || ops[0].Name != o.Deployment {
					t.Fatalf("ops=%+v refusal=%q err=%v", ops, refusal, err)
				}
				return
			}
			for _, want := range []string{
				"Ray default-ray: its operator " + liveAppsNS + "/" + o.Deployment + " has no owner",
				"opendatahub.io/managed",
				"oc annotate deploy/" + o.Deployment + " -n " + liveAppsNS + " opendatahub.io/managed-",
				"oc annotate platformmodules.config.opendatahub.io ray rhoai-nightly-updater/reconcile-requested=",
			} {
				if !strings.Contains(refusal, want) {
					t.Fatalf("refusal lacks %q: %q (ops=%+v err=%v)", want, refusal, ops, err)
				}
			}
			if err != nil || len(ops) != 0 {
				t.Fatalf("ops=%+v err=%v", ops, err)
			}
			assertWrites(t, f)
		})
	}
}

// On RHOAI 3.7 the dashboard's operator during a Dashboard Dev session is
// detached too, but the hard reset ends that session first (Revert asks
// PlatformModule dashboard to take it back), so the check before the
// revert does not refuse it: it is marked, and the reset refuses only when
// it is still detached after the revert.
func TestHardResetOperatorsDashboardDevSessionOnPlatformModuleCluster(t *testing.T) {
	for _, session := range []bool{false, true} {
		t.Run(map[bool]string{false: "manual opt-out", true: "session"}[session], func(t *testing.T) {
			f, c := newFakeAPI(t)
			serveLive36Kinds(f)
			serveInstalledOperatorOwningKueue(f)
			w := newLive37ModuleOperatorWorld()
			o := liveOperator("dashboard")
			w.dropDeployment(o.Deployment)
			ann := map[string]any{components.ManagedAnnotation: "false"}
			if session {
				ann[dashdev.SessionAnnotation] = `{"operatorUID":"dashboard-op-uid","owner":{"apiVersion":"config.opendatahub.io/v1alpha2","kind":"PlatformModule","name":"dashboard","uid":"pm-uid"}}`
			}
			d := platformDeployment(o.Deployment, o.ServiceAccount, "", "", "")
			d["metadata"].(map[string]any)["annotations"] = ann
			w.deployments = append(w.deployments, d)
			w.serve(f)
			servePlatformModulesAPI(f, true)
			for _, m := range live36Operators {
				f.obj(componentsV1+m.Plural, map[string]any{"items": []any{}})
			}
			f.obj(componentsV1+"kueues", map[string]any{"items": []any{}})
			f.obj(componentsV1+"newmodules", map[string]any{"items": []any{}})
			f.obj(componentsV1+o.Plural, map[string]any{"items": []any{map[string]any{"metadata": map[string]any{"name": "default-dashboard", "ownerReferences": []any{map[string]any{"apiVersion": "datasciencecluster.opendatahub.io/v2", "kind": "DataScienceCluster", "name": "default-dsc", "uid": "dsc-uid", "controller": true}}}}}})
			f.obj("/apis/apps/v1/namespaces/"+liveAppsNS+"/deployments/"+o.Deployment, map[string]any{"metadata": map[string]any{"name": o.Deployment, "uid": "dashboard-op-uid", "annotations": ann}})
			ops, refusal, err := dsc.HardResetOperators(c, "dsc-uid")
			if !session {
				if err != nil || len(ops) != 0 || !strings.Contains(refusal, "has no owner") {
					t.Fatalf("ops=%+v refusal=%q err=%v", ops, refusal, err)
				}
				return
			}
			if err != nil || refusal != "" || len(ops) != 1 || !ops[0].DashboardDevSession {
				t.Fatalf("ops=%+v refusal=%q err=%v", ops, refusal, err)
			}
			if left := dsc.DashboardDevSessionLeft(ops); !strings.Contains(left, "has no owner") {
				t.Fatalf("left=%q", left)
			}
			assertWrites(t, f)
		})
	}
}
