package cluster

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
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
	assertReleaseSpecs(t, f, true)
}

// assertReleaseSpecs is assertRelease; ready false checks the specs only
// (what a revert before an RHOAI operation waits for).
func assertReleaseSpecs(t *testing.T, f *dashboardDevFixture, ready bool) {
	t.Helper()
	if !f.owned() || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" || len(f.changedEnv()) != 0 || f.operator.Spec.Template.Spec.Containers[0].Image != fixtureOperatorImage {
		t.Fatalf("operator not restored: owned=%v env=%v image=%s", f.owned(), f.changedEnv(), f.operator.Spec.Template.Spec.Containers[0].Image)
	}
	if ready && !dashdev.DeploymentReady(f.operator) {
		t.Fatalf("operator not ready: %+v", f.operator.Status)
	}
	for name, env := range f.renders {
		if got := fixtureImage(f, name); got != f.releaseEnv[env] {
			t.Fatalf("%s runs %s, want the release %s", name, got, f.releaseEnv[env])
		}
		if ready && !dashdev.DeploymentReady(f.workloads[name]) {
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
			// Before an RHOAI operation only the specs are waited for.
			assertReleaseSpecs(t, f, !forOperation)
			if *f.operator.Spec.Replicas != 2 || len(f.platformPatches) != 0 {
				t.Fatalf("replicas=%d platform patches=%v", *f.operator.Spec.Replicas, f.platformPatches)
			}
		})
	}
}

// The pause of earlier versions (up to 5.0.0-alpha.3) ends only once the
// release is seen: its session stays through the scale-up, so a Revert
// after a failed check, or after the updater restarted between the
// scale-up and the check, checks again instead of reporting success.
func TestDashboardRevertOfTheOldPauseKeepsTheSessionUntilTheRelease(t *testing.T) {
	const pause = `{"operatorUID":"operator-uid","replicas":2,"mode":"main"}`
	setup := func(t *testing.T) (*dashboardDevFixture, *Client, func()) {
		f, c := newDashboardDevFixture(t)
		zero := 0
		f.operator.Spec.Replicas = &zero
		f.operator.Status.Replicas, f.operator.Status.ReadyReplicas, f.operator.Status.UpdatedReplicas = 0, 0, 0
		f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = pause
		for name := range f.renders {
			d := f.workloads[name]
			d.Spec.Template.Spec.Containers[0].Image = "quay.io/opendatahub/dev-" + name + ":main@sha256:" + strings.Repeat("d", 64)
			f.workloads[name] = d
		}
		// The resumed operator is Ready but has not put the release
		// images back yet; resume is it doing so.
		renders := f.renders
		f.renders = map[string]string{}
		return f, c, func() {
			f.renders = renders
			f.render()
		}
	}
	revertWaits := func(t *testing.T, f *dashboardDevFixture, c *Client) {
		t.Helper()
		for attempt := 1; attempt <= 2; attempt++ {
			result, err := RevertDashboardImage(c)
			if err != nil || result.Success || result.ErrorCode != "not_ready" || !strings.Contains(result.Message, "Revert to default again waits once more") {
				t.Fatalf("revert %d: %+v %v", attempt, result, err)
			}
			if *f.operator.Spec.Replicas != 2 || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] != pause {
				t.Fatalf("revert %d: replicas=%d session=%q", attempt, *f.operator.Spec.Replicas, f.operator.Metadata.Annotations[dashdev.SessionAnnotation])
			}
			if active, err := dashdev.Active(c); err != nil || !active {
				t.Fatalf("revert %d: active=%v err=%v", attempt, active, err)
			}
		}
	}
	revertEnds := func(t *testing.T, f *dashboardDevFixture, c *Client) {
		t.Helper()
		if result, err := RevertDashboardImage(c); err != nil || !result.Success {
			t.Fatalf("revert: %+v %v", result, err)
		}
		assertRelease(t, f)
		if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; ok || *f.operator.Spec.Replicas != 2 || len(f.platformPatches) != 0 {
			t.Fatalf("session=%v replicas=%d platform patches=%v", ok, *f.operator.Spec.Replicas, f.platformPatches)
		}
	}
	t.Run("the first check fails", func(t *testing.T) {
		f, c, resume := setup(t)
		revertWaits(t, f, c)
		resume()
		revertEnds(t, f, c)
	})
	t.Run("the updater restarted between the scale-up and the check", func(t *testing.T) {
		f, c, resume := setup(t)
		// What the scale-up patch leaves: the replicas back, the session kept.
		two := 2
		f.operator.Spec.Replicas = &two
		f.rollout()
		revertWaits(t, f, c)
		resume()
		revertEnds(t, f, c)
	})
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

