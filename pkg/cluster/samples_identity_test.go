package cluster

import (
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/mlflow"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// sampleNow is sample id as the samples status reads it now.
func (env *samplesEnv) sampleNow(t *testing.T, id string) types.SampleStatus {
	t.Helper()
	mlflow.InvalidateSamplesStatus(fakeProject)
	st, err := GetMLflowSamplesStatus(env.c, env.user, fakeProject)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range st.Samples {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no sample %s", id)
	return types.SampleStatus{}
}

// removeAs is a project recipe Clean up's remove of id, expecting identity.
func (env *samplesEnv) removeAs(t *testing.T, id, identity string) (*types.OperationResponse, string) {
	t.Helper()
	req := mlflowRequest("remove", id)
	req.Expect = map[string]string{id: identity}
	var steps []UpdateStepEvent
	res, err := RunMLflowSamples(env.user, req, func(e UpdateStepEvent) { steps = append(steps, e) })
	if err != nil {
		t.Fatal(err)
	}
	return res, stepMessages(steps)
}

// A Clean up whose first delete of the training sample (its registered
// model) went through and whose second (its experiment) failed: the
// experiment left is still the run's, so the step is not done, and the
// retry removes it (by its recorded ID).
func TestTrainingSample_CleanupRetryRemovesWhatIsLeft(t *testing.T) {
	env := newSamplesEnv(t)
	if ok, msg, _ := env.run(t, "add", mlflow.SampleTraining); !ok {
		t.Fatalf("add: %s", msg)
	}
	added := env.sampleNow(t, mlflow.SampleTraining)
	if !strings.HasPrefix(added.Identity, "experiment=") || !strings.Contains(added.Identity, ",model=17") {
		t.Fatalf("identity %q", added.Identity)
	}
	env.mlflow.mu.Lock()
	env.mlflow.failNext["POST /api/2.0/mlflow/experiments/delete"] = 500
	env.mlflow.mu.Unlock()
	if res, steps := env.removeAs(t, mlflow.SampleTraining, added.Identity); res.Success {
		t.Fatalf("the experiment's delete failed, yet: %+v\n%s", res, steps)
	}
	left := env.sampleNow(t, mlflow.SampleTraining)
	if same, _ := mlflow.AsAdded(left, added.Identity); !same || left.State != "partial" || left.Parts["model"] != "" {
		t.Fatalf("what is left %+v: not the run's (same %v)", left, same)
	}
	// The experiment left answers 503: the sample reads as unknown (which
	// a Clean up counts as not gone: it tries again), not as removed.
	env.mlflow.mu.Lock()
	env.mlflow.failNext["GET /api/2.0/mlflow/experiments/get-by-name"] = 503
	env.mlflow.mu.Unlock()
	if st := env.sampleNow(t, mlflow.SampleTraining); st.State != "unknown" || slices.Contains(st.Actions, "remove") {
		t.Fatalf("an unreadable experiment reads as %+v", st)
	}
	if res, steps := env.removeAs(t, mlflow.SampleTraining, added.Identity); !res.Success || !strings.Contains(steps, "Deleted experiment") {
		t.Fatalf("retry %+v\n%s", res, steps)
	}
	if st := env.sampleNow(t, mlflow.SampleTraining); st.State != "removed" {
		t.Fatalf("after the retry %+v", st)
	}
}

// A sample removed and added again after the run's Clean up checked it:
// its remove reads each object again right before the delete and leaves
// the new registered model (and the restored experiment) unchanged; the
// same for the MCP server and the skill made again.
func TestSamples_CleanupLeavesWhatWasMadeAgain(t *testing.T) {
	env := newSamplesEnv(t)
	for _, id := range []string{mlflow.SampleTraining, mlflow.SampleMCPServer, mlflow.SampleSkill} {
		if ok, msg, _ := env.run(t, "add", id); !ok {
			t.Fatalf("add %s: %s", id, msg)
		}
		recorded := env.sampleNow(t, id).Identity
		if recorded == "" {
			t.Fatalf("%s: no identity", id)
		}
		if ok, msg, _ := env.run(t, "remove", id); !ok {
			t.Fatalf("remove %s: %s", id, msg)
		}
		if ok, msg, _ := env.run(t, "add", id); !ok {
			t.Fatalf("add %s again: %s", id, msg)
		}
		again := env.sampleNow(t, id)
		if _, changed := mlflow.AsAdded(again, recorded); !changed {
			t.Fatalf("%s: added again, but %+v reads as the run's %q", id, again, recorded)
		}
		res, steps := env.removeAs(t, id, recorded)
		if res.Success || res.ErrorCode != "not_managed" || !strings.Contains(steps, "made again since") {
			t.Fatalf("%s: remove of the run's %+v\n%s", id, res, steps)
		}
		if st := env.sampleNow(t, id); st.State != "present" || st.Identity != again.Identity {
			t.Fatalf("%s: the sample added again was changed: %+v", id, st)
		}
		// The sample as it is now goes when that is what is expected.
		if res, steps := env.removeAs(t, id, again.Identity); !res.Success {
			t.Fatalf("%s: remove %+v\n%s", id, res, steps)
		}
	}
}
