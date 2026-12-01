package workbench

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/authz"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Workbenches are served by this DataScienceCluster component
// (rhods-operator api/datasciencecluster v1-v3: "workbenches").
var Component = envkit.FeatureComponent{Feature: "Workbenches", Keys: []string{"workbenches"}}

// Workbench status labels as rendered in the dashboard (pages/projects/notebook
// utils.ts, concepts/notebooks/NotebookStatusLabel.tsx).
const (
	StateStarting = "starting"
	StateRunning  = "running"
	StateStopping = "stopping"
	StateStopped  = "stopped"
	StateFailed   = "failed"
)

// Unsupported returns text when workbenches cannot be configured in the
// RHOAI 3 style, or "" when they can: a v1-only DataScienceCluster implies
// RHOAI 2.x, where workbenches rely on per-Route oauth-proxy (inject-oauth)
// rather than kube-rbac-proxy on the shared gateway (the dashboard 3.x form
// sets inject-auth). Setup dry-run validates the controller as well
// (kubeRBACProxy).
func Unsupported(dsc rhoai.DSCRead) string {
	if dsc.State == rhoai.DSCStatePresent && dsc.Version == "v1" {
		return "This cluster runs RHOAI 2.x (its DataScienceCluster API is v1 only). This tool sets up workbenches the RHOAI 3 way (kube-rbac-proxy on the shared gateway), which 2.x does not have. Create a workbench in the dashboard instead."
	}
	return ""
}

// componentOn is envkit.ComponentOn.
func componentOn(dsc rhoai.DSCRead, key string) bool { return envkit.ComponentOn(dsc, key) }

// stopped follows dashboard isStopped: the stop annotation is present and
// differs from the controller create-time lock token.
func stopped(meta kube.ObjectMeta) bool {
	v, ok := meta.Annotations[StoppedAnnotation]
	return ok && v != controllerLock
}

// terminal holds Waiting reasons that stay until something fixes them—the
// workbench counts as failed.
var terminal = []string{"ImagePullBackOff", "ErrImagePull", "InvalidImageName", "CrashLoopBackOff", "CreateContainerConfigError", "CreateContainerError", "RunContainerError"}

// State mirrors how the dashboard classifies a workbench
// (pages/projects/notebook/service.ts, utils.ts). podsReady means some pod has
// every container ready and running, kube-rbac-proxy included; pair that with
// isStopped for Starting, Running, Stopping, or Stopped. While still Starting,
// a container stuck in a non-recovering Waiting reason (bad image pull, crash
// loop, absent Secret, and similar) yields Failed plus that reason.
func State(nb Notebook, pods []Pod) (state, reason, message string) {
	ready := false
	// Every pod counts, a terminating one too, as the dashboard counts
	// them (pages/projects/notebook/service.ts): a stopped workbench whose
	// pod is still going away reads Stopping until it is gone.
	for _, p := range pods {
		if len(p.Status.ContainerStatuses) == 0 {
			continue
		}
		all := true
		for _, cs := range p.Status.ContainerStatuses {
			all = all && cs.Ready && cs.State.Running != nil
		}
		ready = ready || all
	}
	isStopped := stopped(nb.Metadata)
	switch {
	case !isStopped && ready:
		return StateRunning, "", ""
	case isStopped && ready:
		return StateStopping, "", ""
	case isStopped:
		return StateStopped, "", ""
	}
	for _, p := range pods {
		if p.Metadata.Terminating() {
			continue
		}
		for _, cs := range p.Status.ContainerStatuses {
			if w := cs.State.Waiting; w != nil && slices.Contains(terminal, w.Reason) {
				if rhoai.IsImagePullReason(w.Reason) {
					// The kind, never the kubelet's message: a registry
					// error can carry a signed URL.
					return StateFailed, w.Reason, rhoai.PullFailureNote(w.Reason, w.Message, cs.Image, p.Metadata.Name, p.Metadata.Namespace)
				}
				return StateFailed, w.Reason, kube.FirstNonEmpty(w.Message, w.Reason)
			}
		}
		for _, cond := range p.Status.Conditions {
			if cond.Type == "PodScheduled" && cond.Status == "False" {
				return StateStarting, kube.FirstNonEmpty(cond.Reason, "Unschedulable"), cond.Message
			}
		}
	}
	return StateStarting, "", ""
}

