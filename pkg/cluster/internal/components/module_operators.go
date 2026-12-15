package components

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// Which Deployment removes a module CR's finalizers, found at run time.
//
// The module operators change between releases (3.6 added aigateway and
// mcplifecycleoperator), and nothing on their Deployments names the module:
// the platform labels them only platform.opendatahub.io/part-of=platform.
// What does name it is their RBAC. Each module operator's ClusterRole
// (rhods-operator rhoai-3.6 prefetched-manifests/<module>/rbac/role.yaml and
// the cluster roles of prefetched-charts) grants its ServiceAccount update
// on its module CR and on <plural>/finalizers, the permission a controller
// needs to own objects through the CR (blockOwnerDeletion), which
// kubebuilder scaffolds for the controller of a kind; the admin, editor and
// viewer roles the modules ship grant neither. So the operator of a module
// is the Deployment that:
//
//   - runs in the applications namespace (the DSCInitialization's), as a
//     ServiceAccount a ClusterRoleBinding lets update or patch the CR and
//     <plural>/finalizers in the kind's own API group
//     (components.platform.opendatahub.io or, for databaseservice,
//     services.platform.opendatahub.io; component_cleanup.go)
//     (<plural>/status when no ServiceAccount there holds that), and
//   - is owned by the Platform or the DataScienceCluster: the platform
//     applies the module operators with that owner (rhods-operator
//     internal/controller/modules README, "Module CR ownership and
//     cleanup"); operands are owned by their module CR, and the RHOAI
//     operator's own Deployment by its CSV. From RHOAI 3.7 the Platform
//     owns one PlatformModule per module (config.opendatahub.io), which
//     deploys that module's operator and is its controller owner instead
//     (opendatahub-operator PR 4362; rhods-operator rhoai-3.7
//     internal/controller/platformmodules platformmodule_controller.go and
//     the modules README, "Ownership and cleanup"; live: dashboard-operator
//     owned by PlatformModule dashboard). Only the controller reference
//     counts there: the PlatformModule sets it (SetControllerReference in
//     the deploy action) and leaves stale non-controller ones behind
//     (deletePlatformModuleResources). Or it is detached from the
//     Platform: it has no owner at all and carries the documented opt-out
//     opendatahub.io/managed: "false" (the platform's deploy action then
//     removes its Platform owner reference and skips it; odh-platform-utilities
//     framework controller/actions/deploy) or a Dashboard Dev annotation of
//     this tool (DashboardDevAnnotation), which Dashboard Dev keeps until
//     the Platform owns the Deployment again.
//
// Module CRs are cluster-scoped, so only ClusterRoleBindings can grant these
// permissions (a RoleBinding grants within its namespace only). The rule
// must name the kind's resource: a resource wildcard ("*", "*/finalizers",
// as in cluster-admin and other broad roles) or a binding to a group of
// ServiceAccounts would make any Deployment look like the operator, so it
// identifies nothing. A "*" verb or API group counts, but a more specific
// grant wins: the operator is the one Deployment whose grant needs the
// fewest wildcards. The RHOAI operator holds these permissions for every
// module too (internal/controller/modules kubebuilder_rbac.go), but its
// Deployment is neither in the applications namespace nor owned by the
// Platform.
//
// A kind no ServiceAccount of the applications namespace may update is the
// RHOAI operator's own when the installed CSV owns its CRD (3.6: Kueue, the
// one component the operator still reconciles in-tree; its CRD ships in the
// operator bundle, the module CRDs ship with their modules). Anything else
// (no such Deployment, several equally specific ones, a ServiceAccount
// with the permissions but no Deployment running as it) is unknown, and
// callers refuse (fail closed).

