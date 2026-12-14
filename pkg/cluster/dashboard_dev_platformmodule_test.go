package cluster

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// RHOAI 3.7 (opendatahub-operator PR 4362, "add PlatformModule tracker,
// split module ownership"): the Platform owns one PlatformModule per module,
// and the PlatformModule deploys and owns the module's operator. Live
// (3.7 nightly, 2026-12-14): Deployment dashboard-operator owned by
// PlatformModule dashboard (config.opendatahub.io/v1alpha2, controller).

// Without a session nothing is overridden, and the RHOAI operations do not
// fail on the check: Update, Install a different build and Re-deploy run.
func TestDashboardDevPlatformModuleOwnedOperatorIsNotAnOverride(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	active, op, err := dashdev.ActiveOperator(c)
	if err != nil || active || op != fixtureAppsNS+"/"+fixtureOperatorName {
		t.Fatalf("active=%v operator=%q err=%v", active, op, err)
	}
	if note, err := dashdev.RevertForOperationNote(c); err != nil || note != "" {
		t.Fatalf("note=%q err=%v", note, err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes=%v", f.writes)
	}
}

func TestOperationsRunWithPlatformModuleOwnedDashboardOperator(t *testing.T) {
	for _, op := range []string{"update", "reinstall", "refresh"} {
		t.Run(op, func(t *testing.T) {
			f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
			f.dashboardOp = `{"metadata":{"ownerReferences":[{"apiVersion":"config.opendatahub.io/v1alpha2","kind":"PlatformModule","name":"dashboard","uid":"pm1","controller":true,"blockOwnerDeletion":true}],"uid":"u1"},"spec":{"replicas":1},"status":{"replicas":1,"readyReplicas":1,"availableReplicas":1,"updatedReplicas":1}}`
			f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
			c := f.client(context.Background())
			var r *types.OperationResponse
			var err error
			switch op {
			case "update":
				r, err = operator.UpdateStream(c, testNightlyImage, func(UpdateStepEvent) {})
			case "reinstall":
				r, err = Reinstall(c, "nightly", testNightlyImage, "")
			case "refresh":
				r, err = RefreshOperator(c)
			}
			if err != nil || r == nil || !r.Success || strings.Contains(r.Message, "Dashboard Dev") {
				t.Fatalf("%s: result=%s", op, fmt.Sprint(r, err))
			}
		})
	}
}

// Deploy refuses before any change, and the page says why: the tool cannot
// ask a PlatformModule to restore the operator (that would be a new write).
func TestDashboardDevDeployRefusesOnPlatformModuleOwnedOperator(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
	result, err := dashdev.DeployBuild(c, "pr", 1, "")
	if err != nil || result.Success || result.ErrorCode != "prerequisites" ||
		!strings.Contains(result.Message, "PlatformModule dashboard") || !strings.Contains(result.Message, "does not support") ||
		!strings.Contains(result.Message, "No changes were made") {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes=%v", f.writes)
	}
	var state types.DashboardState
	populateDashboardDevState(c, &state)
	if state.Override == nil || state.Override.Active || !state.Managed || !strings.Contains(state.Override.DeployBlockedReason, "PlatformModule dashboard") {
		t.Fatalf("state=%+v override=%+v", state, state.Override)
	}
}

// A session started before RHOAI moved to 3.7 (outside the tool): Revert
// removes the opt-out, asks neither the Platform (on 3.7 it does not apply
// the operator) nor the PlatformModule (no permission), and names the
// commands. Once the PlatformModule has restored the operator, Revert sees
// the release and ends the session.
func TestDashboardRevertOnPlatformModuleClusterNamesTheCommands(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	f.toPlatformModule()
	result, err := RevertDashboardImage(c)
	if err != nil || result.Success ||
		!strings.Contains(result.Message, "oc annotate platformmodules.config.opendatahub.io dashboard rhoai-nightly-updater/reconcile-requested=") ||
		!strings.Contains(result.Message, "oc annotate platformmodules.config.opendatahub.io dashboard rhoai-nightly-updater/reconcile-requested-") {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if _, ok := f.operator.Metadata.Annotations[dashdev.ManagedAnnotation]; ok {
		t.Fatal("the opt-out stays, so the PlatformModule would skip the operator")
	}
	if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; !ok {
		t.Fatal("the session went before the release was seen")
	}
	if len(f.platformPatches) != 0 || len(f.platformModulePatches) != 0 {
		t.Fatalf("platform patches=%v platformmodule patches=%v", f.platformPatches, f.platformModulePatches)
	}
	if active, err := dashdev.Active(c); err != nil || !active {
		t.Fatalf("active=%v err=%v", active, err)
	}
	// The admin runs the commands: PlatformModule dashboard reconciles.
	f.restore()
	result, err = RevertDashboardImage(c)
	if err != nil || !result.Success || !f.owned() || len(f.changedEnv()) != 0 {
		t.Fatalf("revert=%+v err=%v env=%v", result, err, f.changedEnv())
	}
	if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; ok {
		t.Fatal("session retained after the release was seen")
	}
	if len(f.platformPatches) != 0 || len(f.platformModulePatches) != 0 {
		t.Fatalf("platform patches=%v platformmodule patches=%v", f.platformPatches, f.platformModulePatches)
	}
	if active, err := dashdev.Active(c); err != nil || active {
		t.Fatalf("active=%v err=%v", active, err)
	}
}

// An opt-out set by hand on 3.7, after the PlatformModule dropped its owner
// reference: the same commands, and nothing patched but the opt-out.
func TestDashboardRevertOfAManualOptOutOnPlatformModuleCluster(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
	f.operator.Metadata.OwnerReferences = nil
	result, err := RevertDashboardImage(c)
	if err != nil || result.Success || !strings.Contains(result.Message, "oc annotate platformmodules.config.opendatahub.io dashboard") {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if len(f.platformPatches) != 0 || len(f.platformModulePatches) != 0 || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" {
		t.Fatalf("platform patches=%v platformmodule patches=%v annotations=%v", f.platformPatches, f.platformModulePatches, f.operator.Metadata.Annotations)
	}
}

// A corrupt session annotation on an operator its PlatformModule owns with
// the release: Revert sees the release under that owner and removes the
// annotation, without asking any Platform.
func TestDashboardRevertCorruptSessionOnPlatformModuleOwnedOperator(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = "{"
	if active, err := dashdev.Active(c); err != nil || !active {
		t.Fatalf("active=%v err=%v", active, err)
	}
	result, err := RevertDashboardImage(c)
	if err != nil || !result.Success {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; ok || len(f.platformPatches) != 0 || len(f.platformModulePatches) != 0 {
		t.Fatalf("annotations=%v platform patches=%v", f.operator.Metadata.Annotations, f.platformPatches)
	}
}
