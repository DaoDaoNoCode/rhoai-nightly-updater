package recipe

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The catalog a user chooses steps from says what each step sets up, how
// long it usually takes and at most (the run's own figures), and the steps
// it needs first, which come before it in run order.
func TestProjectStepCatalog_DescribesEachStep(t *testing.T) {
	cat := ProjectStepCatalog()
	if len(cat) != len(projectStepOrder) {
		t.Fatalf("catalog %v", cat)
	}
	for i, s := range cat {
		d := projectStepDefs[s.ID]
		if s.ID != projectStepOrder[i] || s.Description == "" || s.Action != d.setup {
			t.Errorf("step %d: %+v", i, s)
		}
		if s.TypicalSeconds <= 0 || s.MaxSeconds < s.TypicalSeconds || s.TypicalSeconds != int(d.typical.Seconds()) || s.MaxSeconds != int(d.most.Seconds()) {
			t.Errorf("%s takes %d..%d seconds", s.ID, s.TypicalSeconds, s.MaxSeconds)
		}
		for _, n := range s.Needs {
			if j := slices.Index(projectStepOrder, n); j < 0 || j >= i {
				t.Errorf("%s needs %s, which does not run before it", s.ID, n)
			}
		}
	}
	if pipeline := cat[slices.Index(projectStepOrder, StepProjectPipelineServer)]; !slices.Equal(pipeline.Needs, []string{StepProjectS3}) {
		t.Errorf("the pipeline server needs %v, want the project's S3 storage", pipeline.Needs)
	}
}

// A project recipe's steps are put in run order and chained one after the
// other; the model is the catalog's name; each step carries its project
// action, and the model step its target.
func TestProjectRecipe_OrderActionsAndModel(t *testing.T) {
	spec, problems := ValidateProjectRecipe(types.ProjectRecipeRequest{Project: "p", Steps: []string{"playground", "model", "project-s3", "workbench", "project-pipeline-server", "mlflow-samples"}})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	if !slices.Equal(spec.Steps, projectStepOrder) {
		t.Fatalf("order %v", spec.Steps)
	}
	def, _ := serving.CatalogEntry("")
	if spec.Model != def.Name {
		t.Fatalf("model %q, want the catalog's default %q", spec.Model, def.Name)
	}
	steps := ProjectSteps(spec)
	for i, s := range steps {
		if s.Action != projectStepDefs[s.ID].setup || s.Check == nil || s.Run == nil {
			t.Errorf("step %s: action %q", s.ID, s.Action)
		}
		if i > 0 && !slices.Equal(s.After, []string{steps[i-1].ID}) {
			t.Errorf("step %s comes after %v", s.ID, s.After)
		}
		if typical, most := s.Seconds(); typical <= 0 || most > 15*60 {
			t.Errorf("step %s: %d/%d seconds", s.ID, typical, most)
		}
	}
	if m := steps[3]; m.ID != StepModel || m.Target != def.Name {
		t.Fatalf("model step %+v", m)
	}
	spec.Cleanup = true
	removals := ProjectSteps(spec)
	if removals[0].ID != StepMLflowSamples || removals[0].Action != "mlflow-samples.remove" || !strings.HasPrefix(removals[0].Title, "Remove") {
		t.Fatalf("first removal %+v", removals[0])
	}
}

// What a project recipe refuses: no step, a step twice, a cluster step
// (named as such), an unknown one, a model not of the catalog, a model
// without the model step.
func TestProjectRecipe_Validation(t *testing.T) {
	for _, c := range []struct {
		req  types.ProjectRecipeRequest
		want string
	}{
		{types.ProjectRecipeRequest{Project: "p"}, "at least one step"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"workbench", "workbench"}}, "twice"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"kueue"}}, "cluster step"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"s3"}}, "shared S3 storage"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"gateway"}}, "not a step of a project recipe"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"model"}, Model: "gpt-9"}, "not a model"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"workbench"}, Model: "qwen35-2b"}, "model step is not chosen"},
	} {
		_, problems := ValidateProjectRecipe(c.req)
		if len(problems) == 0 || !strings.Contains(problems[0].Message, c.want) {
			t.Errorf("%+v: %v, want %q", c.req, problems, c.want)
		}
	}
	// Every step of an environment recipe is a cluster step here.
	for id := range clusterStepNames {
		if _, ok := projectStepDefs[id]; ok {
			t.Errorf("%s is both a cluster and a project step", id)
		}
	}
}

