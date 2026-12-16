package recipe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/features"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/mlflow"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Below, run steps follow runner order. Except for the project step, each
// invokes the same handler as its UI control (Install latest nightly,
// Create DataScienceCluster, prerequisite setup for a feature, Environment
// page setup), so recipes cannot alter anything someone could not set in
// the app.
const (
	StepRHOAI   = "rhoai"
	StepDSC     = "dsc"
	StepProject = "project"
	// StepPrerequisites sets up what every feature of the recipe needs, as
	// one set (features.RunPrerequisitesSet).
	StepPrerequisites  = "prerequisites"
	StepS3             = "s3"
	StepPipelineServer = "pipeline-server"
	StepMLflow         = "mlflow"
)

// Each feature's own prerequisites step in the runs of earlier versions,
// before StepPrerequisites: their run records still name them.
const (
	StepPipelinesPrereq     = "pipelines-prereq"
	StepMLflowPrereq        = "mlflow-prereq"
	StepPlaygroundPrereq    = "playground-prereq"
	StepModelRegistryPrereq = "model-registry-prereq"
)

// State is per-run data that flows across steps and what gets recorded:
// the recipe, the build pinned at start, and the project when identified.
type State struct {
	Recipe  types.EnvironmentRecipe
	Pinned  *types.RecipePinnedBuild
	Project *types.RecipeProjectRef
	// RunID is the run's ID, which marks the cluster-wide objects it
	// creates (RecipeRunAnnotation).
	RunID string
	// Components names DataScienceCluster pieces enabled by prerequisite
	// steps; the runner retains the slice when Resume runs.
	Components []string
	// ComponentIDs are the prerequisites record's enablement IDs of
	// Components, as the step that turned each on found them; the runner
	// keeps them when Resume runs.
	ComponentIDs map[string]string
	// Exposure and GatewayRef are how the run's model is reached, once the
	// Models prerequisites step resolved it; the runner keeps them when
	// Resume runs.
	Exposure, GatewayRef string
	// Created are the cluster-wide parts the run created (the MaaS
	// platform, the model registry); the runner keeps them when Resume
	// runs.
	Created []types.RecipeCreatedPart
	// Pending are the create-ids project steps planned for their parts'
	// creates (types.RecipeRun.PendingParts); the runner keeps them when
	// Resume runs.
	Pending []types.RecipePendingPart
	// KueueFirst is the run order the plan chose (KueueFirst): distributed
	// workloads right after the project and what the features need, before
	// the workbench and the model. Plan sets it from the cluster as it is
	// then, and the runner's steps follow it (Steps).
	KueueFirst bool
}

// AddCreated records a cluster-wide part the run created; a part recorded
// again replaces the earlier entry (the newest UID counts).
func (s *State) AddCreated(p types.RecipeCreatedPart) {
	s.Created = slices.DeleteFunc(s.Created, func(e types.RecipeCreatedPart) bool { return e.Part == p.Part })
	s.Created = append(s.Created, p)
	slices.SortFunc(s.Created, func(a, b types.RecipeCreatedPart) int { return strings.Compare(a.Part, b.Part) })
}

// AddPending records the create-id a step plans for its part's create
// (one per nonce), at most maxPendingPerPart per part, the newest.
func (s *State) AddPending(p types.RecipePendingPart) {
	if p.Nonce == "" || slices.Contains(s.Pending, p) {
		return
	}
	s.Pending = append(s.Pending, p)
	n := 0
	for i := len(s.Pending) - 1; i >= 0; i-- {
		if s.Pending[i].Part == p.Part {
			if n++; n > maxPendingPerPart {
				s.Pending = slices.Delete(s.Pending, i, i+1)
			}
		}
	}
}

// maxPendingPerPart bounds the pending creates a run keeps per part (one
// per attempt that left one).
const maxPendingPerPart = 8

// AddComponentID records the enablement ID of key a step turned on (""
// none: a record written before IDs).
func (s *State) AddComponentID(key, id string) {
	s.AddComponents(key)
	if id == "" {
		return
	}
	if s.ComponentIDs == nil {
		s.ComponentIDs = map[string]string{}
	}
	s.ComponentIDs[key] = id
}

// AddComponents logs newly enabled components (deduplicated, sorted).
func (s *State) AddComponents(keys ...string) {
	for _, k := range keys {
		if !slices.Contains(s.Components, k) {
			s.Components = append(s.Components, k)
		}
	}
	slices.Sort(s.Components)
}