// ModuleOperator is the Deployment that removes a module CR's finalizers.
type ModuleOperator struct {
	Namespace, Name string
	// RHOAI: the RHOAI operator itself (the installed CSV owns the CRD).
	RHOAI bool
	// Via says how it was identified.
	Via string
	// Owner is the Deployment's owner, "Platform <name>",
	// "PlatformModule <name>" (RHOAI 3.7 and later) or
	// "DataScienceCluster <name>" ("" for the RHOAI operator and a detached
	// Deployment).
	Owner string
	// Detached: the Deployment has no owner and carries the opt-out or a
	// Dashboard Dev annotation (see above). Nothing updates it while it is
	// detached, and deleting the Platform does not cascade to it. Where the
	// Platform deploys the module operators, disabling its module still
	// deletes it (live on an early 3.7.0-ea.1 nightly that predates
	// PlatformModules: the dashboard set to Removed deleted the opted-out
	// dashboard-operator). Where PlatformModules deploy them
	// (PlatformModuleCluster), it is not deleted: a PlatformModule's cleanup
	// keeps objects with the opt-out and skips objects it is not the
	// controller of (rhods-operator rhoai-3.7 platformmodules
	// deletePlatformModuleResources).
	Detached bool
	// PlatformModuleCluster is a property of the cluster, not of this
	// Deployment: the cluster deploys its module operators through
	// PlatformModules (RHOAI 3.7 and later), so this operator's
	// PlatformModule is the one named after its module, whatever owns the
	// operator now (it may be opted out, unowned, or still owned by the
	// Platform during an upgrade). Known from API discovery
	// (rhoai.PlatformModulesServed), or from any Deployment of the
	// applications namespace with a PlatformModule controller. False for
	// the RHOAI operator itself.
	PlatformModuleCluster bool
	// PlatformModuleClusterErr is why PlatformModuleCluster is unknown (API
	// discovery failed and no Deployment showed it); PlatformModuleCluster
	// is false then. Only decisions that depend on it refuse on it.
	PlatformModuleClusterErr error
}

// ManagedAnnotation is the platform's opt-out: "false" makes the deploy
// action skip an object and drop its Platform owner reference.
const ManagedAnnotation = "opendatahub.io/managed"

// DashboardDevAnnotation prefixes the annotations Dashboard Dev keeps on
// the dashboard module's operator (its session and last action).
const DashboardDevAnnotation = "rhoai-nightly-updater.opendatahub.io/dashboard-dev"

// PlatformModuleKind is the kind (in rhoai.PlatformGroup) that deploys a
// module's operator from RHOAI 3.7 on, one per module, named after it.
const PlatformModuleKind = "PlatformModule"

// ReconcileRequestedAnnotation on a Platform or PlatformModule asks it to
// reconcile once: both reconcile on any change of their own annotations
// (a PlatformModule through the framework's default predicate on
// generation, labels and annotations). Dashboard Dev sets it on either
// (dashdev requestPlatformReconcile, requestPlatformModuleReconcile) and
// removes it again; PlatformModuleReconcileCommands are the manual way.
const ReconcileRequestedAnnotation = "rhoai-nightly-updater/reconcile-requested"

// PlatformModuleReconcileCommands are the commands an admin runs to ask
// PlatformModule module to reconcile once, and to remove the request
// afterwards. at is the request's value as the shell gets it: a timestamp
// the tool made, or a shell expression such as `"$(date ...)"`; it is put in
// unquoted, so it must never come from the cluster.
func PlatformModuleReconcileCommands(module, at string) (set, remove string) {
	resource := "platformmodules." + rhoai.PlatformGroup
	return kube.ShellCommand("oc", "annotate", resource, module) + " " + ReconcileRequestedAnnotation + "=" + at + " --overwrite",
		kube.ShellCommand("oc", "annotate", resource, module, ReconcileRequestedAnnotation+"-")
}

// ReconcileRequestedNow is the shell expression for the request's value in
// commands shown to admins: the current time, in RFC 3339.
const ReconcileRequestedNow = `"$(date -u +%Y-%m-%dT%H:%M:%SZ)"`

// IsPlatformModuleRef reports whether an owner reference's apiVersion and
// kind name a PlatformModule (config.opendatahub.io, any version).
func IsPlatformModuleRef(apiVersion, kind string) bool {
	group, version, ok := strings.Cut(apiVersion, "/")
	return ok && version != "" && group == rhoai.PlatformGroup && kind == PlatformModuleKind
}

func (o ModuleOperator) Ref() string { return o.Namespace + "/" + o.Name }