// Clean up removes what the run created only (its created parts, with
// their UIDs; the samples it added by ID), carries the model only with the
// model step, and a Clean up that did not end is run again for what is
// left.
func TestProjectRecipe_Cleanup(t *testing.T) {
	run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", ProjectUID: "u", Steps: []string{"project-s3", "workbench", "model", "mlflow-samples"}, Model: "qwen35-2b"},
		CreatedParts: []types.RecipeCreatedPart{{Part: "workbench", UID: "wb-uid"}, {Part: "mlflow-samples:training"}, {Part: "maas-platform"}}}
	spec, ok := ProjectCleanup(run)
	if !ok || !spec.Cleanup || spec.CleanupOf != "r1" || !slices.Equal(spec.Steps, []string{"workbench", "mlflow-samples"}) || !slices.Equal(spec.Samples, []string{"training"}) {
		t.Fatalf("clean up %+v %v", spec, ok)
	}
	// A partial setup: the model step never made its model.
	if spec.Model != "" || len(spec.Parts) != 1 || spec.Parts[0].UID != "wb-uid" {
		t.Fatalf("model %q, parts %v", spec.Model, spec.Parts)
	}
	cleanup := &types.RecipeRun{ID: "r2", ProjectRecipe: &spec, Steps: []types.RecipeRunStep{{ID: "mlflow-samples", Status: types.RecipeStepSuccess}, {ID: "workbench", Status: types.RecipeStepFailed}}}
	again, ok := ProjectCleanup(cleanup)
	if !ok || !slices.Equal(again.Steps, []string{"workbench"}) || again.CleanupOf != "r1" || len(again.Samples) != 0 || len(again.Parts) != 1 || again.Parts[0].UID != "wb-uid" {
		t.Fatalf("again %+v %v", again, ok)
	}
	cleanup.Steps[1].Status = types.RecipeStepSuccess
	if _, ok := ProjectCleanup(cleanup); ok {
		t.Fatal("a clean up that succeeded offers another")
	}
	if _, ok := ProjectCleanup(&types.RecipeRun{ProjectRecipe: &types.ProjectRecipe{Steps: []string{"workbench"}}}); ok {
		t.Fatal("a run that created nothing offers a clean up")
	}
	withModel, _ := ProjectCleanup(&types.RecipeRun{ProjectRecipe: &types.ProjectRecipe{Steps: []string{"model"}, Model: "qwen35-2b"}, CreatedParts: []types.RecipeCreatedPart{{Part: "model", UID: "m"}}})
	if withModel.Model != "qwen35-2b" {
		t.Fatalf("the model step's clean up lost its model: %+v", withModel)
	}
}

// projectSeams fakes every read and action of the project steps: the
// tool's objects there (by UID, "" none, "foreign" one it did not make),
// and the requests each action got.
type projectSeams struct {
	uid       map[string]string
	requests  []any
	result    *types.OperationResponse
	afterRun  func()
	samplesIn map[string]bool
	// identity is each sample's identity now (SampleStatus Identity).
	identity map[string]string
	// addFailed: the samples whose add step fails.
	addFailed map[string]bool
	// unreadable: the samples MLflow answers an error for (state unknown).
	unreadable map[string]bool
	// skipped: the model action's client leaves pending creates alone
	// (record.WithoutPendingResolution).
	skipped bool
}