// Ownership reflects what a run provisioned, matching current cluster state:
// per step, whether its slice still counts as created by this run, and a
// Clean up request (POST /api/resources/cleanup/stream) for those slices,
// or nil when nothing qualifies. Only the run record supplies lookup
// names—nothing else:
//   - the project counts while it remains the recipe-created one
//     (deletable via the tool label, recipe annotation, UID stored on the
//     recipes project record), still bears the run-recorded UID, and is not
//     terminating; clean-up includes that UID (RecipeProjectUIDs);
//   - DataScienceCluster components the run turned on and that are still
//     as its setup left them (liveComponents: in their own on state,
//     Unmanaged for kueue, this tool's field manager owns it, and still the
//     enablement the run's step recorded, by its ID); the request names
//     each one's ID (ComponentIDs), checked again before it goes back; a
//     prerequisite step reads as created while any of its feature
//     components do;
//   - the cluster-wide parts the run created, proven on the objects
//     themselves (liveCreated, CreatedPartProblem): the MaaS platform's
//     database Secret and the ModelRegistry carry the run's annotation and
//     the recorded UID and are still this tool's (the registry read with
//     u, the signed-in user's client; nil offers no registry). The
//     request names each by that UID, and Clean up checks it again under
//     the cluster lock before the Environment page's own teardown.
//
// S3 storage, MLflow, and pipeline servers are never attributed to the
// run: storage and MLflow are cluster-wide, and the cluster does not track
// creator identity—claims of run ownership could be faked. A pipeline server
// in the recipe project is cleaned with the project; others fall under
// Clean up everything on the Environment page.
func Ownership(c, u *kube.Client, run *types.RecipeRun) (map[string]bool, *types.CleanupRequest) {
	created := map[string]bool{}
	if run == nil {
		return created, nil
	}
	req := &types.CleanupRequest{}
	if p := run.Project; p != nil && p.Name != "" && p.Owned && p.UID != "" {
		// Match only the project this run created (UID): if it was
		// removed and recreated later by another run, it is not ours.
		if found, _, err := findProject(c, p.Name); err == nil && found.deletable() && !found.meta.Terminating() && found.meta.UID == p.UID {
			created[StepProject] = true
			req.RecipeProjects = []string{p.Name}
			req.RecipeProjectUIDs = map[string]string{p.Name: p.UID}
		}
	}
	for key, live := range liveComponents(c, run) {
		req.Components = append(req.Components, key)
		// Every reviewed component is named, one recorded before IDs as
		// such: Clean up refuses it once the record has an ID for it.
		if req.ComponentIDs == nil {
			req.ComponentIDs = map[string]string{}
		}
		req.ComponentIDs[key] = kube.FirstNonEmpty(live.id, types.ComponentNotIdentified)
		created[prereqStepFor(run, live.feature)] = true
	}
	for part, uid := range liveCreated(c, u, run) {
		switch part {
		case types.RecipePartMaaSPlatform:
			req.MaaSPlatform, req.MaaSPlatformUID, created[StepMaaS] = true, uid, true
		case types.RecipePartModelRegistry:
			req.ModelRegistry, req.ModelRegistryUID, created[StepModelRegistry] = true, uid, true
		case types.RecipePartKueue:
			req.Kueue, req.KueueUID, created[StepKueue] = true, uid, true
			// The words of its Clean up: the teardown turns the setting back.
			created[CreatedKueueSetting] = kueueSettingTurnedOn(c)
		}
	}
	if req.MaaSPlatform || req.ModelRegistry || req.Kueue {
		req.RecipeRunID = run.ID
	}
	delete(created, "")
	slices.Sort(req.Components)
	if len(req.RecipeProjects) == 0 && len(req.Components) == 0 && !req.MaaSPlatform && !req.ModelRegistry && !req.Kueue {
		return created, nil
	}
	return created, req
}

// legacyPrereqStepOf is each feature's own prerequisites step in the runs
// of earlier versions (before StepPrerequisites).
var legacyPrereqStepOf = map[string]string{
	"pipelines": StepPipelinesPrereq, "mlflow": StepMLflowPrereq, "models": StepModelsPrereq,
	"playground": StepPlaygroundPrereq, "model-registry": StepModelRegistryPrereq,
}

// prereqStepFor is the step of run that turned on a component for
// feature: kueue-prereq for Kueue's, the prerequisites step for the
// others, or, in a run recorded before it, the feature's own step.
func prereqStepFor(run *types.RecipeRun, feature string) string {
	if feature == "kueue" {
		return StepKueuePrereq
	}
	for _, st := range run.Steps {
		if st.ID == StepPrerequisites {
			return StepPrerequisites
		}
	}
	return legacyPrereqStepOf[feature]
}

// liveComponents returns component keys the run still owns, each paired
// with the enabling feature: still as this tool's setup left them on the
// DataScienceCluster (features.StillAsSetUp, the check Clean up itself
// makes first: named in the tool's prerequisite record, in the component's
// own on state, its field manager still the tool's), and the enablement
// the run's step recorded (runsEnablement). Whether anything uses a
// component is not checked here: Clean up checks it when it runs, after
// the parts before it (the Kueue setup's queues go first). Failed reads
// yield an empty map (Clean up everything remains available).
func liveComponents(c *kube.Client, run *types.RecipeRun) map[string]liveComponent {
	keys := run.Components
	if len(keys) == 0 {
		return nil
	}
	rec, err := features.ReadPrereqRecord(c)
	if err != nil {
		return nil
	}
	read, err := rhoai.ReadFirstDSC(c)
	if err != nil || read.State != rhoai.DSCStatePresent {
		return nil
	}
	out := map[string]liveComponent{}
	for _, k := range keys {
		if feature, id, ok := features.StillAsSetUp(rec, read.Object, k); ok && id == run.ComponentIDs[k] {
			out[k] = liveComponent{feature: feature, id: id}
		}
	}
	return out
}

// liveComponent is a component a run still owns: the feature that turned
// it on and its enablement ID. The run owns the enablement its step
// recorded and no other: a component turned back and turned on again
// since has another ID. A run and a record from before IDs ("" both) are
// matched as before; a run without an ID never claims an enablement that
// has one (it was turned on by a setup the run did not record).
type liveComponent struct{ feature, id string }

// CreatedKueueSetting is Ownership's created entry (not a step) saying the
// offered distributed workloads setup's teardown also turns the dashboard's
// Kueue setting back, which this run turned on.
const CreatedKueueSetting = "kueue-setting"

// liveCreated returns the cluster-wide parts of run that are still as the
// run created them, proven on the objects themselves (see Ownership), with
// the UID each was proven by. sa reads what the ServiceAccount reads for
// the Environment page; u, the signed-in user's own client, reads the
// model registry (nil: the registry is not offered). The run record alone
// proves nothing (the ServiceAccount can write it): a part is offered only
// when its object carries the run's annotation, has the recorded UID and
// is still this tool's. Any read that fails offers nothing (fail closed).
func liveCreated(sa, u *kube.Client, run *types.RecipeRun) map[string]string {
	out := map[string]string{}
	for _, p := range run.CreatedParts {
		if p.UID == "" || run.ID == "" {
			continue
		}
		if CreatedPartProblem(sa, u, run.ID, p.Part, p.UID) == "" {
			out[p.Part] = p.UID
		}
	}
	return out
}

