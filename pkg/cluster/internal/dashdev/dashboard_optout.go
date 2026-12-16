package dashdev

// Dashboard Dev runs builds through the dashboard module's own operator.
//
// The Platform applies the dashboard module's operator (dashboard-operator on
// RHOAI 3.6 and later) from its chart, with the release's images in the
// operator's env (RELATED_IMAGE_*, from the rhods-operator CSV), and owns it
// as controller. Dashboard Dev uses the documented opt-out instead of
// pausing anything:
//
//   - Deploy records that controller owner (it must be a Platform), sets
//     opendatahub.io/managed: "false" on the operator Deployment together
//     with the session, and waits until the Platform has dropped its owner
//     reference (its deploy action does that for an opted-out object and
//     skips it from then on; odh-platform-utilities framework
//     controller/actions/deploy). Only then it changes the values of
//     RELATED_IMAGE_* entries that already exist (never adds one: the
//     Platform restores only fields it owns) and, on request, the operator's
//     own image. The operator restarts and rolls the dashboard and its module
//     UIs out on those images itself; Deploy waits until it has.
//   - Revert removes the opt-out and asks the recorded Platform to reconcile
//     once by setting ReconcileRequestedAnnotation on it (a metadata-only
//     merge patch with the user's token): without an owner reference the
//     Platform does not watch the Deployment, and its resync interval is
//     10 hours. The Platform then applies the release's image and env and
//     its owner reference again. Revert waits until that is observed, then
//     removes the annotation (one more harmless reconcile) and the session.
//
// RHOAI 3.7 and later (opendatahub-operator PR 4362) move the operator's
// deployment from the Platform to one PlatformModule per module
// (config.opendatahub.io), the operator's controller owner from then on
// (live: dashboard-operator owned by PlatformModule dashboard). The opt-out
// works there as before: the PlatformModule's deploy action drops its owner
// reference from an opted-out object and skips it, and re-adopts the same
// Deployment by name once the opt-out is gone (SetControllerReference and a
// forced server-side apply; odh-platform-utilities framework/v0.6.0
// controller/actions/deploy action_deploy.go run, deploy). It reconciles
// on a change of its own generation, labels or annotations (the
// framework's default predicate; rhods-operator rhoai-3.7
// internal/controller/platformmodules platformmodule_controller.go
// ReconcilerFor), so ReconcileRequestedAnnotation on it asks it to
// reconcile once, as on the Platform. It also watches the Deployments it
// owns (WithDynamicOwnership; framework/v0.6.0
// controller/actions/dynamicownership action_dynamic_ownership.go run:
// EnqueueRequestForOwner with OnlyControllerOwner and, for Deployments,
// predicates.DefaultDeploymentPredicate, which includes
// AnnotationChangedPredicate), so the opt-out on the operator it still
// owns enqueues it too; an opted-out operator only by its deletion (that
// watch has the Deleted predicate). Deploy does not rely on the owned
// watch (it is registered dynamically, after a reconcile has seen the
// operator): after the opt-out it asks the PlatformModule to reconcile,
// waits until it dropped its owner reference, and removes the request.
// Revert removes the opt-out; when the PlatformModule has already taken the
// operator back by itself (it also reconciles on changes of the module's
// CR, of the module CRDs and of the gate ConfigMap) it waits for the
// release, otherwise it asks the PlatformModule to reconcile as it asks the
// Platform (requestPlatformModuleReconcile). Both use the PlatformModule
// named after the module (platformmodule_controller.go maps the module's
// events to the one named after it): the operator's controller when that
// is one, else PlatformModule dashboard, read at the served version. Seen
// live on RHOAI 3.7.0-ea.1 (2026-12-15): Deploy saw the owner reference
// dropped in about 12 s, Revert the operator owned again in about a
// minute, each removing its request.
//
// Values the tool relies on, all read at run time: the operator Deployment
// (module finder), its controller owner and the Platform's API version and
// name (from that owner reference; listed when no session recorded it), the
// served Platform version, whether platformmodules is served and at which
// version (API discovery), the PlatformModule's UID (its owner reference,
// else a read by name), and the release env values (the
// operator's env when the session starts).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

const (
	// ManagedAnnotation is the platform's opt-out (components.ManagedAnnotation).
	ManagedAnnotation = components.ManagedAnnotation
	// ReconcileRequestedAnnotation on the Platform asks it to reconcile once
	// (components.ReconcileRequestedAnnotation).
	ReconcileRequestedAnnotation = components.ReconcileRequestedAnnotation
	// OperatorBuildRepo publishes the dashboard-operator's dev builds
	// (odh-dashboard dashboard-operator/), under the same tags as the
	// dashboard: main, main-<sha> and pr-N (OpenShift CI), odh-stable and
	// odh-pr-N (Konflux).
	OperatorBuildRepo = "opendatahub/odh-dashboard-operator"
	// The operator build choices of a deploy: keep the installed operator
	// (the default, also ""), or run the operator of the selected build.
	OperatorBuildInstalled = "installed"
	OperatorBuildMatch     = "build"
)

// ValidOperatorBuild reports whether v is an operator build choice.
func ValidOperatorBuild(v string) bool {
	return v == "" || v == OperatorBuildInstalled || v == OperatorBuildMatch
}

// DevOperatorCaveat is said wherever a dev operator build is offered or runs.
const DevOperatorCaveat = "A dev dashboard-operator runs with the installed release's CRDs and RBAC; the tool never changes either, so a build that needs new fields or permissions fails."

// LiveSession reports whether a Deployment (uid, annotations) is the
// dashboard module's operator during this tool's Dashboard Dev session: it
// carries a valid session of the opt-out kind for that Deployment. Such an
// opt-out is the tool's own; Diagnostics does not flag it.
func LiveSession(uid string, annotations map[string]string) bool {
	var d Deployment
	d.Metadata.UID, d.Metadata.Annotations = uid, annotations
	s, err := SessionOf(&d)
	return err == nil && s != nil && !s.legacyPause()
}

// desiredOperatorImage is the operator image the session wants: its dev
// build, else the installed one it started with (OperatorImage).
func (s *dashboardDevSession) desiredOperatorImage() string {
	return kube.NonEmpty(s.OperatorTarget, s.OperatorImage)
}

// dashboardDevOwner is the operator Deployment's controller owner reference.
type dashboardDevOwner struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
}

func (o *dashboardDevOwner) String() string { return o.Kind + " " + o.Name }

// isPlatform: the owner is a Platform (config.opendatahub.io, any version).
func (o *dashboardDevOwner) isPlatform() bool {
	group, version, ok := strings.Cut(o.APIVersion, "/")
	return ok && version != "" && group == rhoai.PlatformGroup && o.Kind == "Platform" && o.Name != "" && o.UID != ""
}

// isPlatformModule: the owner is a PlatformModule (RHOAI 3.7 and later; see
// the top of the file).
func (o *dashboardDevOwner) isPlatformModule() bool {
	return components.IsPlatformModuleRef(o.APIVersion, o.Kind) && o.Name != "" && o.UID != ""
}

// resource is the owner's kind as oc names it.
func (o *dashboardDevOwner) resource() string {
	if o.Kind == components.PlatformModuleKind {
		return "platformmodules." + rhoai.PlatformGroup
	}
	return "platforms." + rhoai.PlatformGroup
}