func installProjectSeams(t *testing.T) *projectSeams {
	t.Helper()
	f := &projectSeams{uid: map[string]string{}, samplesIn: map[string]bool{}, identity: map[string]string{"training": "experiment=7,model=1700000000000", "mcp-server": "created=1700000000001"}}
	saved := []any{projectStorageStatus, runProjectStorage, projectDSPAs, pipelineRecord, runProjectPipeline, toolNotebook, toolModel, modelsRecord, runProjectModel, toolPlayground, runPlayground, runWorkbench, sampleStates, runSamples}
	t.Cleanup(func() {
		projectStorageStatus, runProjectStorage = saved[0].(func(*kube.Client, string) *types.ProjectStorageStatus), saved[1].(func(*kube.Client, types.ProjectStorageRequest, func(types.UpdateStepEvent)) (*types.OperationResponse, error))
		projectDSPAs, pipelineRecord = saved[2].(func(*kube.Client, string) ([]storage.DSPA, error)), saved[3].(func(*kube.Client) (storage.PipelineRecord, error))
		runProjectPipeline = saved[4].(func(*kube.Client, types.ProjectPipelineServerRequest, func(types.UpdateStepEvent)) (*types.OperationResponse, error))
		toolNotebook = saved[5].(func(*kube.Client, string) (bool, bool, bool, string, error))
		toolModel, modelsRecord = saved[6].(func(*kube.Client, string, string) (serving.LLMISvcObject, bool, error)), saved[7].(func(*kube.Client) (serving.ModelsRecord, error))
		runProjectModel = saved[8].(func(*kube.Client, types.ProjectModelRequest, func(types.UpdateStepEvent)) (*types.OperationResponse, error))
		toolPlayground = saved[9].(func(*kube.Client, string) (string, error))
		runPlayground = saved[10].(func(*kube.Client, types.PlaygroundRequest, func(types.UpdateStepEvent)) (*types.OperationResponse, error))
		runWorkbench = saved[11].(func(*kube.Client, types.WorkbenchRequest, func(types.UpdateStepEvent)) (*types.OperationResponse, error))
		sampleStates = saved[12].(func(*kube.Client, string) (*types.MLflowSamplesStatus, error))
		runSamples = saved[13].(func(*kube.Client, types.MLflowSamplesRequest, func(types.UpdateStepEvent)) (*types.OperationResponse, error))
	})
	ran := func(req any) *types.OperationResponse {
		f.requests = append(f.requests, req)
		if f.afterRun != nil {
			f.afterRun()
		}
		if f.result != nil {
			return f.result
		}
		return &types.OperationResponse{Success: true}
	}
	projectStorageStatus = func(_ *kube.Client, p string) *types.ProjectStorageStatus {
		switch uid := f.uid[StepProjectS3]; uid {
		case "":
			return &types.ProjectStorageStatus{Project: p}
		case "foreign":
			return &types.ProjectStorageStatus{Project: p, Deployed: true, Objects: []types.ProjectStorageObject{{Kind: "Deployment", Present: true, UID: "x"}}}
		default:
			return &types.ProjectStorageStatus{Project: p, Deployed: true, ManagedByTool: true, Ready: true, Objects: []types.ProjectStorageObject{{Kind: "Deployment", Present: true, Owned: true, UID: uid}}}
		}
	}
	runProjectStorage = func(_ *kube.Client, r types.ProjectStorageRequest, _ func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		return ran(r), nil
	}
	projectDSPAs = func(_ *kube.Client, p string) ([]storage.DSPA, error) {
		if uid := f.uid[StepProjectPipelineServer]; uid != "" {
			return []storage.DSPA{{Meta: kube.ObjectMeta{Name: storage.DSPAName, Namespace: p, UID: uid}}}, nil
		}
		return nil, nil
	}
	pipelineRecord = func(*kube.Client) (storage.PipelineRecord, error) {
		uid := f.uid[StepProjectPipelineServer]
		if uid == "foreign" {
			return storage.PipelineRecord{}, nil
		}
		return storage.PipelineRecord{"p/" + storage.DSPAName: {UID: uid, Storage: storage.RecordedOnProjectStorage}}, nil
	}
	runProjectPipeline = func(_ *kube.Client, r types.ProjectPipelineServerRequest, _ func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		return ran(r), nil
	}
	toolNotebook = func(*kube.Client, string) (bool, bool, bool, string, error) {
		uid := f.uid[StepWorkbench]
		return uid != "", uid != "" && uid != "foreign", false, uid, nil
	}
	runWorkbench = func(_ *kube.Client, r types.WorkbenchRequest, _ func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		return ran(r), nil
	}
	toolModel = func(_ *kube.Client, p, name string) (serving.LLMISvcObject, bool, error) {
		uid := f.uid[StepModel]
		return serving.LLMISvcObject{Metadata: kube.ObjectMeta{Name: name, Namespace: p, UID: uid}}, uid != "", nil
	}
	modelsRecord = func(*kube.Client) (serving.ModelsRecord, error) {
		if uid := f.uid[StepModel]; uid != "foreign" {
			return serving.ModelsRecord{"p/qwen35-2b": {UID: uid}}, nil
		}
		return serving.ModelsRecord{}, nil
	}
	runProjectModel = func(c *kube.Client, r types.ProjectModelRequest, _ func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		f.skipped = record.PendingResolutionSkipped(c)
		return ran(r), nil
	}
	toolPlayground = func(*kube.Client, string) (string, error) {
		if uid := f.uid[StepPlayground]; uid != "foreign" {
			return uid, nil
		}
		return "", nil
	}
	runPlayground = func(_ *kube.Client, r types.PlaygroundRequest, _ func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		return ran(r), nil
	}
	sampleStates = func(*kube.Client, string) (*types.MLflowSamplesStatus, error) {
		st := &types.MLflowSamplesStatus{Available: true}
		for _, id := range []string{"training", "mcp-server"} {
			if f.unreadable[id] {
				st.Samples = append(st.Samples, types.SampleStatus{ID: id, Name: "Sample " + id, State: "unknown", Actions: []string{}})
				continue
			}
			if f.samplesIn[id] {
				st.Samples = append(st.Samples, types.SampleStatus{ID: id, Name: "Sample " + id, State: "present", Actions: []string{"remove"}, Identity: f.identity[id], Parts: partsOf(f.identity[id])})
			} else {
				st.Samples = append(st.Samples, types.SampleStatus{ID: id, State: "absent", Actions: []string{"add"}})
			}
		}
		return st, nil
	}
	runSamples = func(_ *kube.Client, r types.MLflowSamplesRequest, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		res := ran(r)
		// Each sample the action made reports its step's success (as
		// RunSamples does), also when a cancel stopped it after that.
		for _, id := range r.Samples {
			if r.Action == "add" && f.samplesIn[id] && !f.addFailed[id] {
				emit(types.UpdateStepEvent{Step: id, Status: "success"})
			} else if r.Action == "add" {
				emit(types.UpdateStepEvent{Step: id, Status: "failed"})
			}
		}
		return res, nil
	}
	return f
}

