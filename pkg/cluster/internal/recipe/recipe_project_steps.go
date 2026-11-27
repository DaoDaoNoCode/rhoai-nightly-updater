package recipe

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/features"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/mlflow"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/workbench"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Project recipes (the non-admin design, section 1, row "Project recipe";
// B7): steps in one existing data science project, each the Environment
// page's project action for that part, called with the same request body
// the page sends (types.ProjectRecipe). The runner (pkg/api) passes the
// project action's gate again before each step, with the signed-in user's
// token: the steps carry the action (Step.Action) and the object it names
// (Step.Target). Nothing here reaches anything outside the project but
// through those actions, which already run for users.
//
// The steps run one after the other, in projectStepOrder: the project's
// storage before its pipeline server, the pipeline server before the
// workbench (which then gets its Connection), the model before the
// playground (which uses the project's models). A step whose part is set
// up already is skipped (its Check). A step that sets its part up records
// it as the run's (State.Created: the step ID, or "mlflow-samples:<id>"
// per sample it added), and Clean up (ProjectCleanup) removes only those
// parts, each through the page's own removal.

// The project steps that are not also steps of environment recipes.
const (
	StepProjectS3             = "project-s3"
	StepProjectPipelineServer = "project-pipeline-server"
)

// projectStepOrder is the run order of the project steps.
var projectStepOrder = []string{StepProjectS3, StepProjectPipelineServer, StepWorkbench, StepModel, StepPlayground, StepMLflowSamples}

// projectStepDef is a project step: its titles and the project actions
// (pkg/cluster ProjectActions IDs) of its setup and its removal.
type projectStepDef struct {
	title, removeTitle string
	setup, remove      string
	typical, most      time.Duration
}

var projectStepDefs = map[string]projectStepDef{
	StepProjectS3:             {"Project S3 storage", "Remove the project S3 storage", "project-s3.setup", "project-s3.delete", time.Minute, 10 * time.Minute},
	StepProjectPipelineServer: {"Pipeline server on the project storage", "Remove the pipeline server", "project-pipeline-server.setup", "project-pipeline-server.teardown", 2 * time.Minute, 15 * time.Minute},
	StepWorkbench:             {"Workbench", "Remove the workbench", "workbench.setup", "workbench.teardown", 30 * time.Second, 15 * time.Minute},
	StepModel:                 {"Model", "Remove the model", "models.setup", "models.teardown", 5 * time.Minute, 15 * time.Minute},
	StepPlayground:            {"Playground", "Remove the playground", "playground.setup", "playground.teardown", 2 * time.Minute, 9 * time.Minute},
	StepMLflowSamples:         {"MLflow samples", "Remove the MLflow samples", "mlflow-samples.add", "mlflow-samples.remove", time.Minute, 15 * time.Minute},
}

// clusterStepNames are the environment recipes' steps, which act outside
// one project: a project recipe that names one is refused, saying what it
// is.
var clusterStepNames = map[string]string{
	StepRHOAI:               "Installing or updating RHOAI",
	StepDSC:                 "The DataScienceCluster",
	StepProject:             "Creating a project",
	StepPrerequisites:       "What the features need on the cluster",
	StepPipelinesPrereq:     "What pipelines need on the cluster",
	StepMLflowPrereq:        "What MLflow needs on the cluster",
	StepPlaygroundPrereq:    "What the playground needs on the cluster",
	StepModelRegistryPrereq: "What the model registry needs on the cluster",
	StepS3:                  "The cluster's shared S3 storage",
	StepPipelineServer:      "A pipeline server on the cluster's shared S3 storage",
	StepMLflow:              "Setting up MLflow",
	StepMaaS:                "Models as a Service",
	StepModelsPrereq:        "What a model's access needs (the inference gateway)",
	StepMaaSPublish:         "Publishing a model through Models as a Service",
	StepModelRegistry:       "The model registry",
	StepKueuePrereq:         "Distributed workloads (Kueue)",
	StepKueue:               "Distributed workloads (Kueue)",
	StepDashboardDev:        "Dashboard Dev",
}

// sampleCreatedPrefix starts the created part of an MLflow sample a run
// added: "mlflow-samples:<sample id>".
const sampleCreatedPrefix = StepMLflowSamples + ":"

