package cluster

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/authz"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/features"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/mlflow"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/workbench"
)

// Project actions: what a signed-in user who is not a cluster-admin may
// run in one of their own data science projects (the non-admin design,
// recipes-handoff/env-features/non-admin-design-for-approval.md, section
// 1), and what each one sends with their token.
//
// pkg/api's gate (withProjectMutationAuth) runs an action for such a user
// only when an access review with their own token (a
// SelfSubjectAccessReview per request, authz.ReviewUserAccess) allows every
// request the action can send, so a user with partial rights is refused
// before anything is written, with what is missing. A cluster-admin skips
// the reviews: their "*" rule covers every request.
//
// The requests come from two places:
//   - the RBAC scan derives what the code sends to the API server
//     (Source ""): TestProjectActionPreflightMatchesTheScan fails when the
//     scan of an action's code and its rows here differ, and the golden
//     file's "project action requests" section shows them for review;
//   - what platform services send with the user's token, which the scan
//     cannot see, is listed by hand with its source at a pinned release:
//     the dashboard's gen-ai API for the playground
//     (features.GenAIRequests, Source "gen-ai") and MLflow's access reviews
//     for the samples (mlflow.AuthRules, Source "mlflow").

// The namespace a project action's request goes to.
const (
	// ScopeProject: the project the action runs in.
	ScopeProject = "project"
	// ScopeApps: RHOAI's applications namespace (its DSCInitialization's,
	// read with the facts client), where the dashboard's images, hardware
	// profiles and configuration are, which RHOAI lets every user read.
	ScopeApps = "apps"
	// ScopeCluster: cluster-scoped, only reads OpenShift grants every
	// signed-in user (basic-user): the StorageClasses, the projects list.
	ScopeCluster = "cluster"
)

// ProjectNameSelf is a Name that stands for the project itself (a read of
// its own namespace).
const ProjectNameSelf = "{project}"

// The sources of a project action's request.
const (
	SourceScan   = ""
	SourceGenAI  = "gen-ai"
	SourceMLflow = "mlflow"
	// SourceProjectAdmin is the check that the user is an admin of the
	// project (the non-admin design, amendment G1): a request the action
	// never sends, which the admin role grants and edit does not.
	SourceProjectAdmin = "project-admin"
)

// projectAdminCheck is the request whose review tells an admin of the
// project from an editor: create RoleBindings, which Kubernetes' admin
// role has and edit lacks (kubernetes v1.31.0 bootstrappolicy policy.go
// 288-296).
var projectAdminCheck = ProjectRequest{Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "rolebindings", Scope: ScopeProject, Source: SourceProjectAdmin}

// ProjectRequest is one request a project action can send with the user's
// token: what RBAC decides (verb, API group, resource, name) and where.
type ProjectRequest struct {
	Verb, Group, Resource, Name string
	Scope                       string
	Source                      string
	// When, if set, is the condition under which the action makes the
	// request on this cluster and project (WhenKueueQueues); the preflight
	// reviews it only then.
	When string
	// Target, if set, is the choice of a request body the run makes this
	// request for: a catalog model (its name), an MLflow sample (its ID),
	// the workbench teardown's deletion of its storage. A run needs only
	// the requests of the targets its body chooses (MissingFor); the
	// capabilities answer for every target together and for each one.
	Target string
}

// The workbench teardown's targets: its body keeps the storage, or
// deletes it too (types.WorkbenchRequest.DeleteStorage).
const (
	WorkbenchKeepStorage   = workbench.TargetKeepStorage
	WorkbenchDeleteStorage = workbench.TargetDeleteStorage
)

// WorkbenchTeardownTarget is the target of a workbench teardown's body.
func WorkbenchTeardownTarget(deleteStorage bool) string {
	if deleteStorage {
		return WorkbenchDeleteStorage
	}
	return WorkbenchKeepStorage
}

// forTarget is r made only for target.
func forTarget(r ProjectRequest, target string) ProjectRequest {
	r.Target = target
	return r
}

// WhenKueueQueues: a workbench setup reads the project's LocalQueues only
// when the project is Kueue-managed and Kueue is available to the
// dashboard (workbench.QueuesNeeded).
const WhenKueueQueues = "kueue-queues"

// ProjectAction is an action of the Environment page that acts in one
// project.
type ProjectAction struct {
	// ID is "<feature>.<action>", as the capabilities endpoint names it.
	ID string
	// Feature is the route's feature ("workbench", "playground",
	// "mlflow-samples"); Action is the request body's action.
	Feature, Action string
	// Label says what it does, for people.
	Label string
	// ForUsers: a user who is not a cluster-admin may run it (design
	// section 1). Otherwise only a cluster-admin does.
	ForUsers bool
	// Requests are what it can send with the user's token. Nil for an
	// action that is not ForUsers.
	Requests []ProjectRequest
	// AdminRefusal, when set, is why a cluster-admin may not run it (the
	// owner's decision: a cluster-admin does not create project S3
	// storage, and sets pipeline servers up on the shared storage).
	AdminRefusal string
	// Targets are the choices its request body makes among targets
	// (ProjectRequest.Target), when they are not only the names its
	// requests carry: a choice may need no request of its own (the
	// teardown that keeps the storage, the sample without a rollback).
	Targets []string
	// Prerequisites names the cluster check its gate runs
	// (ProjectFeatureBlock) when it is not its Feature's: a model's deploy
	// checks KServe's dependency check as the deploy itself does.
	Prerequisites string
}