// opendatahub.io/managed: "false" on a Dashboard workload makes the
// operator skip it. Deploy restores the value only where this tool's
// legacy PR flow set it (its record, LegacyOriginalManagedAnnotation, is
// there), as Revert does; an opt-out without the record is not the tool's
// and stays: Deploy refuses before any change when the build needs a new
// image in that workload, and otherwise only notes it.
func TestDashboardDeployRestoresOnlyTheToolsWorkloadOptOuts(t *testing.T) {
	optOut := func(f *dashboardDevFixture, name string, annotations map[string]string) {
		d := f.workloads[name]
		d.Metadata.Annotations = annotations
		f.workloads[name] = d
	}
	untouched := func(t *testing.T, f *dashboardDevFixture, name string, want map[string]string) {
		t.Helper()
		if got := f.workloads[name].Metadata.Annotations; !maps.Equal(got, want) {
			t.Fatalf("%s annotations = %v, want %v", name, got, want)
		}
		if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; ok || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" || len(f.changedEnv()) != 0 || !f.owned() {
			t.Fatalf("the deploy changed the operator: %+v", f.operator.Metadata)
		}
	}
	for _, tc := range []struct {
		name, record, wantManaged string
		wantSet                   bool
	}{
		{"set-by-the-tool-over-nothing", `{"present":false}`, "", false},
		{"set-by-the-tool-over-true", `{"present":true,"value":"true"}`, "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			optOut(f, "notebooks-ui", map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: tc.record})
			mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
			result := mustDeploy(t, c, "pr", 5, "")
			annotations := f.workloads["notebooks-ui"].Metadata.Annotations
			value, set := annotations[dashdev.ManagedAnnotation]
			if _, ok := annotations[dashdev.LegacyOriginalManagedAnnotation]; ok || value != tc.wantManaged || set != tc.wantSet || !strings.Contains(fixtureImage(f, "notebooks-ui"), ":odh-pr-5@") {
				t.Fatalf("notebooks-ui = %+v", f.workloads["notebooks-ui"])
			}
			if strings.Contains(strings.Join(result.Logs, "\n"), "older version") || !strings.Contains(strings.Join(result.Logs, "\n"), "notebooks-ui: ") {
				t.Fatalf("logs %v", result.Logs)
			}
		})
	}
	for _, tc := range []struct {
		name        string
		annotations map[string]string
	}{
		{"set-by-someone-else", map[string]string{dashdev.ManagedAnnotation: "false"}},
		// The record says it was "false" before the tool's flow: the user's.
		{"recorded-as-the-users", map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: `{"present":true,"value":"false"}`}},
	} {
		t.Run(tc.name+"-refused", func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			optOut(f, "notebooks-ui", tc.annotations)
			mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
			result, err := dashdev.DeployBuild(c, "pr", 5, "")
			if err != nil || result.Success || result.ErrorCode != "prerequisites" ||
				!strings.HasPrefix(result.Message, "Deployment notebooks-ui is opted out of management (opendatahub.io/managed: \"false\") and nothing shows that this tool set it, so "+fixtureOperatorName+" would leave it alone and its container notebooks-ui would not run the PR #5 (RHOAI build) build.") ||
				!strings.Contains(result.Message, "oc annotate deployment/notebooks-ui -n "+fixtureAppsNS+" opendatahub.io/managed-") || !strings.HasSuffix(result.Message, "No changes were made.") {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			untouched(t, f, "notebooks-ui", tc.annotations)
			if fixtureImage(f, "notebooks-ui") != "release-notebooks" {
				t.Fatalf("notebooks-ui runs %s", fixtureImage(f, "notebooks-ui"))
			}
		})
		t.Run(tc.name+"-noted", func(t *testing.T) {
			// No build of notebooks for the PR: the workload keeps its
			// release image, so the opt-out stops nothing.
			f, c := newDashboardDevFixture(t)
			optOut(f, "notebooks-ui", tc.annotations)
			mockDashboardTags(t, "odh-dashboard:odh-pr-5")
			result := mustDeploy(t, c, "pr", 5, "")
			if !strings.Contains(result.Message, " notebooks-ui stay opted out of management (opendatahub.io/managed: \"false\", not set by this tool) and keep their images.") {
				t.Fatalf("message %q", result.Message)
			}
			want := map[string]string{dashdev.ManagedAnnotation: "false"}
			if _, ok := tc.annotations[dashdev.LegacyOriginalManagedAnnotation]; !ok {
				want = tc.annotations
			}
			if got := f.workloads["notebooks-ui"].Metadata.Annotations; !maps.Equal(got, want) || fixtureImage(f, "notebooks-ui") != "release-notebooks" {
				t.Fatalf("notebooks-ui = %+v", f.workloads["notebooks-ui"])
			}
			// Revert leaves it as it is and says so.
			revert, err := RevertDashboardImage(c)
			if err != nil || !revert.Success || !strings.Contains(revert.Message, "Deployment notebooks-ui stays opted out of management") {
				t.Fatalf("revert=%+v err=%v", revert, err)
			}
			if got := f.workloads["notebooks-ui"].Metadata.Annotations; !maps.Equal(got, want) {
				t.Fatalf("revert changed notebooks-ui: %v", got)
			}
		})
	}
	t.Run("refused-when-it-cannot", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		optOut(f, "notebooks-ui", map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: `{"present":false}`})
		f.failWorkload = "notebooks-ui"
		mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
		result, err := dashdev.DeployBuild(c, "pr", 5, "")
		if err != nil || result.Success || !strings.Contains(result.Message, "Revert to default first") || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
}