// runsDeprecatedImage reports whether the ImageStream of the workbench's image
// selection (stream:tag) is deprecated, as the dashboard's workbench table
// labels it (odh-dashboard rhoai-3.7-ea.1 NotebookImageDisplayName.tsx
// L99-101, L400-402). This tool's workbenches run images of RHOAI's
// applications namespace (the annotation opendatahub.io/workbench-image-namespace
// is "" then); one of another namespace, or a read that fails, shows no label.
func runsDeprecatedImage(c *kube.Client, nb Notebook, sel string) bool {
	name, _, ok := cutLast(sel, ":")
	if !ok || nb.Metadata.Annotations["opendatahub.io/workbench-image-namespace"] != "" {
		return false
	}
	apps, err := rhoai.AppsNamespace(c)
	if err != nil {
		return false
	}
	streams, err := listImageStreams(c, apps)
	if err != nil {
		return false
	}
	for _, s := range streams {
		if s.Metadata.Name == name {
			return s.deprecated()
		}
	}
	return false
}

// itemState builds a WorkbenchState from the project's nightly-workbench and
// PVC; found is false only if both resources are missing.
func itemState(c *kube.Client, project, dashboardURL string, rec Record) (types.WorkbenchState, bool, error) {
	st := types.WorkbenchState{ResourceState: types.ResourceState{Namespace: project, Name: Name}}
	nb, found, err := readNotebook(c, project)
	if err != nil {
		return st, false, err
	}
	pvc, pvcFound, err := readStorage(c, project)
	if err != nil {
		return st, false, err
	}
	var usersErr error
	if pvcFound {
		st.Storage = &types.WorkbenchStorage{Name: StorageName, Size: pvc.Spec.Resources.Requests["storage"], StorageClass: pvc.Spec.StorageClassName, ManagedByTool: rec.OwnsStorage(pvc.Metadata)}
		// What else uses it, so the page warns before a delete refuses.
		e, _ := rec.Get(project)
		st.Storage.UsedBy, usersErr = storageUsers(c, project, e.UID)
		if usersErr != nil {
			st.Storage.UsedByProblem = usersErr.Error()
		}
	}
	if !found {
		st.ManagedByTool = true
		if pvcFound {
			// Set up's own check of the storage, so the page offers Set up
			// only when it accepts it.
			st.Storage.SetupBlockedReason, _, _ = storageSetupRefusal(project, pvc.Metadata, rec, st.Storage.UsedBy, usersErr)
		}
		return st, pvcFound, nil
	}
	st.Deployed = true
	st.UID = nb.Metadata.UID
	st.ManagedByTool = rec.OwnsNotebook(nb.Metadata)
	st.Terminating = nb.Metadata.Terminating()
	st.URL = OpenURL(dashboardURL, project)
	st.Image = nb.Metadata.Annotations[imageDisplayAnnotation]
	if sel := nb.Metadata.Annotations[imageSelectionAnnotation]; sel != "" {
		st.Image = kube.FirstNonEmpty(st.Image, sel)
		if _, tag, ok := cutLast(sel, ":"); ok && st.Image != sel {
			st.Image += " (" + tag + ")"
		}
		st.ImageDeprecated = runsDeprecatedImage(c, nb, sel)
	}
	st.HardwareProfile = profileLabel(c, profileNamespace(c, project, nb.Metadata.Annotations[profileNamespaceAnnotation]), nb.Metadata.Annotations[profileNameAnnotation])
	for _, ct := range nb.Spec.Template.Spec.Containers {
		if ct.Name == Name {
			st.CPU, st.Memory = ResourceText(ct.Resources.Requests["cpu"]), ResourceText(ct.Resources.Requests["memory"])
		}
	}
	_, st.ConnectionAttached = withoutEntry(nb.Metadata.Annotations[ConnectionsAnnotation], project)
	if st.Terminating {
		st.State = StateStopping
		return st, true, nil
	}
	pods, err := listPods(c, project)
	if err != nil {
		return st, true, err
	}
	state, reason, msg := State(nb, pods)
	st.State, st.WaitingReason = state, reason
	st.Ready = state == StateRunning
	st.TerminalError = state == StateFailed
	if msg != "" {
		st.Message = kube.TruncateText(msg, 300)
	}
	return st, true, nil
}

