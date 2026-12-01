package recipe

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/features"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/mlflow"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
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
// up already is skipped (its Check). Once a step's action ran, whatever its
// outcome (a failure, a cancel, a readiness wait that ran out), the part it
// made is recorded as the run's (State.Created: the step ID with the UID
// of the object the tool owns now, or "mlflow-samples:<id>" per sample
// that is there now and was not before). Clean up (ProjectCleanup)
// removes only those parts, each through the page's own removal, and only
// while the very object the run made (its UID) is there: one deleted and
// made again since is left unchanged.

// The project steps that are not also steps of environment recipes.
const (
	StepProjectS3             = "project-s3"
	StepProjectPipelineServer = "project-pipeline-server"
)

// projectStepOrder is the run order of the project steps.
var projectStepOrder = []string{StepProjectS3, StepProjectPipelineServer, StepWorkbench, StepModel, StepPlayground, StepMLflowSamples}

// projectStepDef is a project step: its titles, what it sets up in plain
// words (description), the project actions (pkg/cluster ProjectActions
// IDs) of its setup and its removal, how long it usually takes and at
// most, and the steps whose parts its setup needs first.
type projectStepDef struct {
	title, removeTitle string
	description        string
	setup, remove      string
	typical, most      time.Duration
	needs              []string
}

