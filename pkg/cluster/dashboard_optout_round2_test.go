package cluster

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// assertRelease fails unless the operator runs the release image and env,
// is owned by the Platform and Ready, and every workload it renders runs the
// release image.
func assertRelease(t *testing.T, f *dashboardDevFixture) {
	t.Helper()
	if !f.owned() || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" || len(f.changedEnv()) != 0 || f.operator.Spec.Template.Spec.Containers[0].Image != fixtureOperatorImage {
		t.Fatalf("operator not restored: owned=%v env=%v image=%s", f.owned(), f.changedEnv(), f.operator.Spec.Template.Spec.Containers[0].Image)
	}
	if !dashdev.DeploymentReady(f.operator) {
		t.Fatalf("operator not ready: %+v", f.operator.Status)
	}
	for name, env := range f.renders {
		if got := fixtureImage(f, name); got != f.releaseEnv[env] {
			t.Fatalf("%s runs %s, want the release %s", name, got, f.releaseEnv[env])
		}
		if !dashdev.DeploymentReady(f.workloads[name]) {
			t.Fatalf("%s is not ready: %+v", name, f.workloads[name].Status)
		}
	}
}

// Revert waits for every part of the restore, in whatever order a lagging
// Platform and operator show them.
func TestDashboardRevertWaitsForEachRestoreStep(t *testing.T) {
	for _, tc := range []struct {
		name              string
		order             []string
		statusAfterRender bool
	}{
		{"owner-last", []string{"env", "image", "owner"}, false},
		{"image-last", []string{"owner", "env", "image"}, false},
		{"env-last", []string{"owner", "image", "env"}, false},
		{"operator-status-after-its-workloads", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			mockDashboardTags(t, append(allFixtureTags("odh-pr-5"), "odh-dashboard-operator:odh-pr-5")...)
			mustDeployOperator(t, c, "pr", 5, dashdev.OperatorBuildMatch)
			f.lag, f.restoreOrder, f.statusAfterRender = true, tc.order, tc.statusAfterRender
			if result, err := RevertDashboardImage(c); err != nil || !result.Success {
				t.Fatalf("revert: %+v %v", result, err)
			}
			assertRelease(t, f)
		})
	}
}

// With a cluster that answers late (the Platform's owner reference, the
// operator's status and each workload one read after another), Deploy and
// Revert keep polling until every step is visible, and only then report.
func TestDashboardDevPollsUntilALaggingClusterIsThere(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.lag = true
	mockDashboardTags(t, append(allFixtureTags("odh-pr-5"), "odh-dashboard-operator:odh-pr-5")...)
	result, err := dashdev.DeployBuildOperator(c, "pr", 5, "", dashdev.OperatorBuildMatch)
	if err != nil || !result.Success {
		t.Fatalf("deploy: %+v %v", result, err)
	}
	if f.owned() || !dashdev.DeploymentReady(f.operator) || !strings.Contains(f.operator.Spec.Template.Spec.Containers[0].Image, "odh-dashboard-operator:odh-pr-5@") {
		t.Fatalf("deploy reported before the operator was detached, set and ready: %+v", f.operator)
	}
	for name, env := range f.renders {
		if env == "RELATED_IMAGE_ODH_KUBE_RBAC_PROXY_IMAGE" {
			continue
		}
		if got := fixtureImage(f, name); !strings.Contains(got, ":odh-pr-5@") || !dashdev.DeploymentReady(f.workloads[name]) {
			t.Fatalf("deploy reported before %s rolled out: %s", name, got)
		}
	}
	result, err = RevertDashboardImage(c)
	if err != nil || !result.Success {
		t.Fatalf("revert: %+v %v", result, err)
	}
	assertRelease(t, f)
	if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; ok {
		t.Fatal("session removed before the release was there")
	}
}

// Live repro (recipe-e2e3): a cluster paused by 5bf2296a, reverted by this
// version, reported the release while the module UIs still ran the dev
// images. The scale-up is now observed like any revert.
func TestDashboardRevertObservesTheOldPauseToTheEnd(t *testing.T) {
	for _, forOperation := range []bool{false, true} {
		t.Run(map[bool]string{false: "revert", true: "before-an-rhoai-operation"}[forOperation], func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			f.lag = true
			zero := 0
			f.operator.Spec.Replicas = &zero
			f.operator.Status.Replicas, f.operator.Status.ReadyReplicas, f.operator.Status.UpdatedReplicas = 0, 0, 0
			f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = `{"operatorUID":"operator-uid","replicas":2,"mode":"main"}`
			for name := range f.renders {
				d := f.workloads[name]
				d.Spec.Template.Spec.Containers[0].Image = "quay.io/opendatahub/dev-" + name + ":main@sha256:" + strings.Repeat("d", 64)
				f.workloads[name] = d
			}
			if forOperation {
				if err := dashdev.RevertForOperation(c); err != nil {
					t.Fatal(err)
				}
			} else if result, err := RevertDashboardImage(c); err != nil || !result.Success {
				t.Fatalf("revert: %+v %v", result, err)
			}
			assertRelease(t, f)
			if *f.operator.Spec.Replicas != 2 || len(f.platformPatches) != 0 {
				t.Fatalf("replicas=%d platform patches=%v", *f.operator.Spec.Replicas, f.platformPatches)
			}
		})
	}
}