// ProjectStepCatalog is the steps a project recipe offers, in run order.
func ProjectStepCatalog() []types.ProjectRecipeStep {
	out := make([]types.ProjectRecipeStep, 0, len(projectStepOrder))
	for _, id := range projectStepOrder {
		d := projectStepDefs[id]
		out = append(out, types.ProjectRecipeStep{ID: id, Title: d.title, Action: d.setup})
	}
	return out
}

// ValidateProjectRecipe checks a project recipe's request strictly: at
// least one step, each a project step named once (a cluster step is
// refused, saying what it is), and the model a catalog model when the
// model step is chosen ("" is the catalog's default), none otherwise. It
// returns the recipe with its steps in run order and the model's catalog
// name. The project's name is the caller's to check.
func ValidateProjectRecipe(req types.ProjectRecipeRequest) (types.ProjectRecipe, []types.RecipeProblem) {
	spec := types.ProjectRecipe{Project: req.Project}
	var problems []types.RecipeProblem
	add := func(field, msg string) { problems = append(problems, types.RecipeProblem{Field: field, Message: msg}) }
	switch {
	case len(req.Steps) == 0:
		add("steps", "Choose at least one step.")
	case len(req.Steps) > 2*len(projectStepOrder):
		add("steps", fmt.Sprintf("A project recipe has at most %d steps.", len(projectStepOrder)))
		return spec, problems
	}
	seen := map[string]bool{}
	for i, id := range req.Steps {
		field := fmt.Sprintf("steps[%d]", i)
		_, known := projectStepDefs[id]
		switch {
		case seen[id]:
			add(field, fmt.Sprintf("Step %s is listed twice.", id))
		case clusterStepNames[id] != "":
			add(field, fmt.Sprintf("%s (step %s) is a cluster step: a cluster-admin runs it in an environment recipe. A project recipe runs only steps inside the project.", clusterStepNames[id], id))
		case !known:
			add(field, fmt.Sprintf("%q is not a step of a project recipe (its steps: %s).", kube.TruncateText(id, 64), strings.Join(projectStepOrder, ", ")))
		}
		seen[id] = true
	}
	if seen[StepModel] {
		entry, ok := serving.CatalogEntry(req.Model)
		if !ok {
			add("model", fmt.Sprintf("%q is not a model of this tool's catalog.", kube.TruncateText(req.Model, 64)))
		}
		spec.Model = entry.Name
	} else if req.Model != "" {
		add("model", "A model is named, but the model step is not chosen.")
	}
	for _, id := range projectStepOrder {
		if seen[id] {
			spec.Steps = append(spec.Steps, id)
		}
	}
	return spec, problems
}

// ProjectSteps are the steps of a project recipe run, one after the
// other: its setups in run order, or for a Clean up (spec.Cleanup) the
// removals in the reverse order.
func ProjectSteps(spec types.ProjectRecipe) []Step {
	ids := slices.Clone(spec.Steps)
	if spec.Cleanup {
		slices.Reverse(ids)
	}
	var steps []Step
	prev := ""
	for _, id := range ids {
		d, ok := projectStepDefs[id]
		if !ok {
			continue // ValidateProjectRecipe refused it
		}
		st := Step{ID: id, Title: d.title, Typical: d.typical, Max: d.most, Action: d.setup}
		if spec.Cleanup {
			st.Title, st.Action = d.removeTitle, d.remove
		}
		if id == StepModel {
			st.Target = spec.Model
			if entry, ok := serving.CatalogEntry(spec.Model); ok {
				st.Title += " " + entry.DisplayName
			}
		}
		st.Check, st.Run = projectStepFuncs(id, spec)
		if prev != "" {
			st.After = []string{prev}
		}
		prev = id
		steps = append(steps, st)
	}
	return steps
}