var projectStepDefs = map[string]projectStepDef{
	StepProjectS3: {
		title: "Project S3 storage", removeTitle: "Remove the project S3 storage",
		description: "S3 storage (SeaweedFS) for the project's pipeline server, reachable only inside the cluster.",
		setup:       "project-s3.setup", remove: "project-s3.delete", typical: time.Minute, most: 10 * time.Minute,
	},
	StepProjectPipelineServer: {
		title: "Pipeline server (on the project's S3 storage)", removeTitle: "Remove the pipeline server",
		description: "A pipeline server that keeps its runs on the project's S3 storage, with a connection workbenches can use.",
		setup:       "project-pipeline-server.setup", remove: "project-pipeline-server.teardown", typical: 2 * time.Minute, most: 15 * time.Minute,
		needs: []string{StepProjectS3},
	},
	StepWorkbench: {
		title: "Workbench", removeTitle: "Remove the workbench",
		description: "A Jupyter workbench, " + workbench.Name + ", with its own storage.",
		setup:       "workbench.setup", remove: "workbench.teardown", typical: 30 * time.Second, most: 15 * time.Minute,
	},
	StepModel: {
		title: "Model", removeTitle: "Remove the model",
		description: "A small CPU model of this tool's catalog, reachable only inside the cluster.",
		setup:       "models.setup", remove: "models.teardown", typical: 5 * time.Minute, most: 15 * time.Minute,
	},
	StepPlayground: {
		title: "Playground", removeTitle: "Remove the playground",
		description: "A Gen AI playground with the project's chat models.",
		setup:       "playground.setup", remove: "playground.teardown", typical: 2 * time.Minute, most: 9 * time.Minute,
	},
	StepMLflowSamples: {
		title: "MLflow sample data", removeTitle: "Remove the MLflow sample data",
		description: "Example data in the project's MLflow workspace.",
		setup:       "mlflow-samples.add", remove: "mlflow-samples.remove", typical: time.Minute, most: 15 * time.Minute,
	},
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
// added: "mlflow-samples:<sample id>", with the sample's identity as it was
// then (SampleStatus Identity) as its UID.
const sampleCreatedPrefix = StepMLflowSamples + ":"

// ProjectStepCatalog is the steps a project recipe offers, in run order.
func ProjectStepCatalog() []types.ProjectRecipeStep {
	out := make([]types.ProjectRecipeStep, 0, len(projectStepOrder))
	for _, id := range projectStepOrder {
		d := projectStepDefs[id]
		out = append(out, types.ProjectRecipeStep{
			ID: id, Title: d.title, Action: d.setup, Description: d.description,
			TypicalSeconds: int(d.typical / time.Second), MaxSeconds: int(d.most / time.Second), Needs: slices.Clone(d.needs),
		})
	}
	return out
}

// ValidateProjectRecipe checks a project recipe's request strictly: at
// least one step, each a project step named once (a cluster step is
// refused, saying what it is), and the model a catalog model that is not
// retired when the model step is chosen ("" is the catalog's default),
// none otherwise. It returns the recipe with its steps in run order and
// the model's catalog name. The project's name is the caller's to check.
func ValidateProjectRecipe(req types.ProjectRecipeRequest) (types.ProjectRecipe, []types.RecipeProblem) {
	return validateProjectRecipe(req, false)
}

// ValidateRecordedProjectRecipe is ValidateProjectRecipe for the recipe of
// a recorded run (its Resume, its Clean up), which may name a model
// retired since the run started.
func ValidateRecordedProjectRecipe(req types.ProjectRecipeRequest) (types.ProjectRecipe, []types.RecipeProblem) {
	return validateProjectRecipe(req, true)
}

func validateProjectRecipe(req types.ProjectRecipeRequest, retiredOK bool) (types.ProjectRecipe, []types.RecipeProblem) {
	spec := types.ProjectRecipe{Project: req.Project}
	var problems []types.RecipeProblem
	add := func(field, msg string) { problems = append(problems, types.RecipeProblem{Field: field, Message: msg}) }
	switch {
	case len(req.Steps) == 0:
		add("steps", "Choose at least one step.")
	case len(req.Steps) > len(projectStepOrder):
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
		switch {
		case !ok:
			add("model", fmt.Sprintf("%q is not a model of this tool's catalog.", kube.TruncateText(req.Model, 64)))
		case entry.Retired && !retiredOK:
			add("model", serving.RetiredModelRefusal(entry.Name))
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
			st.Title, st.Action, st.SkipNote = d.removeTitle, d.remove, "Nothing to remove: "
			if id == StepWorkbench {
				// Its Delete keeps the storage (projectStepFuncs).
				st.Target = workbench.TargetKeepStorage
			}
		}
		if id == StepModel {
			st.Target = spec.Model
			if entry, ok := serving.CatalogEntry(spec.Model); ok {
				st.Title += " " + entry.DisplayName
			}
		}
		st.Check, st.Run = projectStepFuncs(id, spec)
		if _, tracked := trackedObjects[id]; tracked && !spec.Cleanup {
			st.Check, st.Prepare = claimingCheck(id, partObjects(spec.Project, spec.Model), st.Check), PlanCreateID(id)
		}
		if prev != "" {
			st.After = []string{prev}
		}
		prev = id
		steps = append(steps, st)
	}
	return steps
}

// ProjectCreatedSteps are the steps whose parts a run recorded as its own
// (its created parts) or may have made (its pending parts), in run order;
// a Clean up run's steps that have not ended well. Nil for a Clean up that
// succeeded.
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
	// A part the run may have made (ResolvePendingParts tells at Clean up).
	for _, p := range run.PendingParts {
		if _, ok := trackedObjects[p.Part]; ok {
			set[p.Part] = true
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
// run that did not end is that run again (its steps not done). It carries
// the model, the samples and the parts' UIDs only for its own steps.
func ProjectCleanup(run *types.RecipeRun) (types.ProjectRecipe, bool) {
	steps := ProjectCreatedSteps(run)
	if len(steps) == 0 {
		return types.ProjectRecipe{}, false
	}
	p := run.ProjectRecipe
	spec := types.ProjectRecipe{Project: p.Project, ProjectUID: p.ProjectUID, Steps: steps, Cleanup: true, CleanupOf: run.ID}
	parts, samples, identities := run.CreatedParts, []string(nil), map[string]string{}
	if p.Cleanup {
		spec.CleanupOf, parts, samples = p.CleanupOf, p.Parts, slices.Clone(p.Samples)
		maps.Copy(identities, p.SampleIdentities)
	} else {
		for _, part := range run.CreatedParts {
			if id, ok := strings.CutPrefix(part.Part, sampleCreatedPrefix); ok {
				samples = append(samples, id)
				if part.UID != "" {
					identities[id] = part.UID
				}
			}
		}
	}
	if slices.Contains(steps, StepModel) {
		spec.Model = p.Model
	}
	if slices.Contains(steps, StepMLflowSamples) {
		spec.Samples = samples
		slices.Sort(spec.Samples)
		if len(identities) > 0 {
			spec.SampleIdentities = identities
		}
	}
	for _, part := range parts {
		if slices.Contains(steps, part.Part) && part.Part != StepMLflowSamples {
			spec.Parts = append(spec.Parts, part)
		}
	}
	return spec, true
}

// partUID is the UID a run recorded for part id (spec.Parts), "" for none.
func partUID(spec types.ProjectRecipe, id string) string {
	for _, p := range spec.Parts {
		if p.Part == id {
			return p.UID
		}
	}
	return ""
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
	projectS3Record      = storage.ReadProjectStorageRecord
	workbenchRecord      = workbench.ReadRecord
	projectS3Deployment  = storage.ReadProjectS3Deployment
	notebookMeta         = workbench.ReadNotebookMeta
)

type (
	checkFunc func(*kube.Client, *State) (Check, error)
	runFunc   func(*kube.Client, *State, func(types.UpdateStepEvent)) (*types.OperationResponse, error)
)

// projectStepFuncs are the Check and Run of step id of spec.
func projectStepFuncs(id string, spec types.ProjectRecipe) (checkFunc, runFunc) {
	p := spec.Project
	probe := partProbes(p, spec.Model)[id]
	if spec.Cleanup {
		if id == StepMLflowSamples {
			return checkRemoveSamples(p, spec.Samples, spec.SampleIdentities), runRemoveSamples(p, spec.Samples, spec.SampleIdentities)
		}
		remove := map[string]func(*kube.Client, func(types.UpdateStepEvent)) (*types.OperationResponse, error){
			// The data volume is kept: deleting it is the page's typed
			// confirmation, never a recipe's.
			StepProjectS3: func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				return runProjectStorage(c, types.ProjectStorageRequest{Project: p, Action: "delete"}, emit)
			},
			// The workbenches the user confirmed taking the dashboard
			// connection off (the Delete dialog's confirmation).
			StepProjectPipelineServer: func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				return runProjectPipeline(c, types.ProjectPipelineServerRequest{Project: p, Action: "teardown", ConfirmWorkbenches: spec.ConfirmWorkbenches}, emit)
			},
			// Its storage is kept, as the page's Delete keeps it.
			StepWorkbench: func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				return runWorkbench(c, types.WorkbenchRequest{Action: "teardown", Project: p}, emit)
			},
			StepModel: func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				return runProjectModel(c, types.ProjectModelRequest{Action: serving.ProjectModelTeardown, Project: p, Model: spec.Model}, emit)
			},
			StepPlayground: func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				return runPlayground(c, types.PlaygroundRequest{Action: "teardown", Project: p}, emit)
			},
		}[id]
		if remove == nil || probe == nil {
			return nil, nil
		}
		return removalCheck(probe, partUID(spec, id)), func(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
			// The Clean up resolved its run's pending creates before it
			// began (ResolvePendingParts, by the run's create-ids): the
			// part's removal resolves none itself, never another run's.
			ctx := c.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			return remove(c.WithContext(record.WithoutPendingResolution(ctx)), emit)
		}
	}
	switch id {
	case StepProjectS3:
		return checkProjectS3(p), recordAfter(id, probe, func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
			return runProjectStorage(c, types.ProjectStorageRequest{Project: p, Action: "setup"}, emit)
		})
	case StepProjectPipelineServer:
		return presenceCheck(probe, "The pipeline server on the project storage is set up in "+p+"."),
			recordAfter(id, probe, func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
				return runProjectPipeline(c, types.ProjectPipelineServerRequest{Project: p, Action: "setup"}, emit)
			})
	case StepWorkbench:
		return checkProjectWorkbench(p), recordAfter(id, probe, func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
			return runWorkbench(c, types.WorkbenchRequest{Action: "setup", Project: p}, emit)
		})
	case StepModel:
		return checkProjectModel(p, spec.Model), recordAfter(id, probe, func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
			// Reached inside the cluster only, token authentication off:
			// the one way a project model action sets a model up.
			return runProjectModel(c, types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: p, Model: spec.Model, Exposure: serving.ExposureInternal}, emit)
		})
	case StepPlayground:
		return presenceCheck(probe, "The playground is set up in "+p+"."), recordAfter(id, probe, func(c *kube.Client, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
			return runPlayground(c, types.PlaygroundRequest{Action: "setup", Project: p}, emit)
		})
	case StepMLflowSamples:
		return checkProjectSamples(p), runAddSamples(p)
	}
	return nil, nil
}

