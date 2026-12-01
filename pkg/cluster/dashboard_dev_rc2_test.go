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
