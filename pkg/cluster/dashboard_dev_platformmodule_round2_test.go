package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Review round on Dashboard Dev on RHOAI 3.7 (PlatformModules): the
// fail-closed branches of Deploy and Revert.

// pmDeployFixture is a 3.7 fixture where the PlatformModule drops its
// owner reference when asked.
func pmDeployFixture(t *testing.T) (*dashboardDevFixture, *Client) {
	t.Helper()
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.toPlatformModule()
	f.detachOnRequest = true
	return f, c
}

// Deploy refuses before any change when PlatformModule dashboard cannot
// be confirmed: missing, recreated, being deleted, unreadable, not
// readable for this user, or a name that cannot be one.
func TestDashboardDevDeployPlatformModulePreflight(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*dashboardDevFixture)
		want  []string
		not   string
	}{
		{"missing", func(f *dashboardDevFixture) {
			f.failGet = map[string]int{fixturePlatformModulePath: http.StatusNotFound}
		}, []string{"PlatformModule dashboard does not exist"}, ""},
		{"recreated", func(f *dashboardDevFixture) { f.platformModuleUID = "other-uid" }, []string{"was replaced"}, ""},
		{"being deleted", func(f *dashboardDevFixture) { f.platformModuleDeleting = true }, []string{"PlatformModule dashboard is being deleted"}, ""},
		{"read error", func(f *dashboardDevFixture) {
			f.failGet = map[string]int{fixturePlatformModulePath: http.StatusInternalServerError}
		}, []string{"Cannot read PlatformModule dashboard"}, ""},
		{"forbidden read", func(f *dashboardDevFixture) {
			f.failGet = map[string]int{fixturePlatformModulePath: http.StatusForbidden}
		}, []string{"may not read or patch PlatformModules"}, "Retry"},
		{"forbidden request (dry run)", func(f *dashboardDevFixture) { f.failPlatformModuleDryRun = http.StatusForbidden }, []string{"may not read or patch PlatformModules"}, "Retry"},
		{"invalid name", func(f *dashboardDevFixture) { f.operator.Metadata.OwnerReferences[0].Name = "dash/board" }, []string{"is not a valid PlatformModule name"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := pmDeployFixture(t)
			tc.setup(f)
			result, err := DeployDashboardMain(c)
			if err != nil || result.Success || !strings.Contains(result.Message, "No changes were made") || (tc.not != "" && strings.Contains(result.Message, tc.not)) {
				t.Fatalf("deploy=%+v err=%v", result, err)
			}
			for _, w := range tc.want {
				if !strings.Contains(result.Message, w) {
					t.Fatalf("message lacks %q: %s", w, result.Message)
				}
			}
			if len(f.writes) != 0 || len(f.envPatches) != 0 || len(f.platformModulePatches) != 0 {
				t.Fatalf("writes=%v env=%v pm=%v", f.writes, f.envPatches, f.platformModulePatches)
			}
		})
	}
}

// An ambiguous failure of the request (500: it may have been applied):
// Deploy removes it again (best effort) and changes no image.
func TestDashboardDevDeployRemovesAnAmbiguousPlatformModuleRequest(t *testing.T) {
	f, c := pmDeployFixture(t)
	f.platformModulePatchStatus = []int{http.StatusInternalServerError}
	result, err := DeployDashboardMain(c)
	if err != nil || result.Success || !strings.Contains(result.Message, "removed the request annotation from PlatformModule dashboard") || !strings.Contains(result.Message, "No images were changed") {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	if len(f.platformModulePatches) != 2 || len(f.envPatches) != 0 {
		t.Fatalf("pm=%v env=%v", f.platformModulePatches, f.envPatches)
	}
}

// The request cannot be removed after the detach: the deploy goes on and
// says so, with the command; also when setting the images then fails.
func TestDashboardDevDeployNamesALeftoverPlatformModuleRequest(t *testing.T) {
	for _, envFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "deployed", true: "images failed"}[envFails], func(t *testing.T) {
			f, c := pmDeployFixture(t)
			f.platformModulePatchStatus = []int{0, http.StatusInternalServerError}
			if envFails {
				f.failEnvPatch = http.StatusForbidden
			}
			result, err := DeployDashboardMain(c)
			if err != nil || result.Success == envFails || !strings.Contains(result.Message, "The request annotation stays on PlatformModule dashboard") ||
				!strings.Contains(result.Message, "oc annotate platformmodules.config.opendatahub.io dashboard rhoai-nightly-updater/reconcile-requested-") {
				t.Fatalf("deploy=%+v err=%v", result, err)
			}
		})
	}
}

// A deploy during a session (operator already detached) removes a request
// an earlier deploy left behind; a removal of nothing changes nothing.
func TestDashboardDevRedeployRemovesALeftoverPlatformModuleRequest(t *testing.T) {
	f, c := pmDeployFixture(t)
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	f.platformModuleAnnotations[dashdev.ReconcileRequestedAnnotation] = "2026-12-15T10:00:00Z"
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	if _, left := f.platformModuleAnnotations[dashdev.ReconcileRequestedAnnotation]; left {
		t.Fatal("the leftover request stays")
	}
}