// CreatedPartProblem says why the cluster-wide part a recipe run (runID)
// recorded creating, as the object of UID uid, is not that object any
// more, or "" when it is: the object carries the run's annotation
// (RecipeRunAnnotation), has that UID and is still this tool's. For the
// MaaS platform the object is Secret maas-db-config of the database this
// tool made (development or CloudNativePG), and the platform is still
// this tool's; for the model registry it is the ModelRegistry, read with
// u (the signed-in user's own client), and the tool's record still owns
// it. Clean up checks it again, under the cluster lock, right before it
// deletes the part.
func CreatedPartProblem(sa, u *kube.Client, runID, part, uid string) string {
	notIt := func(what string) string {
		return fmt.Sprintf("%s is not the one recipe run %s created (it was replaced or changed since); it is not deleted. Reload the page.", what, runID)
	}
	switch part {
	case types.RecipePartMaaSPlatform:
		st, err := maasStatus(sa)
		if err != nil {
			return "Cannot read the MaaS platform: " + err.Error()
		}
		rec, err := maasRecord(sa)
		if err != nil {
			return "Cannot read this tool's MaaS record: " + err.Error()
		}
		if !st.Platform.ManagedByTool || rec.DBNamespace == "" {
			return notIt("The MaaS platform")
		}
		meta, found, err := dbConfigMeta(sa, rec.DBNamespace)
		switch {
		case err != nil:
			return "Cannot read the MaaS database Secret: " + err.Error()
		case !found || meta.UID != uid || meta.Annotations[RecipeRunAnnotation] != runID || !serving.ToolOwned(meta):
			return notIt("The MaaS platform")
		}
		return ""
	case types.RecipePartModelRegistry:
		if u == nil {
			return "The model registry is read with your own sign-in, which this request does not have."
		}
		meta, found, err := registryMeta(sa, u)
		if err != nil {
			return "Cannot read the model registry: " + err.Error()
		}
		if !found || meta.UID != uid || meta.Annotations[RecipeRunAnnotation] != runID || meta.Terminating() {
			return notIt("The model registry")
		}
		rec, err := registryRecord(sa)
		if err != nil {
			return "Cannot read this tool's record of its model registry: " + err.Error()
		}
		if !rec.Owns(meta) {
			return notIt("The model registry")
		}
		return ""
	case types.RecipePartKueue:
		return kueuePartProblem(sa, u, runID, uid, notIt)
	}
	return fmt.Sprintf("%q is not a part a recipe creates.", part)
}

// Check holds the outcome of a step's read-only precondition probe.
type Check struct {
	// Done means the step's target already exists; the run skips execution.
	Done bool
	// Blocked explains why the step cannot proceed (run halts); empty when
	// allowed.
	Blocked string
	// Reason describes cluster state when Done is true.
	Reason string
	// Note, with Done, is the skipped step's whole message in place of its
	// skip note and Reason (a part that cannot be reached and was not
	// checked is not "nothing to remove"); the run's activity log says it
	// too. Reason stays the short why (a Clean up's preview).
	Note string
	// Fix points the operator at where to unblock the step.
	Fix *types.RecipeFix
}

// fixAt builds a RecipeFix for code, targeting page (empty page if none).
func fixAt(code, page string) *types.RecipeFix {
	return &types.RecipeFix{Code: code, Page: page}
}

// In-app routes that RecipeFix values reference.
const (
	pageStatus       = "/"
	pageComponents   = "/components"
	pageDashboardDev = "/dashboard-dev"
	pageEnvironment  = "/environment"
)

// Step describes a single run stage. Check is read-only; Run performs setup
// and may assume Check reported not done and not blocked. Run returns
// *types.OperationResponse for the outcome (Success false halts the run);
// the error slot carries context cancellation or an failure Run could not
// encode (see CONTRIBUTING, Errors and operation results).
type Step struct {
	ID, Title    string
	Typical, Max time.Duration
	// After names the steps of the run this one starts after: each must
	// have ended well (succeeded, or found set up) first. Steps sets it
	// from the run's order (runOrder); steps without one between them run
	// side by side.
	After []string
	// Action is the project action a project recipe's step runs
	// (ProjectSteps), whose gate the runner passes again before the step;
	// Target is what its request chooses among the action's targets (a
	// catalog model; the workbench's Delete keeps its storage), "" for
	// every target. Both "" for an environment recipe's steps.
	Action, Target string
	// SkipNote starts the message of a step its Check found done; ""
	// for "Already set up: ".
	SkipNote string
	Check    func(c *kube.Client, s *State) (Check, error)
	Run      func(c *kube.Client, s *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error)
	// Prepare, when set, is what the runner adds to the run's State
	// before the step starts, in the record write that marks it running
	// (a project step's planned create-id: PlanCreateID).
	Prepare func(s *State)
}

// Seconds exposes typical and maximum durations in whole seconds—the same
// numbers shown on the plan and in the run record.
func (s Step) Seconds() (typical, most int) {
	return int(s.Typical / time.Second), int(s.Max / time.Second)
}