// ProjectCreatedSteps are the steps whose parts a run recorded as its own
// (its created parts), in run order; a Clean up run's steps that have not
// ended well. Nil for a Clean up that succeeded.
func ProjectCreatedSteps(run *types.RecipeRun) []string {
	if run == nil || run.ProjectRecipe == nil {
		return nil
	}
	if run.ProjectRecipe.Cleanup {
		var out []string
		for _, s := range run.Steps {
			if s.Status != types.RecipeStepSuccess && s.Status != types.RecipeStepSkipped {
				out = append(out, s.ID)
			}
		}
		slices.SortFunc(out, byRunOrder)
		return out
	}
	set := map[string]bool{}
	for _, p := range run.CreatedParts {
		id, _, _ := strings.Cut(p.Part, ":")
		if _, ok := projectStepDefs[id]; ok {
			set[id] = true
		}
	}
	var out []string
	for _, id := range projectStepOrder {
		if set[id] {
			out = append(out, id)
		}
	}
	return out
}

func byRunOrder(a, b string) int {
	return slices.Index(projectStepOrder, a) - slices.Index(projectStepOrder, b)
}

// ProjectCleanup is the Clean up of run: a run that removes the parts run
// recorded as its own, false when there are none. Clean up of a Clean up
// run that did not end well is that run again (its steps not done).
func ProjectCleanup(run *types.RecipeRun) (types.ProjectRecipe, bool) {
	steps := ProjectCreatedSteps(run)
	if len(steps) == 0 {
		return types.ProjectRecipe{}, false
	}
	p := run.ProjectRecipe
	spec := types.ProjectRecipe{Project: p.Project, ProjectUID: p.ProjectUID, Steps: steps, Model: p.Model, Cleanup: true, CleanupOf: run.ID}
	if p.Cleanup {
		spec.CleanupOf, spec.Samples = p.CleanupOf, slices.Clone(p.Samples)
		return spec, true
	}
	for _, part := range run.CreatedParts {
		if id, ok := strings.CutPrefix(part.Part, sampleCreatedPrefix); ok {
			spec.Samples = append(spec.Samples, id)
		}
	}
	slices.Sort(spec.Samples)
	return spec, true
}

// Indirection for the project steps' reads and actions; tests replace them.
var (
	projectStorageStatus = storage.GetProjectStorageStatus
	runProjectStorage    = storage.RunProjectStorage
	projectDSPAs         = storage.ListProjectDSPAs
	pipelineRecord       = storage.ReadPipelineRecord
	runProjectPipeline   = storage.RunProjectPipelineServer
	toolNotebook         = workbench.ToolNotebook
	toolPlayground       = features.ToolPlaygroundServerUID
	sampleStates         = mlflow.SampleStates
	toolModel            = serving.ReadToolModel
	modelsRecord         = serving.ReadModelsRecord
	runProjectModel      = serving.RunProjectModel
)

type (
	checkFunc func(*kube.Client, *State) (Check, error)
	runFunc   func(*kube.Client, *State, func(types.UpdateStepEvent)) (*types.OperationResponse, error)
)