// clusterRoleRule is one PolicyRule of a ClusterRole.
type clusterRoleRule struct {
	APIGroups     []string `json:"apiGroups"`
	Resources     []string `json:"resources"`
	ResourceNames []string `json:"resourceNames"`
	Verbs         []string `json:"verbs"`
}

type rbacBinding struct {
	RoleRef struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"roleRef"`
	Subjects []struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"subjects"`
}

// moduleOperatorDeployment is the part of a Deployment the finder reads.
type moduleOperatorDeployment struct {
	Metadata struct {
		Name            string            `json:"name"`
		Annotations     map[string]string `json:"annotations"`
		OwnerReferences []struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Name       string `json:"name"`
			Controller bool   `json:"controller"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				ServiceAccountName string `json:"serviceAccountName"`
				ServiceAccount     string `json:"serviceAccount"` // deprecated alias
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

func (d moduleOperatorDeployment) serviceAccount() string {
	return kube.FirstNonEmpty(d.Spec.Template.Spec.ServiceAccountName, d.Spec.Template.Spec.ServiceAccount, "default")
}

// platformOwner names the Platform, PlatformModule or DataScienceCluster
// that owns the Deployment ("" when none does): its controller reference
// when that is one of them (as metav1.GetControllerOf picks the owner),
// else the first Platform or DataScienceCluster reference. A PlatformModule
// counts only as the controller (see the top of the file).
func (d moduleOperatorDeployment) platformOwner() string {
	platformOrDSC := func(apiVersion, kind string) bool {
		group, _, _ := strings.Cut(apiVersion, "/")
		return (kind == "Platform" && group == rhoai.PlatformGroup) || (kind == "DataScienceCluster" && group == "datasciencecluster.opendatahub.io")
	}
	for _, o := range d.Metadata.OwnerReferences {
		if o.Controller && (platformOrDSC(o.APIVersion, o.Kind) || IsPlatformModuleRef(o.APIVersion, o.Kind)) {
			return o.Kind + " " + o.Name
		}
	}
	for _, o := range d.Metadata.OwnerReferences {
		if platformOrDSC(o.APIVersion, o.Kind) {
			return o.Kind + " " + o.Name
		}
	}
	return ""
}

// detached reports whether the Deployment has no owner and carries the
// platform's opt-out or a Dashboard Dev annotation (see the top of the file).
func (d moduleOperatorDeployment) detached() bool {
	if len(d.Metadata.OwnerReferences) > 0 {
		return false
	}
	if d.Metadata.Annotations[ManagedAnnotation] == "false" {
		return true
	}
	for k := range d.Metadata.Annotations {
		if strings.HasPrefix(k, DashboardDevAnnotation) {
			return true
		}
	}
	return false
}

// ModuleOperatorFinder finds module operators. It reads the
// DSCInitialization, the ClusterRoles and ClusterRoleBindings, the
// applications namespace's Deployments and (only when needed) the installed
// CSV once, so a scan or a change reads them once however many modules it
// checks.
type ModuleOperatorFinder struct {
	c   *kube.Client
	api func() (rhoai.ComponentAPI, error)

	mu          sync.Mutex
	loaded      bool
	loadErr     error
	appNS       string
	roles       map[string][]clusterRoleRule
	bindings    []rbacBinding
	deployments []moduleOperatorDeployment
	csvLoaded   bool
	csv         *InstalledOperator
	csvErr      error
	// Whether the cluster deploys module operators through
	// PlatformModules, read once (platformModuleCluster).
	pmLoaded  bool
	pmCluster bool
	pmErr     error
	// The applications namespace's Pods, read only by finalizerOwner.
	podsLoaded bool
	pods       []moduleOperatorPod
	podsErr    error
}

// moduleOperatorPod is the part of a Pod finalizerOwner reads.
type moduleOperatorPod struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		ServiceAccountName string `json:"serviceAccountName"`
		ServiceAccount     string `json:"serviceAccount"` // deprecated alias
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

// serviceAccount is the ServiceAccount the Pod runs as. The API server sets
// spec.serviceAccountName ("default" when the Pod names none) at admission
// (ServiceAccount admission plugin); "default" is assumed only for a Pod
// that names none, as the API server does.
func (p moduleOperatorPod) serviceAccount() string {
	return kube.FirstNonEmpty(p.Spec.ServiceAccountName, p.Spec.ServiceAccount, "default")
}

// mayRun: the Pod's containers may run or start (Pending, Running, or a
// phase the tool does not know). Only Succeeded and Failed Pods are done:
// all their containers have terminated and will not restart
// (https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-phase).
func (p moduleOperatorPod) mayRun() bool {
	return p.Status.Phase != "Succeeded" && p.Status.Phase != "Failed"
}

// loadPods lists the applications namespace's Pods once. f.mu must be held
// and load must have succeeded.
func (f *ModuleOperatorFinder) loadPods() error {
	if f.podsLoaded {
		return f.podsErr
	}
	f.podsLoaded = true
	var items []moduleOperatorPod
	if err := f.c.ListInto(rhoai.NamespacedPath("v1", "pods", f.appNS, ""), &items); err != nil {
		if kube.IsDecodeError(err) {
			f.podsErr = fmt.Errorf("parse Pods in %s: %w", f.appNS, err)
			return f.podsErr
		}
		f.podsErr = fmt.Errorf("list Pods in %s: %w", f.appNS, err)
		return f.podsErr
	}
	f.pods = items
	return nil
}

func NewModuleOperatorFinder(c *kube.Client, api func() (rhoai.ComponentAPI, error)) *ModuleOperatorFinder {
	if api == nil {
		api = CachedComponentAPI(c)
	}
	return &ModuleOperatorFinder{c: c, api: api}
}

func (f *ModuleOperatorFinder) load() error {
	if !f.loaded {
		f.loaded = true
		f.loadErr = f.read()
	}
	return f.loadErr
}

func (f *ModuleOperatorFinder) read() error {
	appNS, err := rhoai.AppsNamespace(f.c)
	if err != nil {
		return err
	}
	f.appNS = appNS

	body, _, err := f.c.Get(rhoai.ClusterPath("rbac.authorization.k8s.io/v1", "clusterroles", ""))
	if err != nil {
		return fmt.Errorf("list ClusterRoles: %w", err)
	}
	var roles struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Rules []clusterRoleRule `json:"rules"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &roles); err != nil {
		return fmt.Errorf("parse ClusterRoles: %w", err)
	}
	f.roles = map[string][]clusterRoleRule{}
	for _, r := range roles.Items {
		f.roles[r.Metadata.Name] = r.Rules
	}

	body, _, err = f.c.Get(rhoai.ClusterPath("rbac.authorization.k8s.io/v1", "clusterrolebindings", ""))
	if err != nil {
		return fmt.Errorf("list ClusterRoleBindings: %w", err)
	}
	var bindings struct {
		Items []rbacBinding `json:"items"`
	}
	if err := json.Unmarshal(body, &bindings); err != nil {
		return fmt.Errorf("parse ClusterRoleBindings: %w", err)
	}
	f.bindings = bindings.Items

	body, _, err = f.c.Get(rhoai.NamespacedPath("apps/v1", "deployments", f.appNS, ""))
	if err != nil {
		return fmt.Errorf("list Deployments in %s: %w", f.appNS, err)
	}
	var deployments struct {
		Items []moduleOperatorDeployment `json:"items"`
	}
	if err := json.Unmarshal(body, &deployments); err != nil {
		return fmt.Errorf("parse Deployments in %s: %w", f.appNS, err)
	}
	f.deployments = deployments.Items
	return nil
}