// Steps lists a recipe's stages in plan order: RHOAI build,
// DataScienceCluster, optional project, what every feature needs (one
// step), then each feature's setup steps, with distributed workloads
// right after what every feature needs when kueueFirst (KueueFirst, the
// plan's State.KueueFirst). Each step's After says which steps it waits
// for; the others run side by side.
func Steps(r types.EnvironmentRecipe, kueueFirst bool) []Step {
	steps := []Step{
		{ID: StepRHOAI, Title: "RHOAI", Typical: 7 * time.Minute, Max: 15 * time.Minute, Check: checkRHOAI, Run: runRHOAI},
		{ID: StepDSC, Title: "DataScienceCluster", Typical: time.Minute, Max: 7 * time.Minute, Check: checkDSC, Run: runDSC},
	}
	if r.Spec.Project != nil {
		steps = append(steps, Step{ID: StepProject, Title: "Project " + r.Spec.Project.Name, Typical: 10 * time.Second, Max: time.Minute, Check: checkProjectStep, Run: EnsureProject})
	}
	if len(prereqItems(r)) > 0 {
		// After the project (quick, and refused early when it is not the
		// recipe's), before every feature: nothing in it needs the project.
		// On a fresh cluster its operator installs and readiness waits take
		// minutes; once everything is there the run skips it.
		steps = append(steps, Step{ID: StepPrerequisites, Title: "What the features need", Typical: 5 * time.Minute, Max: 15 * time.Minute, Check: checkPrerequisites, Run: runPrerequisites})
	}
	f := r.Spec.Features
	if f.Pipelines.Enabled {
		steps = append(steps,
			Step{ID: StepS3, Title: "S3 storage", Typical: time.Minute, Max: 5 * time.Minute, Check: checkS3, Run: runS3},
			Step{ID: StepPipelineServer, Title: "Pipeline server", Typical: 2 * time.Minute, Max: 10 * time.Minute, Check: checkPipelineServer, Run: runPipelineServer},
		)
	}
	if f.MLflow.Enabled {
		steps = append(steps,
			Step{ID: StepMLflow, Title: "MLflow", Typical: 2 * time.Minute, Max: 10 * time.Minute, Check: checkMLflow, Run: runMLflow},
		)
	}
	return withAfter(inRunOrder(append(steps, featureSteps(r)...), kueueFirst), kueueFirst)
}

// fail is a step's refusal or failure.
func fail(msg, code string) (*types.OperationResponse, error) {
	return &types.OperationResponse{Success: false, Message: msg, ErrorCode: code}, nil
}

// --- RHOAI -------------------------------------------------------------------

// halfInstalledMessage refuses to go on over an operator that is neither
// absent nor installed: an Update that was interrupted, or an install OLM
// has not finished. The recipe does not guess what to do with it.
const halfInstalledMessage = "The RHOAI operator is half installed (%s). A recipe does not go on from here: check the Status page, or RUNBOOK section 6 (an interrupted operation), then run the recipe again."

// checkRHOAI: no operator → run; an operator whose CSV succeeded is kept
// (ifInstalled keep), or is done when the nightly catalog already serves
// the pinned build (ifInstalled update); anything in between is blocked.
// A Dashboard Dev session blocks an install or update, as it blocks Update.
func checkRHOAI(c *kube.Client, s *State) (Check, error) {
	sub, err := rhoai.FindSubscription(c)
	if err != nil {
		return Check{}, fmt.Errorf("read the RHOAI Subscription: %w", err)
	}
	csv, err := rhoai.CSVForInstalledName(c, sub.InstalledCSV)
	if err != nil {
		return Check{}, fmt.Errorf("read the RHOAI operator: %w", err)
	}
	installed := csv.Name != ""
	switch {
	case sub.Problem() != "":
		return Check{Blocked: sub.Problem(), Fix: fixAt(types.RecipeFixOperatorHalfInstalled, pageStatus)}, nil
	case !sub.Found && !installed:
		// Not installed: install.
	case csv.Phase == "Succeeded" && sub.Found:
		if s.Recipe.Spec.RHOAI.IfInstalled != IfInstalledUpdate {
			return Check{Done: true, Reason: fmt.Sprintf("RHOAI %s is installed; the recipe keeps it.", csv.Version)}, nil
		}
		cs, err := rhoai.GetCatalogSource(c)
		if err != nil {
			return Check{}, fmt.Errorf("read the nightly catalog: %w", err)
		}
		if s.Pinned != nil && cs.Exists && strings.HasSuffix(cs.Image, "@"+s.Pinned.Digest) {
			return Check{Done: true, Reason: fmt.Sprintf("RHOAI %s runs the recipe's build (%s).", csv.Version, s.Pinned.Image)}, nil
		}
	default:
		what := fmt.Sprintf("Subscription %s, CSV phase %s", map[bool]string{true: "present", false: "missing"}[sub.Found], kube.FirstNonEmpty(csv.Phase, "unknown"))
		return Check{Blocked: fmt.Sprintf(halfInstalledMessage, what), Fix: fixAt(types.RecipeFixOperatorHalfInstalled, pageStatus)}, nil
	}
	active, op, err := dashdev.ActiveOperator(c)
	if err != nil {
		return Check{}, fmt.Errorf("check for a Dashboard Dev session: %w", err)
	}
	if active {
		return Check{Blocked: fmt.Sprintf("A Dashboard Dev session is active (%s), and installing or updating RHOAI under it would leave the dashboard on its Dashboard Dev builds. Revert the dashboard on the Dashboard Dev page first. Nothing was changed.", dashdev.OverriddenOperatorText(op)), Fix: fixAt(types.RecipeFixDashboardDevActive, pageDashboardDev)}, nil
	}
	return Check{}, nil
}

// runRHOAI installs or updates to the pinned build with Update, the path
// of the Status page's Install latest nightly. It never ends a Dashboard
// Dev session (OperationOptions zero: no RevertDashboardDev).
func runRHOAI(c *kube.Client, s *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	if s.Pinned == nil || s.Pinned.Image == "" {
		return fail("The recipe's build was not resolved when the run started. Run the recipe again. Nothing was changed.", "prerequisites")
	}
	if problem := PinnedBuildProblem(s.Recipe.Spec.RHOAI.Build, s.Pinned); problem != "" {
		return fail(problem, "validation")
	}
	return operator.UpdateStreamWithOptions(c, s.Pinned.Image, operator.OperationOptions{}, emit)
}

// --- DataScienceCluster ------------------------------------------------------