// projectStepFuncs are the Check and Run of step id of spec.
func projectStepFuncs(id string, spec types.ProjectRecipe) (checkFunc, runFunc) {
	p := spec.Project
	if spec.Cleanup {
		switch id {
		case StepProjectS3:
			return removalCheck(func(c *kube.Client) (bool, error) { return projectS3Present(c, p) }), func(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				// The data volume is kept: deleting it is the page's
				// typed confirmation, never a recipe's.
				return runProjectStorage(c, types.ProjectStorageRequest{Project: p, Action: "delete"}, emit)
			}
		case StepProjectPipelineServer:
			return removalCheck(func(c *kube.Client) (bool, error) { return projectPipelinePresent(c, p) }), func(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				return runProjectPipeline(c, types.ProjectPipelineServerRequest{Project: p, Action: "teardown"}, emit)
			}
		case StepWorkbench:
			return removalCheck(func(c *kube.Client) (bool, error) { return projectWorkbenchPresent(c, p) }), func(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				// Its storage is kept, as the page's Delete keeps it.
				return runWorkbench(c, types.WorkbenchRequest{Action: "teardown", Project: p}, emit)
			}
		case StepModel:
			return removalCheck(func(c *kube.Client) (bool, error) { return projectModelPresent(c, p, spec.Model) }), func(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				return runProjectModel(c, types.ProjectModelRequest{Action: serving.ProjectModelTeardown, Project: p, Model: spec.Model}, emit)
			}
		case StepPlayground:
			return removalCheck(func(c *kube.Client) (bool, error) { return projectPlaygroundPresent(c, p) }), func(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				return runPlayground(c, types.PlaygroundRequest{Action: "teardown", Project: p}, emit)
			}
		case StepMLflowSamples:
			return checkRemoveSamples(p, spec.Samples), runRemoveSamples(p, spec.Samples)
		}
		return nil, nil
	}
	switch id {
	case StepProjectS3:
		return checkProjectS3(p), created(id, func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
			return runProjectStorage(c, types.ProjectStorageRequest{Project: p, Action: "setup"}, emit)
		})
	case StepProjectPipelineServer:
		return presenceCheck(func(c *kube.Client) (bool, error) { return projectPipelinePresent(c, p) }, "The pipeline server on the project storage is set up in "+p+"."),
			created(id, func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				return runProjectPipeline(c, types.ProjectPipelineServerRequest{Project: p, Action: "setup"}, emit)
			})
	case StepWorkbench:
		return checkProjectWorkbench(p), created(id, func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
			return runWorkbench(c, types.WorkbenchRequest{Action: "setup", Project: p}, emit)
		})
	case StepModel:
		return checkProjectModel(p, spec.Model), created(id, func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
			// Reached inside the cluster only, token authentication off:
			// the one way a project model action sets a model up.
			return runProjectModel(c, types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: p, Model: spec.Model, Exposure: serving.ExposureInternal}, emit)
		})
	case StepPlayground:
		return checkProjectPlayground(p), created(id, func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
			return runPlayground(c, types.PlaygroundRequest{Action: "setup", Project: p}, emit)
		})
	case StepMLflowSamples:
		return checkProjectSamples(p), runAddSamples(p)
	}
	return nil, nil
}

// created runs a setup and, when it succeeded, records the step's part as
// the run's own: Check found it not set up, so this run made it.
func created(id string, run func(*kube.Client, func(types.UpdateStepEvent)) (*types.OperationResponse, error)) runFunc {
	return func(c *kube.Client, s *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		res, err := run(c, emit)
		if err == nil && res != nil && res.Success {
			s.AddCreated(types.RecipeCreatedPart{Part: id})
		}
		return res, err
	}
}

// presenceCheck is done when present says the tool's part is there.
func presenceCheck(present func(*kube.Client) (bool, error), reason string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		ok, err := present(c)
		if err != nil || !ok {
			return Check{}, err
		}
		return Check{Done: true, Reason: reason}, nil
	}
}

// removalCheck is done when the tool's part is gone already.
func removalCheck(present func(*kube.Client) (bool, error)) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		ok, err := present(c)
		if err != nil || ok {
			return Check{}, err
		}
		return Check{Done: true, Reason: "it is not there any more."}, nil
	}
}

// --- Project S3 storage ------------------------------------------------------

// checkProjectS3: the tool's storage is ready → done; objects the tool did
// not record, a storage being deleted, or one that is not ready (Repair on
// the page) block.
func checkProjectS3(project string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		st := projectStorageStatus(c, project)
		switch {
		case st.Problem != "":
			return Check{}, errors.New(st.Problem)
		case st.Terminating:
			return blockedAt(fmt.Sprintf("The S3 storage of %s is being deleted. Resume once it is gone. Nothing was changed.", project)), nil
		case st.Deployed && !st.ManagedByTool:
			return blockedAt(fmt.Sprintf("Project %s has S3 storage objects this tool did not record; the recipe does not change them. Nothing was changed.", project)), nil
		case st.Deployed && st.Ready:
			return Check{Done: true, Reason: fmt.Sprintf("The S3 storage of %s is ready.", project)}, nil
		case st.Deployed:
			return blockedAt(fmt.Sprintf("The S3 storage of %s is set up but not ready (%s). Repair it on the Environment page, then Resume. Nothing was changed.", project, kube.FirstNonEmpty(st.Message, "no reason given"))), nil
		}
		return Check{}, nil
	}
}

// projectS3Present: one of the tool's storage objects is in the project.
func projectS3Present(c *kube.Client, project string) (bool, error) {
	st := projectStorageStatus(c, project)
	if st.Problem != "" {
		return false, errors.New(st.Problem)
	}
	return st.Deployed && st.ManagedByTool, nil
}