// PrerequisitesKey names the cluster check of a's gate
// (ProjectFeatureBlock): its Prerequisites, else its Feature.
func (a ProjectAction) PrerequisitesKey() string {
	if a.Prerequisites != "" {
		return a.Prerequisites
	}
	return a.Feature
}

// modelSetupPrerequisites is the cluster check of a model's deploy:
// serving.ProjectModelsBlock.
const modelSetupPrerequisites = "models.setup"

func scanned(verb, group, resource, name, scope string) ProjectRequest {
	return ProjectRequest{Verb: verb, Group: group, Resource: resource, Name: name, Scope: scope}
}

// The workbench's own requests. Shared by its actions where the code is.
var (
	wbGetNotebook   = scanned("get", "kubeflow.org", "notebooks", workbench.Name, ScopeProject)
	wbPatchNotebook = scanned("patch", "kubeflow.org", "notebooks", workbench.Name, ScopeProject)
	wbGetStorage    = scanned("get", "", "persistentvolumeclaims", workbench.StorageName, ScopeProject)
	wbDeleteNb      = scanned("delete", "kubeflow.org", "notebooks", workbench.Name, ScopeProject)
	wbDeleteStorage = scanned("delete", "", "persistentvolumeclaims", workbench.StorageName, ScopeProject)
	wbListNotebooks = scanned("list", "kubeflow.org", "notebooks", "", ScopeProject)
	wbListPods      = scanned("list", "", "pods", "", ScopeProject)
	wbPipelineCfg   = scanned("get", "", "secrets", workbench.PipelineSecret, ScopeProject)
	wbProjProfiles  = scanned("list", "infrastructure.opendatahub.io", "hardwareprofiles", "", ScopeProject)
	wbAppsProfiles  = scanned("list", "infrastructure.opendatahub.io", "hardwareprofiles", "", ScopeApps)
)

// genAIRequests are the gen-ai API's requests of the playground calls.
func genAIRequests(calls ...string) []ProjectRequest {
	var out []ProjectRequest
	for _, r := range features.GenAIRequests {
		for _, c := range calls {
			if slices.Contains(r.Calls, c) {
				out = append(out, ProjectRequest{Verb: r.Verb, Group: r.Group, Resource: r.Resource, Name: r.Name, Scope: ScopeProject, Source: SourceGenAI})
				break
			}
		}
	}
	return out
}

// mlflowRequests are MLflow's access reviews of a samples action.
func mlflowRequests(action string) []ProjectRequest {
	return mlflowReviewRequests(mlflow.ActionReviews(action), "")
}

func mlflowReviewRequests(reviews []mlflow.AuthReview, target string) []ProjectRequest {
	var out []ProjectRequest
	for _, r := range reviews {
		out = append(out, ProjectRequest{Verb: r.Verb, Group: mlflow.AuthGroup, Resource: r.Resource, Name: r.Name, Scope: ScopeProject, Source: SourceMLflow, Target: target})
	}
	return out
}

// mlflowRollbackRequests are MLflow's access reviews of the rollback of an
// add, per sample (its target): an add that MLflow refuses half-way removes
// the sample again through its remove path (mlflow rollBackRefusedAdd), so
// the add of a sample needs what that sample's removal needs, and only that.
func mlflowRollbackRequests() []ProjectRequest {
	var out []ProjectRequest
	for _, id := range mlflow.SampleIDs {
		out = append(out, mlflowReviewRequests(mlflow.RollbackReviews(id), id)...)
	}
	return out
}

// The playground's own requests (the RBAC scan's): its server, read for
// ownership; the set up also checks the project and the tool's models, and
// which of the project's models have an address the playground can reach
// (their LLMInferenceServices and Services).
var playgroundServer = scanned("get", "ogx.io", "ogxservers", "lsd-genai-playground", ScopeProject)

var playgroundScanned = []ProjectRequest{
	scanned("get", "", "namespaces", ProjectNameSelf, ScopeProject),
	scanned("get", "", "services", "", ScopeProject),
	scanned("list", "serving.kserve.io", "llminferenceservices", "", ScopeProject),
	playgroundServer,
	scanned("get", "serving.kserve.io", "llminferenceservices", "granite-embedding-125m-english", ScopeProject),
	scanned("get", "serving.kserve.io", "llminferenceservices", "granite-embedding-english-r2", ScopeProject),
	scanned("get", "serving.kserve.io", "llminferenceservices", "qwen25-05b-instruct", ScopeProject),
	scanned("get", "serving.kserve.io", "llminferenceservices", "qwen3-1-7b", ScopeProject),
	scanned("get", "serving.kserve.io", "llminferenceservices", "qwen35-0-8b", ScopeProject),
	scanned("get", "serving.kserve.io", "llminferenceservices", "qwen35-2b", ScopeProject),
	scanned("get", "serving.kserve.io", "llminferenceservices", "qwen35-4b", ScopeProject),
	scanned("get", "serving.kserve.io", "llminferenceservices", "smollm2-135m-instruct", ScopeProject),
}

