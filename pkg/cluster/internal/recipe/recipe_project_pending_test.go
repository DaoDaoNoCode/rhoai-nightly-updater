package recipe

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/workbench"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// partWorld fakes each tracked part's object as it is now (its UID and
// create-id, found or not, a read that fails) and the UID its part's
// record holds, for ResolvePendingParts.
type partWorld struct {
	uid, createID, recorded map[string]string
	readErr, recordErr      map[string]error
	reads                   int
}

func installPartWorld(t *testing.T) *partWorld {
	t.Helper()
	w := &partWorld{uid: map[string]string{}, createID: map[string]string{}, recorded: map[string]string{}, readErr: map[string]error{}, recordErr: map[string]error{}}
	saved := []any{projectS3Deployment, notebookMeta, toolModel, projectS3Record, workbenchRecord, modelsRecord}
	t.Cleanup(func() {
		projectS3Deployment, notebookMeta = saved[0].(func(*kube.Client, string) (kube.ObjectMeta, bool, error)), saved[1].(func(*kube.Client, string) (kube.ObjectMeta, bool, error))
		toolModel = saved[2].(func(*kube.Client, string, string) (serving.LLMISvcObject, bool, error))
		projectS3Record, workbenchRecord = saved[3].(func(*kube.Client) (storage.ProjectStorageRecord, error)), saved[4].(func(*kube.Client) (workbench.Record, error))
		modelsRecord = saved[5].(func(*kube.Client) (serving.ModelsRecord, error))
	})
	object := func(id string) (kube.ObjectMeta, bool, error) {
		w.reads++
		if err := w.readErr[id]; err != nil {
			return kube.ObjectMeta{}, false, err
		}
		uid := w.uid[id]
		meta := kube.ObjectMeta{UID: uid}
		if n := w.createID[id]; n != "" {
			meta.Annotations = map[string]string{record.CreateIDAnnotation: n}
		}
		return meta, uid != "", nil
	}
	projectS3Deployment = func(*kube.Client, string) (kube.ObjectMeta, bool, error) { return object(StepProjectS3) }
	notebookMeta = func(*kube.Client, string) (kube.ObjectMeta, bool, error) { return object(StepWorkbench) }
	toolModel = func(_ *kube.Client, project, name string) (serving.LLMISvcObject, bool, error) {
		meta, found, err := object(StepModel)
		meta.Namespace, meta.Name = project, name
		return serving.LLMISvcObject{Metadata: meta}, found, err
	}
	projectS3Record = func(*kube.Client) (storage.ProjectStorageRecord, error) {
		return storage.ProjectStorageRecord{"p/" + storage.ProjectS3Deployment: {DeploymentUID: w.recorded[StepProjectS3]}}, w.recordErr[StepProjectS3]
	}
	workbenchRecord = func(*kube.Client) (workbench.Record, error) {
		return workbench.Record{"p/" + workbench.Name: {UID: w.recorded[StepWorkbench]}}, w.recordErr[StepWorkbench]
	}
	modelsRecord = func(*kube.Client) (serving.ModelsRecord, error) {
		return serving.ModelsRecord{"p/qwen3-1-7b": {UID: w.recorded[StepModel]}}, w.recordErr[StepModel]
	}
	return w
}