func (f *ModuleOperatorFinder) installedCSV() (*InstalledOperator, error) {
	if !f.csvLoaded {
		f.csvLoaded = true
		f.csv, f.csvErr = ReadInstalledOperator(f.c)
	}
	return f.csv, f.csvErr
}

// Find returns the operator that removes the finalizers of the module's CR
// named crName ("" when the name is not known; rules limited to names then
// count). op is nil when it is unknown, and why says why. err is a read
// error: callers refuse as for an unknown operator.
func (f *ModuleOperatorFinder) Find(module, crName string) (op *ModuleOperator, why string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kind, why, err := f.moduleResource(module)
	if err != nil || why != "" {
		return nil, why, err
	}
	plural := kind.Resource
	for _, sub := range []string{"finalizers", "status"} {
		scores := f.serviceAccountScores(kind.Group, plural, sub, crName)
		if len(scores) == 0 {
			continue
		}
		var best []moduleOperatorDeployment
		bestScore := -1
		for _, d := range f.deployments {
			if d.platformOwner() == "" && !d.detached() {
				continue
			}
			score, ok := scores[d.serviceAccount()]
			switch {
			case !ok:
			case bestScore < 0 || score < bestScore:
				best, bestScore = []moduleOperatorDeployment{d}, score
			case score == bestScore:
				best = append(best, d)
			}
		}
		switch len(best) {
		case 0:
			holders := slices.Sorted(maps.Keys(scores))
			return nil, fmt.Sprintf("in %s, %s may update %s and %s/%s, but no Deployment owned by the Platform runs as %s",
				f.appNS, strings.Join(holders, ", "), plural, plural, sub, kube.Verb(len(holders), "it", "them")), nil
		case 1:
			d := best[0]
			// A discovery failure is carried, not returned: only the
			// decisions that depend on it refuse.
			pm, pmErr := f.platformModuleCluster()
			if d.detached() {
				return &ModuleOperator{Namespace: f.appNS, Name: d.Metadata.Name, Detached: true, PlatformModuleCluster: pm, PlatformModuleClusterErr: pmErr,
					Via: fmt.Sprintf("detached from the Platform (no owner; opt-out or Dashboard Dev annotation); its ServiceAccount %s may update %s and %s/%s", d.serviceAccount(), plural, plural, sub)}, "", nil
			}
			return &ModuleOperator{Namespace: f.appNS, Name: d.Metadata.Name, Owner: d.platformOwner(), PlatformModuleCluster: pm, PlatformModuleClusterErr: pmErr,
				Via: fmt.Sprintf("owned by %s; its ServiceAccount %s may update %s and %s/%s", d.platformOwner(), d.serviceAccount(), plural, plural, sub)}, "", nil
		default:
			var names []string
			for _, d := range best {
				names = append(names, d.Metadata.Name)
			}
			sort.Strings(names)
			return nil, fmt.Sprintf("several Deployments in %s may update %s/%s: %s", f.appNS, plural, sub, strings.Join(names, ", ")), nil
		}
	}
	csv, err := f.installedCSV()
	if err != nil {
		return nil, "", fmt.Errorf("read the installed RHOAI CSV: %w", err)
	}
	crd := kind.CRD()
	if !slices.Contains(csv.OwnedCRDs, crd) {
		return nil, fmt.Sprintf("no ServiceAccount in %s may update %s and %s/finalizers, and the installed CSV %s does not own CRD %s", f.appNS, plural, plural, csv.Name, crd), nil
	}
	if len(csv.Deployments) != 1 {
		return nil, fmt.Sprintf("the installed CSV %s owns CRD %s but installs %d Deployments", csv.Name, crd, len(csv.Deployments)), nil
	}
	return &ModuleOperator{Namespace: rhoai.SubNS, Name: csv.Deployments[0], RHOAI: true,
		Via: fmt.Sprintf("the RHOAI operator: the installed CSV %s owns CRD %s", csv.Name, crd)}, "", nil
}