// Back to the installed operator after a failed patch: the session saved the
// wanted image first, so a retry sets it and the readiness check compares it.
func TestDashboardRetryBackToTheInstalledOperator(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	mockDashboardTags(t, append(allFixtureTags("odh-pr-5"), "odh-dashboard-operator:odh-pr-5")...)
	mustDeployOperator(t, c, "pr", 5, dashdev.OperatorBuildMatch)
	f.failEnvPatch = http.StatusForbidden
	if result, err := dashdev.DeployBuildOperator(c, "pr", 5, "", dashdev.OperatorBuildInstalled); err != nil || result.Success || result.ErrorCode != "partial_failure" {
		t.Fatalf("first: %+v %v", result, err)
	}
	if _, err := dashdev.WaitDeploymentsReady(c); err == nil || !strings.Contains(err.Error(), "operator image") {
		t.Fatalf("the wait does not see the operator image: %v", err)
	}
	f.failEnvPatch = 0
	mustDeployOperator(t, c, "pr", 5, dashdev.OperatorBuildInstalled)
	if got := f.operator.Spec.Template.Spec.Containers[0].Image; got != fixtureOperatorImage {
		t.Fatalf("operator image = %s after the retry", got)
	}
}

// A corrupt session annotation does not stop Revert: workload discovery
// never parses it.
func TestDashboardRevertWithACorruptSession(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
	mustDeploy(t, c, "pr", 5, "")
	f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = "{not json"
	if result, err := RevertDashboardImage(c); err != nil || !result.Success {
		t.Fatalf("revert: %+v %v", result, err)
	}
	assertRelease(t, f)
}

// A container the session set that disappears is reported, not skipped.
func TestDashboardDeployReportsADisappearedWorkload(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.onEnvPatch = func(f *dashboardDevFixture) { delete(f.workloads, "notebooks-ui") }
	mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
	result, err := dashdev.DeployBuild(c, "pr", 5, "")
	if err != nil || result.Success || result.ErrorCode != "not_ready" || !strings.Contains(result.Message, "notebooks-ui/notebooks-ui (not found)") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

// Revert patches the live Platform at the served version, even when the
// recorded owner names another version (an RHOAI update since).
func TestDashboardRevertPatchesTheLivePlatform(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
	mustDeploy(t, c, "pr", 5, "")
	f.platform["apiVersion"] = "config.opendatahub.io/v1alpha3"
	f.discovery["/apis/config.opendatahub.io"] = `{"kind":"APIGroup","name":"config.opendatahub.io","versions":[{"groupVersion":"config.opendatahub.io/v1alpha3","version":"v1alpha3"}],"preferredVersion":{"groupVersion":"config.opendatahub.io/v1alpha3","version":"v1alpha3"}}`
	rhoai.APIVersionsCache.Purge() // discovery after the update
	if result, err := RevertDashboardImage(c); err != nil || !result.Success {
		t.Fatalf("revert: %+v %v", result, err)
	}
	if !strings.HasSuffix(f.patchPaths[len(f.patchPaths)-2], "/config.opendatahub.io/v1alpha3/platforms/"+fixturePlatformName) {
		t.Fatalf("patch paths = %v", f.patchPaths)
	}
	t.Run("a-recreated-platform-is-the-live-one", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
		mustDeploy(t, c, "pr", 5, "")
		f.platform["metadata"].(map[string]any)["uid"] = "new-platform-uid"
		if result, err := RevertDashboardImage(c); err != nil || !result.Success {
			t.Fatalf("revert: %+v %v", result, err)
		}
		if got := f.platformPatches[0]["metadata"].(map[string]any)["uid"]; got != "new-platform-uid" {
			t.Fatalf("patched with uid %v", got)
		}
	})
}