// The MLflow samples' own requests (the RBAC scan's): the projects list
// the run checks the project against.
var samplesScanned = []ProjectRequest{
	scanned("list", "project.openshift.io", "projects", "", ScopeCluster),
}

// perModel is verb on each catalog model's LLMInferenceService: the code
// writes each catalog name out (serving.ToolModelPath), so the scan sees
// one request per name. A request's run acts on the model it names only
// (its Target).
func perModel(verb string) []ProjectRequest {
	var out []ProjectRequest
	for _, m := range serving.ModelCatalog {
		out = append(out, forTarget(scanned(verb, "serving.kserve.io", "llminferenceservices", m.Name, ScopeProject), m.Name))
	}
	return out
}

// The model actions' own requests (the RBAC scan's): the model, its
// rollout (Deployments, pods and their events), the project's quotas, the
// hardware profiles and the dashboard's settings in RHOAI's applications
// namespace (as the dashboard's deploy form reads them), the model's
// Service for its in-cluster address; LocalQueues only where the
// dashboard uses Kueue (WhenKueueQueues, as the workbench's).
var modelSetupScanned = joinRequests(
	[]ProjectRequest{
		scanned("create", "serving.kserve.io", "llminferenceservices", "", ScopeProject),
		scanned("get", "", "namespaces", ProjectNameSelf, ScopeProject),
		scanned("get", "", "services", "", ScopeProject),
		scanned("get", "opendatahub.io", "odhdashboardconfigs", "odh-dashboard-config", ScopeApps),
		scanned("list", "", "events", "", ScopeProject),
		scanned("list", "", "pods", "", ScopeProject),
		scanned("list", "", "resourcequotas", "", ScopeProject),
		scanned("list", "apps", "deployments", "", ScopeProject),
		scanned("list", "infrastructure.opendatahub.io", "hardwareprofiles", "", ScopeApps),
		{Verb: "list", Group: "kueue.x-k8s.io", Resource: "localqueues", Scope: ScopeProject, When: WhenKueueQueues},
	},
	perModel("create"),
	perModel("delete"),
	perModel("get"),
	perModel("patch"),
)