// Bounds of the DataScienceCluster step. Right after the operator's CSV
// succeeded its webhook may not serve yet, so a create that fails that way
// is tried again for dscCreateRetry; then the step waits dscConditionsWait
// for the DSC to report conditions (the operator reconciles it), and in
// what is left of that time for every component to report its own
// conditions, which the step's result lists (moduleNote). It does not wait
// for the whole DSC to be Ready: on a default DSC a component can report
// missing dependencies until a feature's prerequisites are in, and each
// feature waits for its own components. Tests set them with
// SetDSCTimingForTest.
var (
	dscCreateRetry      = 2 * time.Minute
	dscCreateRetryDelay = 10 * time.Second
	dscConditionsWait   = 5 * time.Minute
	dscConditionsPoll   = 5 * time.Second
)

// checkDSC: a DSC exists → done. Without one the step creates the release
// default, or (dataScienceCluster.create false) is blocked.
func checkDSC(c *kube.Client, s *State) (Check, error) {
	read, err := rhoai.ReadFirstDSC(c)
	if err != nil {
		return Check{}, fmt.Errorf("read the DataScienceCluster: %w", err)
	}
	if read.State == rhoai.DSCStatePresent {
		return Check{Done: true, Reason: fmt.Sprintf("DataScienceCluster %s exists.", dscName(read.Object))}, nil
	}
	if !s.Recipe.Spec.DataScienceCluster.Create {
		return Check{Blocked: "There is no DataScienceCluster, and the recipe does not create one. Create it on the Components page, or turn on Create the default DataScienceCluster in the recipe.", Fix: fixAt(types.RecipeFixDSCMissing, pageComponents)}, nil
	}
	return Check{}, nil
}

func dscName(obj map[string]any) string {
	if meta, ok := obj["metadata"].(map[string]any); ok {
		if name, ok := meta["name"].(string); ok {
			return name
		}
	}
	return ""
}

// runDSC creates the installed release's default DataScienceCluster
// (dsc.CreateDefault: the Components page's Create), trying a transient
// failure again, then waits until the operator reports its conditions.
func runDSC(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	emit(types.UpdateStepEvent{Step: StepDSC, Status: "running", Message: "Creating the release's default DataScienceCluster"})
	retryCtx, cancel := kube.Clock().WithTimeout(c.Context(), dscCreateRetry)
	defer cancel()
	var res *types.OperationResponse
	for {
		var err error
		res, err = dsc.CreateDefault(c)
		if err != nil {
			return res, err
		}
		if res.Success || !transientCreateFailure(res) {
			break
		}
		emit(types.UpdateStepEvent{Step: StepDSC, Status: "running", Message: "The operator is not ready to take the DataScienceCluster yet; trying again", Detail: res.Message})
		if kube.Clock().Sleep(retryCtx, dscCreateRetryDelay) != nil {
			if err := c.Context().Err(); err != nil {
				return res, err
			}
			break
		}
	}
	if !res.Success {
		return res, nil
	}
	emit(types.UpdateStepEvent{Step: StepDSC, Status: "running", Message: "Waiting for the operator to report the DataScienceCluster's conditions"})
	ctx, cancel := kube.Clock().WithTimeout(c.Context(), dscConditionsWait)
	defer cancel()
	if err := waitDSCConditions(ctx, c); err != nil {
		if ctxErr := c.Context().Err(); ctxErr != nil {
			return &types.OperationResponse{Success: false, Message: "Stopped while waiting for the DataScienceCluster.", Logs: res.Logs}, ctxErr
		}
		return &types.OperationResponse{Success: false, Message: res.Message + ", but " + err.Error() + ". Resume waits again.", Logs: res.Logs, ErrorCode: "timeout"}, nil
	}
	emit(types.UpdateStepEvent{Step: StepDSC, Status: "running", Message: "Waiting for the components to report their own conditions"})
	rep, complete, repErr := waitModuleReports(ctx, c)
	if ctxErr := c.Context().Err(); ctxErr != nil {
		return &types.OperationResponse{Success: false, Message: "Stopped while waiting for the components' conditions.", Logs: res.Logs}, ctxErr
	}
	note, lines := moduleNote(rep, repErr, complete)
	for _, l := range lines {
		slog.Info("dsc component condition", "condition", l)
	}
	return &types.OperationResponse{Success: true, Message: strings.TrimSpace(strings.TrimSuffix(res.Message, ".") + ". " + note), Logs: append(res.Logs, lines...)}, nil
}

// transientCreateFailure: the create failed in a way that a moment later
// may not (the API server or the operator's webhook was not reachable).
func transientCreateFailure(res *types.OperationResponse) bool {
	if res.ErrorCode == "network" {
		return true
	}
	for _, s := range []string{"failed calling webhook", "no endpoints available", "connection refused", "the server is currently unable to handle the request"} {
		if strings.Contains(res.Message, s) {
			return true
		}
	}
	return false
}

// errDSCNoConditions: the operator did not report the DSC's conditions in
// time.
var errDSCNoConditions = errors.New("the operator has not reported its conditions yet")

// waitDSCConditions polls until the DataScienceCluster has status
// conditions, or ctx (dscConditionsWait) ends.
func waitDSCConditions(ctx context.Context, c *kube.Client) error {
	cc := c.WithContext(ctx)
	for {
		read, err := rhoai.ReadFirstDSC(cc)
		if err == nil && read.State == rhoai.DSCStatePresent {
			if st, ok := read.Object["status"].(map[string]any); ok {
				if conds, ok := st["conditions"].([]any); ok && len(conds) > 0 {
					return nil
				}
			}
		}
		if ctx.Err() != nil || kube.Clock().Sleep(ctx, dscConditionsPoll) != nil {
			if err := c.Context().Err(); err != nil {
				return err
			}
			return fmt.Errorf("%w (waited %s)", errDSCNoConditions, dscConditionsWait)
		}
	}
}

// waitModuleReports polls the components' own conditions until every
// component CR has reported for its current generation, or ctx ends. It
// returns the last report read and whether it was complete; err is the
// last read's error when no read succeeded.
func waitModuleReports(ctx context.Context, c *kube.Client) (components.ModuleReport, bool, error) {
	cc := c.WithContext(ctx)
	var last components.ModuleReport
	var lastErr error
	read := false
	for {
		rep, err := components.ReadModuleReport(cc)
		switch {
		case err == nil:
			last, lastErr, read = rep, nil, true
			if rep.Complete() {
				return rep, true, nil
			}
		case !read:
			lastErr = err
		}
		if ctx.Err() != nil || kube.Clock().Sleep(ctx, dscConditionsPoll) != nil {
			return last, false, lastErr
		}
	}
}