// platformModuleCluster is ModuleOperator.PlatformModuleCluster, read once
// per finder: API discovery says so, or a Deployment of the applications
// namespace has a PlatformModule controller. A discovery read that fails
// is an error only when no such Deployment answers it; Find carries it on
// the operator (PlatformModuleClusterErr). f.mu must be held and load must
// have succeeded.
func (f *ModuleOperatorFinder) platformModuleCluster() (bool, error) {
	if !f.pmLoaded {
		f.pmLoaded = true
		f.pmCluster, f.pmErr = rhoai.PlatformModulesServed(f.c)
		if f.platformModuleControllers() {
			f.pmCluster, f.pmErr = true, nil
		}
	}
	return f.pmCluster, f.pmErr
}

// platformModuleControllers reports whether a Deployment of the
// applications namespace has a PlatformModule controller. f.mu must be held
// and load must have succeeded.
func (f *ModuleOperatorFinder) platformModuleControllers() bool {
	for _, d := range f.deployments {
		for _, o := range d.Metadata.OwnerReferences {
			if o.Controller && IsPlatformModuleRef(o.APIVersion, o.Kind) {
				return true
			}
		}
	}
	return false
}

// moduleResource returns the cluster-scoped module kind named after module
// (in either module API group), with the RBAC and Deployments loaded; why
// says why the tool cannot identify its operator. f.mu must be held.
func (f *ModuleOperatorFinder) moduleResource(module string) (kind rhoai.ComponentKind, why string, err error) {
	api, err := f.api()
	if err != nil {
		return rhoai.ComponentKind{}, "", err
	}
	kind, ok := api.KindForModule(module)
	switch {
	case !ok:
		return rhoai.ComponentKind{}, fmt.Sprintf("no %s kind is named after %s (or more than one)", strings.Join(rhoai.ModuleAPIGroups, " or "), module), nil
	case kind.Namespaced:
		// RoleBindings could grant a namespaced kind; they are not read.
		return rhoai.ComponentKind{}, fmt.Sprintf("%s is namespaced; the tool identifies the operators of cluster-scoped module kinds only", kind.Kind), nil
	}
	if err := f.load(); err != nil {
		return rhoai.ComponentKind{}, "", err
	}
	return kind, "", nil
}