func cutLast(s, sep string) (string, string, bool) {
	for i := len(s) - len(sep); i >= 0; i-- {
		if s[i:i+len(sep)] == sep {
			return s[:i], s[i+len(sep):], true
		}
	}
	return s, "", false
}

// GetStatus produces admin-facing Workbench feature status: DSC/cluster facts
// via sa, user-scoped inventory through u, the target project's
// nightly-workbench, and the resources Set up would apply there.
func GetStatus(sa, u *kube.Client, project string) (*types.WorkbenchStatus, error) {
	return getStatus(sa, u, project, false)
}

// GetProjectStatus is GetStatus of project only, for a user who is not a
// cluster-admin: nothing is read in the tool's other projects, with the
// user's token or otherwise.
func GetProjectStatus(sa, u *kube.Client, project string) (*types.WorkbenchStatus, error) {
	if project == "" {
		return nil, fmt.Errorf("a project is required")
	}
	return getStatus(sa, u, project, true)
}

func getStatus(sa, u *kube.Client, project string, onlyProject bool) (*types.WorkbenchStatus, error) {
	if !u.ActsAsUser() {
		return nil, authz.ErrNotUserClient
	}
	st := &types.WorkbenchStatus{Project: project}
	u = record.SnapshotView(u)
	st.Pending = record.PendingNote(u, PendingPart, func(p string) bool { return project == "" || p == project })
	dsc, dscErr := rhoai.ReadFirstDSC(sa)
	if dscErr == nil {
		st.Blocked = envkit.ComponentBlockFor(u, dsc, Component)
		st.Unsupported = Unsupported(dsc)
	}
	dashURL := dashdev.DashboardURL(sa)
	rec, err := ReadRecord(u)
	if err != nil {
		return nil, err
	}
	projects := rec.Projects()
	if onlyProject {
		projects = nil
	}
	if project != "" && !slices.Contains(projects, project) {
		projects = append(projects, project)
	}
	for _, p := range projects {
		item, found, err := itemState(u, p, dashURL, rec)
		if err != nil {
			if p == project {
				st.PlanProblem, st.PlanProblemCode = fmt.Sprintf("Cannot read the workbench in %s: %v.", p, err), kube.ErrorCodeFromK8sErr(err)
				if onlyProject {
					st.PlanProblem = readProblem("the workbench in "+p, p, err)
				}
			}
			st.ItemsProblem = fmt.Sprintf("Cannot read the workbench in %s: %v.", p, err)
			st.ItemsUnreadable = append(st.ItemsUnreadable, p)
			continue
		}
		if found {
			st.Items = append(st.Items, item)
		}
	}
	if project == "" || st.PlanProblem != "" || st.Blocked != nil || st.Unsupported != "" {
		return st, nil
	}
	if dscErr != nil {
		// The ServiceAccount's read: a user's answer names how it failed
		// only, never its text.
		why := dscErr.Error()
		if onlyProject {
			kube.LogFactReadFailure("cannot read the DataScienceCluster for a user's workbench status", "DataScienceCluster", dscErr)
			why = kube.FactReadProblem(dscErr)
		}
		st.PlanProblem, st.PlanProblemCode = fmt.Sprintf("Cannot read the DataScienceCluster: %s.", why), kube.ErrorCodeFromK8sErr(dscErr)
		return st, nil
	}
	plan, msg, code := BuildPlan(u, project, dsc, onlyProject)
	if msg != "" {
		st.PlanProblem, st.PlanProblemCode = msg, code
		return st, nil
	}
	st.Plan = PlanView(plan)
	return st, nil
}