// Revert, with or without a session, restores opendatahub.io/managed only
// on the workloads that carry the legacy PR flow's record, and leaves an
// opt-out without it (ODH-ADR-Operator-0008's documented user opt-out).
func TestDashboardRevertRestoresOnlyTheToolsWorkloadOptOuts(t *testing.T) {
	for _, withSession := range []bool{false, true} {
		t.Run(map[bool]string{false: "no-session", true: "after-a-deploy"}[withSession], func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			if withSession {
				mockDashboardTags(t, "odh-dashboard:odh-pr-5")
				mustDeploy(t, c, "pr", 5, "")
			}
			legacy := f.workloads[dashdev.DeploymentName]
			legacy.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: `{"present":true,"value":"true"}`}
			f.workloads[dashdev.DeploymentName] = legacy
			user := f.workloads["notebooks-ui"]
			user.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
			f.workloads["notebooks-ui"] = user
			result, err := RevertDashboardImage(c)
			if err != nil || !result.Success || !strings.Contains(result.Message, "Deployment notebooks-ui stays opted out of management (opendatahub.io/managed: \"false\", which this tool did not set)") ||
				strings.Contains(result.Message, "Deployment "+dashdev.DeploymentName+" stays") {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if got := f.workloads[dashdev.DeploymentName].Metadata.Annotations; !maps.Equal(got, map[string]string{dashdev.ManagedAnnotation: "true"}) {
				t.Fatalf("%s annotations = %v", dashdev.DeploymentName, got)
			}
			if got := f.workloads["notebooks-ui"].Metadata.Annotations; !maps.Equal(got, map[string]string{dashdev.ManagedAnnotation: "false"}) {
				t.Fatalf("notebooks-ui annotations = %v", got)
			}
			// Nothing of the tool's is left, so no override is reported.
			if active, err := dashdev.Active(c); err != nil || active {
				t.Fatalf("active=%v err=%v", active, err)
			}
		})
	}
}