// platformModuleOwner is the PlatformModule that deploys the operator on
// RHOAI 3.7 and later: its controller owner when that is a PlatformModule;
// for an operator without a controller, PlatformModule dashboard (each is
// named after its module: platformmodule_controller.go maps the module's
// events to the PlatformModule named after it) when the cluster deploys its
// module operators through PlatformModules
// (target.Operator.PlatformModuleCluster, from API discovery). nil
// otherwise: earlier releases, or an operator the Platform or something
// else controls. The one without a controller is known by kind and name
// only (no UID). err: the operator has no controller and the cluster's
// topology is unknown (platformModuleCluster), so the caller refuses.
func platformModuleOwner(operator *Deployment, target Target) (*dashboardDevOwner, error) {
	o := controllerOwner(operator)
	if o != nil {
		if o.isPlatformModule() {
			return o, nil
		}
		return nil, nil
	}
	switch pm, err := platformModuleCluster(target); {
	case err != nil:
		return nil, err
	case !pm:
		return nil, nil
	}
	return &dashboardDevOwner{Kind: components.PlatformModuleKind, Name: dashboardModule}, nil
}

// platformModuleCluster: the cluster deploys its module operators through
// PlatformModules (components.ModuleOperator.PlatformModuleCluster); err
// says why that is unknown (API discovery failed).
func platformModuleCluster(target Target) (bool, error) {
	if target.Operator == nil {
		return false, nil
	}
	if err := target.Operator.PlatformModuleClusterErr; err != nil {
		return false, fmt.Errorf("cannot tell whether this RHOAI version deploys each module's operator through a PlatformModule: %w", err)
	}
	return target.Operator.PlatformModuleCluster, nil
}

// platformModuleName is the PlatformModule that deploys the operator on a
// PlatformModule cluster: its controller when that is one, else the one
// named after the dashboard module.
func platformModuleName(operator *Deployment) string {
	if o := controllerOwner(operator); o != nil && o.isPlatformModule() {
		return o.Name
	}
	return dashboardModule
}

// controllerOwner is d's controller owner reference, nil when it has none.
func controllerOwner(d *Deployment) *dashboardDevOwner {
	for _, o := range d.Metadata.OwnerReferences {
		if o.Controller {
			return &dashboardDevOwner{APIVersion: o.APIVersion, Kind: o.Kind, Name: o.Name, UID: o.UID}
		}
	}
	return nil
}

func optedOut(d *Deployment) bool { return d.Metadata.Annotations[ManagedAnnotation] == "false" }

// ownedBy: want, a Platform or a PlatformModule, is d's controller. A want
// without a UID (platformModuleOwner) matches by kind and name.
func ownedBy(d *Deployment, want *dashboardDevOwner) bool {
	o := controllerOwner(d)
	switch {
	case o == nil || (!o.isPlatform() && !o.isPlatformModule()) || o.Kind != want.Kind:
		return false
	case want.UID == "":
		return o.Name == want.Name
	}
	return o.UID == want.UID
}

// operatorContainerName is the operator's own container: manager (the
// chart's), else the only one; "" when that is ambiguous.
func operatorContainerName(d *Deployment) string {
	containers := d.Spec.Template.Spec.Containers
	for _, ct := range containers {
		if ct.Name == "manager" {
			return ct.Name
		}
	}
	if len(containers) == 1 {
		return containers[0].Name
	}
	return ""
}

func operatorContainerImage(d *Deployment) string {
	name := operatorContainerName(d)
	for _, ct := range d.Spec.Template.Spec.Containers {
		if ct.Name == name {
			return ct.Image
		}
	}
	return ""
}

// platformObject is the part of a Platform the tool reads.
type platformObject struct {
	Metadata struct {
		Name              string            `json:"name"`
		UID               string            `json:"uid"`
		DeletionTimestamp string            `json:"deletionTimestamp"`
		Annotations       map[string]string `json:"annotations"`
	} `json:"metadata"`
}

// listPlatforms lists the Platforms at the served version; apiVersion is
// that version's group/version ("" when the API is not served).
func listPlatforms(c *kube.Client) (items []platformObject, apiVersion string, err error) {
	r, err := rhoai.ListServed(c, rhoai.PlatformGroup, rhoai.PlatformListFmt, nil, rhoai.PlatformFallbackVersions)
	if err != nil {
		return nil, "", fmt.Errorf("list Platforms: %w", err)
	}
	if r.Version == "" {
		return nil, "", nil
	}
	var list struct {
		Items []platformObject `json:"items"`
	}
	if err := json.Unmarshal(r.Body, &list); err != nil {
		return nil, "", fmt.Errorf("parse Platforms: %w", err)
	}
	return list.Items, rhoai.PlatformGroup + "/" + r.Version, nil
}

// findPlatform is the Platform owner names (by UID) in items, or nil.
func findPlatform(items []platformObject, owner *dashboardDevOwner) *platformObject {
	for i := range items {
		if items[i].Metadata.UID == owner.UID {
			return &items[i]
		}
	}
	return nil
}

// requestPlatformReconcile sets (value a time) or removes (nil) the
// reconcile request on the Platform owner, with c's token (the user's on a
// change), as a metadata-only merge patch bound to its UID.
func requestPlatformReconcile(c *kube.Client, owner *dashboardDevOwner, value any) error {
	_, version, _ := strings.Cut(owner.APIVersion, "/")
	return c.PatchJSON(fmt.Sprintf(rhoai.PlatformListFmt, version)+"/"+owner.Name, map[string]any{
		"metadata": map[string]any{"uid": owner.UID, "annotations": map[string]any{ReconcileRequestedAnnotation: value}},
	})
}

// requestPlatformModuleReconcile is requestPlatformReconcile for a
// PlatformModule owner (with its UID; livePlatformModule): the same
// metadata-only merge patch at the version of its apiVersion.
func requestPlatformModuleReconcile(c *kube.Client, owner *dashboardDevOwner, value any) error {
	_, version, _ := strings.Cut(owner.APIVersion, "/")
	return c.PatchJSON(fmt.Sprintf(rhoai.PlatformModuleListFmt, version)+"/"+owner.Name, map[string]any{
		"metadata": map[string]any{"uid": owner.UID, "annotations": map[string]any{ReconcileRequestedAnnotation: value}},
	})
}

// requestOwnerReconcile is requestPlatformReconcile or
// requestPlatformModuleReconcile, by the owner's kind.
func requestOwnerReconcile(c *kube.Client, owner *dashboardDevOwner, value any) error {
	if owner.Kind == components.PlatformModuleKind {
		return requestPlatformModuleReconcile(c, owner, value)
	}
	return requestPlatformReconcile(c, owner, value)
}

// livePlatformModule is the operator's PlatformModule (platformModuleName: the
// operator's controller when that is a PlatformModule, else the one named
// after the module), read with c's token (the user's on a change) at the
// version API discovery serves platformmodules at, whatever version an
// owner reference or a session recorded (an RHOAI update may stop serving
// it). It returns the live object's apiVersion, name and UID; nil and why
// when it does not exist, is not served, or name cannot be one.
func livePlatformModule(c *kube.Client, operator *Deployment) (live *dashboardDevOwner, deleting bool, why string, err error) {
	owner := dashboardDevOwner{Kind: components.PlatformModuleKind, Name: platformModuleName(operator)}
	name, what := owner.Name, owner.String()
	if len(name) > 253 || !components.DNS1123Subdomain.MatchString(name) {
		return nil, false, strconv.Quote(name) + " is not a valid PlatformModule name", nil
	}
	version, err := rhoai.PlatformModuleVersion(c)
	if err != nil {
		return nil, false, "", err
	}
	if version == "" {
		return nil, false, "API discovery serves no " + rhoai.PlatformModuleResource + " in " + rhoai.PlatformGroup, nil
	}
	body, found, err := c.GetOptional(fmt.Sprintf(rhoai.PlatformModuleListFmt, version) + "/" + name)
	if err != nil {
		return nil, false, "", fmt.Errorf("read %s: %w", what, err)
	}
	if !found {
		return nil, false, what + " does not exist", nil
	}
	var pm platformObject
	if err := json.Unmarshal(body, &pm); err != nil {
		return nil, false, "", fmt.Errorf("parse %s: %w", what, err)
	}
	if pm.Metadata.UID == "" {
		return nil, false, "", fmt.Errorf("parse %s: no metadata.uid", what)
	}
	return &dashboardDevOwner{APIVersion: rhoai.PlatformGroup + "/" + version, Kind: components.PlatformModuleKind, Name: pm.Metadata.Name, UID: pm.Metadata.UID},
		pm.Metadata.DeletionTimestamp != "", "", nil
}

