package components

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/report"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// RolloutNamespaces are the only namespaces assist-rollout may patch: the
// operator's (SubNS) and the applications namespace, as the
// DSCInitialization names it. err is set when the applications namespace
// is not known (no DSCInitialization, or a read error); the list then holds
// the operator namespace only, so nothing is ever allowed by a guess.
func RolloutNamespaces(c *kube.Client) ([]string, error) {
	appNS, err := rhoai.AppsNamespace(c)
	if err != nil {
		return []string{rhoai.SubNS}, err
	}
	return []string{rhoai.SubNS, appNS}, nil
}

// Assist-rollout unblocks exactly one situation: a RollingUpdate Deployment
// whose new pods are Unschedulable because nodes they may run on lack the
// resources its old pods still hold, and whose strategy allows zero
// unavailable pods (the default 25% rounds down to 0 for fewer than 4
// replicas). Setting maxUnavailable=1 lets the Deployment controller stop
// one old pod; the scheduler then retries the Unschedulable pod because a
// pod deletion frees node resources.
//
// It is refused whenever stopping a pod may not help or may leave nothing
// serving:
//   - Every new pod's PodScheduled message must cite only node resources a
//     stopped pod gives back: "Insufficient cpu", "Insufficient memory" or
//     "Too many pods" (the NodeResourcesFit filter reasons,
//     kubernetes pkg/scheduler/framework/plugins/noderesources/fit.go). Any
//     other reason (an untolerated taint, a node selector or affinity, a
//     volume zone conflict, a PreFilter message) means the replacement may
//     stay Pending after the old pod is gone. The message format is
//     "0/<N> nodes are available: <count> <reason>, ... ." followed by an
//     optional PostFilter (preemption) part (FitError.Error in
//     pkg/scheduler/framework/types.go).
//   - The Deployment must have at least 2 replicas and 2 ready pods. With
//     maxUnavailable=1 the controller keeps replicas-1 pods available, so a
//     1-replica Deployment could drop to 0 ready pods. For a module operator
//     that backs a failurePolicy Fail webhook (odh-model-controller, kserve,
//     the notebook controllers) that rejects every matching request (RHOAI
//     operator notes D4).
//
// Who undoes the patch: OLM does not (it only compares the
// olm.deployment-spec-hash label with the CSV's deployment spec,
// operator-lifecycle-manager pkg/controller/install/deployment.go
// checkForDeployments), so on rhods-operator the value stays until the next
// CSV install. Platform and module operators server-side apply their
// manifests with ForceOwnership and reset the field only if their manifest
// sets it; such a Deployment shows that applier as the owner of
// spec.strategy.rollingUpdate.maxUnavailable in managedFields, and the tool
// refuses to patch it (the applier would undo it, and patching again would
// fight it). Otherwise nothing resets the value, so the patch records the
// original value in an annotation and diagnostics offers to restore it once
// the rollout has finished.
const AssistRolloutAnnotation = "rhoai-nightly-updater.opendatahub.io/assist-rollout"

type assistRecord struct {
	MaxUnavailable any    `json:"maxUnavailable"` // original value; nil = unset (defaults to 25%)
	PatchedAt      string `json:"patchedAt"`
}

// strategyApplier returns the server-side-apply manager (other than this
// tool) that owns spec.strategy.rollingUpdate.maxUnavailable, if any.
func strategyApplier(managedFields []deploymentManagedField) string {
	for _, mf := range managedFields {
		if mf.Operation != "Apply" || mf.Manager == "rhoai-nightly-updater" {
			continue
		}
		var fields map[string]map[string]map[string]map[string]json.RawMessage
		if json.Unmarshal(mf.FieldsV1, &fields) != nil {
			continue
		}
		if _, ok := fields["f:spec"]["f:strategy"]["f:rollingUpdate"]["f:maxUnavailable"]; ok {
			return mf.Manager
		}
	}
	return ""
}

type deploymentManagedField struct {
	Manager   string          `json:"manager"`
	Operation string          `json:"operation"`
	FieldsV1  json.RawMessage `json:"fieldsV1"`
}

