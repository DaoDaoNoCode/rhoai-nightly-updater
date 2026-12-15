package dsc

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// What deleting the DataScienceCluster sets off, read from the source of
// rhods-operator rhoai-3.6 @0ea7206c (R), odh-platform-utilities
// framework/v0.3.1 @d7856ba3 (FW) and kubernetes v1.34 @f28b4c9e (K):
//
//  1. The DSC finalizer platform.opendatahub.io/finalizer runs
//     disableDSCModulesOnDelete (R internal/controller/datasciencecluster/
//     datasciencecluster_controller_actions.go:97-113): it server-side
//     applies Removed for the DSC's modules (ConfigFromDSC; monitoring is
//     the DSCInitialization's and stays) on the Platform "default", and
//     nothing else. The framework removes the finalizer in the same
//     reconcile once the finalizer actions return (FW controller/reconciler/
//     reconciler.go:362-374). So the DSC is gone within a reconcile; it does
//     not wait for any module.
//  2. The DSC owns the module CRs and the Kueue component CR (its deploy
//     action applies them with dynamic ownership, R datasciencecluster
//     controller WithDynamicOwnership and provisionModuleCRs/
//     provisionComponents). Once the DSC is gone, the garbage collector
//     deletes them. With propagationPolicy Background (the operator's own
//     test TestDSCDeletion deletes the DSC with no propagationPolicy, R
//     tests/e2e/deletion_test.go:108-112, which for a custom resource is
//     the API server's default, background)
//     they are deleted as any owner-less object: each module CR keeps its
//     own finalizer until its module operator has cleaned up. With
//     Foreground the collector would delete every dependent that has
//     dependents of its own in the foreground too (K pkg/controller/
//     garbagecollector/garbagecollector.go:591-623): the workloads a module
//     CR owns would go while its module operator may still need them for
//     its finalizer. So the hard reset deletes in the background.
//  3. The Platform controller cleans up the modules marked Removed
//     (cleanupDisabledModules, R internal/controller/modules/
//     modules_controller_actions.go:255-341): while a module CR is
//     deleting it keeps the module operator; once the CR is gone ("phase
//     2", :301-304) it deletes the operator's resources (its Deployment,
//     RBAC, chart objects). It reports the modules on the Platform's
//     ModulesReady condition (writeAggregateCondition, :763-806): a
//     disabled module whose CR still exists is "pending deletion" (reason
//     Removed while nothing else is wrong, otherwise "; pending deletion:
//     ..." in the message). The condition is written in the same status
//     update as ProvisioningSucceeded, which carries the generation the
//     reconcile saw (FW reconciler.go:534-545, one ApplyStatus at :577); a
//     reconcile whose actions stopped before updateModuleStatus leaves
//     ModulesReady "ConditionNotSet" (FW conditions_manager.go:198-225).
//
// So the new DSC is created only when (a) the old DSC is gone, (b) no
// object of a module kind (both module API groups) is owned by the old DSC
// any more, (c) the module operator Deployments of the module CRs it owned
// are gone or replaced (phase 2 for each), and (d) the Platform "default"
// reports, for the generation it is at, no module pending deletion. A
// read error is retried until the deadline; the reset then stops and says
// what is still there.

// HardResetOperator is the operator Deployment of a module CR the old DSC
// owned, as it was before the delete.
type HardResetOperator struct {
	Module, Namespace, Name, UID string
	// DashboardDevSession: the dashboard module's operator is detached on
	// a PlatformModule cluster during a Dashboard Dev session, which the
	// hard reset ends first (its Revert returns the operator to its
	// PlatformModule); DashboardDevSessionLeft refuses when it is still so.
	DashboardDevSession bool
}

// DashboardDevSessionLeft is the refusal for an operator of ops still
// marked DashboardDevSession, "" when none is.
func DashboardDevSessionLeft(ops []HardResetOperator) string {
	var out []string
	for _, o := range ops {
		if o.DashboardDevSession {
			out = append(out, fmt.Sprintf("the %s module's operator %s/%s has no owner and a Dashboard Dev session; its PlatformModule does not delete it when the module goes, so the reset would wait for it until it timed out. Click Revert to default on the Dashboard Dev page, then retry", o.Module, o.Namespace, o.Name))
		}
	}
	return strings.Join(out, "; ")
}