// PlanView converts an internal Plan into the struct the UI exposes.
func PlanView(p Plan) *types.WorkbenchPlan {
	v := &types.WorkbenchPlan{
		Image: p.Image.DisplayName, ImageStream: p.Image.Stream, ImageTag: p.Image.Tag, ImageDeprecated: p.Image.Deprecated,
		HardwareProfile: p.Profile.DisplayName, HardwareProfileName: p.Profile.Namespace + "/" + p.Profile.Name,
		CPU: ResourceText(p.Profile.Resources["cpu"]), Memory: ResourceText(p.Profile.Resources["memory"]),
		Queue:       p.Profile.Queue,
		StorageSize: p.StorageSize, StorageClass: p.StorageClass,
		Connection: p.Connection, Pipelines: p.Pipelines, MLflow: p.MLflow,
	}
	return v
}

// ErrPlanUnreadable: what decides a workbench setup's reads could not be
// read; its text names only the read that failed and how.
var ErrPlanUnreadable = errors.New("cannot read what a workbench setup in this project needs")

// QueuesNeeded reports whether a workbench setup in project reads the
// project's Kueue LocalQueues: as BuildPlan decides it, when the project
// is Kueue-managed (label kueue.openshift.io/managed=true) and Kueue is
// available to the dashboard (the DataScienceCluster's kueue component,
// read with the facts client, and the dashboard's disableKueue in apps,
// read with u). u acts with the signed-in user's token. The project
// actions' preflight reviews "list localqueues" only then.
func QueuesNeeded(u *kube.Client, project, apps string) (bool, error) {
	labels, msg, _ := projectLabels(u, project)
	if msg != "" {
		return false, fmt.Errorf("%w (the project)", ErrPlanUnreadable)
	}
	if labels[KueueProjectLabel] != "true" {
		return false, nil
	}
	dsc, err := rhoai.ReadFirstDSC(u.Facts())
	if err != nil {
		kube.LogFactReadFailure("cannot read the DataScienceCluster for a workbench preflight", "DataScienceCluster", err)
		return false, fmt.Errorf("%w (the DataScienceCluster: %s)", ErrPlanUnreadable, kube.FactReadProblem(err))
	}
	cfg, err := readDashboardConfig(u, apps)
	if err != nil {
		return false, fmt.Errorf("%w (the dashboard's settings: %s)", ErrPlanUnreadable, kube.FactReadProblem(err))
	}
	return ModeFor(true, envkit.KueueAvailable(dsc, cfg.Spec.DashboardConfig.DisableKueue)) == OnlyKueue, nil
}

// readProblem says, for a project user's status, that a read of what in
// project failed: by its HTTP status or category only (logged the same
// way), never the API server's text, which names the user and the
// request. A refusal of the user's own token (403) is a note on what an
// admin or editor of the project can do instead.
func readProblem(what, project string, err error) string {
	kube.LogFactReadFailure("a read of a user's workbench status failed", what, err)
	if kube.IsK8sError(err, http.StatusForbidden) {
		return fmt.Sprintf("Your account cannot read %s; an admin or editor of project %s can set up a workbench.", what, project)
	}
	return fmt.Sprintf("Cannot read %s (%s).", what, kube.FactReadProblem(err))
}