type rolloutAssessment struct {
	Namespace       string
	Deployment      string
	Applicable      bool
	Reason          string // why it is not applicable
	ResourceVersion string
	Replicas        int
	MaxUnavailable  string // current value as written in the spec ("25%" when unset)
	NewReplicaSet   string
	PendingPods     []string
	OldReadyPods    int
	// OriginalMaxUnavailable is the raw spec value (nil when unset).
	OriginalMaxUnavailable any
}

func (a rolloutAssessment) target() string { return a.Namespace + "/" + a.Deployment }

func notApplicable(a rolloutAssessment, reason string) rolloutAssessment {
	a.Applicable = false
	a.Reason = reason
	return a
}

// resolveIntOrPercent mirrors intstr.GetScaledValueFromIntOrPercent; an
// unset value is the Deployment default, 25%.
func resolveIntOrPercent(v any, total int, roundUp bool) (int, string, error) {
	if v == nil {
		v = "25%"
	}
	switch val := v.(type) {
	case float64:
		return int(val), strconv.Itoa(int(val)), nil
	case string:
		if !strings.HasSuffix(val, "%") {
			return 0, val, fmt.Errorf("invalid value %q", val)
		}
		pct, err := strconv.Atoi(strings.TrimSuffix(val, "%"))
		if err != nil {
			return 0, val, fmt.Errorf("invalid value %q", val)
		}
		scaled := float64(pct) * float64(total) / 100
		if roundUp {
			return int(math.Ceil(scaled)), val, nil
		}
		return int(math.Floor(scaled)), val, nil
	}
	return 0, fmt.Sprint(v), fmt.Errorf("invalid value %v", v)
}

func labelSelectorString(matchLabels map[string]string) string {
	keys := make([]string, 0, len(matchLabels))
	for k := range matchLabels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+matchLabels[k])
	}
	return strings.Join(parts, ",")
}