// uidProbe reads the UID of the tool's object of a part in the project
// ("" when the tool has none there, or it is being deleted).
type uidProbe func(c *kube.Client) (string, error)

// partProbes are the parts' probes in project (model: the catalog model).
func partProbes(project, model string) map[string]uidProbe {
	return map[string]uidProbe{
		StepProjectS3:             func(c *kube.Client) (string, error) { return projectS3UID(c, project) },
		StepProjectPipelineServer: func(c *kube.Client) (string, error) { return projectPipelineUID(c, project) },
		StepWorkbench:             func(c *kube.Client) (string, error) { return projectWorkbenchUID(c, project) },
		StepModel:                 func(c *kube.Client) (string, error) { return projectModelUID(c, project, model) },
		StepPlayground:            func(c *kube.Client) (string, error) { return projectPlaygroundUID(c, project) },
	}
}

// recordAfter runs a setup and then, whatever its outcome (a failure, a
// cancel, a readiness wait that ran out, an error), records the part the
// tool owns now as the run's, with its object's UID: Check found it not
// set up, so this run made it. The read outlives the step's context
// (readWithin), so a step its deadline ended still records what it made.
//
// The create of the part's object (a tracked part: trackedObjects) uses
// the create-id the run planned for the step and recorded before the step
// started (PlanCreateID; record.WithCreateID): whatever happens after the
// create (it is left pending, or the updater stops before this records
// the part), the run's record names the create-id the object carries, and
// a Resume (claimingCheck) or Clean up (ResolvePendingParts) tells the
// object the run made by it. A UID is never guessed from the object.
func recordAfter(id string, probe uidProbe, run func(*kube.Client, func(types.UpdateStepEvent)) (*types.OperationResponse, error)) runFunc {
	return func(c *kube.Client, s *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		ac := c
		if want, ok := trackedObjects[id]; ok {
			PlanCreateID(id)(s)
			if nonces := plannedNonces(s, id); len(nonces) > 0 {
				ctx := c.Context()
				if ctx == nil {
					ctx = context.Background()
				}
				ac = c.WithContext(record.WithCreateID(ctx, want.part, want.kind, nonces[len(nonces)-1]))
			}
		}
		res, err := run(ac, emit)
		rc, cancel := readWithin(c)
		defer cancel()
		if uid, perr := probe(rc); perr == nil && uid != "" {
			s.AddCreated(types.RecipeCreatedPart{Part: id, UID: uid})
		}
		return res, err
	}
}

// PlanCreateID is the Prepare of tracked step id: it plans the create-id
// of the step's create, once per run (every attempt of the step uses it),
// so the runner records it before the step starts.
func PlanCreateID(id string) func(*State) {
	return func(s *State) {
		if len(plannedNonces(s, id)) > 0 {
			return
		}
		if nonce, err := record.NewCreateID(); err == nil {
			s.AddPending(types.RecipePendingPart{Part: id, Nonce: nonce})
		}
	}
}

// plannedNonces are the create-ids s planned for step id, oldest first.
func plannedNonces(s *State, id string) []string {
	var out []string
	for _, p := range s.Pending {
		if p.Part == id && p.Nonce != "" {
			out = append(out, p.Nonce)
		}
	}
	return out
}

