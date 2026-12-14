package cluster

import (
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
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