// opendatahub.io/managed left on a Dashboard workload by the old PR flow
// makes the operator skip it; Deploy removes it first, as Revert does.
func TestDashboardDeployClearsLeftoverWorkloadOptOuts(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	d := f.workloads["notebooks-ui"]
	d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
	f.workloads["notebooks-ui"] = d
	mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
	mustDeploy(t, c, "pr", 5, "")
	if _, ok := f.workloads["notebooks-ui"].Metadata.Annotations[dashdev.ManagedAnnotation]; ok || !strings.Contains(fixtureImage(f, "notebooks-ui"), ":odh-pr-5@") {
		t.Fatalf("notebooks-ui = %+v", f.workloads["notebooks-ui"])
	}
	t.Run("refused-when-it-cannot", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		d := f.workloads["notebooks-ui"]
		d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
		f.workloads["notebooks-ui"] = d
		f.failWorkload = "notebooks-ui"
		mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
		result, err := dashdev.DeployBuild(c, "pr", 5, "")
		if err != nil || result.Success || !strings.Contains(result.Message, "Revert to default first") || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
}

// A restore that is not seen in time leaves no request on the Platform.
func TestDashboardFailedRestoreRemovesTheRequest(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
	mustDeploy(t, c, "pr", 5, "")
	f.noRestore = true
	result, err := RevertDashboardImage(c)
	if err != nil || result.Success || !strings.Contains(result.Message, "removed the request annotation") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if _, left := f.platform["metadata"].(map[string]any)["annotations"].(map[string]any)[dashdev.ReconcileRequestedAnnotation]; left {
		t.Fatal("the request annotation stays on the Platform")
	}
}

// The redeploy guard fails closed when the release cannot be read, and the
// last action says how the deploy ended.
func TestDashboardStaleGuardFailsClosedAndLastActionCompletes(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
	mustDeploy(t, c, "pr", 5, "")
	override, _ := DashboardOverrideSummary(c)
	if override.LastAction == nil || override.LastAction.Detail != "Deployed PR #5 (RHOAI build)" {
		t.Fatalf("last action = %+v", override.LastAction)
	}
	f.release = ""
	writes := len(f.writes)
	if result, err := dashdev.DeployBuild(c, "pr", 5, ""); err != nil || result.Success || !strings.Contains(result.Message, "Cannot tell whether RHOAI was updated") || len(f.writes) != writes {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

// The hard reset ends a Dashboard Dev session before it deletes anything,
// as Update and Refresh do, and stops when it cannot.
func TestHardResetEndsADashboardDevSessionFirst(t *testing.T) {
	f, c := managerWorld(t, nil)
	operatorRemovesDSCAfter(f, 3)
	deletesAtRevert := -1
	t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) error {
		deletesAtRevert = 0
		for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
			if !d.dryRun() {
				deletesAtRevert++
			}
		}
		return nil
	}))
	if res, _ := runHardReset(t, c, nil); !res.Success || deletesAtRevert != 0 {
		t.Fatalf("result=%+v deletes before the revert=%d", res, deletesAtRevert)
	}
	t.Run("refused-when-it-cannot", func(t *testing.T) {
		f, c := managerWorld(t, nil)
		t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) error { return context.DeadlineExceeded }))
		res, _ := runHardReset(t, c, nil)
		if res.Success || res.ErrorCode != "dashboard_dev_active" {
			t.Fatalf("result=%+v", res)
		}
		for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
			if !d.dryRun() {
				t.Fatal("deleted the DataScienceCluster")
			}
		}
	})
}

// An opt-out outside the tool on a Deployment the Platform applied and no
// longer owns: removing it alone is not enough, the fix says to annotate
// the Platform once.
func TestManagedConfig_ExternalOptOutWithoutOwnerNamesThePlatformStep(t *testing.T) {
	f, c := newFakeAPI(t)
	serveDSCI(f, "redhat-ods-applications")
	f.json("GET", dscV2List, http.StatusOK, `{"items":[{"metadata":{"name":"default-dsc"}}]}`)
	f.json("GET", dscV2List+"/default-dsc", http.StatusOK, `{"status":{"release":{"name":"OpenShift AI Self-Managed","version":"3.6.0"}}}`)
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-applications/deployments", http.StatusOK, `{"items":[
		{"metadata":{"name":"some-operator","uid":"u","annotations":{"opendatahub.io/managed":"false","platform.opendatahub.io/version":"3.6.0"}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}}]}`)
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-operator/deployments", http.StatusOK, `{"items":[]}`)
	resp := diagnostics.CheckManagedConfig(c)
	if len(resp.Problems) != 1 || !strings.Contains(resp.Problems[0].TechnicalCmd, "reconcile-requested") || !strings.Contains(resp.Problems[0].Fix, "annotate the Platform once") {
		t.Fatalf("problems = %+v", resp.Problems)
	}
}