// carriesAny reports whether meta's create-id is one of nonces.
func carriesAny(meta kube.ObjectMeta, nonces []string) bool {
	return slices.ContainsFunc(nonces, func(n string) bool { return record.CarriesCreateID(meta, n) })
}

// claimingCheck is check of tracked setup step id, which claims the part
// the run made in an attempt that did not record it (the updater stopped
// after the create): when the object there carries a create-id the run
// planned for the step, it is the run's. One the part's record holds
// (check found it set up) is recorded as the run's part with its UID; one
// it does not hold yet (its create still pending) is not skipped but
// set up, whose start adopts it (record.ResolvePending), so the step
// records it. Any other object, or a read that fails, leaves check's
// answer as it is.
func claimingCheck(id string, reads map[string]partObject, check checkFunc) checkFunc {
	return func(c *kube.Client, s *State) (Check, error) {
		chk, err := check(c, s)
		nonces := plannedNonces(s, id)
		if err != nil || len(nonces) == 0 || (!chk.Done && chk.Blocked == "") || reads[id] == nil {
			return chk, err
		}
		meta, found, recorded, rerr := reads[id](c)
		if rerr != nil || !found || meta.UID == "" || !carriesAny(meta, nonces) {
			return chk, err
		}
		if chk.Done {
			if recorded == meta.UID {
				s.AddCreated(types.RecipeCreatedPart{Part: id, UID: meta.UID})
			}
			return chk, nil
		}
		if recorded != meta.UID {
			return Check{}, nil
		}
		return chk, nil
	}
}

// PartTracked reports whether the part a project step records (id, or
// "<id>:...") is one whose create the run plans a create-id for before the
// step starts (trackedObjects): Resume and Clean up tell it as the run's
// from that, also when the run's later record writes failed.
func PartTracked(part string) bool {
	id, _, _ := strings.Cut(part, ":")
	_, ok := trackedObjects[id]
	return ok
}

// trackedObjects are the project steps whose part's object is created
// through record.CreateTracked (its create may be left pending), with that
// object's pending part and kind: the project S3 storage's Deployment,
// the workbench's Notebook and the model's LLMInferenceService.
var trackedObjects = map[string]struct{ part, kind string }{
	StepProjectS3: {storage.ProjectS3PendingPart, storage.ProjectS3DeploymentKind},
	StepWorkbench: {workbench.PendingPart, "Notebook"},
	StepModel:     {serving.ModelsPendingPart, "LLMInferenceService"},
}

// partObject reads a part's object in the project as it is now, and the
// UID the part's record holds for it ("" for none).
type partObject func(*kube.Client) (meta kube.ObjectMeta, found bool, recorded string, err error)

// partObjects are the tracked parts' reads in project (model: the catalog
// model): the object, then the part's record afresh.
func partObjects(project, model string) map[string]partObject {
	withRecord := func(read func(*kube.Client) (kube.ObjectMeta, bool, error), recorded func(*kube.Client) (string, error)) partObject {
		return func(c *kube.Client) (kube.ObjectMeta, bool, string, error) {
			meta, found, err := read(c)
			if err != nil || !found {
				return meta, found, "", err
			}
			uid, err := recorded(c)
			return meta, true, uid, err
		}
	}
	return map[string]partObject{
		StepProjectS3: withRecord(func(c *kube.Client) (kube.ObjectMeta, bool, error) { return projectS3Deployment(c, project) },
			func(c *kube.Client) (string, error) {
				rec, err := projectS3Record(c)
				e, _ := rec.Get(project)
				return e.DeploymentUID, err
			}),
		StepWorkbench: withRecord(func(c *kube.Client) (kube.ObjectMeta, bool, error) { return notebookMeta(c, project) },
			func(c *kube.Client) (string, error) {
				rec, err := workbenchRecord(c)
				e, _ := rec.Get(project)
				return e.UID, err
			}),
		StepModel: withRecord(func(c *kube.Client) (kube.ObjectMeta, bool, error) {
			obj, found, err := toolModel(c, project, model)
			return obj.Metadata, found, err
		}, func(c *kube.Client) (string, error) {
			rec, err := modelsRecord(c)
			return rec[serving.ModelRecordKey(project, model)].UID, err
		}),
	}
}