// finalizerOwner is what decides whether a stuck module CR's finalizers may
// be removed (CleanupStuckCRs): the operator that removes them,
// identified as in find, and whether anything that may be it still exists.
//
// When the operator's Deployment is gone, find cannot name it, but its
// ServiceAccount still can: the module's ClusterRoleBinding outlives the
// Deployment unless the platform deletes the operator's resources, which
// it does only once the CR is gone (rhods-operator rhoai-3.6
// modules_controller_actions.go cleanupDisabledModules: the operator is
// kept while the CR is deleting; the Platform finalizer
// waitForModuleCRDeletion holds the Platform-owned operators during a
// cascade delete). So the operator is gone when ServiceAccounts identify
// it and nothing in the applications namespace runs as any ServiceAccount
// that may update the CR together with its finalizers or status: no
// Deployment (whatever owns it and however many replicas it has) and no Pod
// that may still run, whatever controls it (a ReplicaSet left by a deleted
// Deployment, a StatefulSet, a Job, or none). A Pod is what acts on the CR;
// a Deployment only makes Pods.
type finalizerOwner struct {
	Namespace string
	// ServiceAccounts identify the operator: those that may update the CR
	// and <plural>/finalizers (<plural>/status when none may), as Grant
	// says. Empty when the operator is unknown, and Unknown says why.
	ServiceAccounts []string
	Grant           string
	Unknown         string
	// Deployments run as a ServiceAccount that may update the CR and its
	// finalizers or status: while one exists, it may still remove them.
	Deployments []string
	// Pods run as such a ServiceAccount and are not Succeeded or Failed.
	Pods []string
}

// gone: the operator is identified and nothing that may be it exists.
func (o finalizerOwner) Gone() bool {
	return o.Unknown == "" && len(o.ServiceAccounts) > 0 && len(o.Deployments) == 0 && len(o.Pods) == 0
}

// stillThere names the Deployments and Pods that may still be the operator.
func (o finalizerOwner) stillThere() string {
	var out []string
	out = append(out, o.Deployments...)
	for _, p := range o.Pods {
		out = append(out, "Pod "+p)
	}
	return strings.Join(out, ", ")
}