// A tracked step plans its create-id before it starts (Prepare, which the
// runner records first) and its action's create of the part's object uses
// it (the workbench's Notebook, not its storage); every attempt of the
// step uses the same one, and no UID is recorded for an object the tool
// does not own. A step whose creates are not tracked (the playground)
// plans none.
func TestProjectRecipe_PlansCreateIDs(t *testing.T) {
	f := installProjectSeams(t)
	c := testClient()
	seen := map[string][]string{}
	fakeWorkbench, fakeModel, fakePlayground := runWorkbench, runProjectModel, runPlayground
	runWorkbench = func(c *kube.Client, r types.WorkbenchRequest, e func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		seen["pvc"] = append(seen["pvc"], record.PlannedCreateIDForTest(c, workbench.PendingPart, "PersistentVolumeClaim"))
		seen[StepWorkbench] = append(seen[StepWorkbench], record.PlannedCreateIDForTest(c, workbench.PendingPart, "Notebook"))
		return fakeWorkbench(c, r, e)
	}
	runProjectModel = func(c *kube.Client, r types.ProjectModelRequest, e func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		seen[StepModel] = append(seen[StepModel], record.PlannedCreateIDForTest(c, serving.ModelsPendingPart, "LLMInferenceService"))
		return fakeModel(c, r, e)
	}
	t.Cleanup(func() { runWorkbench, runProjectModel, runPlayground = fakeWorkbench, fakeModel, fakePlayground })
	f.result = &types.OperationResponse{Success: false, Message: "The workbench could not be recorded.", ErrorCode: "internal"}
	steps := ProjectSteps(types.ProjectRecipe{Project: "p", Steps: []string{"workbench", "model", "playground"}, Model: "qwen3-1-7b"})
	st := &State{}
	for _, s := range steps {
		if (s.Prepare != nil) == (s.ID == StepPlayground) {
			t.Fatalf("%s: prepare %v", s.ID, s.Prepare != nil)
		}
		if s.Prepare != nil {
			s.Prepare(st)
			s.Prepare(st) // once per run
		}
	}
	if len(st.Pending) != 2 || st.Pending[0].Part != StepWorkbench || st.Pending[1].Part != StepModel || len(st.Pending[0].Nonce) != 32 || st.Pending[0].Nonce == st.Pending[1].Nonce {
		t.Fatalf("planned %v", st.Pending)
	}
	planned := slices.Clone(st.Pending)
	for range 2 { // two attempts
		for _, s := range steps {
			if _, err := s.Run(c, st, func(types.UpdateStepEvent) {}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !slices.Equal(st.Pending, planned) || len(st.Created) != 0 {
		t.Fatalf("pending %v (planned %v), created %v", st.Pending, planned, st.Created)
	}
	if !slices.Equal(seen[StepWorkbench], []string{planned[0].Nonce, planned[0].Nonce}) || !slices.Equal(seen[StepModel], []string{planned[1].Nonce, planned[1].Nonce}) || !slices.Equal(seen["pvc"], []string{"", ""}) {
		t.Fatalf("the actions' create-ids %v", seen)
	}
	// A step run without Prepare (its runner did not plan) plans its own.
	st = &State{}
	if _, err := projectStepOf(t, steps, StepWorkbench).Run(c, st, func(types.UpdateStepEvent) {}); err != nil || len(st.Pending) != 1 || seen[StepWorkbench][2] != st.Pending[0].Nonce {
		t.Fatalf("pending %v %v", st.Pending, err)
	}
	st.AddPending(types.RecipePendingPart{Part: StepWorkbench, Nonce: ""})
	if len(st.Pending) != 1 {
		t.Fatalf("a create-id without a nonce: %v", st.Pending)
	}
	for i := range maxPendingPerPart + 2 {
		st.AddPending(types.RecipePendingPart{Part: StepWorkbench, Nonce: string(rune('a' + i))})
	}
	if len(st.Pending) != maxPendingPerPart || !slices.Contains(st.Pending, types.RecipePendingPart{Part: StepWorkbench, Nonce: string(rune('a' + maxPendingPerPart + 1))}) {
		t.Fatalf("pending %v", st.Pending)
	}
}

// Resume after the updater stopped right after a step's create: a part
// the record holds whose object carries the run's planned create-id is
// claimed as the run's (the step is skipped, its part recorded); one the
// record does not hold yet (its create still pending) is set up, not
// blocked, so its setup adopts it. Another object (another create-id, or
// none) is left as the check says: not claimed.
func TestProjectRecipe_ResumeClaimsByCreateID(t *testing.T) {
	f := installProjectSeams(t)
	w := installPartWorld(t)
	c := testClient()
	for _, id := range []string{StepProjectS3, StepWorkbench, StepModel} {
		step := projectStepOf(t, ProjectSteps(types.ProjectRecipe{Project: "p", Steps: []string{id}, Model: "qwen3-1-7b"}), id)
		for _, tc := range []struct {
			name, createID, owned string
			done, blocked, claim  bool
		}{
			{"recorded, the run's create-id", "run-nonce", "made", true, false, true},
			{"recorded, another create-id", "other-nonce", "made", true, false, false},
			{"recorded, no create-id", "", "made", true, false, false},
			{"not recorded yet, the run's create-id", "run-nonce", "", false, false, false},
			{"not recorded, another create-id", "other-nonce", "", false, true, false},
		} {
			st := &State{Pending: []types.RecipePendingPart{{Part: id, Nonce: "run-nonce"}}}
			if tc.owned != "" {
				f.uid = map[string]string{id: tc.owned}
			} else {
				f.uid = map[string]string{id: "foreign"}
			}
			w.uid, w.createID, w.recorded = map[string]string{id: "made"}, map[string]string{id: tc.createID}, map[string]string{id: tc.owned}
			chk, err := step.Check(c, st)
			claimed := slices.Contains(st.Created, types.RecipeCreatedPart{Part: id, UID: "made"})
			if err != nil || chk.Done != tc.done || (chk.Blocked != "") != tc.blocked || claimed != tc.claim {
				t.Errorf("%s %s: %+v %v, created %v", id, tc.name, chk, err, st.Created)
			}
		}
	}
}

// Clean up counts a part the run did not record as the run's only on
// exact evidence: the object there now carries the create-id the run
// planned for the step, and the part's record holds that object's UID. A
// separate setup by the same user (another create, another create-id) is
// never counted, whenever it ran; nor an object still pending, one the
// record does not hold, or none.
func TestProjectRecipe_CleanupResolvesPendingByCreateID(t *testing.T) {
	installProjectSeams(t)
	w := installPartWorld(t)
	c := testClient()
	for _, id := range []string{StepProjectS3, StepWorkbench, StepModel} {
		run := &types.RecipeRun{ID: "r1", User: "alice", ProjectRecipe: &types.ProjectRecipe{Project: "p", ProjectUID: "u", Steps: []string{id, StepPlayground}, Model: "qwen3-1-7b"},
			PendingParts: []types.RecipePendingPart{{Part: id, Nonce: "run-nonce"}}}
		if got := ProjectCreatedSteps(run); !slices.Equal(got, []string{id}) {
			t.Fatalf("%s: clean up offers %v", id, got)
		}
		for _, tc := range []struct {
			name, uid, createID, recorded string
			want                          bool
		}{
			{"adopted since", "made", "run-nonce", "made", true},
			{"a separate setup by the same user", "other", "other-nonce", "other", false},
			{"an object without a create-id", "other", "", "other", false},
			{"still pending, not recorded", "made", "run-nonce", "", false},
			{"the record holds another object", "made", "run-nonce", "another", false},
			{"not there", "", "", "", false},
		} {
			w.uid, w.createID, w.recorded = map[string]string{id: tc.uid}, map[string]string{id: tc.createID}, map[string]string{id: tc.recorded}
			spec, ok := ProjectCleanup(run)
			if !ok || !slices.Equal(spec.Steps, []string{id}) || len(spec.Parts) != 0 {
				t.Fatalf("%s %s: clean up %+v %v", id, tc.name, spec, ok)
			}
			if unresolved := ResolvePendingParts(c, run, &spec); len(unresolved) != 0 {
				t.Fatalf("%s %s: unresolved %v", id, tc.name, unresolved)
			}
			var want []types.RecipeCreatedPart
			if tc.want {
				want = []types.RecipeCreatedPart{{Part: id, UID: "made"}}
			}
			if !slices.Equal(spec.Parts, want) {
				t.Errorf("%s %s: parts %v, want %v", id, tc.name, spec.Parts, want)
			}
		}
	}
}

// A read that fails leaves the part unresolved, with why, and counts
// nothing: the caller does not clean up as if it were not there. The next
// try, once the reads work, resolves it.
func TestProjectRecipe_PendingReadFailureIsUnresolved(t *testing.T) {
	installProjectSeams(t)
	w := installPartWorld(t)
	c := testClient()
	run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{StepWorkbench}},
		PendingParts: []types.RecipePendingPart{{Part: StepWorkbench, Nonce: "run-nonce"}}}
	w.uid, w.createID, w.recorded = map[string]string{StepWorkbench: "made"}, map[string]string{StepWorkbench: "run-nonce"}, map[string]string{StepWorkbench: "made"}
	for _, fail := range []func(){
		func() { w.readErr[StepWorkbench] = &kube.K8sError{Status: 500} },
		func() { w.recordErr[StepWorkbench] = errors.New("connection refused") },
	} {
		w.readErr, w.recordErr = map[string]error{}, map[string]error{}
		fail()
		spec, _ := ProjectCleanup(run)
		unresolved := ResolvePendingParts(c, run, &spec)
		if why := unresolved[StepWorkbench]; why == "" || len(spec.Parts) != 0 {
			t.Fatalf("unresolved %v, parts %v", unresolved, spec.Parts)
		} else if strings.Contains(why, "run-nonce") {
			t.Fatalf("the reason names the nonce: %q", why)
		}
	}
	w.readErr, w.recordErr = map[string]error{}, map[string]error{}
	spec, _ := ProjectCleanup(run)
	if unresolved := ResolvePendingParts(c, run, &spec); len(unresolved) != 0 || !slices.Equal(spec.Parts, []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "made"}}) {
		t.Fatalf("retry: unresolved %v, parts %v", unresolved, spec.Parts)
	}
	// A part the run recorded keeps its UID when the read fails: its
	// removal reads again.
	recorded := *run
	recorded.CreatedParts = []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "made"}}
	w.readErr[StepWorkbench] = &kube.K8sError{Status: 500}
	spec, _ = ProjectCleanup(&recorded)
	if unresolved := ResolvePendingParts(c, &recorded, &spec); len(unresolved) != 0 || !slices.Equal(spec.Parts, []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "made"}}) {
		t.Fatalf("recorded: unresolved %v, parts %v", unresolved, spec.Parts)
	}
}

