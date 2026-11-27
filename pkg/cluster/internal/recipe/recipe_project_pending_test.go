package recipe

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/workbench"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// pendingEntries fakes the parts' record entries (who recorded each part
// when), on top of installProjectSeams' objects.
type pendingEntries struct {
	by, at map[string]string
	err    error
}

func installPendingEntries(t *testing.T, f *projectSeams) *pendingEntries {
	t.Helper()
	e := &pendingEntries{by: map[string]string{}, at: map[string]string{}}
	savedS3, savedWB, savedModels := projectS3Record, workbenchRecord, modelsRecord
	t.Cleanup(func() { projectS3Record, workbenchRecord, modelsRecord = savedS3, savedWB, savedModels })
	projectS3Record = func(*kube.Client) (storage.ProjectStorageRecord, error) {
		return storage.ProjectStorageRecord{"p/" + storage.ProjectS3Deployment: {DeploymentUID: f.uid[StepProjectS3], By: e.by[StepProjectS3], At: e.at[StepProjectS3]}}, e.err
	}
	workbenchRecord = func(*kube.Client) (workbench.Record, error) {
		return workbench.Record{"p/" + workbench.Name: {UID: f.uid[StepWorkbench], By: e.by[StepWorkbench], At: e.at[StepWorkbench]}}, e.err
	}
	modelsRecord = func(*kube.Client) (serving.ModelsRecord, error) {
		if uid := f.uid[StepModel]; uid != "foreign" {
			return serving.ModelsRecord{"p/qwen3-1-7b": {UID: uid, By: e.by[StepModel], At: e.at[StepModel]}}, nil
		}
		return serving.ModelsRecord{}, nil
	}
	return e
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// A step whose create may have been left pending (its action did not
// succeed and the tool owns no object of the part afterwards) records the
// part as pending, with who ran the action and when; never a UID. A part
// whose creates are not tracked (the playground), a setup that succeeded
// and a part the run made are not pending.
func TestProjectRecipe_RecordsPendingParts(t *testing.T) {
	f := installProjectSeams(t)
	c := testClient()
	c.SetUsername("alice")
	setup := ProjectSteps(types.ProjectRecipe{Project: "p", Steps: []string{"project-s3", "workbench", "model", "playground"}, Model: "qwen3-1-7b"})
	f.result = &types.OperationResponse{Success: false, Message: "Failed to create the workbench.", ErrorCode: "server_error"}
	for _, id := range []string{StepProjectS3, StepWorkbench, StepModel} {
		st := &State{}
		before := time.Now().UTC().Truncate(time.Second)
		if _, err := projectStepOf(t, setup, id).Run(c, st, func(types.UpdateStepEvent) {}); err != nil {
			t.Fatal(err)
		}
		if len(st.Created) != 0 || len(st.Pending) != 1 {
			t.Fatalf("%s: created %v, pending %v", id, st.Created, st.Pending)
		}
		p := st.Pending[0]
		since, _ := time.Parse(time.RFC3339, p.Since)
		until, _ := time.Parse(time.RFC3339, p.Until)
		if p.Part != id || p.By != "alice" || since.Before(before) || until.Before(since) {
			t.Fatalf("%s: pending %+v", id, p)
		}
	}
	st := &State{}
	if _, err := projectStepOf(t, setup, StepPlayground).Run(c, st, func(types.UpdateStepEvent) {}); err != nil || len(st.Pending) != 0 {
		t.Fatalf("the playground's creates are not tracked: %v %v", st.Pending, err)
	}
	f.result = nil
	st = &State{}
	if _, err := projectStepOf(t, setup, StepWorkbench).Run(c, st, func(types.UpdateStepEvent) {}); err != nil || len(st.Pending) != 0 {
		t.Fatalf("a setup that succeeded is not pending: %v %v", st.Pending, err)
	}
	f.result = &types.OperationResponse{Success: false, Message: "The model did not become ready.", ErrorCode: "timeout"}
	f.afterRun = func() { f.uid[StepModel] = "model-uid" }
	st = &State{}
	if _, err := projectStepOf(t, setup, StepModel).Run(c, st, func(types.UpdateStepEvent) {}); err != nil || len(st.Pending) != 0 || len(st.Created) != 1 {
		t.Fatalf("a part the run made is not pending: %v %v %v", st.Created, st.Pending, err)
	}
	// A later attempt replaces the part's earlier window.
	st = &State{}
	st.AddPending(types.RecipePendingPart{Part: StepWorkbench, By: "alice", Since: "a", Until: "b"})
	st.AddPending(types.RecipePendingPart{Part: StepWorkbench, By: "alice", Since: "c", Until: "d"})
	if len(st.Pending) != 1 || st.Pending[0].Since != "c" {
		t.Fatalf("pending %v", st.Pending)
	}
}

// Clean up of a run with a pending part offers its step and counts the
// part as the run's (with the UID its record holds now) only on the
// record's own evidence: the object the tool owns is the one the record
// holds, recorded by who ran the step's action, inside the step's window.
// Anything else leaves the part to Clean up as one it leaves unchanged.
func TestProjectRecipe_CleanupResolvesPendingParts(t *testing.T) {
	f := installProjectSeams(t)
	e := installPendingEntries(t, f)
	c := testClient()
	t0 := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	window := types.RecipePendingPart{By: "alice", Since: stamp(t0), Until: stamp(t0.Add(2 * time.Minute))}
	for _, id := range []string{StepProjectS3, StepWorkbench, StepModel} {
		pending := window
		pending.Part = id
		run := &types.RecipeRun{ID: "r1", User: "alice", ProjectRecipe: &types.ProjectRecipe{Project: "p", ProjectUID: "u", Steps: []string{id, StepPlayground}, Model: "qwen3-1-7b"},
			PendingParts: []types.RecipePendingPart{pending}}
		if got := ProjectCreatedSteps(run); !slices.Equal(got, []string{id}) {
			t.Fatalf("%s: clean up offers %v", id, got)
		}
		for _, tc := range []struct {
			name, uid, by, at string
			err               error
			want              bool
		}{
			{"adopted in the window", "made", "alice", stamp(t0.Add(30 * time.Second)), nil, true},
			{"at the window's ends", "made", "alice", stamp(t0), nil, true},
			{"another creator", "made", "bob", stamp(t0.Add(30 * time.Second)), nil, false},
			{"recorded before the step", "made", "alice", stamp(t0.Add(-time.Second)), nil, false},
			{"recorded again since", "made", "alice", stamp(t0.Add(3 * time.Minute)), nil, false},
			{"no time recorded", "made", "alice", "", nil, false},
			{"not there", "", "alice", stamp(t0.Add(30 * time.Second)), nil, false},
			{"not the tool's", "foreign", "alice", stamp(t0.Add(30 * time.Second)), nil, false},
			{"record unreadable", "made", "alice", stamp(t0.Add(30 * time.Second)), errors.New("boom"), false},
		} {
			if id == StepModel && tc.err != nil {
				continue // the model's record read is the probe's too
			}
			f.uid = map[string]string{id: tc.uid}
			e.by, e.at, e.err = map[string]string{id: tc.by}, map[string]string{id: tc.at}, tc.err
			spec, ok := ProjectCleanup(run)
			if !ok || !slices.Equal(spec.Steps, []string{id}) || len(spec.Parts) != 0 {
				t.Fatalf("%s %s: clean up %+v %v", id, tc.name, spec, ok)
			}
			ResolvePendingParts(c, run, &spec)
			want := []types.RecipeCreatedPart(nil)
			if tc.want {
				want = []types.RecipeCreatedPart{{Part: id, UID: "made"}}
			}
			if !slices.Equal(spec.Parts, want) {
				t.Errorf("%s %s: parts %v, want %v", id, tc.name, spec.Parts, want)
				continue
			}
			// The removal acts on the very object only when it was counted.
			chk, err := projectStepOf(t, ProjectSteps(spec), id).Check(c, &State{})
			if err != nil || chk.Done == tc.want && tc.uid != "" {
				t.Errorf("%s %s: removal check %+v %v", id, tc.name, chk, err)
			}
		}
	}
}

// What ResolvePendingParts leaves alone: a part the run recorded already
// (its own UID kept), a Clean up's own run, and a pending part whose step
// is not one of the Clean up's.
func TestProjectRecipe_ResolvePendingPartsLeavesOthers(t *testing.T) {
	f := installProjectSeams(t)
	e := installPendingEntries(t, f)
	c := testClient()
	now := time.Now().UTC()
	pending := types.RecipePendingPart{Part: StepWorkbench, By: "alice", Since: stamp(now.Add(-time.Minute)), Until: stamp(now.Add(time.Minute))}
	f.uid = map[string]string{StepWorkbench: "made"}
	e.by, e.at = map[string]string{StepWorkbench: "alice"}, map[string]string{StepWorkbench: stamp(now)}
	run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{StepWorkbench}},
		CreatedParts: []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "earlier"}}, PendingParts: []types.RecipePendingPart{pending}}
	spec, _ := ProjectCleanup(run)
	ResolvePendingParts(c, run, &spec)
	if !slices.Equal(spec.Parts, []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "earlier"}}) {
		t.Fatalf("a recorded part was looked at again: %v", spec.Parts)
	}
	cleanupRun := &types.RecipeRun{ID: "r2", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{StepWorkbench}, Cleanup: true, CleanupOf: "r1"},
		Steps: []types.RecipeRunStep{{ID: StepWorkbench, Status: types.RecipeStepFailed}}, PendingParts: []types.RecipePendingPart{pending}}
	spec, _ = ProjectCleanup(cleanupRun)
	ResolvePendingParts(c, cleanupRun, &spec)
	if len(spec.Parts) != 0 {
		t.Fatalf("a Clean up's own run resolved parts: %v", spec.Parts)
	}
	spec = types.ProjectRecipe{Project: "p", Steps: []string{StepModel}, Cleanup: true}
	run.CreatedParts = nil
	ResolvePendingParts(c, run, &spec)
	if len(spec.Parts) != 0 {
		t.Fatalf("a part outside the Clean up's steps: %v", spec.Parts)
	}
	if !strings.Contains(strings.Join(ProjectCreatedSteps(run), ","), StepWorkbench) {
		t.Fatal("a pending part's step is not offered")
	}
}