func projectStepOf(t *testing.T, steps []Step, id string) Step {
	t.Helper()
	for _, s := range steps {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no step %s", id)
	return Step{}
}

// The requests a project recipe sends: Clean up never deletes data (no
// typed volume, the workbench's storage kept) and names only the run's
// model; a model is set up inside the cluster only, token authentication
// off.
func TestProjectRecipe_RequestBodies(t *testing.T) {
	f := installProjectSeams(t)
	c := testClient()
	all := []string{"project-s3", "project-pipeline-server", "workbench", "model", "playground", "mlflow-samples"}
	setup := ProjectSteps(types.ProjectRecipe{Project: "p", Steps: all, Model: "qwen35-2b"})
	if _, err := projectStepOf(t, setup, StepModel).Run(c, &State{}, func(types.UpdateStepEvent) {}); err != nil {
		t.Fatal(err)
	}
	if m := f.requests[0].(types.ProjectModelRequest); m.Exposure != serving.ExposureInternal || m.TokenAuth || m.Action != serving.ProjectModelSetup || m.Model != "qwen35-2b" {
		t.Fatalf("model setup %+v", m)
	}
	f.requests = nil
	f.samplesIn = map[string]bool{"training": true}
	cleanup := ProjectSteps(types.ProjectRecipe{Project: "p", Steps: all, Model: "qwen35-2b", Cleanup: true, Samples: []string{"training"}, SampleIdentities: map[string]string{"training": "experiment=7,model=1700000000000"}, ConfirmWorkbenches: map[string]string{"wb": "wb-uid"}})
	for _, s := range cleanup {
		if _, err := s.Run(c, &State{}, func(types.UpdateStepEvent) {}); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range f.requests {
		switch r := r.(type) {
		case types.ProjectStorageRequest:
			if r.Action != "delete" || r.DeleteData != "" || r.DeleteDataUID != "" {
				t.Errorf("storage removal %+v", r)
			}
		case types.WorkbenchRequest:
			if r.Action != "teardown" || r.DeleteStorage {
				t.Errorf("workbench removal %+v", r)
			}
		case types.ProjectModelRequest:
			if r.Action != serving.ProjectModelTeardown || r.Model != "qwen35-2b" || !f.skipped {
				t.Errorf("model removal %+v", r)
			}
		case types.MLflowSamplesRequest:
			if r.Action != "remove" || !slices.Equal(r.Samples, []string{"training"}) {
				t.Errorf("samples removal %+v", r)
			}
		case types.PlaygroundRequest:
			if r.Action != "teardown" {
				t.Errorf("playground removal %+v", r)
			}
		case types.ProjectPipelineServerRequest:
			if r.Action != "teardown" || r.ConfirmWorkbenches["wb"] != "wb-uid" {
				t.Errorf("pipeline server removal %+v", r)
			}
		}
	}
	if len(f.requests) != len(all) {
		t.Fatalf("%d removals", len(f.requests))
	}
}

// Parts the tool did not make block a setup; Clean up removes a part only
// while the object the run made (its UID) is there: gone, or made again
// since (another UID), it is left unchanged.
func TestProjectRecipe_UnownedAndRemadeParts(t *testing.T) {
	f := installProjectSeams(t)
	c := testClient()
	all := []string{"project-s3", "project-pipeline-server", "workbench", "model", "playground"}
	setup := ProjectSteps(types.ProjectRecipe{Project: "p", Steps: all, Model: "qwen35-2b"})
	for _, id := range []string{"project-s3", "workbench", "model"} {
		f.uid = map[string]string{id: "foreign"}
		chk, err := projectStepOf(t, setup, id).Check(c, &State{})
		if err != nil || chk.Blocked == "" {
			t.Errorf("%s not made by the tool: %+v %v", id, chk, err)
		}
	}
	for _, id := range []string{"project-pipeline-server", "playground"} {
		f.uid = map[string]string{id: "foreign"}
		if chk, err := projectStepOf(t, setup, id).Check(c, &State{}); err != nil || chk.Done {
			t.Errorf("%s: another one is not the tool's: %+v %v", id, chk, err)
		}
	}
	parts := []types.RecipeCreatedPart{}
	for _, id := range all {
		parts = append(parts, types.RecipeCreatedPart{Part: id, UID: "made-" + id})
	}
	cleanup := ProjectSteps(types.ProjectRecipe{Project: "p", Steps: all, Model: "qwen35-2b", Cleanup: true, Parts: parts})
	for _, id := range all {
		step := projectStepOf(t, cleanup, id)
		for _, tc := range []struct {
			uid  string
			done bool
			note string
		}{{"made-" + id, false, ""}, {"remade", true, "left unchanged"}, {"", true, "not there"}} {
			f.uid = map[string]string{id: tc.uid}
			chk, err := step.Check(c, &State{})
			if err != nil || chk.Done != tc.done || !strings.Contains(chk.Reason, tc.note) {
				t.Errorf("%s with %q: %+v %v", id, tc.uid, chk, err)
			}
		}
	}
}

// Storage that is set up but not ready says whether it is still starting
// or needs a repair, and who repairs it (rc.2): the reader is on the
// Environment page already.
func TestProjectRecipe_StorageNotReadySaysWhy(t *testing.T) {
	installProjectSeams(t)
	c := testClient()
	for _, tc := range []struct {
		st   types.ProjectStorageStatus
		want string
	}{
		{types.ProjectStorageStatus{Deployed: true, ManagedByTool: true}, "The S3 storage of p is still starting. Resume once it is ready. Nothing was changed."},
		{types.ProjectStorageStatus{Deployed: true, ManagedByTool: true, Missing: []string{"Service nightly-s3"}}, "The S3 storage of p needs a repair (Repair under S3 storage), which an admin of p runs. Resume once it is repaired. Nothing was changed."},
		{types.ProjectStorageStatus{Deployed: true, ManagedByTool: true, NetworkPolicyProblem: "changed"}, "The S3 storage of p needs a repair (Repair under S3 storage), which an admin of p runs. Resume once it is repaired. Nothing was changed."},
	} {
		st := tc.st
		projectStorageStatus = func(*kube.Client, string) *types.ProjectStorageStatus { return &st }
		chk, err := checkProjectS3("p")(c, &State{})
		if err != nil || chk.Blocked != tc.want {
			t.Errorf("%+v: got %+v %v", tc.st, chk, err)
		}
	}
}

// A setup records the part it made as soon as its action ran, whatever
// its outcome: a model whose readiness wait failed, samples of which only
// the first was added before a cancel.
func TestProjectRecipe_RecordsWhatTheActionMade(t *testing.T) {
	f := installProjectSeams(t)
	c := testClient()
	setup := ProjectSteps(types.ProjectRecipe{Project: "p", Steps: []string{"model", "mlflow-samples"}, Model: "qwen35-2b"})
	f.result = &types.OperationResponse{Success: false, Message: "The model did not become ready.", ErrorCode: "timeout"}
	f.afterRun = func() { f.uid[StepModel] = "model-uid" }
	st := &State{}
	if res, _ := projectStepOf(t, setup, StepModel).Run(c, st, func(types.UpdateStepEvent) {}); res.Success {
		t.Fatal("the readiness failure was lost")
	}
	if !slices.Contains(st.Created, types.RecipeCreatedPart{Part: StepModel, UID: "model-uid"}) {
		t.Fatalf("created %v", st.Created)
	}
	f.result = &types.OperationResponse{Success: false, Message: "Cancelled", ErrorCode: "cancelled"}
	made := fmt.Sprintf("experiment=7,model=%d", time.Now().Add(time.Hour).UnixMilli()) // made by the add
	f.identity["training"] = made
	f.afterRun = func() { f.samplesIn["training"] = true }
	st = &State{}
	if res, _ := projectStepOf(t, setup, StepMLflowSamples).Run(c, st, func(types.UpdateStepEvent) {}); res.Success {
		t.Fatal("the cancel was lost")
	}
	if !slices.Equal(st.Created, []types.RecipeCreatedPart{{Part: "mlflow-samples:training", UID: made}}) {
		t.Fatalf("created %v", st.Created)
	}
	// A create left pending (record.CreateTracked kept its pending entry:
	// the object may exist, its part's record holds no UID yet) is not
	// recorded as the run's: no UID is guessed from the object.
	wb := ProjectSteps(types.ProjectRecipe{Project: "p", Steps: []string{"workbench"}})
	f.result = &types.OperationResponse{Success: false, Message: "Cannot record the workbench; it is pending.", ErrorCode: "pending_create"}
	f.afterRun = func() { f.uid[StepWorkbench] = "foreign" }
	st = &State{}
	if _, err := projectStepOf(t, wb, StepWorkbench).Run(c, st, func(types.UpdateStepEvent) {}); err != nil || len(st.Created) != 0 {
		t.Fatalf("a pending create was recorded: %v %v", st.Created, err)
	}
}

// Clean up removes an MLflow sample only while it is the very one the run
// added: its identity (the MLflow objects' IDs and creation times, recorded
// with the part) is the same now. One removed and added again since (by
// anyone: another identity), one recorded without an identity (a run of an
// earlier version), or one MLflow cannot identify now is left unchanged,
// and the Check (the preview) and the removal's message say so.
func TestProjectRecipe_CleanupRemovesOnlyTheSamplesTheRunAdded(t *testing.T) {
	f := installProjectSeams(t)
	c := testClient()
	const training, mcp = "experiment=7,model=1700000000000", "created=1700000000001"
	run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{StepMLflowSamples}},
		CreatedParts: []types.RecipeCreatedPart{{Part: "mlflow-samples:training", UID: training}, {Part: "mlflow-samples:mcp-server", UID: mcp}}}
	spec, ok := ProjectCleanup(run)
	if !ok || !slices.Equal(spec.Samples, []string{"mcp-server", "training"}) || spec.SampleIdentities["training"] != training || spec.SampleIdentities["mcp-server"] != mcp {
		t.Fatalf("clean up %+v", spec)
	}
	// A Clean up of that Clean up carries them on.
	again, _ := ProjectCleanup(&types.RecipeRun{ID: "r2", ProjectRecipe: &spec, Steps: []types.RecipeRunStep{{ID: StepMLflowSamples, Status: types.RecipeStepFailed}}})
	if again.SampleIdentities["training"] != training {
		t.Fatalf("clean up again %+v", again)
	}
	step := projectStepOf(t, ProjectSteps(spec), StepMLflowSamples)
	removed := func() []string {
		t.Helper()
		var out []string
		for _, r := range f.requests {
			out = append(out, r.(types.MLflowSamplesRequest).Samples...)
		}
		f.requests = nil
		return out
	}
	f.samplesIn = map[string]bool{"training": true, "mcp-server": true}

	// Both the run's: removed.
	if chk, err := step.Check(c, &State{}); err != nil || chk.Done || chk.Reason != "" {
		t.Fatalf("check %+v %v", chk, err)
	}
	if res, err := step.Run(c, &State{}, func(types.UpdateStepEvent) {}); err != nil || !res.Success || !slices.Equal(removed(), []string{"training", "mcp-server"}) {
		t.Fatalf("removal %+v %v", res, err)
	}

	// The MCP server was removed and added again since: only training goes.
	f.identity["mcp-server"] = "created=1800000000000"
	chk, _ := step.Check(c, &State{})
	if chk.Done || !strings.Contains(chk.Reason, "Sample mcp-server was added again since the run, so it is left unchanged") {
		t.Fatalf("check %+v", chk)
	}
	res, _ := step.Run(c, &State{}, func(types.UpdateStepEvent) {})
	if got := removed(); !slices.Equal(got, []string{"training"}) || !strings.Contains(res.Message, "Sample mcp-server was added again since the run") {
		t.Fatalf("removed %v: %q", got, res.Message)
	}

	// Neither can be told: MLflow reports no creation time for the MCP
	// server, and training was added again since. Nothing is removed.
	f.identity = map[string]string{"training": "experiment=7,model=1900000000000"}
	chk, _ = step.Check(c, &State{})
	if !chk.Done || !strings.Contains(chk.Reason, "cannot tell whether Sample mcp-server is the one the run added") || !strings.Contains(chk.Reason, "Sample training was added again since") {
		t.Fatalf("check %+v", chk)
	}
	if res, _ := step.Run(c, &State{}, func(types.UpdateStepEvent) {}); len(removed()) != 0 || !res.Success || !strings.Contains(res.Message, "left unchanged") {
		t.Fatalf("removal %+v", res)
	}

	// A run recorded before identities (alpha.3): its samples are left
	// unchanged, saying why, never deleted by name.
	f.identity = map[string]string{"training": training, "mcp-server": mcp}
	legacy := &types.RecipeRun{ID: "r0", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{StepMLflowSamples}},
		CreatedParts: []types.RecipeCreatedPart{{Part: "mlflow-samples:training"}}}
	spec, ok = ProjectCleanup(legacy)
	if !ok || !slices.Equal(spec.Samples, []string{"training"}) || spec.SampleIdentities != nil {
		t.Fatalf("legacy clean up %+v", spec)
	}
	step = projectStepOf(t, ProjectSteps(spec), StepMLflowSamples)
	chk, _ = step.Check(c, &State{})
	if !chk.Done || !strings.Contains(chk.Reason, "this tool cannot tell whether Sample training is the one the run added, so it is left unchanged (remove it on the MLflow tab if not needed)") {
		t.Fatalf("legacy check %+v", chk)
	}
	if res, _ := step.Run(c, &State{}, func(types.UpdateStepEvent) {}); len(removed()) != 0 || !res.Success {
		t.Fatalf("legacy removal %+v", res)
	}
}