// Record is o as the hard-reset record stores it: namespace/name/uid.
func (o HardResetOperator) Record() string { return o.Namespace + "/" + o.Name + "/" + o.UID }

// ParseHardResetOperator reads Record's form back; false when s is not one.
func ParseHardResetOperator(s string) (HardResetOperator, bool) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return HardResetOperator{}, false
	}
	return HardResetOperator{Namespace: parts[0], Name: parts[1], UID: parts[2]}, true
}

// ownedModuleCR is an object of a module kind owned by the old DSC.
type ownedModuleCR struct {
	Kind       rhoai.ComponentKind
	Name       string
	Finalizers []string
	Deleting   string
	// Blocked is what the CR's status says about why its deletion does
	// not finish (components.ModuleCRItem.DeletionCondition), "" when
	// nothing; BlockedReason its reason, BlockedActive when it is a block
	// that holds now (not only a False Ready condition).
	Blocked       string
	BlockedReason string
	BlockedActive bool
}

// summary names the CR and, for a block, only its reason: what the
// activity log keeps (no free-form operator text).
func (o ownedModuleCR) summary() string {
	s := o.Kind.Kind + " " + o.Name
	if o.BlockedActive {
		s += " (" + kube.NonEmpty(o.BlockedReason, "blocked") + ")"
	}
	return s
}

func (o ownedModuleCR) text() string {
	s := o.Kind.Kind + " " + o.Name
	if o.Deleting != "" {
		s += fmt.Sprintf(" (deleting since %s, finalizers %s", o.Deleting, kube.NonEmpty(strings.Join(o.Finalizers, ", "), "none"))
		if o.Blocked != "" {
			s += "; its status: " + o.Blocked
		}
		s += ")"
	}
	return s
}

// moduleCRsOwnedBy lists the objects of every module kind (both module API
// groups) that have an ownerReference to uid.
func moduleCRsOwnedBy(c *kube.Client, uid string) ([]ownedModuleCR, error) {
	api, err := rhoai.DiscoverComponentAPI(c)
	if err != nil {
		return nil, err
	}
	var out []ownedModuleCR
	for _, k := range api.Kinds {
		if k.Namespaced {
			continue // module CRs are cluster-scoped; a DSC cannot own namespaced objects
		}
		items, err := components.ListKindCRs(c, k)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			for _, ref := range it.Metadata.OwnerReferences {
				if ref.UID == uid {
					cr := ownedModuleCR{Kind: k, Name: it.Metadata.Name, Finalizers: it.Metadata.Finalizers, Deleting: it.Metadata.DeletionTimestamp}
					if cd, active, ok := it.DeletionCondition(); ok {
						cr.Blocked, cr.BlockedReason, cr.BlockedActive = components.ConditionText(cd, 400), cd.Reason, active
					}
					out = append(out, cr)
					break
				}
			}
		}
	}
	return out, nil
}

