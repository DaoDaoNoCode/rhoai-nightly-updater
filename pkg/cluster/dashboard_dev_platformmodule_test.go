package cluster

import (
	"context"
	"encoding/json"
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

// Deploy refuses before any change on a PlatformModule cluster, whatever
// owns the operator, and the page says why: the tool cannot ask a
// PlatformModule to restore the operator (that would be a new write). The
// cluster is known by API discovery, so a Platform-owned operator during an
// upgrade to 3.7 is refused too. Where the operator is already opted out,
// the reason says that Revert to default removes the opt-out and names the
// commands.
func TestDashboardDevDeployRefusesOnPlatformModuleCluster(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*dashboardDevFixture)
		// session: a Dashboard Dev session started before RHOAI moved to
		// 3.7 (outside the tool).
		session bool
		active  bool
		want    []string
	}{
		{"owned by its PlatformModule", func(f *dashboardDevFixture) {}, false, false, []string{"Update, Install a different build and Re-deploy still run"}},
		{"still owned by the Platform", func(f *dashboardDevFixture) {
			pm := f.platform["metadata"].(map[string]any)
			raw, _ := json.Marshal([]any{map[string]any{"apiVersion": f.platform["apiVersion"], "kind": "Platform", "name": pm["name"], "uid": pm["uid"], "controller": true}})
			f.operator.Metadata.OwnerReferences = nil
			json.Unmarshal(raw, &f.operator.Metadata.OwnerReferences)
		}, false, false, nil},
		{"opted out", func(f *dashboardDevFixture) {
			f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
			f.operator.Metadata.OwnerReferences = nil
		}, false, true, []string{"Revert to default removes the opt-out", "oc annotate platformmodules.config.opendatahub.io"}},
		{"no owner", func(f *dashboardDevFixture) { f.operator.Metadata.OwnerReferences = nil }, false, true, []string{"Revert to default removes the opt-out", "oc annotate platformmodules.config.opendatahub.io"}},
		{"a session from before", func(f *dashboardDevFixture) {}, true, true, []string{"Revert to default ends it"}},
		{"scaled to 0", func(f *dashboardDevFixture) {
			zero := 0
			f.operator.Spec.Replicas = &zero
		}, false, true, []string{"Revert to default scales it back up"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			if tc.session {
				mockDashboardRegistry(t, nil)
				if result, err := DeployDashboardMain(c); err != nil || !result.Success {
					t.Fatalf("deploy=%+v err=%v", result, err)
				}
				f.writes = nil
				dashdev.TargetCache.Purge() // the deploy's discovery was of the 3.6 cluster
			}
			f.toPlatformModuleCluster()
			tc.setup(f)
			mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
			result, err := dashdev.DeployBuild(c, "pr", 1, "")
			if err != nil || result.Success || result.ErrorCode != "prerequisites" ||
				!strings.Contains(result.Message, "Dashboard Dev Deploy isn't supported yet on this RHOAI version") ||
				!strings.Contains(result.Message, "PlatformModule dashboard") || !strings.Contains(result.Message, "No changes were made") {
				t.Fatalf("deploy=%+v err=%v", result, err)
			}
			for _, w := range tc.want {
				if !strings.Contains(result.Message, w) {
					t.Fatalf("deploy message lacks %q: %s", w, result.Message)
				}
			}
			if len(f.writes) != 0 || len(f.platformPatches) != 0 {
				t.Fatalf("writes=%v platform patches=%v", f.writes, f.platformPatches)
			}
			var state types.DashboardState
			populateDashboardDevState(c, &state)
			if state.Override == nil || state.Override.Active != tc.active || state.Override.PlatformModule != "dashboard" ||
				!strings.Contains(state.Override.DeployBlockedReason, "isn't supported yet") {
				t.Fatalf("override=%+v", state.Override)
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

// Only the dashboard module is Managed, or the other modules are still
// Platform-owned mid-upgrade: no other Deployment shows a PlatformModule
// controller, but API discovery serves platformmodules. Revert of a
// detached operator takes the PlatformModule path: it removes the opt-out
// and names the commands for PlatformModule dashboard, and never patches
// the Platform (which no longer applies the operator, so waiting for it
// would only time out).
func TestDashboardRevertOnPlatformModuleClusterWithoutPlatformModuleSiblings(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.toPlatformModuleCluster()
	f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
	f.operator.Metadata.OwnerReferences = nil
	result, err := RevertDashboardImage(c)
	if err != nil || result.Success || result.ErrorCode != "prerequisites" ||
		!strings.Contains(result.Message, "oc annotate platformmodules.config.opendatahub.io dashboard rhoai-nightly-updater/reconcile-requested=") {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if len(f.platformPatches) != 0 || len(f.platformModulePatches) != 0 || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" {
		t.Fatalf("platform patches=%v platformmodule patches=%v annotations=%v", f.platformPatches, f.platformModulePatches, f.operator.Metadata.Annotations)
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
	if !strings.Contains(w, "PlatformModule dashboard") || !strings.Contains(w, "oc annotate platformmodules.config.opendatahub.io") || strings.Contains(w, "Platform management") {
		t.Fatalf("warning=%q", w)
	}
}