// BuildPlan, acting as c, resolves the payload Set up would create in project—
// aligned with the dashboard Create workbench form—or a failure message
// (e.g. "no_image", "no_profile", "validation", or the underlying API code).
// neutral (a project user's status) says a read that failed by its HTTP
// status or category only (readProblem), never the API server's text.
func BuildPlan(c *kube.Client, project string, dsc rhoai.DSCRead, neutral bool) (Plan, string, string) {
	labels, msg, code := projectLabels(c, project)
	if msg != "" {
		return Plan{}, msg, code
	}
	apps, err := rhoai.AppsNamespace(c)
	if err != nil {
		return Plan{}, fmt.Sprintf("Cannot find RHOAI's applications namespace, where the workbench images are: %v.", err), "prerequisites"
	}
	fail := func(what string, err error) (Plan, string, string) {
		code := kube.FirstNonEmpty(kube.ErrorCodeFromK8sErr(err), "internal")
		if neutral {
			return Plan{}, readProblem(what, project, err), code
		}
		return Plan{}, fmt.Sprintf("Cannot read %s: %v.", what, err), code
	}
	cfg, err := readDashboardConfig(c, apps)
	if err != nil {
		return fail("the dashboard's settings (OdhDashboardConfig)", err)
	}
	streams, err := listImageStreams(c, apps)
	if err != nil {
		return fail("the workbench images", err)
	}
	image, ok := ChooseImage(streams)
	if !ok {
		return Plan{}, fmt.Sprintf("The dashboard offers no workbench image: no ImageStream in %s labelled %s=true has a tag that is not outdated and has been imported.", apps, notebookImageLabel), "no_image"
	}
	global, err := listProfiles(c, apps)
	if err != nil {
		return fail("the hardware profiles", err)
	}
	local, err := listProfiles(c, project)
	if err != nil {
		return fail("the hardware profiles in "+project, err)
	}
	mode := ModeFor(labels[KueueProjectLabel] == "true", envkit.KueueAvailable(dsc, cfg.Spec.DashboardConfig.DisableKueue))
	var queues []string
	if mode == OnlyKueue {
		// The dashboard keeps every Queue profile when the LocalQueues
		// cannot be read (fail-open); this tool refuses instead (fail
		// closed), so a workbench never waits on a queue that is not there.
		if queues, err = listLocalQueues(c, project); err != nil {
			return fail("the LocalQueues in "+project, err)
		}
	}
	profile, why := ChooseProfile(global, local, mode, queues)
	if why != "" {
		// "no_profile": the cluster offers none for workbenches;
		// "no_profile_project": none fits this project (its Kueue setting).
		code := "no_profile_project"
		if strings.HasPrefix(why, "No enabled") {
			code = "no_profile"
		}
		return Plan{}, why, code
	}
	classes, err := listStorageClasses(c)
	if err != nil {
		return fail("the storage classes", err)
	}
	connectionName, err := toolConnection(c, project)
	if err != nil {
		return fail("the tool's dashboard connection in "+project, err)
	}
	pipelines, err := pipelineConfigExists(c, project)
	if err != nil {
		return fail("Secret "+PipelineSecret+" in "+project, err)
	}
	return Plan{
		Project: project, Username: kube.GetUser(c), Image: image, Profile: profile,
		StorageSize:  kube.FirstNonEmpty(cfg.Spec.NotebookController.PVCSize, DefaultStorageSize),
		StorageClass: ChooseStorageClass(classes, cfg.Spec.NotebookController.StorageClassName),
		Connection:   connectionName != "", ConnectionName: connectionName, Pipelines: pipelines, MLflow: componentOn(dsc, "mlflowoperator"),
	}, "", ""
}

// profileLabel is the hardware profile's display name as the
// dashboard shows it, else its name ("" without one). A profile that
// cannot be read or is gone shows by name.
// profileNamespace is where the hardware profile a Notebook's annotation
// names may be looked up: annotated (the project when it is empty) if that
// is the project itself or RHOAI's applications namespace (where the
// dashboard keeps its profiles, discovered with the facts client), else ""
// (no lookup). Anyone who may edit the Notebook may write the annotation,
// so a name of another project is never followed with the reader's token.
func profileNamespace(c *kube.Client, project, annotated string) string {
	if annotated == "" || annotated == project {
		return project
	}
	if apps := rhoai.ApplicationsNamespace(c); apps != "" && annotated == apps {
		return apps
	}
	return ""
}

func profileLabel(c *kube.Client, namespace, name string) string {
	if name == "" || namespace == "" {
		return name
	}
	profiles, err := listProfiles(c, namespace)
	if err != nil {
		return name
	}
	for _, p := range profiles {
		if p.Metadata.Name == name {
			return kube.FirstNonEmpty(p.Metadata.Annotations[profileDisplayName], name)
		}
	}
	return name
}