// forbidden reports a 403: the user lacks the permission, so a retry
// cannot help.
func forbidden(err error) bool { return kube.IsK8sError(err, http.StatusForbidden) }

// platformModuleForbidden says that the user lacks the PlatformModule
// permissions Dashboard Dev needs on RHOAI 3.7 and later.
const platformModuleForbidden = "Your user may not read or patch PlatformModules: Dashboard Dev on this RHOAI version needs get and patch on platformmodules." + rhoai.PlatformGroup + ", which cluster-admins have."

// dryRunPlatformModuleRequest sends requestPlatformModuleReconcile's patch
// as a server-side dry run (dryRun=All): it checks the permission and the
// UID precondition and changes nothing.
func dryRunPlatformModuleRequest(c *kube.Client, owner *dashboardDevOwner, value any) error {
	_, version, _ := strings.Cut(owner.APIVersion, "/")
	data, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"uid": owner.UID, "annotations": map[string]any{ReconcileRequestedAnnotation: value}},
	})
	if err != nil {
		return err
	}
	_, _, err = c.Do(http.MethodPatch, fmt.Sprintf(rhoai.PlatformModuleListFmt, version)+"/"+owner.Name, "application/merge-patch+json", data, url.Values{"dryRun": {"All"}})
	return err
}

// removeOwnerRequest removes the reconcile request from owner, best effort
// (also after the caller's context ended), and says what happened.
func removeOwnerRequest(c *kube.Client, owner *dashboardDevOwner) string {
	if err := requestOwnerReconcile(c.WithContext(context.WithoutCancel(c.Context())), owner, nil); err != nil {
		return fmt.Sprintf("could not remove the request annotation from %s (%v); remove it with %s", owner, err, reconcileRemoveCommand(owner))
	}
	return "removed the request annotation from " + owner.String()
}

// removePlatformModuleRequest removes the reconcile request from the
// PlatformModule owner, best effort (also after the caller's context
// ended), and says what happened.
func removePlatformModuleRequest(c *kube.Client, owner *dashboardDevOwner) string {
	if err := requestPlatformModuleReconcile(c.WithContext(context.WithoutCancel(c.Context())), owner, nil); err != nil {
		return fmt.Sprintf("could not remove the request annotation from %s (%v); remove it with %s", owner, err, reconcileRemoveCommand(owner))
	}
	return "removed the request annotation from " + owner.String()
}

// reconcileRemoveCommand is the manual removal of the reconcile request.
func reconcileRemoveCommand(owner *dashboardDevOwner) string {
	return kube.ShellCommand("oc", "annotate", owner.resource(), owner.Name, ReconcileRequestedAnnotation+"-")
}

// reconcileCommands are the manual equivalent of requestPlatformReconcile
// and requestPlatformModuleReconcile: set the request, then remove it.
func reconcileCommands(owner *dashboardDevOwner, at string) string {
	if owner.Kind == components.PlatformModuleKind {
		set, remove := components.PlatformModuleReconcileCommands(owner.Name, at)
		return set + ", then, once it is restored, " + remove
	}
	resource := owner.resource()
	return kube.ShellCommand("oc", "annotate", resource, owner.Name, ReconcileRequestedAnnotation+"="+at, "--overwrite") +
		", then, once it is restored, " + kube.ShellCommand("oc", "annotate", resource, owner.Name, ReconcileRequestedAnnotation+"-")
}

// optOutCommand removes the opt-out by hand.
func optOutCommand(operator *Deployment) string {
	return kube.ShellCommand("oc", "annotate", "deploy/"+operator.Metadata.Name, "-n", operator.Metadata.Namespace, ManagedAnnotation+"-")
}

// annotateOperator sets (nil removes) annotations on the operator, bound to
// the read it is based on (uid and resourceVersion).
func annotateOperator(c *kube.Client, operator *Deployment, annotations map[string]any) error {
	return c.PatchJSON(rhoai.NamespacedPath("apps/v1", "deployments", operator.Metadata.Namespace, operator.Metadata.Name), map[string]any{
		"metadata": map[string]any{"uid": operator.Metadata.UID, "resourceVersion": operator.Metadata.ResourceVersion, "annotations": annotations},
	})
}

// annotateOperatorRetrying is annotateOperator on a fresh read, retried on
// conflicts (status updates move resourceVersion); check runs on each read.
func annotateOperatorRetrying(c *kube.Client, operator *Deployment, annotations map[string]any, check func(*Deployment) error) error {
	current := operator
	for attempt := 0; ; attempt++ {
		if check != nil {
			if err := check(current); err != nil {
				return err
			}
		}
		err := annotateOperator(c, current, annotations)
		if err == nil {
			return nil
		}
		if !kube.IsK8sConflict(err) || attempt >= 4 {
			return &operatorPatchError{err}
		}
		next, rerr := readDashboardOperatorAt(c, operator.Metadata.Namespace, operator.Metadata.Name)
		if rerr != nil {
			return rerr
		}
		if next == nil || next.Metadata.UID != operator.Metadata.UID {
			return fmt.Errorf("%s was replaced", operator.Ref())
		}
		current = next
	}
}

// operatorPatchError is an error of annotateOperatorRetrying's patch itself;
// its other errors (check, read, a replaced operator) come before a write.
type operatorPatchError struct{ err error }

func (e *operatorPatchError) Error() string { return e.err.Error() }
func (e *operatorPatchError) Unwrap() error { return e.err }

// mayHaveApplied reports whether annotateOperatorRetrying's err may come
// with its patch applied: a patch that failed without a refusal before
// storage (kube.WriteRefused). Its checks, reads and refused patches
// applied nothing.
func mayHaveApplied(err error) bool {
	pe, ok := errors.AsType[*operatorPatchError](err)
	return ok && !kube.WriteRefused(pe.err)
}

// changedBefore names what a Dashboard Dev run changed before the step that
// failed: the workloads whose opendatahub.io/managed annotation of this
// tool's legacy PR flow it restored (restored: restoreWorkloadManagedAnnotations'
// done, "<name>: <what>") and, when scaledUp, the operator it scaled back
// up. "" when it changed neither.
func changedBefore(operator string, restored []string, scaledUp bool) string {
	var parts []string
	if scaledUp {
		parts = append(parts, "scaled "+operator+" back up")
	}
	if len(restored) > 0 {
		names := make([]string, 0, len(restored))
		for _, r := range restored {
			name, _, _ := strings.Cut(r, ": ")
			names = append(names, name)
		}
		parts = append(parts, ManagedAnnotation+" on "+strings.Join(names, ", ")+" restored as this tool's PR flow had found it")
	}
	if len(parts) == 0 {
		return ""
	}
	return "Changed before that: " + strings.Join(parts, "; ") + "."
}