// A user's opt-out that keeps a workload on the Dashboard Dev build: the
// operator does not replace its image, so Revert does not end the session
// and an RHOAI operation does not go ahead; both name the Deployment and
// say how to proceed. Without the opt-out, Revert ends.
func TestDashboardRevertStopsAtAnOptOutOnTheDevBuild(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
	mustDeploy(t, c, "pr", 5, "")
	d := f.workloads["notebooks-ui"]
	d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
	f.workloads["notebooks-ui"] = d
	// The build by its identity, never the image reference (its digest).
	want := "Deployment notebooks-ui is opted out of management (opendatahub.io/managed: \"false\", which this tool did not set or has no usable record of) and container notebooks-ui still runs the Dashboard Dev build PR #5 (RHOAI build) of quay.io/opendatahub/odh-mod-arch-notebooks,"
	command := "oc annotate deployment/notebooks-ui -n " + fixtureAppsNS + " opendatahub.io/managed-"
	result, err := RevertDashboardImage(c)
	if err != nil || result.Success || !strings.Contains(result.Message, want) || !strings.Contains(result.Message, command) || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] == "" {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	activity := strings.Join(f.configMapWrites, "\n")
	if strings.Contains(result.Message, "@sha256") || strings.Contains(activity, "odh-pr-5@") || !strings.Contains(activity, "still runs the Dashboard Dev build PR #5 (RHOAI build) of quay.io/opendatahub/odh-mod-arch-notebooks") {
		t.Fatalf("message %q, activity %s", result.Message, activity)
	}
	if err := dashdev.RevertForOperation(c); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("RevertForOperation: %v", err)
	}
	delete(d.Metadata.Annotations, dashdev.ManagedAnnotation)
	f.workloads["notebooks-ui"] = d
	f.renderOne("notebooks-ui")
	if result, err := RevertDashboardImage(c); err != nil || !result.Success || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] != "" {
		t.Fatalf("revert after the opt-out went: %+v %v", result, err)
	}
	assertRelease(t, f)
}

// Without a session, Revert that restores a legacy opt-out reports success
// only once the operator has put the release image back and the workload
// is ready; one the operator never restores fails, and says so.
func TestDashboardSessionlessRevertObservesTheRestoredWorkload(t *testing.T) {
	legacyLeftover := func(f *dashboardDevFixture) {
		d := f.workloads["notebooks-ui"]
		d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: `{"present":false}`}
		d.Spec.Template.Spec.Containers[0].Image = "quay.io/opendatahub/odh-mod-arch-notebooks:odh-pr-5@sha256:" + strings.Repeat("e", 64)
		f.workloads["notebooks-ui"] = d
	}
	t.Run("restored", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		legacyLeftover(f)
		f.lag = true // the restored workload's new pods are ready only on later reads
		if active, err := dashdev.Active(c); err != nil || !active {
			t.Fatalf("active=%v err=%v", active, err)
		}
		result, err := RevertDashboardImage(c)
		if err != nil || !result.Success || !slices.Contains(result.Logs, "The dashboard workloads run the release images and are ready.") {
			t.Fatalf("revert: %+v %v", result, err)
		}
		assertRelease(t, f)
		if len(f.workloads["notebooks-ui"].Metadata.Annotations) != 0 {
			t.Fatalf("annotations %v", f.workloads["notebooks-ui"].Metadata.Annotations)
		}
	})
	t.Run("never restored", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		legacyLeftover(f)
		delete(f.renders, "notebooks-ui") // the operator does not render it
		result, err := RevertDashboardImage(c)
		if err != nil || result.Success || result.ErrorCode != "not_ready" || !strings.Contains(result.Message, "notebooks-ui/notebooks-ui does not run the release image yet") {
			t.Fatalf("revert: %+v %v", result, err)
		}
	})
}