// --- Pipeline server on the project storage ---------------------------------

// projectPipelinePresent: the tool's pipeline server, recorded on the
// project's storage, is in the project and not being deleted. Another
// pipeline server is not (its setup refuses it, saying why).
func projectPipelinePresent(c *kube.Client, project string) (bool, error) {
	dspas, err := projectDSPAs(c, project)
	if errors.Is(err, storage.ErrDSPACRDMissing) || err == nil && len(dspas) == 0 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the pipeline servers in %s: %w", project, err)
	}
	rec, err := pipelineRecord(c)
	if err != nil {
		return false, fmt.Errorf("read this tool's record of pipeline servers: %w", err)
	}
	for _, d := range dspas {
		if d.Meta.Name == storage.DSPAName && rec.OwnsOnProjectStorage(d.Meta) && !d.Meta.Terminating() {
			return true, nil
		}
	}
	return false, nil
}

// --- Workbench ---------------------------------------------------------------

// checkProjectWorkbench: the tool's workbench is there → done; one of its
// name the tool did not create, or one being deleted, blocks. What a new
// workbench needs (an image, a hardware profile) its setup checks.
func checkProjectWorkbench(project string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		found, owned, terminating, err := toolNotebook(c, project)
		switch {
		case err != nil:
			return Check{}, fmt.Errorf("read the workbench in %s: %w", project, err)
		case !found:
			return Check{}, nil
		case !owned:
			return blockedAt(fmt.Sprintf("Project %s has a workbench %s that this tool did not create; the recipe does not change it. Nothing was changed.", project, workbench.Name)), nil
		case terminating:
			return blockedAt(fmt.Sprintf("Workbench %s in %s is being deleted. Resume once it is gone. Nothing was changed.", workbench.Name, project)), nil
		}
		return Check{Done: true, Reason: fmt.Sprintf("Workbench %s in %s is set up.", workbench.Name, project)}, nil
	}
}

func projectWorkbenchPresent(c *kube.Client, project string) (bool, error) {
	found, owned, terminating, err := toolNotebook(c, project)
	if err != nil {
		return false, fmt.Errorf("read the workbench in %s: %w", project, err)
	}
	return found && owned && !terminating, nil
}

// --- Model -------------------------------------------------------------------

// modelIn reads the catalog model name in project: found, and whether
// this tool's record owns it.
func modelIn(c *kube.Client, project, name string) (found, owned, terminating bool, err error) {
	obj, found, err := toolModel(c, project, name)
	if err != nil || !found {
		return false, false, false, err
	}
	rec, err := modelsRecord(c)
	if err != nil {
		return true, false, false, fmt.Errorf("read this tool's record of models: %w", err)
	}
	return true, rec.Owns(obj.Metadata), obj.Metadata.Terminating(), nil
}

// checkProjectModel: the tool's model is there → done; one of that name
// the tool did not create, or one being deleted, blocks.
func checkProjectModel(project, name string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		found, owned, terminating, err := modelIn(c, project, name)
		switch {
		case err != nil:
			return Check{}, err
		case !found:
			return Check{}, nil
		case !owned:
			return blockedAt(fmt.Sprintf("Project %s already has an LLMInferenceService named %s that this tool did not create; the recipe does not change it. Nothing was changed.", project, name)), nil
		case terminating:
			return blockedAt(fmt.Sprintf("The model %s in %s is being deleted. Resume once it is gone. Nothing was changed.", name, project)), nil
		}
		return Check{Done: true, Reason: fmt.Sprintf("Model %s is set up in %s.", name, project)}, nil
	}
}

func projectModelPresent(c *kube.Client, project, name string) (bool, error) {
	found, owned, terminating, err := modelIn(c, project, name)
	return found && owned && !terminating, err
}

// --- Playground --------------------------------------------------------------

// checkProjectPlayground: the tool's playground server (by its recorded
// UID) is in the project → done. Another playground, or what the
// playground needs, its setup checks and refuses, saying why.
func checkProjectPlayground(project string) checkFunc {
	return presenceCheck(func(c *kube.Client) (bool, error) { return projectPlaygroundPresent(c, project) }, "The playground is set up in "+project+".")
}

