package components

import (
	"log/slog"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// A component's Ready condition in the DataScienceCluster mirrors its own
// CR's Ready condition, which can be a generic "ConditionNotSet: condition
// DeploymentsAvailable was not set during reconciliation" while the CR's
// other conditions name the cause (live, trainer without the JobSet
// Operator):
//
//	ProvisioningSucceeded=False Error: dependency not met: JobSet Operator is not installed. ...
//	Degraded=True JobSetOperatorNotInstalled: JobSet Operator is not installed. ...
//
// ModuleCauses reads those conditions from the component CRs the
// Diagnostics checks read (listModuleObjects); ApplyModuleCauses puts them
// on the Components page's rows, as RHOAI wrote them.

// ModuleCauses returns, by component (its CR's kind in lower case, as the
// DataScienceCluster names it), the condition that says most specifically
// why it is not ready: Degraded=True, else ProvisioningSucceeded=False,
// each only with a message and for the CR's current generation. A group
// the API server does not serve gives none.
func ModuleCauses(c *kube.Client) (map[string]rhoai.DSCCondition, error) {
	api, err := rhoai.DiscoverComponentAPI(c)
	if err != nil {
		return nil, err
	}
	comps := rhoai.ComponentAPI{Groups: map[string]string{}}
	for _, k := range api.Kinds {
		if k.Group == rhoai.ComponentAPIGroup {
			comps.Kinds = append(comps.Kinds, k)
			comps.Groups[k.Group] = k.Version
		}
	}
	if !comps.Served() {
		return nil, nil
	}
	objs, err := listModuleObjects(c, comps)
	out := map[string]rhoai.DSCCondition{}
	for _, m := range objs {
		if cond, ok := moduleCause(m.Obj); ok {
			out[m.Module] = cond
		}
	}
	return out, err
}

// moduleCause is ModuleCauses' choice for one component CR.
func moduleCause(obj rhoai.DSCObject) (rhoai.DSCCondition, bool) {
	gen := obj.Metadata.Generation
	current := func(cond rhoai.DSCCondition) bool {
		return gen <= 0 || obj.Status.ObservedGeneration >= gen || cond.ObservedGeneration >= gen
	}
	var provisioning *rhoai.DSCCondition
	for i, cond := range obj.Status.Conditions {
		if strings.TrimSpace(cond.Message) == "" || !current(cond) {
			continue
		}
		switch {
		case cond.Type == "Degraded" && cond.Status == "True":
			return cond, true
		case cond.Type == "ProvisioningSucceeded" && cond.Status == "False":
			provisioning = &obj.Status.Conditions[i]
		}
	}
	if provisioning != nil {
		return *provisioning, true
	}
	return rhoai.DSCCondition{}, false
}

// ApplyModuleCauses gives each component that is not ready, and whose CR
// names a cause (ModuleCauses), that condition's reason and message in
// place of the DataScienceCluster's generic one, and the cause they classify
// to (CauseOf). Any other component keeps what the DataScienceCluster says.
func ApplyModuleCauses(resp *types.ComponentsResponse, causes map[string]rhoai.DSCCondition) {
	for i := range resp.Components {
		comp := &resp.Components[i]
		if comp.Status == "Available" || comp.Status == "Removed" {
			continue
		}
		cond, ok := causes[strings.ToLower(comp.Name)]
		if !ok {
			continue
		}
		if cond.Reason != "" {
			comp.Status = cond.Reason
		}
		comp.Message = cond.Message
		comp.Cause = CauseOf(cond)
	}
}

// ReadModuleCauses is ModuleCauses for the Components page: a failed read
// is logged, and what was read is kept (the other rows keep the
// DataScienceCluster's text).
func ReadModuleCauses(c *kube.Client) map[string]rhoai.DSCCondition {
	causes, err := ModuleCauses(c)
	if err != nil {
		slog.Debug("component CRs not read for the Components page", "error", err)
	}
	return causes
}