// HardResetOperators returns the operator Deployments of the module CRs the
// DSC owns. A module CR whose operator the tool cannot identify, or whose
// operator the DSC itself owns (the collector would delete it with the DSC
// while the CR still needs it), is a refusal. So is a detached operator
// (no owner; components.ModuleOperator.Detached) on a cluster that deploys
// its module operators through PlatformModules: its PlatformModule does
// not delete it when the module goes, so the teardown would wait for it
// until it timed out. Kinds the RHOAI operator reconciles itself (Kueue)
// have no Deployment to wait for.
func HardResetOperators(c *kube.Client, dscUID string) ([]HardResetOperator, string, error) {
	owned, err := moduleCRsOwnedBy(c, dscUID)
	if err != nil {
		return nil, "", err
	}
	finder := components.NewModuleOperatorFinder(c, nil)
	var out []HardResetOperator
	seen := map[string]bool{}
	var refusals []string
	for _, cr := range owned {
		op, why, err := finder.Find(cr.Kind.Module(), cr.Name)
		switch {
		case err != nil:
			return nil, "", fmt.Errorf("identify the operator of %s %s: %w", cr.Kind.Kind, cr.Name, err)
		case op == nil:
			refusals = append(refusals, fmt.Sprintf("%s %s: the tool cannot identify its module operator (%s), so it cannot tell when the platform has removed it", cr.Kind.Kind, cr.Name, why))
			continue
		case op.RHOAI:
			continue
		case strings.HasPrefix(op.Owner, "DataScienceCluster "):
			refusals = append(refusals, fmt.Sprintf("%s %s: its operator %s is owned by the DataScienceCluster, so deleting the DSC would garbage-collect it while %s still needs it to remove its finalizer", cr.Kind.Kind, cr.Name, op.Ref(), cr.Name))
			continue
		case op.Detached && op.PlatformModuleClusterErr != nil:
			refusals = append(refusals, fmt.Sprintf("%s %s: its operator %s has no owner, and the tool cannot tell whether this RHOAI version deploys module operators through PlatformModules (%v), which would not delete it when the module goes. Retry once API discovery answers", cr.Kind.Kind, cr.Name, op.Ref(), op.PlatformModuleClusterErr))
			continue
		case op.Detached && op.PlatformModuleCluster && cr.Kind.Module() != "dashboard":
			refusals = append(refusals, detachedRefusal(cr, op))
			continue
		}
		if seen[op.Ref()] {
			continue
		}
		seen[op.Ref()] = true
		body, _, err := c.Get(rhoai.NamespacedPath("apps/v1", "deployments", op.Namespace, op.Name))
		if err != nil {
			return nil, "", fmt.Errorf("read Deployment %s: %w", op.Ref(), err)
		}
		var d struct {
			Metadata struct {
				UID         string            `json:"uid"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(body, &d); err != nil || d.Metadata.UID == "" {
			return nil, "", fmt.Errorf("read Deployment %s: no uid", op.Ref())
		}
		// The dashboard's detached operator during a Dashboard Dev session:
		// the reset ends the session first (DashboardDevSession).
		session := op.Detached && op.PlatformModuleCluster
		if session && !dashdev.LiveSession(d.Metadata.UID, d.Metadata.Annotations) {
			refusals = append(refusals, detachedRefusal(cr, op))
			continue
		}
		out = append(out, HardResetOperator{Module: cr.Kind.Module(), Namespace: op.Namespace, Name: op.Name, UID: d.Metadata.UID, DashboardDevSession: session})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Record() < out[j].Record() })
	return out, strings.Join(refusals, "; "), nil
}

// OperatorsLeft returns the recorded operator Deployments that still exist
// with the recorded UID.
func OperatorsLeft(c *kube.Client, ops []HardResetOperator) ([]HardResetOperator, error) {
	var left []HardResetOperator
	for _, o := range ops {
		var d struct {
			Metadata kube.ObjectMeta `json:"metadata"`
		}
		found, err := c.GetIntoOptional(rhoai.NamespacedPath("apps/v1", "deployments", o.Namespace, o.Name), &d)
		if err != nil {
			if kube.IsDecodeError(err) {
				return nil, fmt.Errorf("parse Deployment %s/%s: %w", o.Namespace, o.Name, err)
			}
			return nil, fmt.Errorf("read Deployment %s/%s: %w", o.Namespace, o.Name, err)
		}
		if !found {
			continue
		}
		if d.Metadata.UID == o.UID {
			left = append(left, o)
		}
	}
	return left, nil
}

// PlatformModulesSettled reports whether the Platform "default" says, for
// the generation it is at, that no module is pending deletion (see the top
// of this file). Without the Platform API (operators before 3.6) or without
// a Platform "default" there is nothing to wait for: the modules
// controller reconciles only "default" (R modules_controller.go:79), and
// module CRs are checked separately. A Platform being deleted is not
// settled (its finalizer waitForModuleCRDeletion holds it while module CRs
// exist, R modules_controller_actions.go:343-391).
func PlatformModulesSettled(c *kube.Client) (bool, string, error) {
	r, err := rhoai.ListServed(c, rhoai.PlatformGroup, rhoai.PlatformListFmt, nil, rhoai.PlatformFallbackVersions)
	switch {
	case kube.IsK8sNotFound(err), err == nil && r.Version == "":
		return true, "no Platform API is served", nil
	case err != nil:
		return false, "", fmt.Errorf("read the Platform: %w", err)
	}
	var list struct {
		Items []struct {
			Metadata kube.ObjectMeta `json:"metadata"`
			Status   struct {
				Conditions []struct {
					rhoai.DSCCondition
					ObservedGeneration int64 `json:"observedGeneration"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(r.Body, &list); err != nil {
		return false, "", fmt.Errorf("parse the Platform: %w", err)
	}
	for _, p := range list.Items {
		if p.Metadata.Name != "default" {
			continue
		}
		if p.Metadata.DeletionTimestamp != "" {
			return false, fmt.Sprintf("Platform default is being deleted (finalizers %s)", kube.NonEmpty(strings.Join(p.Metadata.Finalizers, ", "), "none")), nil
		}
		var provisioned, modules *rhoai.DSCCondition
		var observed int64
		for i := range p.Status.Conditions {
			switch cd := &p.Status.Conditions[i]; cd.Type {
			case "ProvisioningSucceeded":
				provisioned, observed = &cd.DSCCondition, cd.ObservedGeneration
			case "ModulesReady":
				modules = &cd.DSCCondition
			}
		}
		switch {
		case provisioned == nil || observed != p.Metadata.Generation:
			return false, fmt.Sprintf("Platform default has not reported a reconcile of its generation %d yet (ProvisioningSucceeded observedGeneration %d)", p.Metadata.Generation, observed), nil
		case modules == nil:
			return false, "Platform default reports no ModulesReady condition", nil
		case modules.Reason == "ConditionNotSet":
			return false, "Platform default's last reconcile stopped before it checked the modules (ModulesReady: " + kube.TruncateText(modules.Message, 300) + "; ProvisioningSucceeded: " + kube.TruncateText(provisioned.Message, 300) + ")", nil
		case modules.Reason == "Removed" || strings.Contains(modules.Message, "pending deletion"):
			return false, "Platform default: ModulesReady " + modules.Status + " (" + modules.Reason + "): " + kube.TruncateText(modules.Message, 300), nil
		}
		return true, "Platform default reports no module pending deletion (ModulesReady " + modules.Status + ", " + kube.NonEmpty(modules.Reason, "no reason") + ")", nil
	}
	return true, "no Platform default exists", nil
}

// TeardownState is what still stands between the deleted DSC and the
// create: "" when nothing.
type TeardownState struct {
	ModuleCRs []ownedModuleCR
	Operators []HardResetOperator
	Platform  string // why the Platform is not settled
}

func (s TeardownState) done() bool {
	return len(s.ModuleCRs) == 0 && len(s.Operators) == 0 && s.Platform == ""
}

// Progress words the state for a step message.
func (s TeardownState) Progress() string {
	switch {
	case len(s.ModuleCRs) > 0:
		var names []string
		for _, cr := range s.ModuleCRs {
			names = append(names, cr.text())
		}
		return "Waiting for the module CRs the DataScienceCluster owned to be deleted: " + strings.Join(names, "; ")
	case len(s.Operators) > 0:
		var names []string
		for _, o := range s.Operators {
			names = append(names, o.Namespace+"/"+o.Name)
		}
		return "Waiting for the platform to remove the module operators of the deleted module CRs: Deployment " + strings.Join(names, ", ")
	case s.Platform != "":
		return "Waiting for the Platform to report the modules removed: " + s.Platform
	}
	return "Every module the DataScienceCluster owned is cleaned up"
}

// Stuck words, for the timeout, what is still there and what to check.
func (s TeardownState) Stuck() string {
	switch {
	case len(s.ModuleCRs) > 0:
		var names []string
		for _, cr := range s.ModuleCRs {
			names = append(names, cr.text())
		}
		msg := "these module CRs it owned are still there: " + strings.Join(names, "; ") + ". Each one's module operator removes its finalizer; Diagnostics (Platform modules) names the operator and why it does not finish."
		if slices.ContainsFunc(s.ModuleCRs, func(cr ownedModuleCR) bool { return cr.BlockedActive }) {
			msg += " Where a module CR's status says what it waits for, remove what it names (for example the models it lists); its deletion then completes."
		}
		return msg + " Do not remove the finalizers by hand: the module's cleanup would be skipped"
	case len(s.Operators) > 0:
		var names []string
		for _, o := range s.Operators {
			names = append(names, "Deployment "+o.Namespace+"/"+o.Name+" ("+o.Module+")")
		}
		return "their module CRs are gone, but the platform has not removed these module operators yet: " + strings.Join(names, ", ") + ". The platform deletes them once their CR is gone: the Platform itself, or from RHOAI 3.7 each module's PlatformModule. Check their conditions with: oc get platforms.config.opendatahub.io default -o yaml (and on RHOAI 3.7: oc get platformmodules.config.opendatahub.io -o yaml)"
	case s.Platform != "":
		return "the Platform does not report its modules removed yet: " + s.Platform + ". Check it with: oc get platforms.config.opendatahub.io default -o yaml"
	}
	return ""
}

// Summary words, for the activity log, what is still there: names and
// reasons only.
func (s TeardownState) Summary() string {
	switch {
	case len(s.ModuleCRs) > 0:
		var names []string
		for _, cr := range s.ModuleCRs {
			names = append(names, cr.summary())
		}
		return "module CRs still there: " + strings.Join(names, ", ")
	case len(s.Operators) > 0:
		var names []string
		for _, o := range s.Operators {
			names = append(names, o.Namespace+"/"+o.Name)
		}
		return "module operators not removed yet: " + strings.Join(names, ", ")
	case s.Platform != "":
		return "the Platform does not report its modules removed yet"
	}
	return ""
}

// addOwnedHolderChecks adds the holder checks (moduleHoldBlocker) of the
// modules whose CRs the DSC uid owns: the teardown waits for every one of
// them, whatever the DSC's spec says (a component set to Removed whose CR
// is still deleting, or one the operator has not removed yet). A list that
// fails blocks (fail closed).
func (r *removalCheck) addOwnedHolderChecks(c *kube.Client, uid string) {
	owned, err := moduleCRsOwnedBy(c, uid)
	if err != nil {
		r.blocked = addBlock(r.blocked, types.DSCRemovalBlock{Component: "modules", Reasons: []string{"could not list the module CRs the DataScienceCluster owns, so the tool cannot tell what the teardown would wait for: " + err.Error()}})
		return
	}
	for _, cr := range owned {
		m := cr.Kind.Module()
		if moduleHoldHint[m] == "" || slices.Contains(r.holderChecks, m) {
			continue
		}
		r.holderChecks = append(r.holderChecks, m)
		if why := moduleHoldBlocker(c, m); why != "" {
			r.blocked = addBlock(r.blocked, types.DSCRemovalBlock{Component: m, Reasons: []string{why}})
		}
	}
}

// readTeardown reads what is still there after the DSC uid is gone.
func readTeardown(c *kube.Client, uid string, ops []HardResetOperator) (TeardownState, error) {
	var st TeardownState
	var err error
	if st.ModuleCRs, err = moduleCRsOwnedBy(c, uid); err != nil || len(st.ModuleCRs) > 0 {
		return st, err
	}
	if st.Operators, err = OperatorsLeft(c, ops); err != nil || len(st.Operators) > 0 {
		return st, err
	}
	settled, why, err := PlatformModulesSettled(c)
	if err != nil {
		return st, err
	}
	if !settled {
		st.Platform = why
	}
	return st, nil
}

// --- namespaces owned through the DataScienceCluster -------------------------

// maxOwnerDepth bounds how far namespaceOwnerBlocker follows owners.
const maxOwnerDepth = 8

// namespaceOwnerBlocker refuses the hard reset when the garbage collector
// could delete a namespace, and everything in it, together with the DSC. It
// decides as the collector does (K pkg/controller/garbagecollector/
// garbagecollector.go): attemptToDeleteItem leaves an object without owner
// references alone (:546-552) and one with at least one "solid" owner
// (:565-590, it only drops the other references), and deletes it otherwise
// (:591-623 in the foreground, :624-644). classifyReferences (:453-482)
// calls an owner solid when it exists with the referenced UID (isDangling,
// :429-450) and is not waiting for its dependents' deletion:
// deletionTimestamp set and finalizer foregroundDeletion (:475,
// hasDeleteDependentsFinalizer in graph_builder.go:586-588).
//
// So a namespace is safe while one of its owners keeps it: an owner that
// is solid and stays solid when the DSC goes, i.e. it is not of an
// *.opendatahub.io (or opendatahub.io) API group (the DSC, a module CR, the
// Platform, anything else of RHOAI's, which the tool does not tell apart),
// it is not being deleted at all (solid while a background deletion waits
// for other finalizers, but dangling after it: "being deleted is an one-way
// trip", :506-507), and it has no owners itself, or one of its own owners
// keeps it the same way. A namespace no owner keeps is refused when one of
// its owners leads to RHOAI or cannot be resolved (fail closed). A
// namespace whose owners are all gone or being deleted, none of them
// leading to RHOAI, is the collector's already, whatever the reset does,
// and is not refused. Owners are cluster-scoped (a cluster-scoped object
// cannot have a namespaced owner, :416-424). The collector itself retries,
// and so does not delete, while an owner's kind cannot be mapped
// (:408-411) or is namespaced (:346-348); the tool counts those as
// unresolved and refuses.
//
// It reads with the signed-in user's own token (SignedInUser): owners
// can be of any cluster-scoped kind (on an ACM spoke the open-cluster-
// management namespaces are owned by AppliedManifestWorks), which the
// ServiceAccount must not be granted. The user is a cluster-admin (the
// plan's withAdminRead and the reset's withMutationAuth check that). With
// no such client it refuses. It returns the refusal in whole sentences, ""
// when no namespace is at risk.
func namespaceOwnerBlocker(c *kube.Client) string {
	u := c.SignedInUser()
	if u == nil {
		return "The tool reads the namespaces' owners with your own sign-in, and this request has none, so it cannot tell whether the garbage collector would delete a namespace with the DataScienceCluster."
	}
	var items []struct {
		Metadata struct {
			Name            string                `json:"name"`
			OwnerReferences []components.OwnerRef `json:"ownerReferences"`
		} `json:"metadata"`
	}
	if err := u.ListInto("/api/v1/namespaces", &items); err != nil {
		if kube.IsDecodeError(err) {
			return "The namespaces could not be read to check that none would be deleted with the DataScienceCluster: " + err.Error() + "."
		}
		return "The namespaces could not be listed with your sign-in to check that none would be deleted with the DataScienceCluster: " + strings.TrimSuffix(err.Error(), ".") + "."
	}
	resolver := &ownerResolver{c: u, docs: map[string][]apiResource{}, memo: map[string]ownerVerdict{}}
	var lost, unknown []string
	for _, ns := range items {
		if len(ns.Metadata.OwnerReferences) == 0 {
			continue
		}
		v := resolver.owners(ns.Metadata.OwnerReferences, 1, map[string]bool{})
		owned := ns.Metadata.Name + ", owned by " + strings.Join(v.chain, ", owned by ")
		switch v.fate {
		case ownerLeadsToRHOAI:
			lost = append(lost, "namespace "+owned)
		case ownerUnknown:
			unknown = append(unknown, "Namespace "+owned+": "+v.why+". Check its owners with: "+v.check)
		}
	}
	var out []string
	if len(lost) > 0 {
		out = append(out, "Deleting the DataScienceCluster would make the garbage collector delete "+strings.Join(lost, "; ")+
			map[bool]string{true: ", with everything in it", false: ", with everything in them"}[len(lost) == 1]+". Use the soft reset or Fix instead.")
	}
	if len(unknown) > 0 {
		out = append(out, "The tool cannot tell whether the garbage collector would delete a namespace with the DataScienceCluster. "+strings.Join(unknown, " "))
	}
	return strings.Join(out, " ")
}

// isRHOAIGroup: opendatahub.io or one of its subdomains.
func isRHOAIGroup(group string) bool {
	return group == "opendatahub.io" || strings.HasSuffix(group, ".opendatahub.io")
}

type apiResource struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Namespaced bool   `json:"namespaced"`
}

// ownerResolver reads owners of any cluster-scoped kind with the signed-in
// user's client, finding their resource from API discovery.
type ownerResolver struct {
	c    *kube.Client
	docs map[string][]apiResource
	memo map[string]ownerVerdict // by owner UID
}

// ownerFate is what an owner reference means for its dependent once the
// DSC is deleted (namespaceOwnerBlocker).
type ownerFate int

const (
	// ownerKeeps: the owner is solid and stays solid; the collector keeps
	// the dependent.
	ownerKeeps ownerFate = iota
	// ownerNotSolid: the owner is gone (or another object has its name) or
	// is being deleted, whatever the reset does.
	ownerNotSolid
	// ownerLeadsToRHOAI: the owner is RHOAI's, or no owner keeps it and one
	// leads to RHOAI.
	ownerLeadsToRHOAI
	// ownerUnknown: the tool cannot tell.
	ownerUnknown
)

type ownerVerdict struct {
	fate ownerFate
	// chain: the owners from the dependent's own down to where the verdict
	// was made (ownerLeadsToRHOAI and ownerUnknown).
	chain []string
	// why and check (ownerUnknown): what could not be read or resolved, and
	// the oc command that shows the owners there.
	why, check string
}

// owners is the verdict of an object with these owner references: kept
// when one of them keeps it (the collector's "at least one solid owner"),
// else leading to RHOAI when one does, else unknown when one cannot be
// told, else not solid (all gone or being deleted).
func (r *ownerResolver) owners(refs []components.OwnerRef, depth int, path map[string]bool) ownerVerdict {
	var rhoai, unknown *ownerVerdict
	for _, ref := range refs {
		v := r.owner(ref, depth, path)
		switch v.fate {
		case ownerKeeps:
			return v
		case ownerLeadsToRHOAI:
			if rhoai == nil {
				rhoai = &v
			}
		case ownerUnknown:
			if unknown == nil {
				unknown = &v
			}
		}
	}
	switch {
	case rhoai != nil:
		return *rhoai
	case unknown != nil:
		return *unknown
	}
	return ownerVerdict{fate: ownerNotSolid}
}

// owner is the verdict of one owner reference; path holds the UIDs of the
// owners being followed, to tell a loop.
func (r *ownerResolver) owner(ref components.OwnerRef, depth int, path map[string]bool) ownerVerdict {
	group, version, found := strings.Cut(ref.APIVersion, "/")
	if !found {
		group, version = "", ref.APIVersion
	}
	what := fmt.Sprintf("%s %s (%s)", ref.Kind, ref.Name, kube.NonEmpty(ref.APIVersion, "no apiVersion"))
	unknown := func(why string) ownerVerdict {
		resource := strings.ToLower(ref.Kind)
		if group != "" {
			resource += "." + group
		}
		return ownerVerdict{fate: ownerUnknown, chain: []string{what}, why: ref.Kind + " " + ref.Name + " " + strings.TrimSuffix(why, "."),
			check: fmt.Sprintf("oc get %s %s -o jsonpath='{.metadata.ownerReferences}'", resource, ref.Name)}
	}
	switch {
	case isRHOAIGroup(group):
		return ownerVerdict{fate: ownerLeadsToRHOAI, chain: []string{what}}
	case depth > maxOwnerDepth:
		return unknown(fmt.Sprintf("is more than %d owners away, farther than the tool follows", maxOwnerDepth))
	case path[ref.UID]:
		return unknown("is its own owner through the chain (a loop)")
	}
	if v, ok := r.memo[ref.UID]; ok && ref.UID != "" {
		return v
	}
	v := r.read(ref, group, version, what, unknown, depth, path)
	if ref.UID != "" {
		r.memo[ref.UID] = v
	}
	return v
}

// read reads the owner ref and decides from it and its own owners.
func (r *ownerResolver) read(ref components.OwnerRef, group, version, what string, unknown func(string) ownerVerdict, depth int, path map[string]bool) ownerVerdict {
	apiPath, why := r.path(group, version, ref.Kind, ref.Name)
	if why != "" {
		return unknown("cannot be looked up: " + why)
	}
	var obj struct {
		Metadata struct {
			UID               string                `json:"uid"`
			DeletionTimestamp string                `json:"deletionTimestamp"`
			OwnerReferences   []components.OwnerRef `json:"ownerReferences"`
		} `json:"metadata"`
	}
	found, err := r.c.GetIntoOptional(apiPath, &obj)
	if err != nil {
		if kube.IsDecodeError(err) {
			return unknown("could not be read: " + err.Error())
		}
		return unknown("could not be read with your sign-in: " + err.Error())
	}
	if !found {
		return ownerVerdict{fate: ownerNotSolid} // dangling (K :431-437)
	}
	m := obj.Metadata
	switch {
	case m.UID != ref.UID:
		return ownerVerdict{fate: ownerNotSolid} // another object of that name: dangling (K :442-449)
	case m.DeletionTimestamp != "":
		// An owner being deleted never keeps the namespace past the DSC,
		// whichever propagation policy deletes it. Foreground (finalizer
		// foregroundDeletion): not solid now (waitingForDependentsDeletion,
		// K :475-476). Orphan (finalizer orphan): solid now, but the
		// collector then removes its reference from every dependent
		// (orphanDependents, K :668-690). Background: solid now (K :477-478)
		// until the deletion ends in its removal (K :506-507), then
		// dangling. In each case the DSC's reference is what remains, so
		// judging by "solid at this instant" alone would let the namespace
		// go later.
		return ownerVerdict{fate: ownerNotSolid}
	case len(m.OwnerReferences) == 0:
		return ownerVerdict{fate: ownerKeeps}
	}
	path[ref.UID] = true
	defer delete(path, ref.UID)
	v := r.owners(m.OwnerReferences, depth+1, path)
	if v.fate == ownerLeadsToRHOAI || v.fate == ownerUnknown {
		v.chain = append([]string{what}, v.chain...)
	}
	return v
}

// path is the API path of a cluster-scoped object of kind in group/version.
func (r *ownerResolver) path(group, version, kind, name string) (string, string) {
	if version == "" || kind == "" || name == "" {
		return "", "the owner reference is incomplete"
	}
	gv := "/apis/" + group + "/" + version
	if group == "" {
		gv = "/api/" + version
	}
	resources, ok := r.docs[gv]
	if !ok {
		var doc struct {
			Resources []apiResource `json:"resources"`
		}
		if err := r.c.GetInto(gv, &doc); err != nil {
			return "", "API discovery of " + strings.TrimPrefix(gv, "/") + ": " + err.Error()
		}
		resources = doc.Resources
		r.docs[gv] = resources
	}
	for _, res := range resources {
		if res.Kind == kind && !strings.Contains(res.Name, "/") {
			if res.Namespaced {
				return "", kind + " is namespaced, which a namespace's owner cannot be"
			}
			return gv + "/" + res.Name + "/" + name, ""
		}
	}
	return "", "no served resource has kind " + kind
}

// detachedRefusal is the hard reset's refusal for a module operator
// without an owner on a PlatformModule cluster: its PlatformModule does not
// delete it when the module goes.
func detachedRefusal(cr ownedModuleCR, op *components.ModuleOperator) string {
	module := cr.Kind.Module()
	set, remove := components.PlatformModuleReconcileCommands(module, kube.NowRFC3339())
	hint := ""
	if module == "dashboard" {
		hint = " For the dashboard, Revert to default on the Dashboard Dev page does all of this."
	}
	return fmt.Sprintf("%s %s: its operator %s has no owner (it is opted out with %s: \"false\", or was left so by Dashboard Dev). On this RHOAI version its PlatformModule does not delete an operator it does not own when the module goes, so the reset would wait for it until it timed out. Remove the opt-out with %s, then ask PlatformModule %s to take the operator back with %s, remove that request with %s once it owns the Deployment again, and retry.%s",
		cr.Kind.Kind, cr.Name, op.Ref(), components.ManagedAnnotation, kube.ShellCommand("oc", "annotate", "deploy/"+op.Name, "-n", op.Namespace, components.ManagedAnnotation+"-"), module, set, remove, hint)
}
