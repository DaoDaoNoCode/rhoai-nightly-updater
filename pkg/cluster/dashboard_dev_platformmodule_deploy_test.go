package cluster

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Dashboard Dev on RHOAI 3.7, where PlatformModule dashboard deploys and
// owns the operator: Deploy and Revert ask it to reconcile once, as they
// ask the Platform on 3.6 (rhods-operator rhoai-3.7 platformmodule_controller.go;
// odh-platform-utilities framework/v0.6.0 deploy and dynamicownership).

const fixturePlatformModulePath = "/apis/config.opendatahub.io/v1alpha2/platformmodules/dashboard"

// checkPlatformModuleRequests: the PlatformModule patches are pairs of a
// metadata-only reconcile request bound to its UID, then its removal, and
// no request is left on it.
func checkPlatformModuleRequests(t *testing.T, f *dashboardDevFixture, pairs int) {
	t.Helper()
	sets := 0
	for _, patch := range f.platformModulePatches {
		if patch["metadata"].(map[string]any)["annotations"].(map[string]any)[dashdev.ReconcileRequestedAnnotation] != nil {
			sets++
		}
	}
	if sets != pairs || len(f.platformModulePatches) < 2*pairs {
		t.Fatalf("platformmodule patches = %v", f.platformModulePatches)
	}
	for i, patch := range f.platformModulePatches[:2*pairs] {
		metadata, _ := patch["metadata"].(map[string]any)
		if len(patch) != 1 || metadata["uid"] != fixturePlatformModuleUID || len(metadata) != 2 {
			t.Fatalf("patch %d is not a metadata-only patch bound to the UID: %v", i, patch)
		}
		v, ok := metadata["annotations"].(map[string]any)[dashdev.ReconcileRequestedAnnotation]
		if set := i%2 == 0; !ok || (set && v == nil) || (!set && v != nil) {
			t.Fatalf("patch %d: request = %v (set %v)", i, v, ok)
		}
	}
	if _, left := f.platformModuleAnnotations[dashdev.ReconcileRequestedAnnotation]; left {
		t.Fatal("the request annotation stays on the PlatformModule")
	}
	if n := countPaths(f.patchPaths, fixturePlatformModulePath); n != len(f.platformModulePatches) {
		t.Fatalf("platformmodule patch paths = %v", f.patchPaths)
	}
	if len(f.platformPatches) != 0 {
		t.Fatalf("platform patches = %v", f.platformPatches)
	}
}

func countPaths(paths []string, want string) int {
	n := 0
	for _, p := range paths {
		if p == want {
			n++
		}
	}
	return n
}

// Deploy opts the operator out, asks the PlatformModule to reconcile (here
// it drops its owner reference only then), removes the request and sets
// the images; Revert removes the opt-out, reads the PlatformModule (the
// operator has no owner then), asks it to reconcile, sees the release and
// removes the request and the session.
func TestDashboardDevDeployAndRevertOnPlatformModuleCluster(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	f.detachOnRequest = true
	result, err := DeployDashboardMain(c)
	if err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	if f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "false" || len(f.operator.Metadata.OwnerReferences) != 0 {
		t.Fatalf("operator not opted out: %+v", f.operator.Metadata)
	}
	if changed := f.changedEnv(); len(changed) != 3 {
		t.Fatalf("env changes = %v", changed)
	}
	raw := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]
	if !strings.Contains(raw, `"owner":{"apiVersion":"`+fixturePlatformModuleAPIVersion+`","kind":"PlatformModule","name":"dashboard","uid":"`+fixturePlatformModuleUID+`"}`) {
		t.Fatalf("session does not record the PlatformModule: %s", raw)
	}
	if !strings.Contains(result.Message, "opted out of management by PlatformModule dashboard") || strings.Contains(result.Message, "Platform management") {
		t.Fatalf("message = %q", result.Message)
	}
	checkPlatformModuleRequests(t, f, 1)
	var state types.DashboardState
	populateDashboardDevState(c, &state)
	if state.Override == nil || !state.Override.Active || state.Override.DeployBlockedReason != "" || state.Override.PlatformModule != "dashboard" {
		t.Fatalf("override=%+v", state.Override)
	}
	f.reads = nil
	result, err = RevertDashboardImage(c)
	if err != nil || !result.Success || !f.owned() || len(f.changedEnv()) != 0 || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" {
		t.Fatalf("revert=%+v err=%v env=%v", result, err, f.changedEnv())
	}
	if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; ok {
		t.Fatal("session retained after the release was seen")
	}
	if !slices.Contains(f.reads, fixturePlatformModulePath) || !strings.Contains(result.Message, "managed by PlatformModule dashboard again") {
		t.Fatalf("reads=%v message=%q", f.reads, result.Message)
	}
	checkPlatformModuleRequests(t, f, 2)
	if active, err := dashdev.Active(c); err != nil || active {
		t.Fatalf("active=%v err=%v", active, err)
	}
}