// partsOf is a SampleStatus's Parts as an Identity says them (nil for "").
func partsOf(identity string) map[string]string {
	if identity == "" {
		return nil
	}
	out := map[string]string{}
	for p := range strings.SplitSeq(identity, ",") {
		k, v, _ := strings.Cut(p, "=")
		out[k] = v
	}
	return out
}

// A Clean up retry after the training sample's model was deleted, whose
// read of the experiment left (the only object left) answers 503: the
// sample reads as unknown, never as gone. The step is not done (it fails,
// so Clean up again reads it again) and removes nothing.
func TestProjectRecipe_CleanupSampleReadErrorIsNotGone(t *testing.T) {
	f := installProjectSeams(t)
	c := testClient()
	spec := types.ProjectRecipe{Project: "p", Steps: []string{StepMLflowSamples}, Cleanup: true, Samples: []string{"training"},
		SampleIdentities: map[string]string{"training": "experiment=7,model=1700000000000"}}
	step := projectStepOf(t, ProjectSteps(spec), StepMLflowSamples)
	f.unreadable = map[string]bool{"training": true}
	chk, err := step.Check(c, &State{})
	if err != nil || chk.Done || !strings.Contains(chk.Blocked, "Cannot read Sample training in MLflow now") {
		t.Fatalf("check %+v %v", chk, err)
	}
	res, err := step.Run(c, &State{}, func(types.UpdateStepEvent) {})
	if err != nil || res.Success || res.ErrorCode != "unknown" || len(f.requests) != 0 {
		t.Fatalf("removal %+v %v; requests %v", res, err, f.requests)
	}
}

