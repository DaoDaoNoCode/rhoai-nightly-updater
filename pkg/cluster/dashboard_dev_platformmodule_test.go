package cluster

import (
	"context"
	"net/http"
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
			if err != nil || r == nil || !r.Success || r.ErrorCode != "" {
				t.Fatalf("%s: err=%v result=%+v", op, err, r)
			}
		})
	}
}

// RHOAI 3.6 (no platformmodules served): the override names no
// PlatformModule, and Deploy is not refused for it.
func TestDashboardDevOverrideNamesNoPlatformModuleOn36(t *testing.T) {
	_, c := newDashboardDevFixture(t)
	var state types.DashboardState
	populateDashboardDevState(c, &state)
	if state.Override == nil || state.Override.PlatformModule != "" || state.Override.DeployBlockedReason != "" {
		t.Fatalf("override=%+v", state.Override)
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

// The PlatformModule reconciles on more than its own changes (the module's
// CR, among other watches), so it may take the operator back as soon as
// the opt-out is gone. Revert then waits for the release under it, as it
// does for the Platform, instead of naming commands nobody needs: here the
// operator is not Ready yet when it is owned again.
func TestDashboardRevertWaitsWhenThePlatformModuleTakesTheOperatorBack(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	f.toPlatformModuleCluster()
	f.platformModuleAdopts = true
	f.lag = true // owned first, then the release, then Ready, one read after another
	result, err := RevertDashboardImage(c)
	if err != nil || !result.Success || !f.owned() || len(f.changedEnv()) != 0 || !dashdev.DeploymentReady(f.operator) {
		t.Fatalf("revert=%+v err=%v env=%v", result, err, f.changedEnv())
	}
	if strings.Contains(result.Message, "oc annotate") || len(f.platformPatches) != 0 || len(f.platformModulePatches) != 0 {
		t.Fatalf("revert=%+v platform patches=%v", result, f.platformPatches)
	}
	if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; ok {
		t.Fatal("session retained after the release was seen")
	}
}

// What waiting cannot change stops that wait with its cause (here the
// operator Deployment is paused), not with the commands for the
// PlatformModule; the session stays.
func TestDashboardRevertUnderThePlatformModuleStopsOnAPausedOperator(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	f.toPlatformModuleCluster()
	f.platformModuleAdopts = true
	f.operator.Spec.Paused = true
	f.noRollout = true // its pods keep the dev build
	f.operator.Status.UpdatedReplicas = 0
	result, err := RevertDashboardImage(c)
	want := "Deployment " + fixtureOperatorName + " is paused (spec.paused)"
	if err != nil || result.Success || result.ErrorCode != "not_ready" || !strings.Contains(result.Message, want) || strings.Contains(result.Message, "oc annotate platformmodules") {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; !ok {
		t.Fatal("the session went although the release was not seen")
	}
	if len(f.platformPatches) != 0 || len(f.platformModulePatches) != 0 {
		t.Fatalf("platform patches=%v platformmodule patches=%v", f.platformPatches, f.platformModulePatches)
	}
}

// A discovery read of config.opendatahub.io that fails (503) on a 3.6
// cluster does not block what does not depend on it: no session is active,
// and the RHOAI operations run. Deploy, which needs to know, refuses with
// the reason.
func TestDashboardDevDiscoveryFailureBlocksOnlyWhatDependsOnIt(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.failGet = map[string]int{"/apis/config.opendatahub.io": http.StatusServiceUnavailable}
	if active, _, err := dashdev.ActiveOperator(c); err != nil || active {
		t.Fatalf("active=%v err=%v", active, err)
	}
	if note, err := dashdev.RevertForOperationNote(c); err != nil || note != "" {
		t.Fatalf("note=%q err=%v", note, err)
	}
	mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
	result, err := dashdev.DeployBuild(c, "pr", 1, "")
	if err != nil || result.Success || result.ErrorCode != "prerequisites" || !strings.Contains(result.Message, "Cannot tell whether this RHOAI version deploys") ||
		!strings.Contains(result.Message, "No changes were made") {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes=%v", f.writes)
	}
	var state types.DashboardState
	populateDashboardDevState(c, &state)
	if state.OperatorError != "" || state.Override == nil || !strings.Contains(state.Override.DeployBlockedReason, "Cannot tell whether") {
		t.Fatalf("state error=%q override=%+v", state.OperatorError, state.Override)
	}
	// An operator its Platform controls needs no answer: a corrupt session
	// annotation is reverted as before.
	f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = "{"
	if result, err := RevertDashboardImage(c); err != nil || !result.Success {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	// An opted-out operator does: which owner to ask depends on it, so
	// Revert refuses before any change.
	f.writes = nil
	f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
	f.operator.Metadata.OwnerReferences = nil
	result, err = RevertDashboardImage(c)
	if err != nil || result.Success || !strings.Contains(result.Message, "Cannot tell whether this RHOAI version deploys") {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if len(f.writes) != 0 || len(f.platformPatches) != 0 || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "false" {
		t.Fatalf("writes=%v platform patches=%v", f.writes, f.platformPatches)
	}
}

// The same 503 in front of Update (the Dashboard Dev guard reads the
// operator through the finder): Update runs.
func TestUpdateRunsWhenPlatformModuleDiscoveryFails(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.dashboardOp = `{"metadata":{"ownerReferences":[{"apiVersion":"config.opendatahub.io/v1alpha2","kind":"Platform","name":"default","uid":"p1","controller":true}],"uid":"u1"},"spec":{"replicas":1},"status":{"replicas":1,"readyReplicas":1,"availableReplicas":1,"updatedReplicas":1}}`
	f.onSubscribe = olmInstalls("rhods-operator.3.6.0")
	f.intercept = func(_ *fakeOLM, w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/apis/config.opendatahub.io" {
			return false
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"kind":"Status","status":"Failure","reason":"ServiceUnavailable","code":503}`))
		return true
	}
	r, err := operator.UpdateStream(f.client(context.Background()), testNightlyImage, func(UpdateStepEvent) {})
	if err != nil || r == nil || !r.Success || r.ErrorCode != "" {
		t.Fatalf("err=%v result=%+v", err, r)
	}
}

// When the PlatformModule has taken the operator back but the release does
// not arrive in time (the bound passes; no cause waiting cannot change),
// Revert names the commands that ask the PlatformModule to reconcile, so
// an admin can nudge it instead of retrying for the same answer.
func TestDashboardRevertUnderThePlatformModuleTimesOutWithTheCommands(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	f.toPlatformModuleCluster()
	f.platformModuleAdopts = true
	f.noRollout = true // the operator never becomes Ready on the release
	result, err := RevertDashboardImage(c)
	if err != nil || result.Success || result.ErrorCode != "not_ready" || !strings.Contains(result.Message, "did not happen within") ||
		!strings.Contains(result.Message, "oc annotate platformmodules.config.opendatahub.io dashboard rhoai-nightly-updater/reconcile-requested=") {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if len(f.platformPatches) != 0 || len(f.platformModulePatches) != 0 {
		t.Fatalf("platform patches=%v platformmodule patches=%v", f.platformPatches, f.platformModulePatches)
	}
}

// On RHOAI 3.7 the override's warnings name the PlatformModule and what
// Revert does there, not Platform management.
func TestDashboardDevWarningsOnPlatformModuleCluster(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.toPlatformModuleCluster()
	f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
	f.operator.Metadata.OwnerReferences = nil
	var state types.DashboardState
	populateDashboardDevState(c, &state)
	if state.Override == nil || len(state.Override.Warnings) != 1 {
		t.Fatalf("override=%+v", state.Override)
	}
	w := state.Override.Warnings[0]
	if !strings.Contains(w, "PlatformModule dashboard") || !strings.Contains(w, "asks PlatformModule dashboard to reconcile once") || strings.Contains(w, "Platform management") {
		t.Fatalf("warning=%q", w)
	}
}