// Deploy again during a session (another build): the operator is already
// detached, so the PlatformModule is not asked again.
func TestDashboardDevRedeployOnPlatformModuleClusterAsksOnce(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	f.detachOnRequest = true
	for range 2 {
		if result, err := DeployDashboardMain(c); err != nil || !result.Success {
			t.Fatalf("deploy=%+v err=%v", result, err)
		}
	}
	// One request and its removal, then the second deploy's removal of a
	// possible leftover (a no-op here).
	checkPlatformModuleRequests(t, f, 1)
}

// The PlatformModule does not drop its owner reference in time: Deploy
// changes no image, removes its request (best effort) and says to revert.
func TestDashboardDevDeployOnPlatformModuleClusterRemovesTheRequestWhenNotDetached(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	f.detachOnRequest = true
	f.noDetach = true
	result, err := DeployDashboardMain(c)
	if err != nil || result.Success || !strings.Contains(result.Message, "PlatformModule dashboard dropping its owner reference") ||
		!strings.Contains(result.Message, "No images were changed") || !strings.Contains(result.Message, "the request annotation from PlatformModule dashboard") {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	if len(f.changedEnv()) != 0 {
		t.Fatalf("env changes = %v", f.changedEnv())
	}
	checkPlatformModuleRequests(t, f, 1)
}

// A refused request (403): Deploy stops after the opt-out, changes no
// image and says to revert.
func TestDashboardDevDeployOnPlatformModuleClusterStopsWhenTheRequestIsRefused(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	f.detachOnRequest = true
	f.failPlatformModulePatch = http.StatusForbidden
	result, err := DeployDashboardMain(c)
	if err != nil || result.Success || !strings.Contains(result.Message, "could not ask PlatformModule dashboard to reconcile") ||
		!strings.Contains(result.Message, "No images were changed. Click Revert to default") {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	if len(f.changedEnv()) != 0 || len(f.platformModulePatches) != 1 || len(f.envPatches) != 0 {
		t.Fatalf("env=%v platformmodule patches=%v", f.changedEnv(), f.platformModulePatches)
	}
}

// What still refuses Deploy on RHOAI 3.7, before any change, and the page
// says why.
func TestDashboardDevDeployRefusalsOnPlatformModuleCluster(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*dashboardDevFixture)
		// session: a Dashboard Dev session started before RHOAI moved to
		// 3.7 (outside the tool).
		session bool
		active  bool
		want    string
	}{
		{"still owned by the Platform", func(f *dashboardDevFixture) {
			pm := f.platform["metadata"].(map[string]any)
			raw, _ := json.Marshal([]any{map[string]any{"apiVersion": f.platform["apiVersion"], "kind": "Platform", "name": pm["name"], "uid": pm["uid"], "controller": true}})
			f.operator.Metadata.OwnerReferences = nil
			json.Unmarshal(raw, &f.operator.Metadata.OwnerReferences)
		}, false, false, "but this RHOAI version deploys it through PlatformModule dashboard"},
		{"opted out", func(f *dashboardDevFixture) {
			f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
			f.operator.Metadata.OwnerReferences = nil
		}, false, true, "Click Revert to default to return it to PlatformModule dashboard"},
		{"no owner", func(f *dashboardDevFixture) { f.operator.Metadata.OwnerReferences = nil }, false, true, "Click Revert to default to return it to PlatformModule dashboard"},
		{"a session from before", func(f *dashboardDevFixture) {}, true, true, "Click Revert to default, then deploy again"},
		{"scaled to 0", func(f *dashboardDevFixture) {
			zero := 0
			f.operator.Spec.Replicas = &zero
		}, false, true, "Click Revert to default to scale it back up"},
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
			if err != nil || result.Success || result.ErrorCode != "prerequisites" || !strings.Contains(result.Message, tc.want) || !strings.Contains(result.Message, "No changes were made") {
				t.Fatalf("deploy=%+v err=%v", result, err)
			}
			if len(f.writes) != 0 || len(f.platformPatches) != 0 || len(f.platformModulePatches) != 0 {
				t.Fatalf("writes=%v platform patches=%v", f.writes, f.platformModulePatches)
			}
			var state types.DashboardState
			populateDashboardDevState(c, &state)
			if state.Override == nil || state.Override.Active != tc.active || state.Override.PlatformModule != "dashboard" || !strings.Contains(state.Override.DeployBlockedReason, tc.want) {
				t.Fatalf("override=%+v", state.Override)
			}
		})
	}
}