// FinalizerOwner returns the finalizerOwner of the module's CR crName. A
// kind no ServiceAccount of the applications namespace may update is
// unknown here even when the RHOAI operator reconciles it (Kueue): that
// operator is never gone for good, a reinstall brings it back. err is a
// read error: callers refuse as for an unknown operator.
func (f *ModuleOperatorFinder) FinalizerOwner(module, crName string) (finalizerOwner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kind, why, err := f.moduleResource(module)
	if err != nil {
		return finalizerOwner{}, err
	}
	if why != "" {
		return finalizerOwner{Unknown: why}, nil
	}
	plural := kind.Resource
	out := finalizerOwner{Namespace: f.appNS}
	related := map[string]bool{}
	for _, sub := range []string{"finalizers", "status"} {
		scores := f.serviceAccountScores(kind.Group, plural, sub, crName)
		for sa := range scores {
			related[sa] = true
		}
		if len(out.ServiceAccounts) == 0 && len(scores) > 0 {
			out.ServiceAccounts = slices.Sorted(maps.Keys(scores))
			out.Grant = fmt.Sprintf("%s and %s/%s", plural, plural, sub)
		}
	}
	if len(out.ServiceAccounts) == 0 {
		out.Unknown = fmt.Sprintf("no ServiceAccount in %s may update %s and %s/finalizers or %s/status", f.appNS, plural, plural, plural)
	}
	for _, d := range f.deployments {
		if related[d.serviceAccount()] {
			out.Deployments = append(out.Deployments, f.appNS+"/"+d.Metadata.Name)
		}
	}
	sort.Strings(out.Deployments)
	if len(related) == 0 {
		return out, nil
	}
	if err := f.loadPods(); err != nil {
		return finalizerOwner{}, err
	}
	for _, p := range f.pods {
		if related[p.serviceAccount()] && p.mayRun() {
			out.Pods = append(out.Pods, f.appNS+"/"+p.Metadata.Name)
		}
	}
	sort.Strings(out.Pods)
	return out, nil
}

// serviceAccountScores returns, for each ServiceAccount of the applications
// namespace that a ClusterRoleBinding names and lets update or patch both
// the module CR and its subresource sub (in the kind's API group), the
// fewest wildcards its grant needs (bestRuleScore). Group subjects are not
// followed: a binding to every ServiceAccount (system:serviceaccounts,
// system:authenticated) would make any Deployment look like the operator.
func (f *ModuleOperatorFinder) serviceAccountScores(group, plural, sub, crName string) map[string]int {
	out := map[string]int{}
	for _, b := range f.bindings {
		if b.RoleRef.Kind != "ClusterRole" {
			continue
		}
		rules := f.roles[b.RoleRef.Name]
		mainScore, okMain := bestRuleScore(rules, group, plural, "", crName)
		subScore, okSub := bestRuleScore(rules, group, plural, sub, crName)
		if !okMain || !okSub {
			continue
		}
		for _, s := range b.Subjects {
			if s.Kind != "ServiceAccount" || s.Namespace != f.appNS {
				continue
			}
			if cur, seen := out[s.Name]; !seen || mainScore+subScore < cur {
				out[s.Name] = mainScore + subScore
			}
		}
	}
	return out
}

// bestRuleScore is the fewest wildcards among the rules that allow update
// or patch on plural (or its subresource sub) in the kind's API group, as
// the API server matches rules (k8s pkg/apis/rbac/v1 evaluation_helpers.go;
// resourceNames limit the names). ok is false when no rule allows it. A
// "*" verb or API group counts as one wildcard each. The rule must name the
// resource: "*" and "*/<sub>" (cluster-admin and other broad roles) say
// nothing about which kind a ServiceAccount reconciles, so they identify
// no operator.
func bestRuleScore(rules []clusterRoleRule, group, plural, sub, crName string) (best int, ok bool) {
	resource := plural
	if sub != "" {
		resource += "/" + sub
	}
	for _, r := range rules {
		score := 0
		if !slices.Contains(r.Resources, resource) {
			continue
		}
		switch {
		case slices.Contains(r.APIGroups, group):
		case slices.Contains(r.APIGroups, "*"):
			score++
		default:
			continue
		}
		switch {
		case slices.Contains(r.Verbs, "update"), slices.Contains(r.Verbs, "patch"):
		case slices.Contains(r.Verbs, "*"):
			score++
		default:
			continue
		}
		if len(r.ResourceNames) > 0 && crName != "" && !slices.Contains(r.ResourceNames, crName) {
			continue
		}
		if !ok || score < best {
			best, ok = score, true
		}
	}
	return best, ok
}