// operatorChange is what Deploy sets on the operator: env values by name
// (only existing entries) and, when Image is set, its own image. Before are
// the values the deploy read, so a concurrent edit is not overwritten.
type operatorChange struct {
	Env         map[string]string
	Before      map[string]string
	Image       string
	BeforeImage string
}

// patchOperatorEnv applies change to the opted-out operator with a strategic
// merge patch of its containers (env entries merge by name), bound to a
// fresh read and retried on conflicts. It refuses when the operator was
// replaced, is no longer opted out or owned by nobody, an env entry is gone,
// or someone else changed a value since Deploy read it.
func patchOperatorEnv(c *kube.Client, operator *Deployment, change operatorChange) error {
	ns, name := operator.Metadata.Namespace, operator.Metadata.Name
	path := rhoai.NamespacedPath("apps/v1", "deployments", ns, name)
	for attempt := range 5 {
		current, err := readDashboardOperatorAt(c, ns, name)
		if err != nil {
			return err
		}
		switch {
		case current == nil || current.Metadata.UID != operator.Metadata.UID:
			return fmt.Errorf("%s was replaced", operator.Ref())
		case !optedOut(current):
			return fmt.Errorf("%s is no longer opted out of Platform management", name)
		case controllerOwner(current) != nil:
			return fmt.Errorf("%s is owned by %s again", name, controllerOwner(current))
		}
		var containers []map[string]any
		seen := map[string]bool{}
		managerName := operatorContainerName(current)
		for _, ct := range current.Spec.Template.Spec.Containers {
			patch := map[string]any{"name": ct.Name}
			var env []map[string]string
			for _, e := range ct.Env {
				target, ok := change.Env[e.Name]
				if !ok {
					continue
				}
				seen[e.Name] = true
				if e.Value == target {
					continue
				}
				if e.Value != change.Before[e.Name] {
					return fmt.Errorf("%s changed during the deployment; refusing to overwrite it", e.Name)
				}
				env = append(env, map[string]string{"name": e.Name, "value": target})
			}
			if len(env) > 0 {
				patch["env"] = env
			}
			if change.Image != "" && ct.Name == managerName && ct.Image != change.Image {
				if ct.Image != change.BeforeImage {
					return fmt.Errorf("the image of %s changed during the deployment; refusing to overwrite it", name)
				}
				patch["image"] = change.Image
			}
			if len(patch) > 1 {
				containers = append(containers, patch)
			}
		}
		for env := range change.Env {
			if !seen[env] {
				return fmt.Errorf("%s no longer has %s", name, env)
			}
		}
		if change.Image != "" && managerName == "" {
			return fmt.Errorf("cannot tell which container of %s runs the operator", name)
		}
		if len(containers) == 0 {
			return nil
		}
		data, _ := json.Marshal(map[string]any{
			"metadata": map[string]any{"uid": current.Metadata.UID, "resourceVersion": current.Metadata.ResourceVersion},
			"spec":     map[string]any{"template": map[string]any{"spec": map[string]any{"containers": containers}}},
		})
		_, _, err = c.StrategicPatch(path, data)
		if err == nil {
			return nil
		}
		if !kube.IsK8sConflict(err) || attempt == 4 {
			return err
		}
		if err := kube.Clock().Sleep(c.Context(), time.Duration(attempt+1)*100*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("operator env patch exhausted conflict retries")
}

// Bounds of the observed waits: the Platform dropping or setting its owner
// reference, the operator rolling out, and its workloads following. Live,
// the Platform answered within seconds and the workloads were Ready about
// 35 seconds later; the bound leaves room for a slow image pull. Variables
// so tests can shorten them (SetOperatorTimingForTest).
var (
	observeTimeout = 5 * time.Minute
	observePoll    = 2 * time.Second
)

// errObserveFailed wraps a state waiting cannot change.
var errObserveFailed = errors.New("waiting cannot help")

// observe polls check until it is done, it fails, the bound passes or the
// client's context ends (the caller cancelled). Network errors are retried.
func observe(c *kube.Client, what string, check func(c *kube.Client) (done bool, waiting string, err error)) error {
	ctx, cancel := kube.Clock().WithTimeout(c.Context(), observeTimeout)
	defer cancel()
	cc := c.WithContext(ctx)
	last := "not read yet"
	ended := func() error {
		if cerr := c.Context().Err(); cerr != nil {
			return fmt.Errorf("stopped waiting for %s (%s): %w", what, last, cerr)
		}
		return fmt.Errorf("%s did not happen within %s: %s", what, observeTimeout, last)
	}
	for {
		done, waiting, err := check(cc)
		if ctx.Err() != nil {
			return ended()
		}
		switch {
		case err != nil && kube.IsNetworkError(err):
			last = err.Error()
		case err != nil:
			return err
		case done:
			return nil
		default:
			last = waiting
		}
		if kube.Clock().Sleep(ctx, observePoll) != nil {
			return ended()
		}
	}
}

// detachedFromOwner waits until owner (the Platform, or the PlatformModule
// on RHOAI 3.7 and later) dropped its owner reference from the opted-out
// operator.
func detachedFromOwner(c *kube.Client, operator *Deployment, owner *dashboardDevOwner) error {
	who := "the Platform"
	if owner.Kind == components.PlatformModuleKind {
		who = owner.String()
	}
	return observe(c, who+" dropping its owner reference from "+operator.Metadata.Name, func(c *kube.Client) (bool, string, error) {
		current, err := readDashboardOperatorAt(c, operator.Metadata.Namespace, operator.Metadata.Name)
		switch {
		case err != nil:
			return false, "", err
		case current == nil || current.Metadata.UID != operator.Metadata.UID:
			return false, "", fmt.Errorf("%w: %s was replaced", errObserveFailed, operator.Ref())
		case !optedOut(current):
			return false, "", fmt.Errorf("%w: the opt-out was removed from %s", errObserveFailed, operator.Ref())
		case controllerOwner(current) == nil:
			return true, "", nil
		}
		return false, controllerOwner(current).String() + " still owns it", nil
	})
}

// restoredCheck is one observation of Revert: owner (the Platform, or the
// PlatformModule on RHOAI 3.7 and later; ownedBy) owns the operator again,
// it is not opted out, none of the session's values is left
// (session may be nil), it is Ready, and every dashboard workload's pod
// template has the image the operator's env names and is Ready.
//
// needReady false is the check before an RHOAI operation: everything but
// the Ready tests (the Deployment controller rolls the pods out to the
// release specs by itself), and the operator must have replicas
// (spec.replicas > 0). A paused Deployment (spec.paused) whose rollout is
// not done stops the check in both modes: it would never roll out. When it
// is done, it records in seen (when not nil) the Deployments not Ready yet
// and the dashboard workloads it saw on the release images.
func restoredCheck(c *kube.Client, ns, name string, owner *dashboardDevOwner, session *dashboardDevSession, needReady bool, seen *restoreSeen) (bool, string, error) {
	current, err := readDashboardOperatorAt(c, ns, name)
	switch {
	case err != nil:
		return false, "", err
	case current == nil:
		return false, "Deployment " + ns + "/" + name + " does not exist (the RHOAI platform recreates it)", nil
	case optedOut(current):
		return false, "", fmt.Errorf("%w: %s is opted out again", errObserveFailed, name)
	case !ownedBy(current, owner):
		return false, owner.String() + " does not own " + name + " yet", nil
	}
	if session != nil {
		env := dashboardOperatorEnv(current)
		for _, b := range session.Bindings {
			if b.TargetImage != "" && b.TargetImage != releaseValue(session, b.EnvVar, "") && env[b.EnvVar] == b.TargetImage {
				return false, b.EnvVar + " still names the Dashboard Dev build", nil
			}
		}
		if session.OperatorTarget != "" && operatorContainerImage(current) == session.OperatorTarget {
			return false, name + " still runs the dev operator build", nil
		}
	}
	var notReady []string
	switch {
	case current.Spec.Paused && !DeploymentReady(*current):
		return false, "", fmt.Errorf("%w: %s", errObserveFailed, pausedText(ns, name))
	case !needReady && dashboardOperatorReplicas(current) == 0:
		return false, name + " is scaled to 0 replicas", nil
	case DeploymentReady(*current):
	case needReady:
		return false, fmt.Sprintf("%s: %d of %d replicas ready", name, current.Status.ReadyReplicas, dashboardOperatorReplicas(current)), nil
	default:
		notReady = append(notReady, name)
	}
	items, err := listDashboardNamespaceDeployments(c, ns)
	if err != nil {
		return false, "", err
	}
	// What Active decides on (optedOutDevBuilds), matched to the operator's
	// env or not: the operator leaves such a workload alone, so waiting
	// cannot change it, and the revert stops (the session stays).
	if dev := optedOutDevBuilds(items, current); len(dev) > 0 {
		return false, "", fmt.Errorf("%w: %s", errObserveFailed, devBuildOptOutText(ns, dev[0]))
	}
	images, workloads, err := dashboardWorkloadsIn(items, current, session)
	if errors.Is(err, errNoDashboard) {
		// Done, but no workload was seen on the release.
		seen.set(notReady, nil)
		return true, "", nil
	}
	if err != nil {
		return false, "", err
	}
	env := dashboardOperatorEnv(current)
	for _, image := range images {
		// A paused Deployment whose template has the release image never
		// rolls its pods out to it, opted out or not.
		if d := workloads[image.Deployment]; image.CurrentImage == env[image.EnvVar] && d.Spec.Paused && !DeploymentReady(d) {
			return false, "", fmt.Errorf("%w: %s", errObserveFailed, pausedText(ns, image.Deployment))
		}
		if d := workloads[image.Deployment]; optedOut(&d) {
			// The operator leaves it alone by design (Revert reports the
			// annotation it could not remove), and waiting cannot change
			// it: one that still runs a Dashboard Dev build stops the
			// revert, so the session stays.
			if value, set := managedAfterRestore(d.Metadata.Annotations); set && value == "false" && runsDevBuild(image, session) {
				return false, "", fmt.Errorf("%w: %s", errObserveFailed, devBuildOptOutText(ns, image))
			}
			continue
		}
		if image.CurrentImage != env[image.EnvVar] {
			return false, image.Deployment + "/" + image.Container + " does not run the release image yet", nil
		}
		if !DeploymentReady(workloads[image.Deployment]) {
			if needReady {
				return false, image.Deployment + " is not ready yet", nil
			}
			if !slices.Contains(notReady, image.Deployment) {
				notReady = append(notReady, image.Deployment)
			}
		}
	}
	// Seen on the release: every container matched to the operator's env
	// has the image it names (an opted-out workload's too).
	released := map[string]Deployment{}
	for _, d := range workloads {
		released[d.Metadata.UID] = d
	}
	for _, image := range images {
		if image.CurrentImage != env[image.EnvVar] {
			delete(released, image.WorkloadUID)
		}
	}
	seen.set(notReady, released)
	return true, "", nil
}

// restoreSeen is what a done restoredCheck saw: the Deployments not Ready
// yet (needReady false), and the dashboard workloads on the release images,
// by UID, as listed then.
type restoreSeen struct {
	notReady string
	released map[string]Deployment
}

func (s *restoreSeen) set(notReady []string, released map[string]Deployment) {
	if s != nil {
		s.notReady, s.released = strings.Join(notReady, ", "), released
	}
}

// pausedText names a paused Deployment that blocks a revert and says how
// to proceed.
func pausedText(ns, name string) string {
	return fmt.Sprintf("Deployment %s is paused (spec.paused), so its pods do not roll out to the release; resume it with %s, then retry", name, kube.ShellCommand("oc", "rollout", "resume", "deployment/"+name, "-n", ns))
}

// deployRefusal is why Deploy refuses on the operator's own state, ""
// when it does not: one rule for Deploy's preflight and the status
// (DashboardOverride.DeployBlockedReason), so the page does not offer a
// Deploy that is refused. release is the installed RHOAI release; ""
// (unknown) skips the check that the session's release is still the
// installed one, which Deploy then makes itself (fail closed).
// target says whether the cluster deploys its module operators through
// PlatformModules (platformModuleCluster): there the operator's owner must
// be its PlatformModule (on earlier releases a Platform); when that is
// unknown Deploy refuses, with the reason.
func deployRefusal(operator *Deployment, release string, target Target) string {
	pm, err := platformModuleCluster(target)
	if err != nil {
		return kube.SentenceStart(err.Error()) + ", and on one Dashboard Dev puts the operator back through its PlatformModule. Retry once API discovery answers."
	}
	pmName := ""
	if pm {
		pmName = platformModuleName(operator)
	}
	returnTo := "the Platform"
	if pm {
		returnTo = components.PlatformModuleKind + " " + pmName
	}
	opName := operator.Metadata.Name
	if dashboardOperatorReplicas(operator) == 0 {
		return opName + " is scaled to 0 replicas (the pause of earlier versions of this tool (up to 5.0.0-alpha.3), or a change outside the tool). Click Revert to default to scale it back up, then deploy again."
	}
	session, err := SessionOf(operator)
	if err != nil {
		return err.Error() + ". Click Revert to default to return the operator to " + returnTo + ", then deploy again."
	}
	if session != nil && session.legacyPause() {
		return "The Dashboard Dev session on " + opName + " was started by an older version that paused the operator. Click Revert to default, then deploy again."
	}
	if session == nil {
		switch owner := controllerOwner(operator); {
		case optedOut(operator) || owner == nil:
			return opName + " is already opted out of " + optedOutOf(pmName) + " outside Dashboard Dev (opendatahub.io/managed: \"false\", or no owner). Click Revert to default to return it to " + returnTo + ", then deploy again."
		case pm && !owner.isPlatformModule():
			return opName + " is controlled by " + owner.String() + " (" + owner.APIVersion + "), but this RHOAI version deploys it through " + returnTo + " (an RHOAI update may still be in progress), so the tool cannot tell how it is restored. Deploy again once " + returnTo + " owns it."
		case !pm && !owner.isPlatform():
			return opName + " is controlled by " + owner.String() + " (" + owner.APIVersion + "), not by a Platform, so the tool cannot tell how it is restored."
		}
		return ""
	}
	if pm && !session.Owner.isPlatformModule() { // Owner is set: a legacy pause is refused above
		return "The Dashboard Dev session on " + opName + " was started when " + session.Owner.String() + " applied the operator, and this RHOAI version deploys it through " + returnTo + ". Click Revert to default, then deploy again."
	}
	if session.ReleaseVersion == "" {
		return "The session does not record the RHOAI release it started on, so an update since cannot be ruled out. Click Revert to default, then deploy again."
	}
	if reasons := dashboardStaleReasons(session, release); len(reasons) > 0 {
		return kube.SentenceStart(strings.Join(reasons, "; ")) + " since the session started. Click Revert to default to apply the new release, then deploy again."
	}
	return ""
}

// DeployMain deploys the latest main build of the given flavor ("" means
// the RHOAI build) with the installed operator.
func DeployMain(c *kube.Client, flavor string) (*types.OperationResponse, error) {
	return DeployBuildOperator(c, "main", 0, flavor, OperatorBuildInstalled)
}

// DeployMainWith is DeployMain with an operator build choice.
func DeployMainWith(c *kube.Client, flavor, operatorBuild string) (*types.OperationResponse, error) {
	return DeployBuildOperator(c, "main", 0, flavor, operatorBuild)
}

// DeployBuild deploys a build with the installed operator.
func DeployBuild(c *kube.Client, mode string, pr int, flavor string) (*types.OperationResponse, error) {
	return DeployBuildOperator(c, mode, pr, flavor, OperatorBuildInstalled)
}

// DeployBuildOperator deploys the dashboard build mode ("main" or "pr" with
// pr) of flavor through the dashboard module's operator (see the top of
// the file). operatorBuild says whether the operator itself runs the same
// build. It waits until everything runs it, bounded by observeTimeout and
// DeploymentsReadyTimeout and the client's context.
func DeployBuildOperator(c *kube.Client, mode string, pr int, flavor, operatorBuild string) (*types.OperationResponse, error) {
	if flavor == "" {
		flavor = FlavorRHOAI
	}
	logs := []string{}
	fail := func(message, code string) (*types.OperationResponse, error) {
		return &types.OperationResponse{Success: false, Message: message, ErrorCode: code, Logs: logs}, nil
	}
	if !ValidFlavor(flavor) {
		return fail("Unknown dashboard build flavor "+strconv.Quote(flavor)+"; use rhoai or odh.", "validation")
	}
	if !ValidOperatorBuild(operatorBuild) {
		return fail("Unknown operator build "+strconv.Quote(operatorBuild)+"; use installed or build.", "validation")
	}
	devOperator := operatorBuild == OperatorBuildMatch
	dashboardDevMu.Lock()
	defer dashboardDevMu.Unlock()
	target, operator, err := LoadOperator(c, true)
	if err != nil {
		return fail(kube.SentenceStart(err.Error())+". No changes were made.", kube.ErrorCodeOr(err, "prerequisites"))
	}
	if operator == nil {
		if target.Removed != "" {
			return fail("The dashboard is not deployed ("+target.Removed+"). No changes were made.", "prerequisites")
		}
		return fail("Dashboard Dev needs the dashboard module's operator, and this cluster has no dashboard module ("+target.Legacy+"). No changes were made.", "prerequisites")
	}
	opName := operator.Metadata.Name
	logs = append(logs, fmt.Sprintf("Dashboard operator: Deployment %s (%s)", operator.Ref(), target.Operator.Via))
	if why := deployRefusal(operator, "", target); why != "" {
		return fail(why+" No changes were made.", "prerequisites")
	}
	session, _ := SessionOf(operator) // an unreadable session is refused above
	newSession := session == nil
	var owner *dashboardDevOwner
	if newSession {
		// The owner is recorded before the opt-out makes the Platform drop it.
		owner = controllerOwner(operator)
	} else {
		owner = session.Owner
		// The opted-out operator kept the old release's env through the
		// update; a new build on top would mix the two releases.
		// Fail closed: without the current release the mix cannot be ruled out.
		release, err := installedRelease(c)
		if err != nil {
			return fail("Cannot tell whether RHOAI was updated since the session started: "+err.Error()+". Click Revert to default, then deploy again. No changes were made.", kube.ErrorCodeOr(err, "prerequisites"))
		}
		if why := deployRefusal(operator, release, target); why != "" {
			return fail(why+" No changes were made.", "prerequisites")
		}
	}
	// On RHOAI 3.7 and later the owner is the operator's PlatformModule
	// (deployRefusal), read by the name and version of its owner reference.
	pmCluster, _ := platformModuleCluster(target) // unknown: refused above
	pmName := ""
	if pmCluster {
		// The PlatformModule by name (its controller, else the module's)
		// at the served version; its UID must be the recorded owner's.
		pmName = platformModuleName(operator)
		live, deleting, why, err := livePlatformModule(c, operator)
		switch {
		case err != nil && forbidden(err):
			return fail(platformModuleForbidden+" No changes were made.", kube.ErrorCodeFromK8sErr(err))
		case err != nil:
			return fail("Cannot read "+components.PlatformModuleKind+" "+pmName+", which deploys "+opName+": "+err.Error()+". No changes were made.", kube.ErrorCodeOr(err, "prerequisites"))
		case live == nil:
			return fail(why+". No changes were made.", "prerequisites")
		case live.UID != owner.UID:
			return fail(owner.String()+" (uid "+owner.UID+"), which owns "+opName+", was replaced: the live one has uid "+live.UID+". No changes were made.", "prerequisites")
		case deleting:
			return fail(live.String()+" is being deleted (the dashboard module removed, or RHOAI uninstalled); it does not delete an opted-out "+opName+". No changes were made.", "prerequisites")
		}
		owner = live
	} else {
		platforms, _, err := listPlatforms(c)
		if err != nil {
			return fail("Cannot read the Platform that owns "+opName+": "+err.Error()+". No changes were made.", kube.ErrorCodeOr(err, "prerequisites"))
		}
		switch platform := findPlatform(platforms, owner); {
		case platform == nil:
			return fail(owner.String()+" (uid "+owner.UID+"), which owns "+opName+", does not exist. No changes were made.", "prerequisites")
		case platform.Metadata.DeletionTimestamp != "":
			return fail(owner.String()+" is being deleted (RHOAI uninstall in progress); an opted-out "+opName+" would not be deleted with it. No changes were made.", "prerequisites")
		}
	}
	if deleting, err := dashboardCRDeleting(c); err != nil {
		return fail("Cannot check whether the Dashboard is being deleted: "+err.Error()+". No changes were made.", kube.ErrorCodeOr(err, "prerequisites"))
	} else if deleting {
		return fail("The Dashboard CR is being deleted (dashboard removal or RHOAI uninstall in progress). No changes were made.", "prerequisites")
	}
	images, workloads, err := discoverDashboardWorkloads(c, operator, session)
	if err != nil {
		return fail(err.Error(), "prerequisites")
	}
	managerName := operatorContainerName(operator)
	if devOperator && managerName == "" {
		return fail("Cannot tell which container of "+opName+" runs the operator (no container named manager, and more than one). No changes were made.", "prerequisites")
	}
	tags := BuildTags(mode, pr, flavor)
	label := "latest main"
	if mode == "pr" {
		label = fmt.Sprintf("PR #%d", pr)
	}
	label += " (" + dashboardFlavorLabel(flavor) + ")"
	type checked struct {
		image string
		tag   string
		found bool
		err   error
	}
	resolve := func(ctx context.Context, repo string) checked {
		image, tag, found, err := ResolveBuildTags(ctx, repo, tags)
		if err == nil && found && mode == "main" {
			// One labels read and one HEAD more per repository: the
			// operator's env then names the commit, not a tag that moves.
			image = pinDashboardMainBuild(ctx, repo, tag, image)
		}
		return checked{image, tag, found, err}
	}
	repos := make([]string, 0, len(images)+1)
	for _, image := range images {
		repos = append(repos, image.Repository)
	}
	if devOperator {
		repos = append(repos, OperatorBuildRepo)
	}
	resolved := make([]checked, len(repos))
	done := make(chan struct{}, len(repos))
	for i, repo := range repos {
		go func() {
			resolved[i] = resolve(c.Context(), repo)
			done <- struct{}{}
		}()
	}
	for range repos {
		<-done
	}
	now := kube.NowRFC3339()
	user := kube.GetUser(c)
	if newSession {
		release, err := installedRelease(c)
		if err != nil {
			return fail("Cannot read the installed RHOAI release: "+err.Error()+". No changes were made.", kube.ErrorCodeOr(err, "prerequisites"))
		}
		session = &dashboardDevSession{OperatorUID: operator.Metadata.UID, Owner: owner, StartedAt: now, StartedBy: user,
			ReleaseVersion: release, OperatorImage: operatorContainerImage(operator)}
	}
	// Baselines: the release values, recorded when the session started.
	var baseline []dashboardDevBaseline
	for _, image := range images {
		original := image.CurrentImage
		for _, b := range session.Baseline {
			if b.Deployment == image.Deployment && b.Container == image.Container && b.UID == image.WorkloadUID && b.Image != "" {
				original = b.Image
			}
		}
		baseline = append(baseline, dashboardDevBaseline{Deployment: image.Deployment, UID: image.WorkloadUID, Container: image.Container, EnvVar: image.EnvVar, Image: original, DefaultImage: image.DefaultImage})
	}
	// Every container gets an explicit target so switching builds never leaves
	// a container on the previous session's build.
	var bindings []dashboardDevBinding
	envTargets := map[string]string{}
	built := 0
	for i, image := range images {
		r := resolved[i]
		if r.err != nil {
			return fail("Cannot verify "+image.Repository+": "+r.err.Error()+". No changes were made.", "network")
		}
		binding := dashboardDevBinding{Deployment: image.Deployment, UID: image.WorkloadUID, Container: image.Container, EnvVar: image.EnvVar}
		if r.found {
			built++
			binding.TargetImage, binding.Source, binding.Tag = r.image, mode, r.tag
		} else {
			if mode == "main" {
				return fail("Missing main image for "+image.Repository+" (tags "+strings.Join(tags, ", ")+"). No changes were made.", "validation")
			}
			binding.TargetImage, binding.Source = image.DefaultImage, "baseline"
		}
		if prev, ok := envTargets[image.EnvVar]; ok && prev != binding.TargetImage {
			return fail(image.EnvVar+" feeds containers that would need different images. No changes were made.", "prerequisites")
		}
		envTargets[image.EnvVar] = binding.TargetImage
		bindings = append(bindings, binding)
	}
	if built == 0 {
		return fail("No installed dashboard components have an image for "+strings.Join(tags, " or ")+". Ensure CI has published the PR images.", "validation")
	}
	// A workload opted out of the operator (opendatahub.io/managed:
	// "false") by someone else stays so (restoreWorkloadManagedAnnotations):
	// the operator skips it, so a container of it that needs a new image
	// would never get it, and the deploy is refused before any change.
	blocked, optedOutNote := map[string][]string{}, []string{}
	for i, b := range bindings {
		if value, set := managedAfterRestore(workloads[b.Deployment].Metadata.Annotations); !set || value != "false" {
			continue
		}
		if b.TargetImage != images[i].CurrentImage {
			blocked[b.Deployment] = append(blocked[b.Deployment], b.Container)
		}
	}
	for _, name := range deploymentNames(images) {
		if value, set := managedAfterRestore(workloads[name].Metadata.Annotations); !set || value != "false" {
			continue
		}
		if containers := blocked[name]; len(containers) > 0 {
			which := "container " + strings.Join(containers, ", ")
			if len(containers) > 1 {
				which = "containers " + strings.Join(containers, ", ")
			}
			return fail(fmt.Sprintf("Deployment %s is opted out of management (%s: \"false\") and nothing shows that this tool set it, so %s would leave it alone and its %s would not run the %s build. Remove the opt-out if %s should follow the operator (%s), then deploy again. No changes were made.",
				name, ManagedAnnotation, opName, which, label, name, workloadOptOutCommand(operator.Metadata.Namespace, name)), "prerequisites")
		}
		optedOutNote = append(optedOutNote, name)
	}
	operatorTarget, operatorTag := "", ""
	if devOperator {
		r := resolved[len(images)]
		switch {
		case r.err != nil:
			return fail("Cannot verify "+OperatorBuildRepo+": "+r.err.Error()+". No changes were made.", "network")
		case !r.found:
			return fail("No dashboard-operator build for "+strings.Join(tags, " or ")+" in "+OperatorBuildRepo+"; deploy with the installed operator instead. No changes were made.", "validation")
		}
		operatorTarget, operatorTag = r.image, r.tag
	}
	session.Mode = mode
	session.PR = pr
	session.Flavor = flavor
	session.Bindings = bindings
	session.Baseline = baseline
	session.TargetsRecorded = true
	session.UpdatedAt = now
	session.UpdatedBy = user
	session.OperatorTarget, session.OperatorTag = operatorTarget, operatorTag
	// The image the operator must run, saved with the session before it is
	// set: a retry after a failed patch sets and checks the same one (the
	// installed image when going back from a dev operator).
	setImage := session.desiredOperatorImage()
	raw, err := json.Marshal(session)
	if err != nil {
		return fail("Cannot record the session: "+err.Error(), "internal")
	}
	action, _ := json.Marshal(types.DashboardDevAction{Action: "deploy-" + mode, By: user, At: now, Detail: "Deploying " + label})
	// The registry lookups took a while: what the deploy was decided on
	// (the workloads, their images and opt-outs) is read again right
	// before the first write, and a change refuses it.
	again, againWorkloads, err := discoverDashboardWorkloads(c, operator, session)
	if err != nil {
		return fail("Cannot read the dashboard workloads again before changing them: "+err.Error()+". No changes were made.", kube.ErrorCodeOr(err, "prerequisites"))
	}
	if before, now := workloadsDecidedOn(images, workloads), workloadsDecidedOn(again, againWorkloads); !maps.Equal(before, now) {
		var changed []string
		for key := range now {
			if before[key] != now[key] {
				changed = append(changed, key)
			}
		}
		for key := range before {
			if _, ok := now[key]; !ok {
				changed = append(changed, key)
			}
		}
		sort.Strings(changed)
		return fail("The dashboard workloads changed while the deploy checked the builds ("+strings.Join(changed, ", ")+": a workload, its image or its opendatahub.io/managed). No changes were made; deploy again.", "conflict")
	}
	// 0. opendatahub.io/managed that this tool's legacy PR flow set on a
	// Dashboard-owned workload (it carries the flow's record): the operator
	// skips such a workload, so it would never run the build. Revert
	// restores it too.
	// The PlatformModule request below, as a dry run before the first
	// write: a user who may not patch PlatformModules is refused here.
	if pmCluster && controllerOwner(operator) != nil {
		if err := dryRunPlatformModuleRequest(c, owner, now); err != nil {
			if forbidden(err) {
				return fail(platformModuleForbidden+" No changes were made.", kube.ErrorCodeFromK8sErr(err))
			}
			return fail("Cannot ask "+owner.String()+" to reconcile (a dry run of the request failed: "+err.Error()+"). No changes were made.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites"))
		}
	}
	restored, _, _, failures := restoreWorkloadManagedAnnotations(c, operator.Metadata.Namespace, operator, false)
	if len(failures) > 0 {
		return fail(strings.TrimSuffix("Cannot restore the opendatahub.io/managed value that this tool's PR flow set on "+strings.Join(failures, "; ")+". Click Revert to default first. No changes were made to "+opName+". "+changedBefore(opName, restored, false), " "), "prerequisites")
	}
	logs = append(logs, restored...)
	for _, name := range optedOutNote {
		logs = append(logs, name+": opted out of management ("+ManagedAnnotation+": \"false\", not set by this tool); the build does not change its images, so it is left as it is.")
	}
	// 1. The opt-out and the session (with the recorded owner) in one patch.
	unchanged := func(current *Deployment) error {
		// A retry after a conflict re-checks what the deploy was decided on.
		if current.Metadata.Annotations[SessionAnnotation] != operator.Metadata.Annotations[SessionAnnotation] ||
			(newSession && (optedOut(current) || !ownedBy(current, owner))) {
			return fmt.Errorf("%s changed during the deployment", opName)
		}
		return nil
	}
	if err := annotateOperatorRetrying(c, operator, map[string]any{ManagedAnnotation: "false", SessionAnnotation: string(raw), dashboardDevLastActionAnnotation: string(action)}, unchanged); err != nil {
		message := "Could not opt " + opName + " out of " + optedOutOf(pmName) + ": " + err.Error() + "."
		before := changedBefore(opName, restored, false)
		switch {
		case mayHaveApplied(err):
			message += " Whether " + opName + " was opted out is not known: the page shows its state. Deploy again to finish, or Revert to default."
			if before != "" {
				message += " " + before
			}
		case before != "":
			message += " " + before + " " + opName + " is unchanged."
		default:
			message += " No changes were made."
		}
		return fail(message, kube.ErrorCodeFromK8sErr(err))
	}
	if newSession {
		logs = append(logs, fmt.Sprintf("%s: set %s: \"false\" and saved the session (owner %s, uid %s).", opName, ManagedAnnotation, owner, owner.UID))
	} else {
		logs = append(logs, opName+": session updated.")
	}
	// 2. The owner drops its owner reference: from then on it leaves the
	// operator alone, and the values below stick. A PlatformModule is asked
	// to reconcile for it (see the top of the file), once: a deploy during
	// a session finds the operator detached already.
	requested, requestNote := false, ""
	if pmCluster && controllerOwner(operator) != nil {
		if err := requestPlatformModuleReconcile(c, owner, now); err != nil {
			removed, perm := "", ""
			if !kube.WriteRefused(err) {
				// It may have been applied: not left behind.
				removed = "; " + removePlatformModuleRequest(c, owner)
			}
			if forbidden(err) {
				perm = " " + platformModuleForbidden
			}
			return fail(fmt.Sprintf("Opted %s out of %s, but could not ask %s to reconcile: %v%s.%s No images were changed. Click Revert to default to remove the opt-out.", opName, optedOutOf(pmName), owner, err, removed, perm), kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites"))
		}
		requested = true
		logs = append(logs, fmt.Sprintf("%s: set %s=%s.", owner, ReconcileRequestedAnnotation, now))
	} else if pmCluster {
		// Already detached (a deploy during a session): a request an
		// earlier deploy could not remove goes now (removing an absent
		// annotation changes nothing, so it starts no reconcile).
		if err := requestPlatformModuleReconcile(c, owner, nil); err != nil {
			logs = append(logs, fmt.Sprintf("%s: could not check for a leftover %s (%v); remove it with %s.", owner, ReconcileRequestedAnnotation, err, reconcileRemoveCommand(owner)))
		}
	}
	if err := detachedFromOwner(c, operator, owner); err != nil {
		removed := ""
		if requested {
			removed = " " + kube.SentenceStart(removePlatformModuleRequest(c, owner)) + "."
		}
		return fail(err.Error()+"."+removed+" No images were changed. Click Revert to default to remove the opt-out.", "prerequisites")
	}
	logs = append(logs, owner.String()+" dropped its owner reference from "+opName+".")
	if requested {
		if err := requestPlatformModuleReconcile(c, owner, nil); err != nil {
			requestNote = fmt.Sprintf(" The request annotation stays on %s (%v); remove it with %s.", owner, err, reconcileRemoveCommand(owner))
		} else {
			logs = append(logs, fmt.Sprintf("%s: removed %s.", owner, ReconcileRequestedAnnotation))
		}
	}
	// 3. The values: existing env entries only, and the operator's image.
	before := dashboardOperatorEnv(operator)
	if err := patchOperatorEnv(c, operator, operatorChange{Env: envTargets, Before: before, Image: setImage, BeforeImage: operatorContainerImage(operator)}); err != nil {
		message := fmt.Sprintf("Could not set the images on %s: %s. Retry the deploy to finish, or Revert to default.", opName, err.Error()) + requestNote
		record.Activity(c, types.ActivityEntry{Timestamp: now, User: user, Action: "deploy-dashboard-" + mode, Detail: message, Success: false})
		return fail(message, "partial_failure")
	}
	for _, b := range bindings {
		note := ""
		if b.Source == "baseline" {
			note = " (no build for " + strings.Join(tags, "/") + "; release image)"
		}
		logs = append(logs, b.Deployment+"/"+b.Container+" ("+b.EnvVar+"): "+b.TargetImage+note)
	}
	operatorNote := opName + " keeps the installed operator"
	if setImage != operatorContainerImage(operator) {
		logs = append(logs, opName+"/"+managerName+": "+setImage)
	}
	if operatorTarget != "" {
		operatorNote = opName + " runs the " + label + " operator (" + DevOperatorCaveat + ")"
	}
	// 4. The operator restarts and rolls the workloads out itself.
	_, waitErr := WaitDeploymentsReady(c)
	message := fmt.Sprintf("Deployed %s: %d of %d dashboard containers run the new build", label, built, len(images))
	if built < len(images) {
		message += fmt.Sprintf("; the other %d have no build for it and run the release image", len(images)-built)
	}
	message += "; " + operatorNote + ". " + opName + " is opted out of " + optedOutOf(pmName) + " and does not follow RHOAI updates; revert after testing."
	if len(optedOutNote) > 0 {
		message += " " + strings.Join(optedOutNote, ", ") + " stay opted out of management (" + ManagedAnnotation + ": \"false\", not set by this tool) and keep their images."
	}
	success, code := true, ""
	if waitErr != nil {
		success, code = false, "not_ready"
		message = fmt.Sprintf("Deployed %s, but it is not running yet: %s. Revert to default returns the dashboard to the release.", label, waitErr.Error())
	} else if crs, err := readDashboardCRs(c); err == nil && len(crs.NotReady) > 0 {
		success, code = false, "not_ready"
		message += " But " + strings.Join(crs.NotReady, "; ") + ". Revert to default returns the dashboard to the release."
	}
	// The last action says how it ended (the page shows it).
	ended, _ := json.Marshal(types.DashboardDevAction{Action: "deploy-" + mode, By: user, At: now, Detail: map[bool]string{true: "Deployed ", false: "Deployed, not ready: "}[success] + label})
	if current, err := readDashboardOperatorAt(c, operator.Metadata.Namespace, opName); err == nil && current != nil && current.Metadata.UID == operator.Metadata.UID {
		if err := annotateOperatorRetrying(c, current, map[string]any{dashboardDevLastActionAnnotation: string(ended)}, nil); err != nil {
			slog.Warn("cannot record the end of the Dashboard Dev deploy", "error", err)
		}
	}
	message += requestNote
	logs = append(logs, message)
	record.Activity(c, types.ActivityEntry{Timestamp: now, User: user, Action: "deploy-dashboard-" + mode, Detail: message, Success: success})
	return &types.OperationResponse{Success: success, Message: message, Logs: logs, ErrorCode: code}, nil
}