func joinRequests(parts ...[]ProjectRequest) []ProjectRequest {
	var out []ProjectRequest
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// projectActions are the project actions, in the order the capabilities
// endpoint lists them.
var projectActions = []ProjectAction{
	{ID: "workbench.setup", Feature: "workbench", Action: "setup", Label: "Set up the workbench", ForUsers: true, Requests: []ProjectRequest{
		scanned("create", "", "persistentvolumeclaims", "", ScopeProject),
		scanned("create", "kubeflow.org", "notebooks", "", ScopeProject),
		wbDeleteStorage, wbDeleteNb,
		scanned("get", "", "namespaces", ProjectNameSelf, ScopeProject),
		wbGetStorage, wbPipelineCfg,
		scanned("get", "", "secrets", "rhoai-nightly-updater-s3", ScopeProject),
		scanned("get", "", "secrets", storage.ProjectConnectionSecretName, ScopeProject),
		wbGetNotebook,
		scanned("get", "opendatahub.io", "odhdashboardconfigs", "odh-dashboard-config", ScopeApps),
		wbListPods,
		scanned("list", "image.openshift.io", "imagestreams", "", ScopeApps),
		wbAppsProfiles, wbProjProfiles,
		wbListNotebooks,
		{Verb: "list", Group: "kueue.x-k8s.io", Resource: "localqueues", Scope: ScopeProject, When: WhenKueueQueues},
		scanned("list", "storage.k8s.io", "storageclasses", "", ScopeCluster),
	}},
	{ID: "workbench.start", Feature: "workbench", Action: "start", Label: "Start the workbench", ForUsers: true, Requests: []ProjectRequest{
		wbPipelineCfg, wbGetNotebook, wbProjProfiles, wbPatchNotebook,
	}},
	{ID: "workbench.stop", Feature: "workbench", Action: "stop", Label: "Stop the workbench", ForUsers: true, Requests: []ProjectRequest{
		wbGetNotebook, wbPatchNotebook,
	}},
	// The teardown deletes the storage only when its body asks for it.
	{ID: "workbench.teardown", Feature: "workbench", Action: "teardown", Label: "Delete the workbench", ForUsers: true,
		Targets: []string{WorkbenchKeepStorage, WorkbenchDeleteStorage}, Requests: []ProjectRequest{
			forTarget(wbDeleteStorage, WorkbenchDeleteStorage), wbDeleteNb, wbGetStorage, wbGetNotebook, wbListPods, wbListNotebooks,
		}},
	{ID: "workbench.delete-storage", Feature: "workbench", Action: "delete-storage", Label: "Delete the workbench's kept storage", ForUsers: true, Requests: []ProjectRequest{
		wbDeleteStorage, wbGetStorage, wbGetNotebook, wbListPods, wbListNotebooks,
	}},
	{ID: "playground.setup", Feature: "playground", Action: "setup", Label: "Set up the playground", ForUsers: true,
		Requests: joinRequests(playgroundScanned, genAIRequests("status", "install"))},
	{ID: "playground.teardown", Feature: "playground", Action: "teardown", Label: "Delete the playground", ForUsers: true,
		Requests: joinRequests([]ProjectRequest{playgroundServer}, genAIRequests("status", "delete"))},
	// An add that MLflow refuses half-way removes the sample again through
	// its remove path (mlflow rollBackRefusedAdd), so the add of a sample
	// needs what that sample's removal needs too: a user who may add but
	// not delete it is refused before anything is made, not left with half
	// a sample. Its targets are the samples its body chooses.
	{ID: "mlflow-samples.add", Feature: "mlflow-samples", Action: "add", Label: "Add MLflow sample data", ForUsers: true,
		Targets: mlflow.SampleIDs, Requests: joinRequests(samplesScanned, mlflowRequests("add"), mlflowRollbackRequests())},
	{ID: "mlflow-samples.remove", Feature: "mlflow-samples", Action: "remove", Label: "Remove MLflow sample data", ForUsers: true,
		Requests: joinRequests(samplesScanned, mlflowRequests("remove"))},
	// Regenerate replaces the demo's data: not in the design's list of
	// what users may run (section 1: add, remove), so a cluster-admin's.
	{ID: "mlflow-samples.regenerate", Feature: "mlflow-samples", Action: "regenerate", Label: "Regenerate the MLflow demo"},
	// Project S3 storage: set up, repair and delete by admins of the
	// project only (G1; projectAdminCheck). A cluster-admin repairs and
	// deletes one, and does not set one up.
	{ID: "project-s3.setup", Feature: "project-s3", Action: "setup", Label: "Set up the project's S3 storage", ForUsers: true,
		AdminRefusal: storage.AdminCannotCreateProjectStorage, Requests: joinRequests(projectS3Apply, []ProjectRequest{projectAdminCheck})},
	{ID: "project-s3.repair", Feature: "project-s3", Action: "repair", Label: "Repair the project's S3 storage", ForUsers: true,
		Requests: joinRequests(projectS3Apply, []ProjectRequest{projectAdminCheck})},
	{ID: "project-s3.delete", Feature: "project-s3", Action: "delete", Label: "Delete the project's S3 storage", ForUsers: true,
		Requests: joinRequests(projectS3Delete, []ProjectRequest{projectAdminCheck})},
	// Its pipeline server: admins and editors of the project.
	{ID: "project-pipeline-server.setup", Feature: "project-pipeline-server", Action: "setup", Label: "Set up the pipeline server on the project's S3 storage", ForUsers: true,
		AdminRefusal: storage.AdminUsesSharedStorage, Requests: projectPipelineSetup},
	{ID: "project-pipeline-server.teardown", Feature: "project-pipeline-server", Action: "teardown", Label: "Delete the pipeline server on the project's S3 storage", ForUsers: true,
		Requests: projectPipelineTeardown},
	// A project's models (the design's section 1 row "Model, internal,
	// token auth off"): reached only inside the cluster, no gateway, no
	// MaaS, no Role or RoleBinding, nothing outside the project; through
	// the gateway or with token authentication a cluster-admin's (the
	// Models tab). The delete leaves token objects a cluster-admin's setup
	// made to garbage collection, so it needs no rights on them.
	{ID: "models.setup", Feature: "models", Action: serving.ProjectModelSetup, Label: "Deploy a model", ForUsers: true, Requests: modelSetupScanned, Prerequisites: modelSetupPrerequisites},
	{ID: "models.teardown", Feature: "models", Action: serving.ProjectModelTeardown, Label: "Delete a model", ForUsers: true, Requests: joinRequests(
		perModel("delete"),
		perModel("get"),
	)},
}

// The project storage's own requests (the RBAC scan's), by its objects'
// names.
func projectS3Requests(verbs ...string) []ProjectRequest {
	var out []ProjectRequest
	for _, o := range []struct{ group, resource, name string }{
		{"", "persistentvolumeclaims", storage.ProjectS3PVC},
		{"", "secrets", storage.ProjectS3Secret},
		{"networking.k8s.io", "networkpolicies", storage.ProjectS3NetworkPolicy},
		{"apps", "deployments", storage.ProjectS3Deployment},
		{"", "services", storage.ProjectS3Service},
	} {
		for _, v := range verbs {
			out = append(out, scanned(v, o.group, o.resource, o.name, ScopeProject))
		}
	}
	return out
}

var (
	// The pods of the storage (label app=nightly-s3): a rollback and a
	// delete remove the NetworkPolicy only once none is left.
	projectS3Pods  = scanned("list", "", "pods", "", ScopeProject)
	projectS3Apply = joinRequests(projectS3Requests("create", "get", "patch", "delete"), []ProjectRequest{projectS3Pods,
		// Whether a pipeline server uses it, before a new key is made.
		scanned("list", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", "", ScopeProject),
		scanned("create", "", "persistentvolumeclaims", "", ScopeProject),
		scanned("create", "", "secrets", "", ScopeProject),
		scanned("create", "networking.k8s.io", "networkpolicies", "", ScopeProject),
		scanned("create", "apps", "deployments", "", ScopeProject),
		scanned("create", "", "services", "", ScopeProject),
	})
	projectS3Delete = joinRequests(projectS3Requests("get", "delete"), []ProjectRequest{projectS3Pods,
		scanned("list", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", "", ScopeProject),
	})
	projectPipelineSetup = []ProjectRequest{
		scanned("create", "", "secrets", "", ScopeProject),
		scanned("create", "", "secrets", storage.DSPASecretName, ScopeProject),
		scanned("create", "", "secrets", storage.ProjectConnectionSecretName, ScopeProject),
		scanned("create", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", "", ScopeProject),
		scanned("create", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", storage.DSPAName, ScopeProject),
		scanned("delete", "", "secrets", storage.DSPASecretName, ScopeProject),
		scanned("delete", "", "secrets", storage.ProjectConnectionSecretName, ScopeProject),
		scanned("delete", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", storage.DSPAName, ScopeProject),
		scanned("get", "", "secrets", storage.DSPASecretName, ScopeProject),
		scanned("get", "", "secrets", storage.ProjectConnectionSecretName, ScopeProject),
		scanned("get", "", "secrets", storage.ProjectS3Secret, ScopeProject),
		scanned("get", "", "persistentvolumeclaims", storage.ProjectS3PVC, ScopeProject),
		scanned("get", "", "services", storage.ProjectS3Service, ScopeProject),
		scanned("get", "networking.k8s.io", "networkpolicies", storage.ProjectS3NetworkPolicy, ScopeProject),
		scanned("get", "apps", "deployments", storage.ProjectS3Deployment, ScopeProject),
		scanned("get", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", storage.DSPAName, ScopeProject),
		scanned("list", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", "", ScopeProject),
		scanned("patch", "", "secrets", storage.DSPASecretName, ScopeProject),
		scanned("patch", "", "secrets", storage.ProjectConnectionSecretName, ScopeProject),
		scanned("patch", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", storage.DSPAName, ScopeProject),
	}
	projectPipelineTeardown = []ProjectRequest{
		scanned("delete", "", "secrets", storage.DSPASecretName, ScopeProject),
		scanned("delete", "", "secrets", storage.ProjectConnectionSecretName, ScopeProject),
		scanned("delete", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", storage.DSPAName, ScopeProject),
		scanned("get", "", "secrets", storage.DSPASecretName, ScopeProject),
		scanned("get", "", "secrets", storage.ProjectConnectionSecretName, ScopeProject),
		scanned("get", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", storage.DSPAName, ScopeProject),
		scanned("list", "datasciencepipelinesapplications.opendatahub.io", "datasciencepipelinesapplications", "", ScopeProject),
		scanned("list", "kubeflow.org", "notebooks", "", ScopeProject),
		scanned("patch", "kubeflow.org", "notebooks", "", ScopeProject),
	}
)

// ProjectActions are the project actions (a copy).
func ProjectActions() []ProjectAction {
	return slices.Clone(projectActions)
}

// ProjectActionID is the ID of feature's action.
func ProjectActionID(feature, action string) string { return feature + "." + action }

// ProjectActionByID is the project action with this ID.
func ProjectActionByID(id string) (ProjectAction, bool) {
	for _, a := range projectActions {
		if a.ID == id {
			return a, true
		}
	}
	return ProjectAction{}, false
}

// ErrAppsNamespaceUnknown: an action reads in RHOAI's applications
// namespace, which could not be read (fail closed).
var ErrAppsNamespaceUnknown = errors.New("RHOAI's applications namespace could not be read")

// accessRequest is r for project, with apps the applications namespace.
func (r ProjectRequest) accessRequest(project, apps string) (AccessRequest, error) {
	out := AccessRequest{Verb: r.Verb, Group: r.Group, Resource: r.Resource, Name: r.Name}
	if r.Name == ProjectNameSelf {
		out.Name = project
	}
	switch r.Scope {
	case ScopeProject:
		out.Namespace = project
	case ScopeApps:
		if apps == "" {
			return AccessRequest{}, ErrAppsNamespaceUnknown
		}
		out.Namespace = apps
	case ScopeCluster:
	default:
		return AccessRequest{}, fmt.Errorf("unknown scope %q", r.Scope)
	}
	return out, nil
}

// AccessRequest is authz.AccessRequest.
type AccessRequest = authz.AccessRequest

// MissingPermission is a request the user's RBAC does not allow, with who
// can grant it.
type MissingPermission struct {
	Request AccessRequest `json:"request"`
	// Text says it for people: the request and who can grant it.
	Text string `json:"text"`
	// Source is the request's source in the action's table (its wording).
	Source string `json:"-"`
	// Target: the body's choice the request is made for
	// (ProjectRequest.Target), "" for every run.
	Target string `json:"-"`
	// Problem, for a request whose review failed (ActionReview.Unchecked),
	// says how: an HTTP status or a category, never the API's words.
	Problem string `json:"-"`
}

// ActionReview is the preflight's answer for one action: what the user's
// RBAC does not allow (none: allowed), or Err when it could not be told
// (fail closed: the action is not allowed).
//
// Unchecked are its requests whose access review failed, each with how
// (MissingPermission.Problem): a run that needs one cannot be told (fail
// closed, UncheckedProblem), a run that needs none of them (another
// target's) is answered by Missing.
type ActionReview struct {
	Missing   []MissingPermission
	Unchecked []MissingPermission
	Err       error
}

// ErrAccessReviewFailed: an access review with the user's token could not
// be made or came back without a decision.
var ErrAccessReviewFailed = authz.ErrAccessReviewFailed

// UncheckedProblem says why a run whose needed requests are unchecked (as
// MissingFor gives them for its targets) cannot be told: each way their
// reviews failed, once.
func UncheckedProblem(unchecked []MissingPermission) error {
	var how []string
	for _, m := range unchecked {
		if !slices.Contains(how, m.Problem) {
			how = append(how, m.Problem)
		}
	}
	return fmt.Errorf("%w (%s; %d of the requests it needs not checked)", ErrAccessReviewFailed, strings.Join(how, ", "), len(unchecked))
}

// ReviewProjectActions reviews the requests of the actions ids in project
// with the user's own token (u; apps is RHOAI's applications namespace, ""
// when it is not known) and returns each action's answer. Each distinct
// request is reviewed once, however many actions send it, and a
// conditional request (When) only where the action makes it. With targets
// (what a run's body chooses), a request made only for another target is
// not reviewed: a run waits for, and fails on, its own reviews only; nil
// targets (the capabilities) review every target's. An action
// whose requests cannot be resolved (it needs the applications namespace,
// or its condition cannot be read) gets its own Err, the others are still
// reviewed. A review that fails concerns only the actions that send its
// request (ActionReview.Unchecked); the others keep their answers. It
// fails closed: an action users may not run, a client that is not the
// user's, or a token the API server does not accept (401) is an error for
// the whole call.
func ReviewProjectActions(u *Client, ids []string, project, apps string, targets []string) (map[string]ActionReview, error) {
	type key = AccessRequest
	out := map[string]ActionReview{}
	index := map[key]int{}
	var distinct []AccessRequest
	per := map[string][]key{}
	// sources: per action, the source of each request that has its own
	// wording (the same request may be another action's with another).
	sources := map[string]map[key]string{}
	// made: per action, the target a request is made for; "" when one of
	// its rows is made for every run (then every run needs it).
	made := map[string]map[key]string{}
	type cond struct {
		v   bool
		err error
	}
	conds := map[string]cond{}
	condition := func(when string) (bool, error) {
		if c, ok := conds[when]; ok {
			return c.v, c.err
		}
		var c cond
		switch when {
		case WhenKueueQueues:
			c.v, c.err = workbench.QueuesNeeded(u, project, apps)
		default:
			c.err = fmt.Errorf("unknown condition %q", when)
		}
		conds[when] = c
		return c.v, c.err
	}
actions:
	for _, id := range ids {
		a, ok := ProjectActionByID(id)
		if !ok || !a.ForUsers {
			return nil, fmt.Errorf("%q is not a project action users may run", id)
		}
		var reqs []key
		sources[id] = map[key]string{}
		made[id] = map[key]string{}
		for _, r := range a.Requests {
			if r.When != "" {
				if apps == "" {
					out[id] = ActionReview{Err: ErrAppsNamespaceUnknown}
					continue actions
				}
				needed, err := condition(r.When)
				if err != nil {
					out[id] = ActionReview{Err: err}
					continue actions
				}
				if !needed {
					continue
				}
			}
			req, err := r.accessRequest(project, apps)
			if err != nil {
				out[id] = ActionReview{Err: err}
				continue actions
			}
			if !slices.Contains(reqs, req) {
				reqs = append(reqs, req)
				made[id][req] = r.Target
			} else if made[id][req] != r.Target {
				made[id][req] = ""
			}
			if r.Source != SourceScan && sources[id][req] == "" {
				sources[id][req] = r.Source
			}
		}
		if len(targets) > 0 {
			reqs = slices.DeleteFunc(reqs, func(req key) bool {
				return made[id][req] != "" && !slices.Contains(targets, made[id][req])
			})
		}
		per[id] = reqs
		for _, req := range reqs {
			if _, seen := index[req]; !seen {
				index[req] = len(distinct)
				distinct = append(distinct, req)
			}
		}
	}
	reviews, err := authz.ReviewUserAccess(u, distinct)
	if err != nil {
		return nil, err
	}
	no, failed := map[key]bool{}, map[key]string{}
	for _, d := range reviews.Denied {
		no[d] = true
	}
	for _, f := range reviews.Failed {
		failed[f.Request] = f.Problem
	}
	for id, reqs := range per {
		r := ActionReview{}
		for _, req := range reqs {
			problem, bad := failed[req]
			if !no[req] && !bad {
				continue
			}
			src := sources[id][req]
			m := MissingPermission{Request: req, Text: missingText(req, src, project), Source: src, Target: made[id][req], Problem: problem}
			if bad {
				r.Unchecked = append(r.Unchecked, m)
			} else {
				r.Missing = append(r.Missing, m)
			}
		}
		out[id] = r
	}
	return out, nil
}

// saidRequest is r as the missing texts say it: a create without the
// name of the object. RBAC cannot restrict create by resource name
// (Kubernetes docs, Using RBAC Authorization, "Referring to resources":
// the new object's name may not be known at authorization time), so a
// name would suggest a grant that does not exist, and the action's
// create of the collection already says the same permission.
func saidRequest(r AccessRequest) AccessRequest {
	if r.Verb == "create" {
		r.Name = ""
	}
	return r
}

// missingText says a missing request and who can grant it.
// source is the request's source in the action's table: its wording.
func missingText(r AccessRequest, source, project string) string {
	r = saidRequest(r)
	switch {
	case source == SourceProjectAdmin && r.Namespace == project:
		return fmt.Sprintf("Only an admin of project %s sets up, repairs and deletes its S3 storage (the OpenShift admin role there); ask an admin of project %s.", project, project)
	}
	if r.Namespace == project {
		return fmt.Sprintf("%s: ask an admin of project %s to give you the edit role there.", r, project)
	}
	return fmt.Sprintf("%s: RHOAI lets every signed-in user read this, but your account may not; ask a cluster-admin.", r)
}

// MissingTextFor is the text of a missing request r (from source) of an
// action in project, with who can grant it.
func MissingTextFor(r AccessRequest, source, project string) string {
	return missingText(r, source, project)
}

// ProjectActionTargets are the choices among targets the body of action
// id makes (ProjectRequest.Target): the action's Targets, or else its
// requests' targets (the catalog models), each once, in the action's order;
// none for an action without targets. The action's access reviews already
// cover each of them.
func ProjectActionTargets(id string) []string {
	a, _ := ProjectActionByID(id)
	if len(a.Targets) > 0 {
		return slices.Clone(a.Targets)
	}
	var out []string
	for _, r := range a.Requests {
		// A retired model is a choice of a setup too: the setup takes it
		// in place, over the tool's own model of it (serving planModel).
		if r.Target != "" && !slices.Contains(out, r.Target) {
			out = append(out, r.Target)
		}
	}
	return out
}

// MissingFor is what of missing a run needs. With targets (what its body
// chooses: a catalog model, MLflow samples, the teardown's storage
// choice), a request made for another target is not needed. Without (the
// capabilities: any target), every request is; one that names its own
// target (a catalog model) stands for "the one chosen", without a name,
// each once.
func MissingFor(missing []MissingPermission, targets []string, project string) []MissingPermission {
	var out []MissingPermission
	for _, m := range missing {
		switch {
		case m.Target == "":
		case len(targets) > 0:
			if !slices.Contains(targets, m.Target) {
				continue
			}
		case m.Request.Name == m.Target:
			m.Request.Name = ""
			m.Text = missingText(m.Request, m.Source, project)
			if slices.ContainsFunc(out, func(o MissingPermission) bool { return o.Request == m.Request }) {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// MissingSummary is the refusal of an action whose requests are missing:
// what, who can grant it, and that nothing was changed.
func MissingSummary(label, project string, missing []MissingPermission) string {
	return MissingSummaryFor(label, project, missing) + " Nothing was changed."
}

// MissingSummaryFor is what a capability says of an action whose requests
// are missing: the same as the gate's refusal, without "Nothing was
// changed" (nothing was tried). It is short: when the user is not an
// admin of the project and the action needs one (the project-admin
// check), only that; else the missing requests in the project, grouped by
// object, then who grants them once, and the same for the requests outside
// the project.
func MissingSummaryFor(label, project string, missing []MissingPermission) string {
	var inProject, elsewhere []AccessRequest
	for _, m := range missing {
		switch {
		case m.Source == SourceProjectAdmin && m.Request.Namespace == project:
			return fmt.Sprintf("Only an admin of project %s can %s; ask one of them.", project, lowerFirst(label))
		case m.Request.Namespace == project:
			inProject = append(inProject, m.Request)
		default:
			elsewhere = append(elsewhere, m.Request)
		}
	}
	var parts []string
	if len(inProject) > 0 {
		parts = append(parts, fmt.Sprintf("%s in %s needs permissions your OpenShift account does not have there: %s. Ask an admin of project %s to give you the edit role there.", label, project, requestsText(inProject, false), project))
	}
	if len(elsewhere) > 0 {
		parts = append(parts, fmt.Sprintf("%s needs reads RHOAI lets every signed-in user make, which your account may not: %s. Ask a cluster-admin.", label, requestsText(elsewhere, true)))
	}
	return strings.Join(parts, " ")
}

// requestsText says requests for people, each object once with its verbs
// ("delete and patch llminferenceservices.serving.kserve.io
// smollm2-135m-instruct"), in the order first seen, a create without a
// name (saidRequest); withNamespace adds where.
func requestsText(reqs []AccessRequest, withNamespace bool) string {
	type object struct{ group, resource, subresource, name, namespace string }
	var order []object
	verbs := map[object][]string{}
	for _, r := range reqs {
		r = saidRequest(r)
		o := object{r.Group, r.Resource, r.Subresource, r.Name, r.Namespace}
		if !withNamespace {
			o.namespace = ""
		}
		if _, seen := verbs[o]; !seen {
			order = append(order, o)
		}
		if !slices.Contains(verbs[o], r.Verb) {
			verbs[o] = append(verbs[o], r.Verb)
		}
	}
	texts := make([]string, 0, len(order))
	for _, o := range order {
		v := verbs[o]
		slices.Sort(v)
		words := strings.Join(v, ", ")
		if len(v) > 1 {
			words = strings.Join(v[:len(v)-1], ", ") + " and " + v[len(v)-1]
		}
		// The request's own words without its verb (String starts " <resource>").
		obj := AccessRequest{Group: o.group, Resource: o.resource, Subresource: o.subresource, Name: o.name, Namespace: o.namespace}.String()
		texts = append(texts, words+obj)
	}
	return strings.Join(texts, "; ")
}

// lowerFirst is s with its first letter in lower case ("Delete the ..." ->
// "delete the ...").
func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// MissingTexts are the texts of missing, each once (requests may share
// their words).
func MissingTexts(missing []MissingPermission) []string {
	texts := make([]string, 0, len(missing))
	for _, m := range missing {
		if !slices.Contains(texts, m.Text) {
			texts = append(texts, m.Text)
		}
	}
	return texts
}

// projectFeatureComponents are the DataScienceCluster components a
// feature's project actions need.
func projectFeatureComponents(feature string) []envkit.FeatureComponent {
	switch feature {
	case "workbench":
		return []envkit.FeatureComponent{workbench.Component}
	case "mlflow-samples":
		return []envkit.FeatureComponent{envkit.MLflowComponent}
	case "playground":
		return features.PlaygroundComponents
	case "project-pipeline-server":
		return []envkit.FeatureComponent{envkit.PipelinesComponent}
	case "models":
		return []envkit.FeatureComponent{serving.KServeComponent}
	}
	return nil
}

// ProjectFeatureBlock is why feature's project actions cannot run on this
// cluster, with its errorCode ("prerequisites", or
// envkit.ErrorCodePrerequisitesUnknown when the DataScienceCluster cannot
// be read: fail closed), "" when they may. It reads the
// DataScienceCluster with the facts client (envkit.SetupComponentBlock).
// feature is an action's PrerequisitesKey: a model's deploy is refused as
// its own check refuses it (serving.ProjectModelsBlock: KServe off, its
// dependency check not run yet, or naming what Set up what Models needs
// installs), in the words a project user may read.
func ProjectFeatureBlock(c *Client, feature string) (string, string) {
	if feature == modelSetupPrerequisites {
		return serving.ProjectModelsBlock(c)
	}
	for _, fc := range projectFeatureComponents(feature) {
		if reason, code := envkit.SetupComponentBlock(c, fc); reason != "" {
			return reason, code
		}
	}
	return "", ""
}

// NeedsAppsNamespace reports whether one of the actions ids sends a
// request to RHOAI's applications namespace.
func NeedsAppsNamespace(ids []string) bool {
	for _, id := range ids {
		a, _ := ProjectActionByID(id)
		for _, r := range a.Requests {
			if r.Scope == ScopeApps {
				return true
			}
		}
	}
	return false
}

// ProjectAppsNamespace is RHOAI's applications namespace, as its
// DSCInitialization names it, read with c's facts client (the
// ServiceAccount's; rhoai.DiscoverNamespaces). An error (RHOAI not
// installed, the read failed) says only how the read failed, not the
// ServiceAccount's error text.
func ProjectAppsNamespace(c *Client) (string, error) {
	ns, err := rhoai.DiscoverNamespaces(c)
	if err != nil {
		if errors.Is(err, rhoai.ErrNoDSCInitialization) {
			return "", fmt.Errorf("%w: RHOAI has no DSCInitialization on this cluster", ErrAppsNamespaceUnknown)
		}
		kube.LogFactReadFailure("cannot read RHOAI's applications namespace for a project action", "DSCInitialization", err)
		return "", fmt.Errorf("%w (%s)", ErrAppsNamespaceUnknown, kube.FactReadProblem(err))
	}
	if ns.Applications == "" {
		return "", ErrAppsNamespaceUnknown
	}
	return ns.Applications, nil
}