// A legacy opt-out on a workload the operator does not put back in time:
// Revert restores opendatahub.io/managed but keeps the legacy record until
// it sees the release, so a second Revert observes again instead of
// reporting success while the dev build still runs, and Active (the guard of
// an RHOAI operation) still reports the override. Once the operator renders
// the release image, Revert ends and drops the record.
func TestDashboardRevertKeepsTheLegacyRecordUntilTheRelease(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	d := f.workloads["notebooks-ui"]
	d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: `{"present":false}`}
	d.Spec.Template.Spec.Containers[0].Image = "quay.io/opendatahub/odh-mod-arch-notebooks:odh-pr-5@sha256:" + strings.Repeat("e", 64)
	f.workloads["notebooks-ui"] = d
	delete(f.renders, "notebooks-ui") // the operator does not render it
	for attempt := 1; attempt <= 2; attempt++ {
		result, err := RevertDashboardImage(c)
		if err != nil || result.Success || result.ErrorCode != "not_ready" || !strings.Contains(result.Message, "notebooks-ui/notebooks-ui does not run the release image yet") {
			t.Fatalf("revert %d: %+v %v", attempt, result, err)
		}
		if got := f.workloads["notebooks-ui"].Metadata.Annotations; !maps.Equal(got, map[string]string{dashdev.LegacyOriginalManagedAnnotation: `{"present":false}`}) {
			t.Fatalf("revert %d left annotations %v", attempt, got)
		}
	}
	if active, operator, err := dashdev.ActiveOperator(c); err != nil || !active || operator != fixtureAppsNS+"/"+fixtureOperatorName {
		t.Fatalf("active=%v operator=%q err=%v", active, operator, err)
	}
	if err := dashdev.RevertForOperation(c); err == nil || !strings.Contains(err.Error(), "does not run the release image yet") {
		t.Fatalf("RevertForOperation: %v", err)
	}
	// The operator puts the release image back.
	f.renders["notebooks-ui"] = "RELATED_IMAGE_ODH_MOD_ARCH_NOTEBOOKS_IMAGE"
	f.renderOne("notebooks-ui")
	if result, err := RevertDashboardImage(c); err != nil || !result.Success {
		t.Fatalf("revert after the release: %+v %v", result, err)
	}
	assertRelease(t, f)
	if got := f.workloads["notebooks-ui"].Metadata.Annotations; len(got) != 0 {
		t.Fatalf("annotations %v", got)
	}
	if active, err := dashdev.Active(c); err != nil || active {
		t.Fatalf("active=%v err=%v", active, err)
	}
}

// Revert drops a legacy record only for a workload it saw on the release
// images in this revert, as it saw it then (UID and resourceVersion), with
// opendatahub.io/managed already at the recorded value. Otherwise the
// record stays, Revert does not report success, and Active still sees it.
func TestDashboardRevertDropsOnlyRecordsItSawOnTheRelease(t *testing.T) {
	recorded := func(f *dashboardDevFixture, annotations map[string]string, image string) {
		d := f.workloads["notebooks-ui"]
		d.Metadata.Annotations = annotations
		d.Spec.Template.Spec.Containers[0].Image = image
		f.workloads["notebooks-ui"] = d
	}
	const record = `{"present":false}`
	devImage := "quay.io/opendatahub/odh-mod-arch-notebooks:odh-pr-5@sha256:" + strings.Repeat("e", 64)
	for _, tc := range []struct {
		name  string
		setup func(f *dashboardDevFixture)
	}{
		{"the dashboard Deployment is missing", func(f *dashboardDevFixture) {
			delete(f.workloads, dashdev.DeploymentName)
			recorded(f, map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: record}, devImage)
		}},
		{"its container cannot be matched to the operator's env", func(f *dashboardDevFixture) {
			delete(f.renders, "notebooks-ui")
			recorded(f, map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: record}, "old-notebooks")
			d := f.workloads["notebooks-ui"]
			d.Spec.Template.Spec.Containers[0].Name = "renamed"
			f.workloads["notebooks-ui"] = d
		}},
		{"it changed after the check", func(f *dashboardDevFixture) {
			// opendatahub.io/managed is restored already: the only write is
			// the drop, bound to what the check saw, and it conflicts.
			recorded(f, map[string]string{dashdev.LegacyOriginalManagedAnnotation: record}, "release-notebooks")
			f.workloadConflicts = 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			tc.setup(f)
			result, err := RevertDashboardImage(c)
			if err != nil || result.Success || !strings.Contains(result.Message, "notebooks-ui: ") || !strings.Contains(result.Message, dashdev.LegacyOriginalManagedAnnotation+" stays") {
				t.Fatalf("revert: %+v %v", result, err)
			}
			if got := f.workloads["notebooks-ui"].Metadata.Annotations[dashdev.LegacyOriginalManagedAnnotation]; got != record {
				t.Fatalf("the record is %q", got)
			}
			if active, err := dashdev.Active(c); err != nil || !active {
				t.Fatalf("active=%v err=%v", active, err)
			}
		})
	}
}