func projectPlaygroundPresent(c *kube.Client, project string) (bool, error) {
	uid, err := toolPlayground(c, project)
	if err != nil {
		return false, fmt.Errorf("read the playground in %s: %w", project, err)
	}
	return uid != "", nil
}

// --- MLflow samples ----------------------------------------------------------

// projectSamples reads the samples of project as an add or remove finds
// them (mlflow.SampleStates).
func projectSamples(c *kube.Client, project string) (*types.MLflowSamplesStatus, error) {
	st, err := sampleStates(c, project)
	if err != nil {
		return nil, fmt.Errorf("read the MLflow samples in %s: %w", project, err)
	}
	return st, nil
}

// checkProjectSamples: nothing left to add, every sample's state read →
// done.
func checkProjectSamples(project string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		st, err := projectSamples(c, project)
		if err != nil || !st.Available {
			return Check{}, err // Run says why MLflow cannot take them
		}
		ids, repairs, unknown := addableSamples(st)
		if len(ids) > 0 || len(unknown) > 0 {
			return Check{}, nil
		}
		return Check{Done: true, Reason: samplesInMessage(project, repairs)}, nil
	}
}

// runAddSamples is the MLflow tab's Add all in the project; each sample it
// added is recorded as the run's.
func runAddSamples(project string) runFunc {
	return func(c *kube.Client, s *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		st, err := projectSamples(c, project)
		if err != nil {
			return fail(fmt.Sprintf("Cannot read the MLflow samples in %s: %v. Nothing was changed.", project, err), kube.ErrorCodeOr(err, "prerequisites"))
		}
		if !st.Available {
			return fail(kube.FirstNonEmpty(st.Reason, "MLflow is not ready.")+" Nothing was changed; Resume tries again.", "prerequisites")
		}
		ids, repairs, unknown := addableSamples(st)
		res := &types.OperationResponse{Success: true, Message: samplesInMessage(project, repairs)}
		if len(ids) > 0 {
			if res, err = runSamples(c, types.MLflowSamplesRequest{Project: project, Action: "add", Samples: ids}, emit); err != nil || res == nil || !res.Success {
				return res, err
			}
			for _, id := range ids {
				s.AddCreated(types.RecipeCreatedPart{Part: sampleCreatedPrefix + id})
			}
		}
		if len(unknown) > 0 {
			return &types.OperationResponse{Success: false, Message: fmt.Sprintf("Cannot tell whether these MLflow samples are in %s: %s. Resume checks them again.", project, strings.Join(unknown, "; ")), Logs: res.Logs, ErrorCode: "unknown"}, nil
		}
		return res, nil
	}
}

// removableSamples are the samples of ids whose state allows Remove.
func removableSamples(st *types.MLflowSamplesStatus, ids []string) []string {
	var out []string
	for _, s := range st.Samples {
		if slices.Contains(ids, s.ID) && slices.Contains(s.Actions, "remove") {
			out = append(out, s.ID)
		}
	}
	return out
}

// checkRemoveSamples: none of the samples the run added is left → done.
func checkRemoveSamples(project string, ids []string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		st, err := projectSamples(c, project)
		if err != nil || !st.Available {
			return Check{}, err
		}
		if len(removableSamples(st, ids)) > 0 {
			return Check{}, nil
		}
		return Check{Done: true, Reason: "the samples the run added are not there any more."}, nil
	}
}

// runRemoveSamples is the MLflow tab's Remove of the samples the run
// added, never others.
func runRemoveSamples(project string, ids []string) runFunc {
	return func(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		st, err := projectSamples(c, project)
		if err != nil {
			return fail(fmt.Sprintf("Cannot read the MLflow samples in %s: %v. Nothing was changed.", project, err), kube.ErrorCodeOr(err, "prerequisites"))
		}
		if !st.Available {
			return fail(kube.FirstNonEmpty(st.Reason, "MLflow is not ready.")+" Nothing was changed; Resume tries again.", "prerequisites")
		}
		present := removableSamples(st, ids)
		if len(present) == 0 {
			return &types.OperationResponse{Success: true, Message: "The samples the run added are not there any more."}, nil
		}
		return runSamples(c, types.MLflowSamplesRequest{Project: project, Action: "remove", Samples: present}, emit)
	}
}
