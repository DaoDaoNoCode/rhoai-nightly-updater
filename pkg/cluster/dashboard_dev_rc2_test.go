package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
)

// legacyWorkloadRecord gives notebooks-ui the opt-out of this tool's
// legacy PR flow, with its record, so Deploy and Revert restore it first.
func legacyWorkloadRecord(f *dashboardDevFixture) {
	d := f.workloads["notebooks-ui"]
	d.Metadata.Annotations = map[string]string{dashdev.ManagedAnnotation: "false", dashdev.LegacyOriginalManagedAnnotation: `{"present":true,"value":"true"}`}
	f.workloads["notebooks-ui"] = d
}

// rc.2 B2: Revert to default restores the workload opt-outs of the legacy
// PR flow before step 2. When step 2 then fails, the message names that
// restore and never says "Nothing was changed"; an unanswered opt-out
// removal says its outcome is unknown; a refusal with nothing before it
// still says "Nothing was changed".
func TestDashboardRevertNamesWhatItChangedBeforeAFailedStep(t *testing.T) {
	t.Run("restored-then-refused", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
		mustDeploy(t, c, "pr", 1, "")
		legacyWorkloadRecord(f)
		f.failOperatorPatch = http.StatusUnprocessableEntity
		result, err := RevertDashboardImage(c)
		if err != nil || result.Success || strings.Contains(result.Message, "Nothing was changed") {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if !strings.Contains(result.Message, "Changed before that: opendatahub.io/managed on notebooks-ui") {
			t.Errorf("message does not name the restored workload: %q", result.Message)
		}
	})
	t.Run("ambiguous", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
		mustDeploy(t, c, "pr", 1, "")
		f.failOperatorPatch = http.StatusInternalServerError
		result, err := RevertDashboardImage(c)
		if err != nil || result.Success || strings.Contains(result.Message, "Nothing was changed") || !strings.Contains(result.Message, "may or may not be removed") {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
	t.Run("refused-first", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-1")...)
		mustDeploy(t, c, "pr", 1, "")
		f.failOperatorPatch = http.StatusForbidden
		result, err := RevertDashboardImage(c)
		if err != nil || result.Success || !strings.Contains(result.Message, "Nothing was changed.") {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
}

// rc.2 D2: Deploy restores the legacy workload opt-outs (step 0) before it
// opts the operator out (step 1). A failed step 1 names that restore; an
// unanswered patch says its outcome is unknown; "No changes were made."
// only when nothing was.
func TestDashboardDeployNamesWhatItChangedBeforeAFailedOptOut(t *testing.T) {
	t.Run("restored-then-refused", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		legacyWorkloadRecord(f)
		mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
		f.failOperatorPatch = http.StatusUnprocessableEntity
		result, err := dashdev.DeployBuild(c, "pr", 5, "")
		if err != nil || result.Success || strings.Contains(result.Message, "No changes were made") {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if !strings.Contains(result.Message, "Changed before that: opendatahub.io/managed on notebooks-ui") {
			t.Errorf("message does not name the restored workload: %q", result.Message)
		}
	})
	t.Run("ambiguous", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
		f.failOperatorPatch = http.StatusInternalServerError
		result, err := dashdev.DeployBuild(c, "pr", 5, "")
		if err != nil || result.Success || strings.Contains(result.Message, "No changes were made") || !strings.Contains(result.Message, "is not known") {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
	t.Run("refused-first", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
		f.failOperatorPatch = http.StatusForbidden
		result, err := dashdev.DeployBuild(c, "pr", 5, "")
		if err != nil || result.Success || !strings.HasSuffix(result.Message, "No changes were made.") {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
}

// rc.2 D1: the status carries the reason Deploy refuses on the operator's
// state (DeployBlockedReason), the same text as Deploy's refusal, so the
// page does not offer it. An unknown installed release is not a reason.
func TestDashboardStatusCarriesTheDeployRefusal(t *testing.T) {
	refused := func(t *testing.T, c *Client) string {
		t.Helper()
		result, err := dashdev.DeployBuild(c, "pr", 5, "")
		if err != nil || result.Success || !strings.HasSuffix(result.Message, " No changes were made.") {
			t.Fatalf("deploy=%+v err=%v", result, err)
		}
		return strings.TrimSuffix(result.Message, " No changes were made.")
	}
	reason := func(t *testing.T, c *Client) string {
		t.Helper()
		override, err := DashboardOverrideSummary(c)
		if err != nil || override == nil {
			t.Fatalf("override=%+v err=%v", override, err)
		}
		return override.DeployBlockedReason
	}
	t.Run("none", func(t *testing.T) {
		_, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
		if got := reason(t, c); got != "" {
			t.Fatalf("reason %q without a session", got)
		}
		mustDeploy(t, c, "pr", 5, "")
		if got := reason(t, c); got != "" {
			t.Fatalf("reason %q in a current session", got)
		}
	})
	t.Run("stale", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
		mustDeploy(t, c, "pr", 5, "")
		f.release = "9.9.9"
		got := reason(t, c)
		if got == "" || got != refused(t, c) || !strings.Contains(got, "Revert to default") {
			t.Fatalf("reason %q", got)
		}
	})
	t.Run("paused", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		zero := 0
		f.operator.Spec.Replicas = &zero
		got := reason(t, c)
		if got == "" || got != refused(t, c) {
			t.Fatalf("reason %q", got)
		}
	})
	t.Run("opted-out-outside", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
		got := reason(t, c)
		if got == "" || got != refused(t, c) {
			t.Fatalf("reason %q", got)
		}
	})
	t.Run("release-unknown", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-5")...)
		mustDeploy(t, c, "pr", 5, "")
		f.release = ""
		if got := reason(t, c); got != "" {
			t.Fatalf("an unknown release is shown as a reason: %q", got)
		}
	})
}
