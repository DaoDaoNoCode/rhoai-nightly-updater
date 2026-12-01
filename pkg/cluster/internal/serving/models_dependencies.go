package serving

import (
	"fmt"
	"slices"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// KServe's dependency check (LLMDependenciesCondition) and what Models'
// setups do about it: one rule for the Models tab, Set up what Models needs
// (features/feature_setup.go) and a model's own setup (an admin's and a
// project user's).
//
// What KServe declares: on OpenShift (platform "ocp") its Connectivity Link
// and cert-manager checks are both Subscription checks with severity None in
// this condition group (opendatahub-io/kserve kserve-module/pkg/kservemodule
// dependencies.go, the same on red-hat-data-services/kserve rhoai-3.7-ea.1);
// the cert-manager CRD checks with severity Error apply only to plain
// Kubernetes (platform "xks"), and checkDependencies skips them on
// OpenShift. Live on RHOAI 3.7.0-ea.1, with Connectivity Link removed and
// the condition naming it, a new model reached inside the cluster was Ready
// and answered. Nothing else was observed, so for what this tool does not
// install it says only that it does not block on it.
//
// What Set up installs when the check names it: cert-manager for every
// exposure (RHOAI's component requirements list it for KServe: "Installing
// and uninstalling OpenShift AI Self-Managed", 3.4, section 3.1.2 "Component
// requirements": Model serving platform (kserve) and Distributed Inference
// with llm-d: "Install the cert-manager Operator"); Connectivity Link only
// for a model reached through a gateway or MaaS (DependencyInstalls).
//
// A model setup stops only while KServe has not checked yet, or while the
// check names something Set up for the model's exposure installs (it waits
// until KServe sees it); otherwise it goes on with the note Set up ends
// with.

// CertManagerOperator is the cert-manager Operator for Red Hat OpenShift as
// odh-gitops installs it (opendatahub-io/odh-gitops at 72ffa08,
// components/operators/cert-manager: Namespace cert-manager-operator,
// OperatorGroup cert-manager-operator without a spec, Subscription
// openshift-cert-manager-operator from redhat-operators with automatic
// approval). The channel is the package's default (stable-v1 when this was
// written). The operator makes its operand, CertManager/cluster, itself.
// Its CSV declares AWS token auth (a role ARN the console asks for), which
// is optional: RHOAI uses self-signed and CA issuers only, so no role is
// set. An install found elsewhere (the console puts it in
// cert-manager-operator with an own-namespace OperatorGroup named after the
// package) is used as it is. cert-manager.io served with a cert-manager
// Deployment but no CSV is a cert-manager not installed by OLM: KServe does
// not count it, and a second one would fight it, so setup refuses.
var CertManagerOperator = envkit.OperatorSpec{ID: "cert-manager", Title: "cert-manager Operator for Red Hat OpenShift", Pkg: "openshift-cert-manager-operator",
	SubName: "openshift-cert-manager-operator", SubNames: []string{"openshift-cert-manager-operator"}, Namespace: "cert-manager-operator",
	Source: "redhat-operators", Group: "cert-manager-operator", API: CertManagerGroup, Controller: "cert-manager"}

// CertManagerGroup is cert-manager's API group.
const CertManagerGroup = "cert-manager.io"

// DependencyOperators are the operators KServe's dependency check may name
// that this tool installs.
var DependencyOperators = []envkit.OperatorSpec{CertManagerOperator, RHCLOperator}

// DependencyInstalls are the operators of DependencyOperators that Set up
// what Models needs installs, for a model reached by exposure ("" for none
// chosen yet), when KServe's dependency check names them: cert-manager for
// every exposure, Connectivity Link only through a gateway or MaaS (KServe's
// controller needs its AuthPolicy API only for a model with token
// authentication, router_preconditions_odh.go).
func DependencyInstalls(exposure string) []envkit.OperatorSpec {
	if exposure == ExposureInternal || exposure == "" {
		return []envkit.OperatorSpec{CertManagerOperator}
	}
	return slices.Clone(DependencyOperators)
}

// OperatorNamed: op is the operator a condition's mention names.
func OperatorNamed(op envkit.OperatorSpec, mention string) bool {
	key := components.NormalizeOperatorName(mention)
	for _, n := range []string{op.Pkg, op.Title, op.ID, op.SubName} {
		if n != "" && components.NormalizeOperatorName(n) == key {
			return true
		}
	}
	return false
}

// Dependencies is KServe's dependency check sorted for one Set up.
type Dependencies struct {
	// Status is "True", "False" or "" (not reported), Message its message.
	Status, Message string
	// Starting: KServe has not run its check yet (DependencyCheckStarting).
	Starting bool
	// Installs: what it names that Set up installs; Unneeded: operators of
	// DependencyOperators that it names and this exposure does not use;
	// Others: what it names that this tool does not install.
	Installs, Unneeded, Others []string
	// Unparsed: it is False and names no operator this tool can read.
	Unparsed bool
}

// ReadDependencies sorts KServe's dependency check on the DataScienceCluster
// dsc for a Set up that installs installs (DependencyInstalls).
func ReadDependencies(dsc map[string]any, installs []envkit.OperatorSpec) Dependencies {
	d := Dependencies{}
	d.Status, d.Message = llmDependencies(dsc)
	if d.Status != "False" {
		return d
	}
	if d.Starting = DependencyCheckStarting(dsc, LLMDependenciesCondition); d.Starting {
		return d
	}
	mentions := components.ParseMissingDependencies(d.Message)
	d.Unparsed = len(mentions) == 0
	for _, m := range mentions {
		i := slices.IndexFunc(DependencyOperators, func(op envkit.OperatorSpec) bool { return OperatorNamed(op, m) })
		switch {
		case i < 0:
			d.Others = append(d.Others, m)
		case slices.ContainsFunc(installs, func(op envkit.OperatorSpec) bool { return op.ID == DependencyOperators[i].ID }):
			d.Installs = append(d.Installs, m)
		default:
			d.Unneeded = append(d.Unneeded, m)
		}
	}
	return d
}

// Blocks: a model setup stops (KServe has not checked yet, or Set up still
// installs, or waits for, what it names).
func (d Dependencies) Blocks() bool {
	return d.Status == "False" && (d.Starting || len(d.Installs) > 0)
}

// Note says what the check names that Set up does not install: what this
// exposure does not use, and (manual) what this tool does not install or
// cannot read, quoting KServe, for a cluster-admin. "" when it names
// nothing else.
func (d Dependencies) Note() (string, bool) {
	if d.Status != "False" || d.Starting {
		return "", false
	}
	var out []string
	if len(d.Unneeded) > 0 {
		out = append(out, fmt.Sprintf("KServe reports %s not installed; models reached inside the cluster do not use %s, and Set up for a gateway (or the MaaS tab) installs %s.", strings.Join(d.Unneeded, " and "), kube.Verb(len(d.Unneeded), "it", "them"), kube.Verb(len(d.Unneeded), "it", "them")))
	}
	quote := kube.TruncateText(kube.FirstNonEmpty(d.Message, "not met"), 300)
	switch {
	case len(d.Others) > 0:
		out = append(out, fmt.Sprintf("KServe reports %q. This tool does not install %s and does not block on %s; the Components page shows the details.", quote, strings.Join(d.Others, ", "), kube.Verb(len(d.Others), "it", "them")))
	case d.Unparsed:
		out = append(out, fmt.Sprintf("KServe reports %q. This tool does not block on it; the Components page shows the details.", quote))
	}
	return strings.Join(out, " "), len(d.Others) > 0 || d.Unparsed
}

// ProjectNote is Note for a project user: it names neither the operators
// nor KServe's message (the ServiceAccount's read).
func (d Dependencies) ProjectNote() string {
	if d.Status != "False" || d.Starting {
		return ""
	}
	var out []string
	if len(d.Unneeded) > 0 {
		out = append(out, "KServe reports an operator missing that models reached inside the cluster do not use.")
	}
	if len(d.Others) > 0 || d.Unparsed {
		out = append(out, "KServe reports something missing that this tool does not install, and does not block on; a cluster-admin sees the details on the Components page.")
	}
	return strings.Join(out, " ")
}

// ProjectDependencyWords is a project user's refusal while KServe names
// what Set up what Models needs installs.
const ProjectDependencyWords = "KServe reports an operator missing that Set up what Models needs installs. A cluster-admin runs it on the Models tab (Environment page)."

// ModelsBlock says why no model reached by exposure ("" for none chosen
// yet: what stops every exposure) can be set up from the
// DataScienceCluster: KServe is not turned on, it has not checked its
// dependencies yet, or it names what Set up what Models needs installs for
// that exposure (ReadDependencies). It returns the dependency check's
// status too; not reported is not a block.
func ModelsBlock(dsc rhoai.DSCRead, exposure string) (*types.ComponentBlock, string) {
	if block := envkit.ComponentBlock(dsc, KServeComponent); block != nil {
		return block, ""
	}
	d := ReadDependencies(dsc.Object, DependencyInstalls(exposure))
	switch {
	case d.Status == "False" && d.Starting:
		return &types.ComponentBlock{Component: "kserve", Reason: KServeStartingWords}, d.Status
	case d.Blocks():
		meta, _ := dsc.Object["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		names := strings.Join(d.Installs, " and ")
		return &types.ComponentBlock{Component: "kserve",
			Reason: fmt.Sprintf("KServe reports %s not installed (DataScienceCluster %s, %s=False: %s). Set up what Models needs (Models tab) sets %s up and waits until KServe sees %s; run it first.", names, name, LLMDependenciesCondition, kube.TruncateText(d.Message, 300), kube.Verb(len(d.Installs), "it", "them"), kube.Verb(len(d.Installs), "it", "them"))}, d.Status
	}
	return nil, d.Status
}