// ResolvePendingParts settles, for spec, the Clean up of run (a run that
// set up, not a Clean up), the creates of run's steps it did not record
// (left pending, or the updater stopped first). A part counts as the
// run's, with its object's UID, only when the object there now carries a
// create-id the run planned for the step (the object is the one the
// step's create made, record.CarriesCreateID) and the part's record holds
// that object's UID (it is this tool's, adopted since or recorded). That
// replaces a UID the run recorded for the part in an earlier attempt (an
// object made again since by a later attempt).
//
// The updater can stop after a step's create and before the part's record
// holds the object: the create's pending entry (record.CreateTracked) then
// names it, with the run's create-id. With adopt (a Clean up, under the
// project's lock) each such part is resolved first, as the part's own Set
// up and Delete do (resolvePartPending: the pending entry's object is
// adopted when it carries its create-id and was made in its create's
// window, record.Adoptable), so the record holds it and it counts. Without
// adopt (the preview: no lock, no write) a part whose object the
// resolution would adopt counts the same, and is returned in adoptable.
//
// Anything else adds nothing: the part stays one Clean up leaves
// unchanged (an object with another run's create-id, or one made outside
// its create's window, is never the run's). What cannot be told now
// leaves the part unresolved, with why (the answer, by step): a read that
// fails, an object the run made that cannot be recorded yet, or a create
// that may still store its object. The caller must not clean up as if
// such a part were not there. A part the run recorded keeps its UID when
// its object cannot be read (its removal reads again).
func ResolvePendingParts(c *kube.Client, run *types.RecipeRun, spec *types.ProjectRecipe, adopt bool) (unresolved map[string]string, adoptable []string) {
	if run == nil || run.ProjectRecipe == nil || run.ProjectRecipe.Cleanup || spec == nil || !spec.Cleanup {
		return nil, nil
	}
	nonces := map[string][]string{}
	for _, p := range run.PendingParts {
		if _, ok := trackedObjects[p.Part]; ok && slices.Contains(spec.Steps, p.Part) && p.Nonce != "" {
			nonces[p.Part] = append(nonces[p.Part], p.Nonce)
		}
	}
	unknown := func(id, why string) {
		if unresolved == nil {
			unresolved = map[string]string{}
		}
		unresolved[id] = why
	}
	reads := partObjects(spec.Project, spec.Model)
	for _, id := range projectStepOrder {
		if len(nonces[id]) == 0 {
			continue
		}
		if adopt {
			resolvePartPending(c, id, spec.Project, nonces[id])
		}
		meta, found, recorded, err := reads[id](c)
		if err != nil {
			kube.LogFactReadFailure("whether a project recipe run made a part cannot be read", "project recipe", err, "part", id)
			if partUID(*spec, id) != "" {
				continue // the part the run recorded stays; its removal reads again
			}
			unknown(id, fmt.Sprintf("whether the run made it cannot be checked now (%s); try again", kube.FactReadProblem(err)))
			continue
		}
		if found && meta.UID != "" && recorded == meta.UID && carriesAny(meta, nonces[id]) {
			setPart(spec, id, meta.UID)
			continue
		}
		entry, pending, err := runPendingCreate(c, id, spec.Project, nonces[id])
		switch {
		case err != nil:
			kube.LogFactReadFailure("whether a project recipe run left a create pending cannot be read", "project recipe", err, "part", id)
			unknown(id, fmt.Sprintf("whether the run made it cannot be checked now (%s); try again", kube.FactReadProblem(err)))
		case !pending:
			// No create of the run's is pending: the object there, if any,
			// is not the one the run made.
		case found && meta.UID != "" && record.Adoptable(meta, entry):
			if adopt {
				// The resolution above could not record it.
				unknown(id, "the run made it, but this tool cannot take it on as its own now; try again")
				continue
			}
			setPart(spec, id, meta.UID)
			adoptable = append(adoptable, id)
		case !found && record.MayStillStore(entry):
			unknown(id, "the run's create of it may still be under way; try again in a few minutes")
		case !found:
			// The create's bound has passed, but the read above may have
			// come before it: only a read from now on says it stored
			// nothing.
			if _, again, _, err := reads[id](c); err != nil {
				kube.LogFactReadFailure("whether a project recipe run made a part cannot be read", "project recipe", err, "part", id)
				unknown(id, fmt.Sprintf("whether the run made it cannot be checked now (%s); try again", kube.FactReadProblem(err)))
			} else if again {
				unknown(id, "the run's create of it finished just now; try again")
			}
		}
	}
	slices.SortFunc(spec.Parts, func(a, b types.RecipeCreatedPart) int { return byRunOrder(a.Part, b.Part) })
	return unresolved, adoptable
}

// setPart makes uid the part id of spec (a Clean up's parts).
func setPart(spec *types.ProjectRecipe, id, uid string) {
	spec.Parts = slices.DeleteFunc(spec.Parts, func(p types.RecipeCreatedPart) bool { return p.Part == id })
	spec.Parts = append(spec.Parts, types.RecipeCreatedPart{Part: id, UID: uid})
}

// runPendingCreate is the pending entry (record.CreateTracked) of tracked
// part id's object in project whose create-id is one of nonces (the run's),
// read afresh; pending false when there is none.
func runPendingCreate(c *kube.Client, id, project string, nonces []string) (record.PendingCreate, bool, error) {
	entries, err := pendingCreates(c)
	if err != nil {
		return record.PendingCreate{}, false, err
	}
	want := trackedObjects[id]
	for _, slot := range slices.Sorted(maps.Keys(entries)) {
		if e := entries[slot]; e.Part == want.part && e.Kind == want.kind && e.Project == project && slices.Contains(nonces, e.Nonce) {
			return e, true, nil
		}
	}
	return record.PendingCreate{}, false, nil
}

// resolvePartPending resolves the pending creates of tracked part id in
// project whose create-id is one of nonces (the run's: never another run's
// or user's), as the part's own Set up and Delete do at their start
// (record.ResolvePendingOf: it adopts, drops or keeps, never deletes);
// pendingCreates reads the pending entries. Tests replace them.
var (
	resolvePartPending = func(c *kube.Client, id, project string, nonces []string) {
		switch id {
		case StepProjectS3:
			storage.ResolveProjectS3PendingOf(c, project, nonces)
		case StepWorkbench:
			workbench.ResolvePendingOf(c, project, nonces)
		case StepModel:
			serving.ResolveModelsPendingOf(c, project, nonces)
		}
	}
	pendingCreates = record.ReadPendingCreates
)