// A session started before RHOAI moved to 3.7, or an opt-out set by hand
// after the PlatformModule dropped its owner reference (with or without
// other PlatformModule-owned operators): Revert removes the opt-out, asks
// PlatformModule dashboard (never the Platform, which no longer applies
// the operator) to reconcile, sees the release and removes the request.
func TestDashboardRevertOnPlatformModuleClusterAsksThePlatformModule(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *dashboardDevFixture, *Client)
	}{
		{"a session from 3.6", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			mockDashboardRegistry(t, nil)
			if result, err := DeployDashboardMain(c); err != nil || !result.Success {
				t.Fatalf("deploy=%+v err=%v", result, err)
			}
			f.toPlatformModule()
		}},
		{"a manual opt-out", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			f.toPlatformModule()
			f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
			f.operator.Metadata.OwnerReferences = nil
		}},
		{"no PlatformModule siblings", func(t *testing.T, f *dashboardDevFixture, c *Client) {
			f.toPlatformModuleCluster()
			f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
			f.operator.Metadata.OwnerReferences = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			tc.setup(t, f, c)
			result, err := RevertDashboardImage(c)
			if err != nil || !result.Success || !f.owned() || len(f.changedEnv()) != 0 || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" {
				t.Fatalf("revert=%+v err=%v env=%v", result, err, f.changedEnv())
			}
			if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; ok {
				t.Fatal("session retained after the release was seen")
			}
			checkPlatformModuleRequests(t, f, 1)
		})
	}
}

// The request is refused (403, a user who may not patch PlatformModules):
// Revert has removed the opt-out, changes nothing else, keeps the session
// and names the commands.
func TestDashboardRevertWhenThePlatformModuleRequestIsRefused(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	f.toPlatformModule()
	f.failPlatformModulePatch = http.StatusForbidden
	envBefore := f.changedEnv()
	result, err := RevertDashboardImage(c)
	if err != nil || result.Success || !strings.Contains(result.Message, "could not ask PlatformModule dashboard to reconcile") ||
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
	if len(f.platformModulePatches) != 1 || len(f.platformPatches) != 0 || len(f.changedEnv()) != len(envBefore) || f.owned() {
		t.Fatalf("platformmodule patches=%v platform patches=%v env=%v", f.platformModulePatches, f.platformPatches, f.changedEnv())
	}
}

// The operator has no owner and PlatformModule dashboard does not exist
// (404): Revert refuses before it removes the opt-out.
func TestDashboardRevertRefusesWhenThePlatformModuleIsMissing(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
	f.operator.Metadata.OwnerReferences = nil
	f.failGet = map[string]int{fixturePlatformModulePath: http.StatusNotFound}
	result, err := RevertDashboardImage(c)
	if err != nil || result.Success || result.ErrorCode != "prerequisites" || !strings.Contains(result.Message, "PlatformModule dashboard does not exist") ||
		!strings.Contains(result.Message, "Nothing was changed") {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if len(f.writes) != 0 || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "false" {
		t.Fatalf("writes=%v annotations=%v", f.writes, f.operator.Metadata.Annotations)
	}
}

// The release is not seen in time after the request: Revert removes the
// request (best effort), keeps the session and says so.
func TestDashboardRevertRemovesThePlatformModuleRequestWhenTheRestoreTimesOut(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	f.noRestore = true
	result, err := RevertDashboardImage(c)
	if err != nil || result.Success || result.ErrorCode != "not_ready" || !strings.Contains(result.Message, "did not happen within") ||
		!strings.Contains(result.Message, "the request annotation from PlatformModule dashboard") {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; !ok {
		t.Fatal("the session went before the release was seen")
	}
	checkPlatformModuleRequests(t, f, 2)
}

// An RHOAI operation (Update, Install a different build, Re-deploy, the
// hard reset) during a 3.7 session ends it through the same Revert first.
func TestRevertForOperationEndsAPlatformModuleSession(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	f.detachOnRequest = true
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	note, err := dashdev.RevertForOperationNote(c)
	if err != nil || !strings.Contains(note, "managed by PlatformModule dashboard again") || !f.owned() || len(f.changedEnv()) != 0 {
		t.Fatalf("note=%q err=%v env=%v", note, err, f.changedEnv())
	}
	checkPlatformModuleRequests(t, f, 2)
}