// A dashboard Deployment no Dashboard owns yet (awaiting adoption) that is
// opted out and runs a Dashboard Dev build is an override: Active reports
// it and Revert stops on it, naming it. Without the dev build it stops
// nothing.
func TestDashboardOwnerlessHostOnADevBuildIsAnOverride(t *testing.T) {
	host := func(f *dashboardDevFixture, image string) {
		d := f.workloads[dashdev.DeploymentName]
		d.Metadata.OwnerReferences = nil
		d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
		d.Spec.Template.Spec.Containers[0].Image = image
		f.workloads[dashdev.DeploymentName] = d
	}
	t.Run("on a dev build", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		host(f, "quay.io/opendatahub/odh-dashboard:odh-pr-5@sha256:"+strings.Repeat("e", 64))
		if active, _, err := dashdev.ActiveOperator(c); err != nil || !active {
			t.Fatalf("active=%v err=%v", active, err)
		}
		want := "Deployment " + dashdev.DeploymentName + " is opted out of management"
		if err := dashdev.RevertForOperation(c); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("RevertForOperation: %v", err)
		}
		if result, err := RevertDashboardImage(c); err != nil || result.Success || !strings.Contains(result.Message, want) {
			t.Fatalf("revert: %+v %v", result, err)
		}
	})
	t.Run("on the release image", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		host(f, "release-host")
		if active, _, err := dashdev.ActiveOperator(c); err != nil || active {
			t.Fatalf("active=%v err=%v", active, err)
		}
		if err := dashdev.RevertForOperation(c); err != nil || len(f.writes) != 0 {
			t.Fatalf("RevertForOperation: %v, writes %v", err, f.writes)
		}
	})
}

// An ownerless dashboard Deployment keeps its live opt-out: Revert restores
// records only on Dashboard-owned workloads, so the legacy record's value
// says nothing of what it will be. On a dev build it is an override.
func TestDashboardOwnerlessHostWithALegacyRecordKeepsItsOptOut(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	d := f.workloads[dashdev.DeploymentName]
	d.Metadata.OwnerReferences = nil
	d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: `{"present":false}`}
	d.Spec.Template.Spec.Containers[0].Image = "quay.io/opendatahub/odh-dashboard:odh-pr-5@sha256:" + strings.Repeat("e", 64)
	f.workloads[dashdev.DeploymentName] = d
	if active, _, err := dashdev.ActiveOperator(c); err != nil || !active {
		t.Fatalf("active=%v err=%v", active, err)
	}
	if err := dashdev.RevertForOperation(c); err == nil || !strings.Contains(err.Error(), "Deployment "+dashdev.DeploymentName+" is opted out of management") {
		t.Fatalf("RevertForOperation: %v", err)
	}
}

// A paused workload the user opted out, whose template has the release
// image, never rolls its pods out: both reverts stop on it (the opt-out
// shortcut comes after the pause check).
func TestDashboardRevertStopsAtAPausedOptedOutWorkload(t *testing.T) {
	paused := func(f *dashboardDevFixture) {
		d := f.workloads["notebooks-ui"]
		d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
		d.Spec.Paused = true
		d.Status.UpdatedReplicas = 0
		f.workloads["notebooks-ui"] = d
	}
	want := "Deployment notebooks-ui is paused (spec.paused)"
	t.Run("Revert to default", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		paused(f)
		if result, err := RevertDashboardImage(c); err != nil || result.Success || !strings.Contains(result.Message, want) {
			t.Fatalf("revert: %+v %v", result, err)
		}
	})
	t.Run("before an RHOAI operation", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		paused(f)
		f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = "{" // something to end
		if err := dashdev.RevertForOperation(c); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("RevertForOperation: %v", err)
		}
	})
}