// presenceCheck is done when the tool's part is there.
func presenceCheck(probe uidProbe, reason string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		uid, err := probe(c)
		if err != nil || uid == "" {
			return Check{}, err
		}
		return Check{Done: true, Reason: reason}, nil
	}
}

// removalCheck is done when the part the run made is not there: gone, or
// another object (made again since, by anyone: its UID is not the one the
// run recorded), which is left unchanged.
func removalCheck(probe uidProbe, recorded string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		uid, err := probe(c)
		switch {
		case err != nil:
			return Check{}, err
		case uid == "":
			return Check{Done: true, Reason: "it is not there any more."}, nil
		case recorded == "" || uid != recorded:
			return Check{Done: true, Reason: "it is not the one the run created (it was made again since), so it is left unchanged."}, nil
		}
		return Check{}, nil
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
		case st.Deployed && len(st.Missing) == 0 && st.NetworkPolicyProblem == "":
			// Nothing to repair: it is still starting.
			return blockedAt(fmt.Sprintf("The S3 storage of %s is still starting. Resume once it is ready. Nothing was changed.", project)), nil
		case st.Deployed:
			return blockedAt(fmt.Sprintf("The S3 storage of %s needs a repair (Repair under S3 storage), which an admin of %s runs. Resume once it is repaired. Nothing was changed.", project, project)), nil
		}
		return Check{}, nil
	}
}

// projectS3UID is the UID of the tool's storage Deployment in the project
// (the object its server runs as), "" when there is none.
func projectS3UID(c *kube.Client, project string) (string, error) {
	st := projectStorageStatus(c, project)
	if st.Problem != "" {
		return "", errors.New(st.Problem)
	}
	if st.Terminating {
		return "", nil
	}
	for _, o := range st.Objects {
		if o.Kind == "Deployment" && o.Present && o.Owned {
			return o.UID, nil
		}
	}
	return "", nil
}

// --- Pipeline server on the project storage ---------------------------------

// projectPipelineUID is the UID of the tool's pipeline server, recorded on
// the project's storage, in the project and not being deleted. Another
// pipeline server is not the tool's (its setup refuses it, saying why).
func projectPipelineUID(c *kube.Client, project string) (string, error) {
	dspas, err := projectDSPAs(c, project)
	if errors.Is(err, storage.ErrDSPACRDMissing) || err == nil && len(dspas) == 0 {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the pipeline servers in %s: %w", project, err)
	}
	rec, err := pipelineRecord(c)
	if err != nil {
		return "", fmt.Errorf("read this tool's record of pipeline servers: %w", err)
	}
	for _, d := range dspas {
		if d.Meta.Name == storage.DSPAName && rec.OwnsOnProjectStorage(d.Meta) && !d.Meta.Terminating() {
			return d.Meta.UID, nil
		}
	}
	return "", nil
}

// --- Workbench ---------------------------------------------------------------