// A part the run recorded in an earlier attempt (UID old) whose object was
// made again by a later attempt's create, left pending and adopted since:
// the later attempt's create-id decides, and the part's UID is the new
// object's. While the old object is there, the old UID stays.
func TestProjectRecipe_PendingLaterAttemptReplacesAnOldUID(t *testing.T) {
	installProjectSeams(t)
	w := installPartWorld(t)
	c := testClient()
	run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{StepWorkbench}},
		CreatedParts: []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "old"}},
		PendingParts: []types.RecipePendingPart{{Part: StepWorkbench, Nonce: "first-nonce"}, {Part: StepWorkbench, Nonce: "second-nonce"}}}
	w.uid, w.createID, w.recorded = map[string]string{StepWorkbench: "new"}, map[string]string{StepWorkbench: "second-nonce"}, map[string]string{StepWorkbench: "new"}
	spec, _ := ProjectCleanup(run)
	ResolvePendingParts(c, run, &spec)
	if !slices.Equal(spec.Parts, []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "new"}}) {
		t.Fatalf("parts %v", spec.Parts)
	}
	w.uid, w.createID, w.recorded = map[string]string{StepWorkbench: "old"}, map[string]string{StepWorkbench: "old-nonce"}, map[string]string{StepWorkbench: "old"}
	spec, _ = ProjectCleanup(run)
	ResolvePendingParts(c, run, &spec)
	if !slices.Equal(spec.Parts, []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "old"}}) {
		t.Fatalf("parts %v", spec.Parts)
	}
}