// MLflow not available: an Add stops without "Resume tries again" (the
// card says what Resume can do), a Clean up names Clean up again, which it
// offers instead of Resume (rc.2).
func TestProjectRecipe_SamplesWithoutMLflowSayWhatGoesOn(t *testing.T) {
	installProjectSeams(t)
	c := testClient()
	sampleStates = func(*kube.Client, string) (*types.MLflowSamplesStatus, error) {
		return &types.MLflowSamplesStatus{Reason: "MLflow is not ready.", Samples: []types.SampleStatus{}}, nil
	}
	add := projectStepOf(t, ProjectSteps(types.ProjectRecipe{Project: "p", Steps: []string{StepMLflowSamples}}), StepMLflowSamples)
	res, err := add.Run(c, &State{}, func(types.UpdateStepEvent) {})
	if err != nil || res.Success || res.Message != "MLflow is not ready. Nothing was changed." {
		t.Errorf("add: %+v %v", res, err)
	}
	spec := types.ProjectRecipe{Project: "p", Steps: []string{StepMLflowSamples}, Cleanup: true, Samples: []string{"training"},
		SampleIdentities: map[string]string{"training": "experiment=7,model=1700000000000"}}
	remove := projectStepOf(t, ProjectSteps(spec), StepMLflowSamples)
	res, err = remove.Run(c, &State{}, func(types.UpdateStepEvent) {})
	if err != nil || res.Success || res.Message != "MLflow is not ready. Nothing was removed; Clean up again once MLflow is available." {
		t.Errorf("remove: %+v %v", res, err)
	}
}

