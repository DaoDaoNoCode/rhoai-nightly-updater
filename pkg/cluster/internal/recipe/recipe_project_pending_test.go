package recipe

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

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
	// made is each object's creationTimestamp ("" for none).
	made               map[string]string
	readErr, recordErr map[string]error
	reads              int
	// entries are the pending creates (record.CreateTracked) by slot;
	// entriesErr fails their read. resolved lists the parts resolved
	// (resolvePartPending); adopts: a resolution adopts an object as
	// record.ResolvePending does (its record then holds it, and its entry
	// goes), otherwise it changes nothing (a write that fails).
	entries    map[string]record.PendingCreate
	entriesErr error
	// hidden: the object reads as not there for this many more reads (a
	// create that commits after them).
	hidden   int
	resolved []string
	nonces   []string // the create-ids each resolution was given
	adopts   bool
}

func installPartWorld(t *testing.T) *partWorld {
	t.Helper()
	w := &partWorld{uid: map[string]string{}, createID: map[string]string{}, recorded: map[string]string{}, made: map[string]string{}, readErr: map[string]error{}, recordErr: map[string]error{},
		entries: map[string]record.PendingCreate{}}
	saved := []any{projectS3Deployment, notebookMeta, toolModel, projectS3Record, workbenchRecord, modelsRecord}
	origResolve, origEntries := resolvePartPending, pendingCreates
	t.Cleanup(func() { resolvePartPending, pendingCreates = origResolve, origEntries })
	pendingCreates = func(*kube.Client) (map[string]record.PendingCreate, error) {
		return maps.Clone(w.entries), w.entriesErr
	}
	resolvePartPending = func(_ *kube.Client, id, project string, nonces []string) {
		w.resolved = append(w.resolved, id)
		w.nonces = append(w.nonces, nonces...)
		if !w.adopts || w.entriesErr != nil {
			return
		}
		want := trackedObjects[id]
		for slot, e := range w.entries {
			if e.Part != want.part || e.Kind != want.kind || e.Project != project || !slices.Contains(nonces, e.Nonce) {
				continue
			}
			meta, found, _ := w.object(id)
			if found && record.Adoptable(meta, e) {
				w.recorded[id] = meta.UID
			}
			if found || !record.MayStillStore(e) {
				delete(w.entries, slot)
			}
		}
	}
	t.Cleanup(func() {
		projectS3Deployment, notebookMeta = saved[0].(func(*kube.Client, string) (kube.ObjectMeta, bool, error)), saved[1].(func(*kube.Client, string) (kube.ObjectMeta, bool, error))
		toolModel = saved[2].(func(*kube.Client, string, string) (serving.LLMISvcObject, bool, error))
		projectS3Record, workbenchRecord = saved[3].(func(*kube.Client) (storage.ProjectStorageRecord, error)), saved[4].(func(*kube.Client) (workbench.Record, error))
		modelsRecord = saved[5].(func(*kube.Client) (serving.ModelsRecord, error))
	})
	object := func(id string) (kube.ObjectMeta, bool, error) {
		w.reads++
		return w.object(id)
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

// object is part id's object as it is now.
func (w *partWorld) object(id string) (kube.ObjectMeta, bool, error) {
	if err := w.readErr[id]; err != nil {
		return kube.ObjectMeta{}, false, err
	}
	if w.hidden > 0 {
		w.hidden--
		return kube.ObjectMeta{}, false, nil
	}
	uid := w.uid[id]
	meta := kube.ObjectMeta{UID: uid, CreationTimestamp: w.made[id]}
	if n := w.createID[id]; n != "" {
		meta.Annotations = map[string]string{record.CreateIDAnnotation: n}
	}
	return meta, uid != "", nil
}

// pend adds the pending entry of part id's create in project p with nonce,
// started at start.
func (w *partWorld) pend(id, nonce string, start time.Time) {
	want := trackedObjects[id]
	w.entries[want.part+"/"+want.kind+"/"+nonce] = record.PendingCreate{Part: want.part, Kind: want.kind, Project: "p", Name: "obj", Nonce: nonce, StartedAt: start.UTC().Format(time.RFC3339)}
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
			if unresolved, _ := ResolvePendingParts(c, run, &spec, true); len(unresolved) != 0 {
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
		unresolved, _ := ResolvePendingParts(c, run, &spec, true)
		if why := unresolved[StepWorkbench]; why == "" || len(spec.Parts) != 0 {
			t.Fatalf("unresolved %v, parts %v", unresolved, spec.Parts)
		} else if strings.Contains(why, "run-nonce") {
			t.Fatalf("the reason names the nonce: %q", why)
		}
	}
	w.readErr, w.recordErr = map[string]error{}, map[string]error{}
	spec, _ := ProjectCleanup(run)
	if unresolved, _ := ResolvePendingParts(c, run, &spec, true); len(unresolved) != 0 || !slices.Equal(spec.Parts, []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "made"}}) {
		t.Fatalf("retry: unresolved %v, parts %v", unresolved, spec.Parts)
	}
	// A part the run recorded keeps its UID when the read fails: its
	// removal reads again.
	recorded := *run
	recorded.CreatedParts = []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "made"}}
	w.readErr[StepWorkbench] = &kube.K8sError{Status: 500}
	spec, _ = ProjectCleanup(&recorded)
	if unresolved, _ := ResolvePendingParts(c, &recorded, &spec, true); len(unresolved) != 0 || !slices.Equal(spec.Parts, []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "made"}}) {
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
	ResolvePendingParts(c, run, &spec, true)
	if !slices.Equal(spec.Parts, []types.RecipeCreatedPart{{Part: StepWorkbench, UID: "new"}}) {
		t.Fatalf("parts %v", spec.Parts)
	}
	w.uid, w.createID, w.recorded = map[string]string{StepWorkbench: "old"}, map[string]string{StepWorkbench: "old-nonce"}, map[string]string{StepWorkbench: "old"}
	spec, _ = ProjectCleanup(run)
	ResolvePendingParts(c, run, &spec, true)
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
	ResolvePendingParts(c, cleanupRun, &spec, true)
	run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{StepWorkbench}}, PendingParts: pending}
	other := types.ProjectRecipe{Project: "p", Steps: []string{StepModel}, Cleanup: true}
	ResolvePendingParts(c, run, &other, true)
	if len(spec.Parts) != 0 || len(other.Parts) != 0 || w.reads != 0 || len(w.resolved) != 0 {
		t.Fatalf("parts %v %v, %d reads, resolved %v", spec.Parts, other.Parts, w.reads, w.resolved)
	}
}