// What ResolvePendingParts leaves alone: a Clean up's own run, and a
// pending create whose step is not one of the Clean up's (nothing read).
func TestProjectRecipe_ResolvePendingPartsLeavesOthers(t *testing.T) {
	installProjectSeams(t)
	w := installPartWorld(t)
	c := testClient()
	w.uid, w.createID, w.recorded = map[string]string{StepWorkbench: "made"}, map[string]string{StepWorkbench: "n"}, map[string]string{StepWorkbench: "made"}
	pending := []types.RecipePendingPart{{Part: StepWorkbench, Nonce: "n"}}
	cleanupRun := &types.RecipeRun{ID: "r2", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{StepWorkbench}, Cleanup: true, CleanupOf: "r1"},
		Steps: []types.RecipeRunStep{{ID: StepWorkbench, Status: types.RecipeStepFailed}}, PendingParts: pending}
	spec, _ := ProjectCleanup(cleanupRun)
	ResolvePendingParts(c, cleanupRun, &spec)
	run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{StepWorkbench}}, PendingParts: pending}
	other := types.ProjectRecipe{Project: "p", Steps: []string{StepModel}, Cleanup: true}
	ResolvePendingParts(c, run, &other)
	if len(spec.Parts) != 0 || len(other.Parts) != 0 || w.reads != 0 {
		t.Fatalf("parts %v %v, %d reads", spec.Parts, other.Parts, w.reads)
	}
}