// pmRevertFixture has a 3.7 session to revert.
func pmRevertFixture(t *testing.T) (*dashboardDevFixture, *Client) {
	t.Helper()
	f, c := pmDeployFixture(t)
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	f.platformModulePatches, f.writes = nil, nil
	return f, c
}

// A PlatformModule being deleted, or one this user may not read: Revert
// refuses before it removes the opt-out.
func TestDashboardRevertPlatformModulePreflight(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*dashboardDevFixture)
		want  []string
	}{
		{"being deleted", func(f *dashboardDevFixture) { f.platformModuleDeleting = true }, []string{"PlatformModule dashboard is being deleted"}},
		{"forbidden read", func(f *dashboardDevFixture) {
			f.failGet = map[string]int{fixturePlatformModulePath: http.StatusForbidden}
		},
			[]string{"may not read or patch PlatformModules", "oc annotate platformmodules.config.opendatahub.io dashboard rhoai-nightly-updater/reconcile-requested="}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := pmRevertFixture(t)
			tc.setup(f)
			result, err := RevertDashboardImage(c)
			if err != nil || result.Success || strings.Contains(result.Message, "Retry") {
				t.Fatalf("revert=%+v err=%v", result, err)
			}
			for _, w := range tc.want {
				if !strings.Contains(result.Message, w) {
					t.Fatalf("message lacks %q: %s", w, result.Message)
				}
			}
			if len(f.writes) != 0 || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "false" {
				t.Fatalf("writes=%v", f.writes)
			}
		})
	}
}

// The request fails: an ambiguous failure is removed again (best effort);
// a 403 says the user may not patch PlatformModules and names the commands.
func TestDashboardRevertPlatformModuleRequestFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		patches int
		want    string
	}{
		{"ambiguous", http.StatusInternalServerError, 2, "removed the request annotation from PlatformModule dashboard"},
		{"forbidden", http.StatusForbidden, 1, "may not read or patch PlatformModules"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := pmRevertFixture(t)
			f.platformModulePatchStatus = []int{tc.status}
			result, err := RevertDashboardImage(c)
			if err != nil || result.Success || !strings.Contains(result.Message, tc.want) ||
				!strings.Contains(result.Message, "oc annotate platformmodules.config.opendatahub.io dashboard rhoai-nightly-updater/reconcile-requested=") {
				t.Fatalf("revert=%+v err=%v", result, err)
			}
			if len(f.platformModulePatches) != tc.patches {
				t.Fatalf("pm patches=%v", f.platformModulePatches)
			}
		})
	}
}

// After an RHOAI update the session may record a PlatformModule version
// that is no longer served: Deploy again and Revert read and ask it at the
// version discovery serves.
func TestDashboardDevUsesTheServedPlatformModuleVersion(t *testing.T) {
	f, c := pmRevertFixture(t)
	raw := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]
	f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = strings.Replace(raw, fixturePlatformModuleAPIVersion, "config.opendatahub.io/v1alpha1", 1)
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("deploy=%+v err=%v", result, err)
	}
	if result, err := RevertDashboardImage(c); err != nil || !result.Success || !f.owned() {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	for _, p := range f.patchPaths {
		if strings.Contains(p, "v1alpha1") {
			t.Fatalf("patched an unserved version: %v", f.patchPaths)
		}
	}
}

// On 3.7 the override names the PlatformModule, not a Platform.
func TestDashboardDevOverrideOnPlatformModuleClusterNamesNoPlatform(t *testing.T) {
	_, c := pmRevertFixture(t)
	var state types.DashboardState
	populateDashboardDevState(c, &state)
	if state.Override == nil || state.Override.Platform != "" || state.Override.PlatformModule != "dashboard" {
		t.Fatalf("override=%+v", state.Override)
	}
}

// The hard reset ends the session first; its operator list is read before
// and after (dsc.SetHardResetOperatorsForTest). The reset goes on when the
// re-read shows the operator owned again, and refuses, the DSC untouched,
// when the operator is still marked (the revert said nothing).
func TestHardResetEndsAPlatformModuleSessionFirst(t *testing.T) {
	marked := []dsc.HardResetOperator{{Module: "dashboard", Namespace: "redhat-ods-applications", Name: "dashboard-operator", UID: "u", DashboardDevSession: true}}
	for _, ended := range []bool{true, false} {
		t.Run(map[bool]string{true: "ended", false: "still detached"}[ended], func(t *testing.T) {
			f, c := managerWorld(t, nil)
			operatorRemovesDSCAfter(f, 3)
			reverted := false
			t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) (string, error) {
				reverted = true
				if ended {
					return "dashboard-operator is managed by PlatformModule dashboard again.", nil
				}
				return "", nil
			}))
			t.Cleanup(dsc.SetHardResetOperatorsForTest(func(*kube.Client, string) ([]dsc.HardResetOperator, string, error) {
				if reverted {
					return nil, "", nil
				}
				return marked, "", nil
			}))
			res, _ := runHardReset(t, c, nil)
			if ended {
				if !res.Success {
					t.Fatalf("result=%+v", res)
				}
				return
			}
			if res.Success || !strings.Contains(res.Message, "has no owner after the Dashboard Dev revert") {
				t.Fatalf("result=%+v", res)
			}
			for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
				if !d.dryRun() {
					t.Fatal("deleted the DataScienceCluster")
				}
			}
		})
	}
}