// checkProjectWorkbench: the tool's workbench is there → done; one of its
// name the tool did not create, or one being deleted, blocks. What a new
// workbench needs (an image, a hardware profile) its setup checks.
func checkProjectWorkbench(project string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		found, owned, terminating, _, err := toolNotebook(c, project)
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

func projectWorkbenchUID(c *kube.Client, project string) (string, error) {
	found, owned, terminating, uid, err := toolNotebook(c, project)
	if err != nil {
		return "", fmt.Errorf("read the workbench in %s: %w", project, err)
	}
	if !found || !owned || terminating {
		return "", nil
	}
	return uid, nil
}

// --- Model -------------------------------------------------------------------

// modelIn reads the catalog model name in project: found, whether this
// tool's record owns it, whether it is being deleted, and its UID.
func modelIn(c *kube.Client, project, name string) (found, owned, terminating bool, uid string, err error) {
	obj, found, err := toolModel(c, project, name)
	if err != nil || !found {
		return false, false, false, "", err
	}
	rec, err := modelsRecord(c)
	if err != nil {
		return true, false, false, "", fmt.Errorf("read this tool's record of models: %w", err)
	}
	return true, rec.Owns(obj.Metadata), obj.Metadata.Terminating(), obj.Metadata.UID, nil
}

// checkProjectModel: the tool's model is there → done; one of that name
// the tool did not create, or one being deleted, blocks.
func checkProjectModel(project, name string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		found, owned, terminating, _, err := modelIn(c, project, name)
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

// RetiredModelProblem is why the resume of a project recipe run cannot
// finish, or "": its model step would set up a model retired from the
// catalog (the run started before), which only a model of it this tool
// already has in the project satisfies (checkProjectModel). It is checked
// before any step runs, failing closed when the model cannot be read. A
// project user is told a failed read by its HTTP status or category only,
// as the project's model actions do (serving readText): the tool's record
// is the ServiceAccount's read, whose error names the ServiceAccount and
// the ConfigMap. The error is logged without its text (LogFactReadFailure).
func RetiredModelProblem(c *kube.Client, spec types.ProjectRecipe) string {
	if spec.Cleanup || !slices.Contains(spec.Steps, StepModel) || !serving.RetiredModelName(spec.Model) {
		return ""
	}
	uid, err := projectModelUID(c, spec.Project, spec.Model)
	if err != nil {
		if c.ProjectUser() {
			kube.LogFactReadFailure("cannot read the model of a resumed project recipe run", "model "+spec.Model, err, "project", spec.Project)
			return fmt.Sprintf("Cannot read model %s in %s, which this run sets up, or this tool's record of it (%s).", spec.Model, spec.Project, kube.FactReadProblem(err))
		}
		return fmt.Sprintf("Cannot read model %s in %s, which this run sets up: %v.", spec.Model, spec.Project, err)
	}
	if uid == "" {
		return retiredRunProblem(spec.Model, spec.Project)
	}
	return ""
}

// retiredRunProblem: a recorded run would set up retired model name in
// project, where this tool has no model of it. Earlier attempts of the
// run may have done steps; this resume started none.
func retiredRunProblem(name, project string) string {
	return fmt.Sprintf("%s Project %s has no model of it from this tool, so this run cannot finish; this resume started no steps. Clean up the run, or run the recipe again with another model.", serving.RetiredModelRefusal(name), project)
}

func projectModelUID(c *kube.Client, project, name string) (string, error) {
	found, owned, terminating, uid, err := modelIn(c, project, name)
	if err != nil || !found || !owned || terminating {
		return "", err
	}
	return uid, nil
}

// --- Playground --------------------------------------------------------------

// projectPlaygroundUID is the UID of the tool's playground server (by its
// recorded UID) in the project. Another playground, or what the playground
// needs, its setup checks and refuses, saying why.
func projectPlaygroundUID(c *kube.Client, project string) (string, error) {
	uid, err := toolPlayground(c, project)
	if err != nil {
		return "", fmt.Errorf("read the playground in %s: %w", project, err)
	}
	return uid, nil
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

// runAddSamples is the MLflow tab's Add all in the project. Whatever its
// outcome (a sample that failed, a cancel between samples), each sample
// that could be added before and is there now is recorded as the run's.
func runAddSamples(project string) runFunc {
	return func(c *kube.Client, s *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		st, err := projectSamples(c, project)
		if err != nil {
			return fail(fmt.Sprintf("Cannot read the MLflow samples in %s (%s). Nothing was changed.", project, kube.FactReadProblem(err)), kube.ErrorCodeOr(err, "prerequisites"))
		}
		if !st.Available {
			// Not "Resume tries again": the card says next to Resume whether it can.
			return fail(kube.FirstNonEmpty(st.Reason, "MLflow is not ready.")+" Nothing was changed.", "prerequisites")
		}
		ids, repairs, unknown := addableSamples(st)
		res := &types.OperationResponse{Success: true, Message: samplesInMessage(project, repairs)}
		if len(ids) > 0 {
			// Only what this Add made is claimed: a sample its step
			// succeeded for, made from its start on (recordAddedSamples).
			start := kube.Clock().Now()
			added := map[string]bool{}
			res, err = runSamples(c, types.MLflowSamplesRequest{Project: project, Action: "add", Samples: ids}, func(e types.UpdateStepEvent) {
				if slices.Contains(ids, e.Step) && e.Status != "running" {
					added[e.Step] = e.Status == "success"
				}
				emit(e)
			})
			var made []string
			for _, id := range ids {
				if added[id] {
					made = append(made, id)
				}
			}
			recordAddedSamples(c, s, project, made, start)
			if err != nil || res == nil || !res.Success {
				return res, err
			}
		}
		if len(unknown) > 0 {
			return &types.OperationResponse{Success: false, Message: fmt.Sprintf("Cannot tell whether %d MLflow samples are in %s. Resume checks them again.", len(unknown), project), Logs: res.Logs, ErrorCode: "unknown"}, nil
		}
		return res, nil
	}
}

// recordAddedSamples records as the run's each sample of ids (absent
// before the add, and the add's step for it succeeded) that is there now
// and was made by that add: its creation times are not before start
// (mlflow.CreatedSince; one another client made before the add, which the
// add then found there, is not the run's). Each is recorded with its
// identity (Clean up removes it only while it is the same). Anything
// unclear is not claimed: Clean up then leaves it.
func recordAddedSamples(c *kube.Client, s *State, project string, ids []string, start time.Time) {
	if len(ids) == 0 {
		return
	}
	rc, cancel := readWithin(c)
	defer cancel()
	st, err := projectSamples(rc, project)
	if err != nil || !st.Available {
		return
	}
	for _, sm := range st.Samples {
		if removable(sm, ids) && sm.Identity != "" && mlflow.CreatedSince(sm, start) {
			s.AddCreated(types.RecipeCreatedPart{Part: sampleCreatedPrefix + sm.ID, UID: sm.Identity})
		}
	}
}

// removable: s is one of ids and its state allows Remove.
func removable(s types.SampleStatus, ids []string) bool {
	return slices.Contains(ids, s.ID) && slices.Contains(s.Actions, "remove")
}

// verifiedSamples splits the removable samples of ids into those whose
// objects there now are still the ones the run added (mlflow.AsAdded
// against the identity the run recorded, identities; each object on its
// own, so what a Clean up that stopped left is removed by its retry) and
// the others, which are left unchanged: note says why, in plain words (""
// when none is left). A sample whose identity is unknown, then or now (a
// run recorded before identities, an MLflow that does not report creation
// times), cannot be told from one removed and added again since, so it is
// never removed automatically.
func verifiedSamples(st *types.MLflowSamplesStatus, ids []string, identities map[string]string) (remove []string, note string) {
	var changed, unknown []string
	for _, s := range st.Samples {
		if !removable(s, ids) {
			continue
		}
		same, other := mlflow.AsAdded(s, identities[s.ID])
		switch {
		case same:
			remove = append(remove, s.ID)
		case other:
			changed = append(changed, kube.FirstNonEmpty(s.Name, s.ID))
		default:
			unknown = append(unknown, kube.FirstNonEmpty(s.Name, s.ID))
		}
	}
	var notes []string
	if len(changed) > 0 {
		notes = append(notes, fmt.Sprintf("%s %s added again since the run, so %s left unchanged", strings.Join(changed, ", "), kube.Verb(len(changed), "was", "were"), kube.Verb(len(changed), "it is", "they are")))
	}
	if len(unknown) > 0 {
		notes = append(notes, fmt.Sprintf("this tool cannot tell whether %s %s the run added, so %s left unchanged (remove %s on the MLflow tab if not needed)",
			strings.Join(unknown, ", "), kube.Verb(len(unknown), "is the one", "are the ones"), kube.Verb(len(unknown), "it is", "they are"), kube.Verb(len(unknown), "it", "them")))
	}
	return remove, strings.Join(notes, "; ")
}

// unreadableSamples says which samples of ids MLflow could not be read
// for now ("" when none): a Clean up neither counts them as gone nor
// removes anything then (fail closed: Clean up again reads them again).
func unreadableSamples(st *types.MLflowSamplesStatus, ids []string) string {
	var names []string
	for _, s := range st.Samples {
		if slices.Contains(ids, s.ID) && s.State == "unknown" {
			names = append(names, kube.FirstNonEmpty(s.Name, s.ID))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("Cannot read %s in MLflow now, so whether the run's samples are still there cannot be told. Nothing was removed; Clean up again tries again.", strings.Join(names, ", "))
}

// samplesUnreachableNote is a Clean up's sample data step skipped while
// MLflow is not deployed, and samplesUnreachableReason its preview's why.
// What became of MLflow's data (its volume may be retained, or its garbage
// collection still pending) is not read, so neither says.
const (
	samplesUnreachableNote   = "MLflow is not deployed on this cluster, so this run's sample data cannot be reached and was not checked. Nothing was removed here."
	samplesUnreachableReason = "cannot be reached while MLflow is not deployed; skipped"
)

// checkRemoveSamples: none of the samples the run added is left as it
// added it → done (with why any are left unchanged). Otherwise not done,
// its reason saying what is left unchanged.
func checkRemoveSamples(project string, ids []string, identities map[string]string) checkFunc {
	return func(c *kube.Client, _ *State) (Check, error) {
		st, err := projectSamples(c, project)
		switch {
		case err == nil && !st.Available && st.NotDeployed:
			// No MLflow on the cluster (its CR read answered NotFound): the
			// samples cannot be reached, so the step is skipped, saying so,
			// and Clean up goes on. Every other reason stops it (Run).
			return Check{Done: true, Reason: samplesUnreachableReason, Note: samplesUnreachableNote}, nil
		case err != nil || !st.Available:
			return Check{}, err
		}
		if msg := unreadableSamples(st, ids); msg != "" {
			// Not done: the step fails and Clean up again reads it again.
			return Check{Blocked: msg}, nil
		}
		remove, note := verifiedSamples(st, ids, identities)
		if len(remove) == 0 {
			return Check{Done: true, Reason: kube.FirstNonEmpty(note, "the samples the run added are not there any more") + "."}, nil
		}
		if note != "" {
			return Check{Reason: note + "."}, nil
		}
		return Check{}, nil
	}
}

// runRemoveSamples is the MLflow tab's Remove of the samples the run
// added, never others, and only while each is still the one it added.
func runRemoveSamples(project string, ids []string, identities map[string]string) runFunc {
	return func(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
		st, err := projectSamples(c, project)
		if err != nil {
			return fail(fmt.Sprintf("Cannot read the MLflow samples in %s (%s). Nothing was changed.", project, kube.FactReadProblem(err)), kube.ErrorCodeOr(err, "prerequisites"))
		}
		if !st.Available {
			// A Clean up offers Clean up again, never Resume.
			return fail(kube.FirstNonEmpty(st.Reason, "MLflow is not ready.")+" Nothing was removed; Clean up again once MLflow is available.", "prerequisites")
		}
		if msg := unreadableSamples(st, ids); msg != "" {
			return fail(msg, "unknown")
		}
		present, note := verifiedSamples(st, ids, identities)
		if note != "" {
			note = " " + strings.ToUpper(note[:1]) + note[1:] + "."
		}
		if len(present) == 0 {
			if note == "" {
				return &types.OperationResponse{Success: true, Message: "The samples the run added are not there any more."}, nil
			}
			return &types.OperationResponse{Success: true, Message: "No sample the run added is left to remove." + note}, nil
		}
		// Each object is read again right before its delete and left
		// unchanged when it is not the recorded one any more (Expect).
		expect := map[string]string{}
		for _, id := range present {
			expect[id] = identities[id]
		}
		res, err := runSamples(c, types.MLflowSamplesRequest{Project: project, Action: "remove", Samples: present, Expect: expect}, emit)
		if res != nil && note != "" {
			out := *res
			out.Message += note
			res = &out
		}
		return res, err
	}
}