// dscNoteBudget bounds the step result's note: the run record keeps a
// step's message to 1024 bytes (pkg/api maxOperationMessageBytes), the
// create's own sentence included. The advice, the components not reported
// yet and the count of conditions left out are kept within it first; a
// condition that does not fit in what is left is counted, and one alone too
// long for it is shortened (dscNoteCut). Every condition goes to the
// updater's log in full, and the Components page shows each message.
const dscNoteBudget = 900

// dscNoteCut marks a condition message shortened to fit the run record.
const dscNoteCut = " [shortened; the Components page shows it in full]"

// dscNoteAdvice follows the list of components that are not ready.
const dscNoteAdvice = " A component that is still starting becomes ready on its own; one that reports a missing prerequisite stays not ready until an administrator installs it (the Components page shows the cause, Diagnostics the commands)."

// moduleNote is the step result's note about the components, from their
// own conditions as RHOAI reports them: which are not ready (those the
// operator could not provision first), which have not reported yet, or
// that all report ready. It is a note: the step has succeeded. lines are
// the same conditions in full, for the result's logs.
func moduleNote(rep components.ModuleReport, err error, complete bool) (string, []string) {
	if err != nil {
		return fmt.Sprintf("Could not read the components' own conditions: %v. The Components page shows each component's state.", err), nil
	}
	if !rep.Served {
		return "This RHOAI serves no component API (" + rhoai.ComponentAPIGroup + "), so the components' own conditions cannot be read; the Components page shows their state.", nil
	}
	wait := components.FormatDuration(dscConditionsWait)
	if rep.Total == 0 {
		return fmt.Sprintf("No component reported its own conditions within %s of the create; the Components page shows each one as RHOAI reports it.", wait), nil
	}
	var lines []string
	unreported := ""
	if len(rep.NotReported) > 0 {
		for _, s := range rep.NotReported {
			lines = append(lines, s+": no conditions reported for its current generation")
		}
		unreported = fmt.Sprintf("Not reported yet within %s of the create: %s.", wait, namesOrCount(rep.NotReported, 200))
	}
	if len(rep.NotReady) == 0 {
		if unreported == "" && complete {
			return fmt.Sprintf("All %d components report Ready.", rep.Ready), lines
		}
		return unreported, lines
	}
	const head = "Not ready when checked, as RHOAI reports it: "
	// Kept free for "; and N more not ready." and the separators.
	const countRoom = 32
	room := dscNoteBudget - len(head) - len(dscNoteAdvice) - len(unreported) - 1 - countRoom
	var b strings.Builder
	b.WriteString(head)
	shown, more := 0, 0
	for _, m := range rep.NotReady {
		line := m.Line()
		lines = append(lines, line)
		used := b.Len() - len(head)
		sep := ""
		if shown > 0 {
			sep = clauseSeparator(b.String())
		}
		switch {
		case more == 0 && used+len(sep)+len(line) <= room:
		case shown == 0:
			// The first condition alone is too long: shortened, so the
			// rest of the note still fits.
			line = cutUTF8(line, room-len(dscNoteCut)) + dscNoteCut
		default:
			more++
			continue
		}
		b.WriteString(sep + line)
		shown++
	}
	if more > 0 {
		sep, label := clauseSeparator(b.String()), "and"
		if sep == " " {
			label = "And"
		}
		fmt.Fprintf(&b, "%s%s %d more not ready", sep, label, more)
	}
	if !endsSentence(b.String()) {
		b.WriteString(".")
	}
	b.WriteString(dscNoteAdvice)
	if unreported != "" {
		b.WriteString(" " + unreported)
	}
	return b.String(), lines
}

// cutUTF8 is s cut to at most n bytes, on a character boundary.
func cutUTF8(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimRight(s[:n], " ")
}

// namesOrCount lists names when they fit in limit bytes, else counts them.
func namesOrCount(names []string, limit int) string {
	if s := strings.Join(names, ", "); len(s) <= limit {
		return s
	}
	return fmt.Sprintf("%d components", len(names))
}

// endsSentence: s ends with the end of a sentence, as RHOAI's condition
// messages often do.
func endsSentence(s string) bool {
	return strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") || strings.HasSuffix(s, "?")
}

// clauseSeparator goes between two listed conditions: a space after a
// message that ends a sentence (the message stays as RHOAI wrote it), else
// a semicolon.
func clauseSeparator(s string) string {
	if endsSentence(s) {
		return " "
	}
	return "; "
}

// --- feature prerequisites ---------------------------------------------------

// prereqItems is what the recipe's features need on the cluster, as one
// set, in the order of their steps: Models for the recipe's exposure (with
// none, what every way needs: StepModelsPrereq adds what the resolved one
// needs), and only the Kueue operators (kueue-prereq turns its component
// on, after the other features are set up, as before).
func prereqItems(r types.EnvironmentRecipe) []features.SetItem {
	f := r.Spec.Features
	var items []features.SetItem
	for _, it := range []struct {
		on   bool
		item features.SetItem
	}{
		{f.Pipelines.Enabled, features.SetItem{Feature: "pipelines"}},
		{f.MLflow.Enabled, features.SetItem{Feature: "mlflow"}},
		{f.Models.Enabled, features.SetItem{Feature: "models", Exposure: f.Models.Exposure}},
		{f.Playground.Enabled, features.SetItem{Feature: "playground"}},
		{f.ModelRegistry.Enabled, features.SetItem{Feature: "model-registry"}},
		{f.Kueue.Enabled, features.SetItem{Feature: "kueue", OperatorsOnly: true}},
	} {
		if it.on {
			items = append(items, it.item)
		}
	}
	return items
}