// assessRolloutBlock reads the Deployment, its ReplicaSets (selected by the
// Deployment's own spec.selector.matchLabels and filtered by controller
// ownerReference UID, because several RHOAI Deployments share selector
// labels such as control-plane=controller-manager) and the new ReplicaSet's
// pods, and decides whether a maxUnavailable=1 patch would unblock it.
func assessRolloutBlock(c *kube.Client, namespace, name string) (rolloutAssessment, error) {
	a := rolloutAssessment{Namespace: namespace, Deployment: name}

	var dep struct {
		Metadata struct {
			UID             string                   `json:"uid"`
			ResourceVersion string                   `json:"resourceVersion"`
			ManagedFields   []deploymentManagedField `json:"managedFields"`
		} `json:"metadata"`
		Spec struct {
			Replicas *int `json:"replicas"`
			Selector struct {
				MatchLabels map[string]string `json:"matchLabels"`
			} `json:"selector"`
			Strategy struct {
				Type          string `json:"type"`
				RollingUpdate *struct {
					MaxUnavailable any `json:"maxUnavailable"`
					MaxSurge       any `json:"maxSurge"`
				} `json:"rollingUpdate"`
			} `json:"strategy"`
		} `json:"spec"`
	}
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("apps/v1", "deployments", namespace, name), &dep)
	if err != nil {
		if kube.IsDecodeError(err) {
			return a, fmt.Errorf("parse deployment: %w", err)
		}
		return a, fmt.Errorf("read deployment: %w", err)
	}
	if !found {
		return notApplicable(a, "the Deployment no longer exists"), nil
	}
	a.ResourceVersion = dep.Metadata.ResourceVersion
	a.Replicas = 1
	if dep.Spec.Replicas != nil {
		a.Replicas = *dep.Spec.Replicas
	}
	if dep.Spec.Strategy.Type != "" && dep.Spec.Strategy.Type != "RollingUpdate" {
		return notApplicable(a, fmt.Sprintf("the Deployment uses the %s strategy", dep.Spec.Strategy.Type)), nil
	}
	var rawUnavailable, rawSurge any
	if ru := dep.Spec.Strategy.RollingUpdate; ru != nil {
		rawUnavailable, rawSurge = ru.MaxUnavailable, ru.MaxSurge
	}
	a.OriginalMaxUnavailable = rawUnavailable
	if applier := strategyApplier(dep.Metadata.ManagedFields); applier != "" {
		return notApplicable(a, fmt.Sprintf("%s manages its rollout strategy and would undo the change", applier)), nil
	}
	unavailable, unavailableStr, err := resolveIntOrPercent(rawUnavailable, a.Replicas, false)
	if err != nil {
		return notApplicable(a, "cannot read maxUnavailable: "+err.Error()), nil
	}
	surge, _, err := resolveIntOrPercent(rawSurge, a.Replicas, true)
	if err != nil {
		return notApplicable(a, "cannot read maxSurge: "+err.Error()), nil
	}
	a.MaxUnavailable = unavailableStr
	// The Deployment controller allows one unavailable pod when both resolve
	// to zero (deployment util ResolveFenceposts).
	if surge == 0 && unavailable == 0 {
		unavailable = 1
	}
	if unavailable >= 1 {
		return notApplicable(a, fmt.Sprintf("the strategy already allows %d unavailable pod(s) (maxUnavailable %s of %d replicas), so it is not what blocks the rollout", unavailable, unavailableStr, a.Replicas)), nil
	}

	var rsQuery url.Values
	if len(dep.Spec.Selector.MatchLabels) > 0 {
		rsQuery = url.Values{"labelSelector": {labelSelectorString(dep.Spec.Selector.MatchLabels)}}
	}
	rsBody, _, err := c.Do(http.MethodGet, rhoai.NamespacedPath("apps/v1", "replicasets", namespace, ""), "", nil, rsQuery)
	if err != nil {
		return a, fmt.Errorf("list replicasets: %w", err)
	}
	var rsList struct {
		Items []struct {
			Metadata struct {
				Name            string            `json:"name"`
				UID             string            `json:"uid"`
				Labels          map[string]string `json:"labels"`
				Annotations     map[string]string `json:"annotations"`
				OwnerReferences []struct {
					UID        string `json:"uid"`
					Controller *bool  `json:"controller"`
				} `json:"ownerReferences"`
			} `json:"metadata"`
			Spec struct {
				Replicas *int `json:"replicas"`
			} `json:"spec"`
			Status struct {
				ReadyReplicas int `json:"readyReplicas"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rsBody, &rsList); err != nil {
		return a, fmt.Errorf("parse replicasets: %w", err)
	}

	type rsInfo struct {
		name, uid, hash string
		revision        int
		desired, ready  int
	}
	var owned []rsInfo
	for _, rs := range rsList.Items {
		ownedByDep := false
		for _, ref := range rs.Metadata.OwnerReferences {
			if ref.UID == dep.Metadata.UID && ref.Controller != nil && *ref.Controller {
				ownedByDep = true
			}
		}
		if !ownedByDep {
			continue
		}
		rev, err := strconv.Atoi(rs.Metadata.Annotations["deployment.kubernetes.io/revision"])
		if err != nil {
			slog.Warn("assist-rollout: ReplicaSet without a numeric revision", "replicaSet", rs.Metadata.Name)
			continue
		}
		desired := 0
		if rs.Spec.Replicas != nil {
			desired = *rs.Spec.Replicas
		}
		owned = append(owned, rsInfo{
			name: rs.Metadata.Name, uid: rs.Metadata.UID, hash: rs.Metadata.Labels["pod-template-hash"],
			revision: rev, desired: desired, ready: rs.Status.ReadyReplicas,
		})
	}
	if len(owned) == 0 {
		return notApplicable(a, "no ReplicaSets belong to the Deployment"), nil
	}
	sort.Slice(owned, func(i, j int) bool { return owned[i].revision > owned[j].revision })
	newest := owned[0]
	a.NewReplicaSet = newest.name
	for _, old := range owned[1:] {
		a.OldReadyPods += old.ready
	}
	if newest.desired == 0 || newest.ready >= newest.desired {
		return notApplicable(a, "the newest ReplicaSet is not waiting for pods"), nil
	}
	if a.OldReadyPods == 0 {
		return notApplicable(a, "no old pods are holding resources, so stopping one would not help"), nil
	}
	if ready := a.OldReadyPods + newest.ready; a.Replicas < 2 || ready < 2 {
		return notApplicable(a, fmt.Sprintf("only %d pod(s) are ready (%d replica(s)), so letting Kubernetes stop one could leave the Deployment with no ready pod while its replacement is still Pending (a module operator's failurePolicy Fail webhooks would then reject requests)", ready, a.Replicas)), nil
	}

	podSelector := ""
	if newest.hash != "" {
		podSelector = "pod-template-hash=" + newest.hash
	}
	pods, err := ListPods(c, namespace, podSelector)
	if err != nil {
		return a, fmt.Errorf("list pods: %w", err)
	}
	for _, p := range pods {
		ownedByRS := false
		for _, ref := range p.Metadata.OwnerReferences {
			if ref.UID == newest.uid {
				ownedByRS = true
			}
		}
		if !ownedByRS || p.Metadata.DeletionTimestamp != "" || p.Status.Phase != "Pending" {
			continue
		}
		for _, cond := range p.Status.Conditions {
			if cond.Type == "PodScheduled" && cond.Status == "False" && cond.Reason == "Unschedulable" {
				// Allowed when at least one node rejected the pod only for
				// lack of cpu, memory or pod slots (see ResourceOnlyNodes);
				// taints or selectors on other nodes do not matter.
				if nodes, other := ResourceOnlyNodes(cond.Message); nodes == 0 {
					return notApplicable(a, fmt.Sprintf("pod %s is Unschedulable, but no node rejected it only for lack of cpu, memory or pod slots, so stopping an old pod does not help (%s)", p.Metadata.Name, strings.Join(other, "; "))), nil
				}
				a.PendingPods = append(a.PendingPods, p.Metadata.Name)
			}
		}
	}
	if len(a.PendingPods) == 0 {
		return notApplicable(a, "the new pods are not Unschedulable, so the cause is not node capacity"), nil
	}
	sort.Strings(a.PendingPods)
	a.Applicable = true
	return a, nil
}

// schedulerFitPrefix matches the start of the scheduler's FitError message.
var schedulerFitPrefix = regexp.MustCompile(`^0/\d+ nodes are available: `)

// resourceFitReason matches one filter-histogram entry caused by node
// resources that stopping a pod gives back; the group is the node count.
var resourceFitReason = regexp.MustCompile(`^(\d+) (Insufficient cpu|Insufficient memory|Too many pods)$`)

// ResourceOnlyNodes reads the scheduler's FitError message
// ("0/X nodes are available: <PreFilterMsg>. <FilterMsg>. <PostFilterMsg>.",
// FitError.Error in kubernetes pkg/scheduler/framework/types.go). It returns
// how many nodes rejected the pod only for cpu, memory or pod count, and the
// other histogram entries.
//
// Each node is counted under the reasons of ONE filter plugin: the
// framework's RunFilterPlugins returns at the first plugin that rejects the
// node (pkg/scheduler/framework/runtime/framework.go), and the default
// filter order runs NodeUnschedulable, NodeName, TaintToleration,
// NodeAffinity and NodePorts before NodeResourcesFit
// (pkg/scheduler/apis/config/v1/default_plugins.go, checked at v1.35.0).
// So a node counted under "Insufficient cpu" passed the taint, selector,
// affinity and port filters: only its free resources were short, and an
// old pod stopped there gives them back. Tainted control-plane or infra
// nodes on other nodes do not change that. Resource entries of several
// kinds can count the same node (NodeResourcesFit reports every short
// resource), so the count is the largest one, not the sum. A PreFilter
// message (no histogram) or an unparsable one gives 0.
func ResourceOnlyNodes(msg string) (int, []string) {
	msg = strings.TrimSpace(msg)
	loc := schedulerFitPrefix.FindStringIndex(msg)
	if loc == nil {
		if msg == "" {
			msg = "the scheduler gave no reason"
		}
		return 0, []string{msg}
	}
	rest := msg[loc[1]:]
	// The filter histogram ends with ". " before the PostFilter
	// (preemption) part, or with the final ".".
	if i := strings.Index(rest, ". "); i >= 0 {
		rest = rest[:i]
	} else {
		rest = strings.TrimSuffix(rest, ".")
	}
	nodes := 0
	var other []string
	for entry := range strings.SplitSeq(rest, ", ") {
		entry = strings.TrimSpace(entry)
		m := resourceFitReason.FindStringSubmatch(entry)
		if m == nil {
			other = append(other, entry)
			continue
		}
		if n, err := strconv.Atoi(m[1]); err == nil && n > nodes {
			nodes = n
		}
	}
	return nodes, other
}

// assistConfirmMessage is the confirmation text for one applicable assessment.
func assistConfirmMessage(a rolloutAssessment) string {
	return fmt.Sprintf("This patches Deployment %s: spec.strategy.rollingUpdate.maxUnavailable %s -> 1 (%d replicas). "+
		"Kubernetes then stops one of the %d old pod(s) so that the pod(s) %s, which at least one eligible node rejects only for lack of cpu, memory or pod slots, can use its resources. "+
		"One replica is unavailable during the switch; at least %d stay available. No pods are deleted by the tool.\n\n"+
		"The original value is saved in the annotation %s. Nothing resets it automatically; once the rollout has finished, Diagnostics offers to restore it.",
		a.target(), a.MaxUnavailable, a.Replicas, a.OldReadyPods, strings.Join(a.PendingPods, ", "), a.Replicas-1, AssistRolloutAnnotation)
}

// AttachRolloutAssist offers the assist-rollout fix on an Unschedulable
// problem only when the precondition holds right now.
func AttachRolloutAssist(c *kube.Client, p *report.Problem, namespace, deployment string) {
	if ok, _ := IsRolloutNamespace(c, namespace); !ok {
		return
	}
	a, err := assessRolloutBlock(c, namespace, deployment)
	if err != nil {
		p.Evidence = append(p.Evidence, fmt.Sprintf("Could not check the rollout of %s/%s: %v", namespace, deployment, err))
		return
	}
	if !a.Applicable {
		p.Evidence = append(p.Evidence, fmt.Sprintf("Automatic unblock not offered for Deployment %s: %s.", a.target(), a.Reason))
		return
	}
	p.Fix = fmt.Sprintf("The rollout of %s is waiting for old pods to release resources. The tool can allow Kubernetes to replace one old pod at a time (maxUnavailable=1).", a.target())
	p.AutoFixable = true
	p.AutoFixAction = "assist-rollout:" + a.target()
	p.ConfirmMessage = assistConfirmMessage(a)
	p.AffectedObjects = append([]string{"Deployment " + a.target()}, p.AffectedObjects...)
}

// IsRolloutNamespace reports whether assist-rollout may patch Deployments
// in ns. why explains a refusal (fail closed when the applications
// namespace is not known).
func IsRolloutNamespace(c *kube.Client, ns string) (ok bool, why string) {
	allowed, err := RolloutNamespaces(c)
	if slices.Contains(allowed, ns) {
		return true, ""
	}
	if err != nil {
		return false, fmt.Sprintf("Assist rollout only works on Deployments in %s or the applications namespace, and whether %s is the applications namespace cannot be told: %v.", rhoai.SubNS, ns, err)
	}
	return false, fmt.Sprintf("Assist rollout only works on Deployments in %s.", strings.Join(allowed, " or "))
}

var dns1123Name = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// patchMaxUnavailable re-checks the precondition and sets maxUnavailable=1,
// guarded by the resourceVersion that was assessed.
func patchMaxUnavailable(c *kube.Client, namespace, name string) (rolloutAssessment, bool, string) {
	a, err := assessRolloutBlock(c, namespace, name)
	if err != nil {
		return a, false, fmt.Sprintf("%s/%s: could not check the rollout: %v", namespace, name, err)
	}
	if !a.Applicable {
		return a, false, ""
	}
	record, _ := json.Marshal(assistRecord{MaxUnavailable: a.OriginalMaxUnavailable, PatchedAt: kube.NowRFC3339()})
	patch, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"resourceVersion": a.ResourceVersion,
			"annotations":     map[string]any{AssistRolloutAnnotation: string(record)},
		},
		"spec": map[string]any{
			"strategy": map[string]any{"rollingUpdate": map[string]any{"maxUnavailable": 1}},
		},
	})
	respBody, _, err := c.StrategicPatch(rhoai.NamespacedPath("apps/v1", "deployments", namespace, name), patch)
	if err != nil {
		if kube.IsK8sConflict(err) {
			return a, false, fmt.Sprintf("%s: the Deployment changed while it was being checked; nothing was patched. Run diagnostics again.", a.target())
		}
		return a, false, fmt.Sprintf("%s: patch failed: %v", a.target(), err)
	}
	var patched struct {
		Spec struct {
			Strategy struct {
				RollingUpdate *struct {
					MaxUnavailable any `json:"maxUnavailable"`
				} `json:"rollingUpdate"`
			} `json:"strategy"`
		} `json:"spec"`
	}
	if json.Unmarshal(respBody, &patched) != nil || patched.Spec.Strategy.RollingUpdate == nil ||
		fmt.Sprint(patched.Spec.Strategy.RollingUpdate.MaxUnavailable) != "1" {
		return a, false, fmt.Sprintf("%s: the API accepted the patch but the returned Deployment does not show maxUnavailable=1", a.target())
	}
	slog.Info("assist-rollout: set maxUnavailable=1", "deployment", a.target(), "pendingPods", a.PendingPods)
	return a, true, ""
}

// AssistRollout unblocks every Deployment in the RHOAI namespaces whose
// rollout is blocked by Unschedulable new pods and a zero maxUnavailable.
func AssistRollout(c *kube.Client) (*types.OperationResponse, error) {
	var targets []string
	var logs []string
	namespaces, nsErr := RolloutNamespaces(c)
	if nsErr != nil {
		logs = append(logs, fmt.Sprintf("Warning: the applications namespace is not known, so only %s is checked: %v", rhoai.SubNS, nsErr))
	}
	for _, ns := range namespaces {
		deps, err := Deployments(c, ns)
		if err != nil {
			logs = append(logs, fmt.Sprintf("Warning: could not list deployments in %s: %v", ns, err))
			continue
		}
		for _, dep := range deps {
			// Only Deployments that are short of updated or ready pods can
			// have a blocked rollout.
			if dep.Desired > 0 && (dep.UpdatedReplicas < dep.Desired || dep.Ready < dep.Desired) {
				targets = append(targets, ns+"/"+dep.Name)
			}
		}
	}
	return assistTargets(c, targets, logs)
}

// AssistRolloutFor unblocks one Deployment, if its rollout is blocked.
func AssistRolloutFor(c *kube.Client, namespace, name string) (*types.OperationResponse, error) {
	ok, why := IsRolloutNamespace(c, namespace)
	if !ok || !dns1123Name.MatchString(name) || len(name) > 253 {
		return &types.OperationResponse{
			Success:   false,
			Message:   kube.FirstNonEmpty(why, "Unknown Deployment."),
			ErrorCode: "validation",
		}, nil
	}
	return assistTargets(c, []string{namespace + "/" + name}, nil)
}

func assistTargets(c *kube.Client, targets []string, logs []string) (*types.OperationResponse, error) {
	var patched, failed, failures []string
	for _, t := range targets {
		ns, name, _ := strings.Cut(t, "/")
		a, ok, failure := patchMaxUnavailable(c, ns, name)
		switch {
		case ok:
			patched = append(patched, a.target())
			logs = append(logs, fmt.Sprintf("Patched Deployment %s: maxUnavailable %s -> 1 (Unschedulable pods: %s)", a.target(), a.MaxUnavailable, strings.Join(a.PendingPods, ", ")))
		case failure != "":
			failed = append(failed, t)
			failures = append(failures, failure)
			logs = append(logs, "Error: "+failure)
		default:
			logs = append(logs, fmt.Sprintf("Skipped %s: %s", t, a.Reason))
		}
	}

	if len(patched) > 0 {
		record.Activity(c, types.ActivityEntry{
			Timestamp: kube.NowRFC3339(),
			User:      kube.GetUser(c),
			Action:    "assist-rollout",
			Detail:    "maxUnavailable=1 on " + strings.Join(patched, ", "),
			Success:   len(failed) == 0,
		})
	}

	switch {
	case len(patched) == 0 && len(failed) == 0:
		msg := "Nothing to do: no rollout is blocked by Unschedulable pods and a zero maxUnavailable. Nothing was changed."
		if len(targets) == 1 && len(logs) > 0 {
			msg = "Nothing to do: " + strings.TrimPrefix(logs[len(logs)-1], "Skipped ") + ". Nothing was changed."
		}
		return &types.OperationResponse{Success: false, Message: msg, Logs: logs, ErrorCode: "nothing_to_do"}, nil
	case len(failed) > 0 && len(patched) == 0:
		return &types.OperationResponse{Success: false, Message: "Could not unblock: " + strings.Join(failures, "; "), Logs: logs}, nil
	case len(failed) > 0:
		return &types.OperationResponse{
			Success:   false,
			Message:   fmt.Sprintf("Unblocked %s; failed on %s.", strings.Join(patched, ", "), strings.Join(failed, ", ")),
			Logs:      logs,
			ErrorCode: "partial_failure",
		}, nil
	}
	return &types.OperationResponse{
		Success: true,
		Message: fmt.Sprintf("Set maxUnavailable=1 on %s. Kubernetes now replaces one old pod at a time; the rollout should finish within a few minutes. Afterwards, Diagnostics offers to restore the original value.", strings.Join(patched, ", ")),
		Logs:    logs,
	}, nil
}

// RestoreRolloutStrategy puts back the maxUnavailable value that
// assist-rollout saved in its annotation, once the rollout has finished.
func RestoreRolloutStrategy(c *kube.Client, namespace, name string) (*types.OperationResponse, error) {
	if ok, why := IsRolloutNamespace(c, namespace); !ok || !dns1123Name.MatchString(name) {
		return &types.OperationResponse{Success: false, Message: kube.FirstNonEmpty(why, "Unknown Deployment."), ErrorCode: "validation"}, nil
	}
	target := namespace + "/" + name
	path := rhoai.NamespacedPath("apps/v1", "deployments", namespace, name)
	body, found, err := c.GetOptional(path)
	if err != nil {
		return &types.OperationResponse{Success: false, Message: fmt.Sprintf("Cannot read Deployment %s: %v", target, err), ErrorCode: kube.ErrorCodeFromK8sErr(err)}, nil
	}
	if !found {
		return NothingToDo(fmt.Sprintf("Deployment %s no longer exists. Nothing was changed.", target), nil), nil
	}
	dep, err := parseRolloutDeployment(body)
	if err != nil {
		return &types.OperationResponse{Success: false, Message: err.Error()}, nil
	}
	raw := dep.Metadata.Annotations[AssistRolloutAnnotation]
	if raw == "" {
		return NothingToDo(fmt.Sprintf("Deployment %s has no saved rollout strategy. Nothing was changed.", target), nil), nil
	}
	if !dep.RolloutComplete() {
		return &types.OperationResponse{Success: false, Message: fmt.Sprintf("The rollout of %s has not finished yet; restoring now could block it again. Nothing was changed.", target), ErrorCode: "prerequisites"}, nil
	}
	var rec assistRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return &types.OperationResponse{Success: false, Message: fmt.Sprintf("The saved value on %s is not readable (%v); remove the annotation %s by hand.", target, err, AssistRolloutAnnotation)}, nil
	}

	spec := map[string]any{}
	current := dep.CurrentMaxUnavailable()
	restoring := current == "1"
	if restoring {
		// A strategic-merge null removes the field, so the API default (25%) applies again.
		spec["strategy"] = map[string]any{"rollingUpdate": map[string]any{"maxUnavailable": rec.MaxUnavailable}}
	}
	patchObj := map[string]any{
		"metadata": map[string]any{
			"resourceVersion": dep.Metadata.ResourceVersion,
			"annotations":     map[string]any{AssistRolloutAnnotation: nil},
		},
	}
	if len(spec) > 0 {
		patchObj["spec"] = spec
	}
	patch, _ := json.Marshal(patchObj)
	if _, _, err := c.StrategicPatch(path, patch); err != nil {
		if kube.IsK8sConflict(err) {
			return &types.OperationResponse{Success: false, Message: fmt.Sprintf("Deployment %s changed while it was being checked; nothing was changed. Run diagnostics again.", target), ErrorCode: "conflict"}, nil
		}
		return &types.OperationResponse{Success: false, Message: fmt.Sprintf("Failed to patch Deployment %s: %v", target, err), ErrorCode: kube.ErrorCodeFromK8sErr(err)}, nil
	}

	original := "unset (Kubernetes default 25%)"
	if rec.MaxUnavailable != nil {
		original = fmt.Sprint(rec.MaxUnavailable)
	}
	msg := fmt.Sprintf("Restored maxUnavailable on %s to %s and removed the saved note.", target, original)
	if !restoring {
		msg = fmt.Sprintf("maxUnavailable on %s is already %s (changed by its owner), so it was left as is; the saved note was removed.", target, kube.NonEmpty(current, "unset"))
	}
	record.Activity(c, types.ActivityEntry{
		Timestamp: kube.NowRFC3339(),
		User:      kube.GetUser(c),
		Action:    "restore-rollout-strategy",
		Detail:    msg,
		Success:   true,
	})
	return &types.OperationResponse{Success: true, Message: msg}, nil
}

type RolloutDeployment struct {
	Metadata struct {
		Name            string            `json:"name"`
		Namespace       string            `json:"namespace"`
		UID             string            `json:"uid"`
		ResourceVersion string            `json:"resourceVersion"`
		Generation      int64             `json:"generation"`
		Annotations     map[string]string `json:"annotations"`
		OwnerReferences []OwnerRef        `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int `json:"replicas"`
		Strategy struct {
			RollingUpdate *struct {
				MaxUnavailable any `json:"maxUnavailable"`
			} `json:"rollingUpdate"`
		} `json:"strategy"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		Replicas           int   `json:"replicas"`
		UpdatedReplicas    int   `json:"updatedReplicas"`
		ReadyReplicas      int   `json:"readyReplicas"`
	} `json:"status"`
}

func parseRolloutDeployment(body []byte) (RolloutDeployment, error) {
	var d RolloutDeployment
	if err := json.Unmarshal(body, &d); err != nil {
		return d, fmt.Errorf("parse deployment: %w", err)
	}
	return d, nil
}

func (d RolloutDeployment) RolloutComplete() bool {
	replicas := 1
	if d.Spec.Replicas != nil {
		replicas = *d.Spec.Replicas
	}
	return d.Status.ObservedGeneration >= d.Metadata.Generation && d.Status.UpdatedReplicas == replicas &&
		d.Status.ReadyReplicas == replicas && d.Status.Replicas == replicas
}

func (d RolloutDeployment) CurrentMaxUnavailable() string {
	if d.Spec.Strategy.RollingUpdate == nil || d.Spec.Strategy.RollingUpdate.MaxUnavailable == nil {
		return ""
	}
	return fmt.Sprint(d.Spec.Strategy.RollingUpdate.MaxUnavailable)
}