// The updater stopped after a step's create and before the part's record
// held the object (the create's pending entry names it, with the run's
// create-id). Clean up, under the project's lock, resolves it first as the
// part's own Delete does, so the record holds the object and it counts as
// the run's, with its UID: the trail is never lost to a Clean up that
// skips it. The preview resolves nothing (no lock, no write) and counts
// the same object as adoptable. A resolution that cannot record it, a
// create that may still store its object, or entries that cannot be read
// leave the part unresolved: Clean up refuses, the run's record kept.
func TestProjectRecipe_CleanupAdoptsTheRunsPendingCreate(t *testing.T) {
	installProjectSeams(t)
	c := testClient()
	now := time.Now()
	for _, id := range []string{StepProjectS3, StepWorkbench, StepModel} {
		run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{id}, Model: "qwen3-1-7b"},
			PendingParts: []types.RecipePendingPart{{Part: id, Nonce: "run-nonce"}}}
		world := func(adopts bool) *partWorld {
			w := installPartWorld(t)
			w.uid, w.createID, w.made = map[string]string{id: "made"}, map[string]string{id: "run-nonce"}, map[string]string{id: now.UTC().Format(time.RFC3339)}
			w.pend(id, "run-nonce", now)
			w.adopts = adopts
			return w
		}

		w := world(true)
		spec, _ := ProjectCleanup(run)
		unresolved, adoptable := ResolvePendingParts(c, run, &spec, true)
		if len(unresolved) != 0 || len(adoptable) != 0 || !slices.Equal(spec.Parts, []types.RecipeCreatedPart{{Part: id, UID: "made"}}) || !slices.Equal(w.resolved, []string{id}) || !slices.Equal(w.nonces, []string{"run-nonce"}) || len(w.entries) != 0 {
			t.Fatalf("%s: clean up: unresolved %v, adoptable %v, parts %v, resolved %v, entries %v", id, unresolved, adoptable, spec.Parts, w.resolved, w.entries)
		}

		w = world(true)
		spec, _ = ProjectCleanup(run)
		unresolved, adoptable = ResolvePendingParts(c, run, &spec, false)
		if len(unresolved) != 0 || !slices.Equal(adoptable, []string{id}) || !slices.Equal(spec.Parts, []types.RecipeCreatedPart{{Part: id, UID: "made"}}) || len(w.resolved) != 0 || len(w.entries) != 1 {
			t.Fatalf("%s: preview: unresolved %v, adoptable %v, parts %v, resolved %v", id, unresolved, adoptable, spec.Parts, w.resolved)
		}

		world(false) // the adoption's write fails: the entry stays
		spec, _ = ProjectCleanup(run)
		unresolved, _ = ResolvePendingParts(c, run, &spec, true)
		if !strings.Contains(unresolved[id], "cannot take it on as its own now") || len(spec.Parts) != 0 {
			t.Fatalf("%s: adoption failed: unresolved %v, parts %v", id, unresolved, spec.Parts)
		}

		w = world(true) // not there yet: its create may still store it
		w.uid = map[string]string{}
		for _, adopt := range []bool{true, false} {
			spec, _ = ProjectCleanup(run)
			unresolved, _ = ResolvePendingParts(c, run, &spec, adopt)
			if !strings.Contains(unresolved[id], "may still be under way") || len(spec.Parts) != 0 || len(w.entries) != 1 {
				t.Fatalf("%s: create under way (adopt %v): unresolved %v, parts %v", id, adopt, unresolved, spec.Parts)
			}
		}
		w.entries = map[string]record.PendingCreate{}
		w.pend(id, "run-nonce", now.Add(-record.PendingCreateBound-time.Minute)) // its create can store nothing any more
		spec, _ = ProjectCleanup(run)
		if unresolved, _ = ResolvePendingParts(c, run, &spec, false); len(unresolved) != 0 || len(spec.Parts) != 0 {
			t.Fatalf("%s: create over: unresolved %v, parts %v", id, unresolved, spec.Parts)
		}

		w = world(true)
		w.entriesErr = &kube.K8sError{Status: 500}
		spec, _ = ProjectCleanup(run)
		unresolved, _ = ResolvePendingParts(c, run, &spec, true)
		if why := unresolved[id]; !strings.Contains(why, "cannot be checked now (HTTP 500)") || strings.Contains(why, "run-nonce") || len(spec.Parts) != 0 {
			t.Fatalf("%s: entries unreadable: unresolved %v, parts %v", id, unresolved, spec.Parts)
		}
	}
}