// checkPrerequisites: what every feature needs is ready → done; a reason
// its setup cannot make one ready blocks.
func checkPrerequisites(c *kube.Client, s *State) (Check, error) {
	items := prereqItems(s.Recipe)
	st, err := prereqSetStatus(c, items)
	if err != nil {
		return Check{}, fmt.Errorf("read what the features need: %w", err)
	}
	ready := true
	for _, it := range items {
		fp := st.Features[it.Feature]
		if fp.SetupBlockedReason != "" {
			return Check{Blocked: features.FeatureTitle(it.Feature) + ": " + fp.SetupBlockedReason, Fix: fixAt(types.RecipeFixFeatureBlocked, pageEnvironment)}, nil
		}
		ready = ready && fp.Ready
	}
	if ready {
		return Check{Done: true, Reason: "Everything the features need is there."}, nil
	}
	return Check{}, nil
}

// runPrerequisites sets up what every feature needs, as one set, and
// records the components it turned on (claimComponents).
func runPrerequisites(c *kube.Client, s *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	items := prereqItems(s.Recipe)
	var claim []string
	for _, it := range items {
		if !it.OperatorsOnly {
			claim = append(claim, it.Feature)
		}
	}
	return claimComponents(c, s, StepPrerequisites, claim, emit, func() (*types.OperationResponse, error) {
		return runPrereqSet(c, items, emit)
	})
}

// checkPrereqFor: what feature needs, for a model reached by exposure
// (Models: gateways need Connectivity Link too), is ready → done; a reason
// the setup cannot make it ready blocks.
func checkPrereqFor(c *kube.Client, feature, exposure string) (Check, error) {
	st, err := prereqStatus(c, exposure)
	if err != nil {
		return Check{}, fmt.Errorf("read what %s needs: %w", feature, err)
	}
	fp := st.Features[feature]
	switch {
	case fp.Ready:
		return Check{Done: true, Reason: "Everything it needs is there."}, nil
	case fp.SetupBlockedReason != "":
		return Check{Blocked: fp.SetupBlockedReason, Fix: fixAt(types.RecipeFixFeatureBlocked, pageEnvironment)}, nil
	}
	return Check{}, nil
}

// prereqRecordReadTimeout bounds the read of the prerequisites record
// after the setup, which also runs when the step's context has ended.
const prereqRecordReadTimeout = 10 * time.Second

// runPrereqFor runs Set up what feature needs, for a model reached by
// exposure, and records the components it turned on (claimComponents).
func runPrereqFor(c *kube.Client, s *State, step, feature, exposure string, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	return claimComponents(c, s, step, []string{feature}, emit, func() (*types.OperationResponse, error) {
		return features.RunPrerequisites(c, types.PrerequisitesRequest{Feature: feature, Exposure: exposure}, emit)
	})
}

// claimComponents runs setup and records the DataScienceCluster components
// it turned on (State.Components), from facts, not from what the record
// gained: a component of the features, recorded by Set up, that was not
// on before the step (features.OnComponents) and that the
// DataScienceCluster now has on under this tool's field manager
// (features.TurnedOnByTool). Set up records every component before its
// first patch, so a failed patch leaves later ones recorded but never
// changed: they are not claimed, and a Resume whose retry turns one on
// claims it then. A component on before the step is never claimed. A
// component whose patch went through is claimed also when the setup then
// failed. Each is claimed with the enablement ID Set up recorded for it
// (State.ComponentIDs), which the run's Clean up names. When a read fails
// nothing is claimed, and the step says so (its message, its progress and
// the log): the run's Clean up then does not offer them, Clean up
// everything still does.
func claimComponents(c *kube.Client, s *State, step string, feats []string, emit func(types.UpdateStepEvent), setup func() (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	onBefore, readErr := onComponents(c)
	res, err := setup()
	if readErr == nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Context()), prereqRecordReadTimeout)
		defer cancel()
		var after prereqRecordKeys
		if after, readErr = readPrereqKeys(c.WithContext(ctx)); readErr == nil {
			var gained []string
			for key, e := range after {
				// Turned on by this setup: off before it, recorded for its
				// features (with the enablement ID the setup wrote).
				if !onBefore[key] && slices.Contains(feats, e.feature) {
					gained = append(gained, key)
				}
			}
			if len(gained) > 0 {
				var on map[string]bool
				if on, readErr = turnedOnByTool(c.WithContext(ctx), gained); readErr == nil {
					for _, key := range gained {
						if on[key] {
							s.AddComponentID(key, after[key].id)
						}
					}
				}
			}
		}
	}
	if readErr != nil {
		note := fmt.Sprintf("The run cannot tell which DataScienceCluster components this step turned on (%v), so the recipe's Clean up does not offer them; Clean up everything on the Environment page does.", readErr)
		slog.Warn("recipe step: components not recorded", "step", step, "error", readErr)
		emit(types.UpdateStepEvent{Step: step, Status: "running", Message: note})
		if res != nil {
			res.Message = strings.TrimSpace(res.Message + " " + note)
			res.Logs = append(res.Logs, "WARN: "+note)
		}
	}
	return res, err
}

// prereqRecordKeys are the components of the prerequisites record, with
// the feature that turned each on and its enablement ID.
type prereqRecordKeys map[string]struct{ feature, id string }

func readPrereqKeys(c *kube.Client) (prereqRecordKeys, error) {
	rec, err := features.ReadPrereqRecord(c)
	if err != nil {
		return nil, err
	}
	out := prereqRecordKeys{}
	for key, comp := range rec.Components {
		out[key] = struct{ feature, id string }{comp.Feature, comp.ID}
	}
	return out, nil
}

// --- Pipelines ---------------------------------------------------------------