// A corrupt session annotation on a Platform-owned operator without any
// legacy record: Revert to default observes once too before it removes the
// annotation, as the revert before an operation does.
func TestDashboardRevertWithACorruptSessionObserves(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = "{"
	delete(f.renders, "notebooks-ui")
	d := f.workloads["notebooks-ui"]
	d.Spec.Template.Spec.Containers[0].Image = "quay.io/opendatahub/odh-mod-arch-notebooks:odh-pr-5@sha256:" + strings.Repeat("e", 64)
	f.workloads["notebooks-ui"] = d
	result, err := RevertDashboardImage(c)
	if err != nil || result.Success || !strings.Contains(result.Message, "notebooks-ui/notebooks-ui does not run the release image yet") {
		t.Fatalf("revert: %+v %v", result, err)
	}
	if f.operator.Metadata.Annotations[dashdev.SessionAnnotation] != "{" {
		t.Fatal("the corrupt annotation was removed before the release was seen")
	}
}

// The check before an RHOAI operation reads the dashboard workloads once and
// decides only on the opted-out ones: workloads it cannot match to the
// operator's env, or that no Dashboard owns yet, never stop the operation
// unless they run a Dashboard Dev build opted out of the operator, which
// Revert then names.
func TestDashboardActiveDecidesOnlyOnOptedOutDevBuilds(t *testing.T) {
	devImage := "quay.io/opendatahub/odh-mod-arch-notebooks:odh-pr-5@sha256:" + strings.Repeat("e", 64)
	for _, tc := range []struct {
		name  string
		setup func(f *dashboardDevFixture)
	}{
		{"the dashboard awaits adoption (no Dashboard owner yet)", func(f *dashboardDevFixture) {
			d := f.workloads[dashdev.DeploymentName]
			d.Metadata.OwnerReferences = nil
			f.workloads[dashdev.DeploymentName] = d
		}},
		{"no container matches the operator's env", func(f *dashboardDevFixture) {
			for name, d := range f.workloads {
				d.Spec.Template.Spec.Containers[0].Name, d.Spec.Template.Spec.Containers[0].Image = "c-"+name, "other-"+name
				f.workloads[name] = d
			}
		}},
		{"an opted-out workload no Dashboard owns, on a dev build", func(f *dashboardDevFixture) {
			d := f.workloads["notebooks-ui"]
			d.Metadata.OwnerReferences = nil
			d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
			d.Spec.Template.Spec.Containers[0].Image = devImage
			f.workloads["notebooks-ui"] = d
		}},
		{"an opted-out workload on a release image", func(f *dashboardDevFixture) {
			d := f.workloads["notebooks-ui"]
			d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
			d.Spec.Template.Spec.Containers[0].Name, d.Spec.Template.Spec.Containers[0].Image = "renamed", "other-notebooks"
			f.workloads["notebooks-ui"] = d
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			tc.setup(f)
			if active, _, err := dashdev.ActiveOperator(c); err != nil || active {
				t.Fatalf("active=%v err=%v", active, err)
			}
			if err := dashdev.RevertForOperation(c); err != nil || len(f.writes) != 0 {
				t.Fatalf("RevertForOperation: %v, writes %v", err, f.writes)
			}
		})
	}
	t.Run("an opted-out dev build in a container nothing matches", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		d := f.workloads["notebooks-ui"]
		d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
		d.Spec.Template.Spec.Containers[0].Name, d.Spec.Template.Spec.Containers[0].Image = "renamed", devImage
		f.workloads["notebooks-ui"] = d
		if active, _, err := dashdev.ActiveOperator(c); err != nil || !active {
			t.Fatalf("active=%v err=%v", active, err)
		}
		// Revert does not report success while it stays.
		err := dashdev.RevertForOperation(c)
		if err == nil || !strings.Contains(err.Error(), "Deployment notebooks-ui is opted out of management") || !strings.Contains(err.Error(), "container renamed still runs the Dashboard Dev build") {
			t.Fatalf("RevertForOperation: %v", err)
		}
	})
	t.Run("one read of the workloads", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		lists := func() int {
			n := 0
			for _, path := range f.reads {
				if strings.HasSuffix(path, "/namespaces/"+fixtureAppsNS+"/deployments") {
					n++
				}
			}
			return n
		}
		if _, err := dashdev.DiscoverTarget(c); err != nil {
			t.Fatal(err)
		}
		discovery := lists()
		f.reads = nil
		if active, _, err := dashdev.ActiveOperator(c); err != nil || active {
			t.Fatalf("active=%v err=%v", active, err)
		}
		if got := lists(); got != discovery+1 {
			t.Fatalf("%d lists of the workloads, want the discovery's %d and one", got, discovery)
		}
	})
}