// What the run did not make is never counted, adopted into the run or
// removed, under the lock or in the preview: an object that carries
// another run's create-id (its pending entry another run's), and one with
// the run's create-id made outside its create's window (the create-id
// copied onto another object by someone who can read the annotation).
func TestProjectRecipe_CleanupLeavesWhatTheRunDidNotMake(t *testing.T) {
	installProjectSeams(t)
	c := testClient()
	now := time.Now()
	for _, id := range []string{StepProjectS3, StepWorkbench, StepModel} {
		run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{id}, Model: "qwen3-1-7b"},
			PendingParts: []types.RecipePendingPart{{Part: id, Nonce: "run-nonce"}}}
		for _, tc := range []struct {
			name, createID, entryNonce string
			made, started              time.Time
		}{
			{"another run's create-id", "other-nonce", "other-nonce", now, now},
			{"made before its create's window", "run-nonce", "run-nonce", now.Add(-10 * time.Minute), now},
			{"made after its create's window", "run-nonce", "run-nonce", now, now.Add(-record.PendingCreateBound - 5*time.Minute)},
		} {
			for _, adopt := range []bool{true, false} {
				w := installPartWorld(t)
				w.uid, w.createID, w.made = map[string]string{id: "theirs"}, map[string]string{id: tc.createID}, map[string]string{id: tc.made.UTC().Format(time.RFC3339)}
				w.pend(id, tc.entryNonce, tc.started)
				w.adopts = true
				spec, _ := ProjectCleanup(run)
				unresolved, adoptable := ResolvePendingParts(c, run, &spec, adopt)
				if len(unresolved) != 0 || len(adoptable) != 0 || len(spec.Parts) != 0 {
					t.Errorf("%s %s (adopt %v): unresolved %v, adoptable %v, parts %v", id, tc.name, adopt, unresolved, adoptable, spec.Parts)
				}
				if tc.entryNonce == "run-nonce" && w.recorded[id] != "" {
					t.Errorf("%s %s: adopted into the record", id, tc.name)
				}
				// Clean up's removal is only for the run's UID: none here.
				if steps := ProjectSteps(spec); len(steps) != 1 || partUID(spec, id) != "" {
					t.Errorf("%s %s: clean up steps %v, part %q", id, tc.name, steps, partUID(spec, id))
				}
			}
		}
	}
}