// MLflow not deployed (its CR read answered NotFound, rc.2): the Clean
// up's sample data check is done with a note that says the data cannot be
// reached and was not checked, never that it was removed or is gone, and
// nothing is removed. Every other reason MLflow cannot be used (not ready,
// being deleted, a failed read) still stops the step, removing nothing.
func TestProjectRecipe_CleanupSkipsSamplesOnlyWhenMLflowIsNotDeployed(t *testing.T) {
	f := installProjectSeams(t)
	c := testClient()
	spec := types.ProjectRecipe{Project: "p", Steps: []string{StepMLflowSamples}, Cleanup: true, Samples: []string{"training"},
		SampleIdentities: map[string]string{"training": "experiment=7,model=1700000000000"}}
	step := projectStepOf(t, ProjectSteps(spec), StepMLflowSamples)
	sampleStates = func(*kube.Client, string) (*types.MLflowSamplesStatus, error) {
		return &types.MLflowSamplesStatus{Reason: "MLflow is not deployed on this cluster. A cluster-admin sets it up.", NotDeployed: true, Samples: []types.SampleStatus{}}, nil
	}
	chk, err := step.Check(c, &State{})
	want := "MLflow is not deployed on this cluster, so this run's sample data cannot be reached and was not checked. Data MLflow kept on its own volume was deleted with it. Nothing was removed here."
	if err != nil || !chk.Done || chk.Blocked != "" || chk.Note != want || chk.Reason != "cannot be reached while MLflow is not deployed; skipped" {
		t.Fatalf("not deployed: %+v %v", chk, err)
	}
	for _, tc := range []struct {
		name string
		st   *types.MLflowSamplesStatus
		err  error
	}{
		{"not ready", &types.MLflowSamplesStatus{Reason: "MLflow is not ready.", Samples: []types.SampleStatus{}}, nil},
		{"being deleted", &types.MLflowSamplesStatus{Reason: "MLflow is being deleted.", Samples: []types.SampleStatus{}}, nil},
		{"no address", &types.MLflowSamplesStatus{Reason: "This MLflow reports no https address in its CR (status.url).", Samples: []types.SampleStatus{}}, nil},
		{"read error", nil, errors.New("read the MLflow CR: 503")},
	} {
		sampleStates = func(*kube.Client, string) (*types.MLflowSamplesStatus, error) { return tc.st, tc.err }
		chk, err := step.Check(c, &State{})
		if chk.Done || chk.Note != "" {
			t.Errorf("%s: check %+v %v", tc.name, chk, err)
		}
		if tc.err != nil {
			if err == nil {
				t.Errorf("%s: no error", tc.name)
			}
			continue
		}
		res, err := step.Run(c, &State{}, func(types.UpdateStepEvent) {})
		if err != nil || res.Success {
			t.Errorf("%s: run %+v %v", tc.name, res, err)
		}
	}
	if len(f.requests) != 0 {
		t.Errorf("removed: %v", f.requests)
	}
}