// checkS3: the tool's storage deployed and ready → done; storage that is
// not the tool's, or a reason setup refuses, blocks.
func checkS3(c *kube.Client, _ *State) (Check, error) {
	st := storage.S3Status(c)
	switch {
	case st.Deployed && st.ManagedByTool && st.Ready:
		return Check{Done: true, Reason: "The S3 storage is set up and ready."}, nil
	case st.SetupBlockedReason != "":
		return Check{Blocked: st.SetupBlockedReason, Fix: fixAt(types.RecipeFixFeatureBlocked, pageEnvironment)}, nil
	}
	return Check{}, nil
}

// runS3 is the Pipelines tab's Set up of the S3 storage, which waits for it.
func runS3(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	emit(types.UpdateStepEvent{Step: StepS3, Status: "running", Message: "Setting up the S3 storage"})
	return storage.SetupS3(c)
}

func projectOf(s *State) string {
	if s.Project != nil && s.Project.Name != "" {
		return s.Project.Name
	}
	return projectName(s.Recipe.Spec.Project)
}

// checkPipelineServer: the tool's pipeline server in the project is ready
// → done; one the tool did not create blocks (odh-dashboard shows only a
// project's first one).
func checkPipelineServer(c *kube.Client, s *State) (Check, error) {
	project := projectOf(s)
	dspas, err := storage.ListDSPAs(c, project)
	if errors.Is(err, storage.ErrDSPACRDMissing) {
		return Check{}, nil // Set up reports it
	}
	if err != nil {
		return Check{}, fmt.Errorf("list the pipeline servers in %s: %w", project, err)
	}
	for _, d := range dspas {
		if !d.ManagedByTool() {
			return Check{Blocked: fmt.Sprintf("Project %s has a pipeline server this tool did not create (%s); the dashboard shows only one per project. Nothing was changed.", project, d.Meta.Name), Fix: fixAt(types.RecipeFixFeatureBlocked, pageEnvironment)}, nil
		}
		if storage.PipelineServerState(d, "").Ready {
			return Check{Done: true, Reason: fmt.Sprintf("The pipeline server in %s is ready.", project)}, nil
		}
	}
	return Check{}, nil
}

// runPipelineServer is the Pipelines tab's Set up, then the wait the page
// makes in the browser, made here.
func runPipelineServer(c *kube.Client, s *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	project := projectOf(s)
	emit(types.UpdateStepEvent{Step: StepPipelineServer, Status: "running", Message: fmt.Sprintf("Setting up the pipeline server in %s", project)})
	res, err := storage.SetupPipelineServer(c, project)
	if err != nil || !res.Success {
		return res, err
	}
	emit(types.UpdateStepEvent{Step: StepPipelineServer, Status: "running", Message: fmt.Sprintf("Waiting for the pipeline server in %s to be ready (usually 1 to 3 minutes)", project)})
	if _, err := storage.WaitPipelineServerReady(c, project); err != nil {
		if ctxErr := c.Context().Err(); ctxErr != nil {
			return &types.OperationResponse{Success: false, Message: "Stopped while waiting for the pipeline server.", Logs: res.Logs}, ctxErr
		}
		code := "timeout"
		if errors.Is(err, storage.ErrPipelineServerFailed) {
			code = "prerequisites"
		}
		return &types.OperationResponse{Success: false, Message: fmt.Sprintf("The pipeline server in %s was set up but is not ready: %v. Resume waits again.", project, err), Logs: res.Logs, ErrorCode: kube.ErrorCodeOr(err, code)}, nil
	}
	return &types.OperationResponse{Success: true, Message: fmt.Sprintf("The pipeline server in %s is ready.", project), Logs: res.Logs}, nil
}

// --- MLflow ------------------------------------------------------------------

// checkMLflow: MLflow ready → done (whoever set it up: it is the
// cluster's one MLflow).
func checkMLflow(c *kube.Client, _ *State) (Check, error) {
	st, err := mlflow.ReadStatus(c)
	if err != nil {
		return Check{}, fmt.Errorf("read MLflow: %w", err)
	}
	if st.Ready {
		return Check{Done: true, Reason: "MLflow is ready."}, nil
	}
	if st.SetupBlockedReason != "" && !st.Deployed {
		return Check{Blocked: st.SetupBlockedReason, Fix: fixAt(types.RecipeFixFeatureBlocked, pageEnvironment)}, nil
	}
	return Check{}, nil
}

// runMLflow is the MLflow tab's Set up (when MLflow is not deployed), then
// the wait the page makes in the browser. Only the Set up makes MLflow the
// run's: one found deployed is waited for, not taken over.
func runMLflow(c *kube.Client, _ *State, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	var logs []string
	st, err := mlflow.ReadStatus(c)
	if err != nil {
		return fail(fmt.Sprintf("Cannot read MLflow: %v. Nothing was changed.", err), kube.ErrorCodeOr(err, "prerequisites"))
	}
	if !st.Deployed {
		emit(types.UpdateStepEvent{Step: StepMLflow, Status: "running", Message: "Setting up MLflow"})
		res, err := mlflow.Setup(c)
		if err != nil || !res.Success {
			return res, err
		}
		logs = res.Logs
	}
	emit(types.UpdateStepEvent{Step: StepMLflow, Status: "running", Message: "Waiting for MLflow to be ready (usually 1 to 3 minutes)"})
	if _, err := mlflow.WaitReady(c); err != nil {
		if ctxErr := c.Context().Err(); ctxErr != nil {
			return &types.OperationResponse{Success: false, Message: "Stopped while waiting for MLflow.", Logs: logs}, ctxErr
		}
		code := "timeout"
		if errors.Is(err, mlflow.ErrCannotStart) {
			code = "prerequisites"
		}
		return &types.OperationResponse{Success: false, Message: fmt.Sprintf("MLflow was set up but is not ready: %v. Resume waits again.", err), Logs: logs, ErrorCode: kube.ErrorCodeOr(err, code)}, nil
	}
	return &types.OperationResponse{Success: true, Message: "MLflow is ready.", Logs: logs}, nil
}