// A create whose bound passed while Clean up checked it: the object read
// that said "not there" may have come before the bound, and the create can
// still have stored it. Only a read after the bound counts: the object
// there then (the create committed late) leaves the part unresolved; still
// not there is conclusive; a read that fails refuses.
func TestProjectRecipe_PendingCreateAtItsBoundIsReadAgain(t *testing.T) {
	installProjectSeams(t)
	c := testClient()
	start := time.Now().Add(-record.PendingCreateBound - time.Second)
	for _, id := range []string{StepProjectS3, StepWorkbench, StepModel} {
		run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{id}, Model: "qwen3-1-7b"},
			PendingParts: []types.RecipePendingPart{{Part: id, Nonce: "run-nonce"}}}
		for _, tc := range []struct {
			name    string
			hidden  int
			readErr bool
			want    string
		}{
			{"stored after the first read", 1, false, "finished just now"},
			{"not there after the bound", 100, false, ""},
			{"the second read fails", 1, true, "cannot be checked now"},
		} {
			for _, adopt := range []bool{true, false} {
				w := installPartWorld(t)
				w.uid, w.createID, w.made = map[string]string{id: "made"}, map[string]string{id: "run-nonce"}, map[string]string{id: start.UTC().Format(time.RFC3339)}
				w.pend(id, "run-nonce", start)
				w.hidden = tc.hidden
				if tc.readErr {
					// The first read answers 404, the next one fails.
					reads := 0
					read := func() (kube.ObjectMeta, bool, error) {
						if reads++; reads == 1 {
							return kube.ObjectMeta{}, false, nil
						}
						return kube.ObjectMeta{}, false, &kube.K8sError{Status: 503}
					}
					projectS3Deployment = func(*kube.Client, string) (kube.ObjectMeta, bool, error) { return read() }
					notebookMeta = func(*kube.Client, string) (kube.ObjectMeta, bool, error) { return read() }
					toolModel = func(*kube.Client, string, string) (serving.LLMISvcObject, bool, error) {
						meta, found, err := read()
						return serving.LLMISvcObject{Metadata: meta}, found, err
					}
				}
				spec, _ := ProjectCleanup(run)
				unresolved, _ := ResolvePendingParts(c, run, &spec, adopt)
				if got := unresolved[id]; tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) || len(spec.Parts) != 0 {
					t.Errorf("%s %s (adopt %v): unresolved %q, parts %v", id, tc.name, adopt, got, spec.Parts)
				}
			}
		}
	}
}