// Only what this run's Add made is the run's: a sample another MLflow
// client made between the recipe's read and its Add (the Add then finds
// it there and succeeds; its creation time is before the Add started), or
// one whose add step failed, is not claimed, so Clean up leaves it.
func TestProjectRecipe_AddClaimsOnlyWhatItMade(t *testing.T) {
	f := installProjectSeams(t)
	c := testClient()
	step := projectStepOf(t, ProjectSteps(types.ProjectRecipe{Project: "p", Steps: []string{StepMLflowSamples}}), StepMLflowSamples)
	before := fmt.Sprintf("experiment=7,model=%d", time.Now().Add(-time.Minute).UnixMilli())
	for _, tc := range []struct {
		name     string
		identity string
		failed   bool
	}{
		{"made by another client before the add", before, false},
		{"its add failed", fmt.Sprintf("experiment=7,model=%d", time.Now().Add(time.Hour).UnixMilli()), true},
		{"no creation time", "", false},
	} {
		f.samplesIn, f.result = map[string]bool{}, nil
		f.identity = map[string]string{"training": tc.identity}
		f.addFailed = map[string]bool{"training": tc.failed}
		f.afterRun = func() { f.samplesIn["training"] = true }
		st := &State{}
		if _, err := step.Run(c, st, func(types.UpdateStepEvent) {}); err != nil {
			t.Fatal(err)
		}
		run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", Steps: []string{StepMLflowSamples}}, CreatedParts: st.Created}
		if _, cleanup := ProjectCleanup(run); len(st.Created) != 0 || cleanup {
			t.Errorf("%s: claimed %v (clean up offered %v)", tc.name, st.Created, cleanup)
		}
	}
}