// The PR flow before the record (before 2026-10-05) left managed=false and
// a PR image on a Dashboard workload without a record: an override that
// Active reports and Revert names, but never restores by itself.
func TestDashboardPreRecordPRDeployIsAnUnresolvedOverride(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	d := f.workloads["notebooks-ui"]
	d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
	d.Spec.Template.Spec.Containers[0].Image = "quay.io/opendatahub/odh-mod-arch-notebooks:odh-pr-5@sha256:" + strings.Repeat("e", 64)
	f.workloads["notebooks-ui"] = d
	if active, err := dashdev.Active(c); err != nil || !active {
		t.Fatalf("active=%v err=%v", active, err)
	}
	err := dashdev.RevertForOperation(c)
	if err == nil || !strings.Contains(err.Error(), "Deployment notebooks-ui is opted out of management") || !strings.Contains(err.Error(), "oc annotate deployment/notebooks-ui -n "+fixtureAppsNS+" opendatahub.io/managed-") {
		t.Fatalf("RevertForOperation: %v", err)
	}
	if got := f.workloads["notebooks-ui"].Metadata.Annotations; !maps.Equal(got, map[string]string{dashdev.ManagedAnnotation: "false"}) {
		t.Fatalf("annotations %v", got)
	}
	// The same opt-out on a release image is the user's and no override.
	d.Spec.Template.Spec.Containers[0].Image = "release-notebooks"
	f.workloads["notebooks-ui"] = d
	if active, err := dashdev.Active(c); err != nil || active {
		t.Fatalf("active=%v err=%v", active, err)
	}
}

// Deploy decides on the workloads read before the registry lookups: an
// opt-out added meanwhile refuses it before the first write.
func TestDashboardDeployRefusesWhenTheWorkloadsChangeDuringTheLookups(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	m := mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
	var once sync.Once
	m.onRequest = func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			d := f.workloads["notebooks-ui"]
			d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false"}
			f.workloads["notebooks-ui"] = d
		})
	}
	result, err := dashdev.DeployBuild(c, "pr", 5, "")
	if err != nil || result.Success || result.ErrorCode != "conflict" || !strings.Contains(result.Message, "changed while the deploy checked the builds (notebooks-ui/notebooks-ui") || !strings.Contains(result.Message, "No changes were made") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(f.writes) != 0 || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] != "" {
		t.Fatalf("writes %v", f.writes)
	}
}

// The restore of a legacy opt-out is bound to the resourceVersion it was
// decided on, and decided again after a conflict.
func TestDashboardLegacyOptOutRestoreRetriesAConflict(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	d := f.workloads["notebooks-ui"]
	d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: `{"present":false}`}
	f.workloads["notebooks-ui"] = d
	f.workloadConflicts = 1
	mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
	mustDeploy(t, c, "pr", 5, "")
	if len(f.workloads["notebooks-ui"].Metadata.Annotations) != 0 || !strings.Contains(fixtureImage(f, "notebooks-ui"), ":odh-pr-5@") {
		t.Fatalf("notebooks-ui = %+v", f.workloads["notebooks-ui"])
	}
	if len(f.workloadPatchRVs) != 2 || f.workloadPatchRVs[0] == "" || f.workloadPatchRVs[1] == "" {
		t.Fatalf("patches bound to %q", f.workloadPatchRVs)
	}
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
	t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) (string, error) {
		deletesAtRevert = 0
		for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
			if !d.dryRun() {
				deletesAtRevert++
			}
		}
		return "", nil
	}))
	if res, _ := runHardReset(t, c, nil); !res.Success || deletesAtRevert != 0 {
		t.Fatalf("result=%+v deletes before the revert=%d", res, deletesAtRevert)
	}
	t.Run("refused-when-it-cannot", func(t *testing.T) {
		f, c := managerWorld(t, nil)
		t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) (string, error) { return "", context.DeadlineExceeded }))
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
