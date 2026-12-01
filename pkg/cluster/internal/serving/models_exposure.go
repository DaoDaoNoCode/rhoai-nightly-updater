package serving

import (
	"crypto/md5" //nolint:gosec // KServe's name rule (kmeta.ChildName), not cryptography.
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// How a model is reached (its exposure), chosen per model when it is set
// up. KServe's LLMInferenceService routing (red-hat-data-services/kserve
// rhoai-3.6, pkg/controller/v1alpha2/llmisvc router.go and
// router_preconditions_odh.go):
//   - spec.router {route: {}, gateway: {}}: KServe makes an HTTPRoute on its
//     default gateway, the one inferenceservice-config's
//     ingress.kserveIngressGateway names (openshift-ingress/
//     openshift-ai-inference on RHOAI 3.x). With that gateway missing the
//     model reports HTTPRoutesReady=False (WaitingForGateway).
//   - spec.router {route: {}, gateway: {refs: [...]}}: the HTTPRoute is on
//     those gateways, any gateway whose listeners admit the project; a ref
//     to a missing gateway is GatewaysReady=False (RefsInvalid).
//   - no spec.router.route: no HTTPRoute at all; the model answers only at
//     its cluster-internal address (status.addresses,
//     https://<name>-kserve-workload-svc.<ns>.svc.cluster.local).
//
// With token authentication on (the default unless the model carries
// security.opendatahub.io/enable-auth: "false"), KServe does not make the
// model Ready while Kuadrant's AuthPolicy API is missing
// (GatewayPreconditionNotMet, router_preconditions_odh.go:51-76), with or
// without a route. odh-model-controller adds AuthPolicy <gateway>-authn to
// KServe's default gateway and to any gateway a model references, unless the
// gateway is labelled opendatahub.io/managed=false or is owned by a
// GatewayConfig (the operator's data-science-gateway, which admits only
// openshift-ingress and redhat-ods-applications). maas-default-gateway is
// managed=false: MaaS's own controller authenticates its calls.
//
// The RHOAI operator does not create the default gateway; Red Hat's
// odh-gitops chart (rhai-on-openshift-chart) does, and so can this tool
// (inference_gateway.go), as its own explicit part: a model setup never
// creates it. The dashboard deploys with {route: {}, gateway: {}}, and its
// MaaS option writes refs [maas-default-gateway] alone
// (odh-dashboard rhoai-3.6 maasDeploymentTransformer.ts).
const (
	ExposureDefault  = "default-gateway"
	ExposureMaaS     = "maas"
	ExposureGateway  = "gateway"
	ExposureInternal = "internal"
	// dataScienceGatewayName is the RHOAI operator's gateway for its own
	// UIs (GatewayConfig default-gateway), never one for models.
	dataScienceGatewayName = "data-science-gateway"
	gatewayConfigKind      = "GatewayConfig"
	ODHManagedLabel        = "opendatahub.io/managed"
)

// gatewayNameRegex is a Gateway's name: a DNS subdomain.
var gatewayNameRegex = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// ValidExposure reports whether e is an exposure a setup request may name.
func ValidExposure(e string) bool {
	switch e {
	case "", ExposureDefault, ExposureMaaS, ExposureGateway, ExposureInternal:
		return true
	}
	return false
}

// listAllGateways lists the Gateways of every namespace (read-only; the
// list is the one otherGatewaysOfClass reads).
func listAllGateways(c *kube.Client) ([]GatewayObject, error) {
	var list struct {
		Items []GatewayObject `json:"items"`
	}
	found, err := c.GetIntoOptional(rhoai.ClusterPath("gateway.networking.k8s.io/v1", "gateways", ""), &list)
	if err != nil {
		if kube.IsDecodeError(err) {
			return nil, fmt.Errorf("parse the Gateways: %w", err)
		}
		return nil, fmt.Errorf("list the Gateways: %w", err)
	}
	if !found {
		return nil, nil
	}
	return list.Items, nil
}

func gatewayKey(ns, name string) string { return ns + "/" + name }

func findGateway(gws []GatewayObject, ns, name string) (GatewayObject, bool) {
	for _, g := range gws {
		if g.Metadata.Namespace == ns && g.Metadata.Name == name {
			return g, true
		}
	}
	return GatewayObject{}, false
}

// gatewayExclusion says why a gateway is never offered for a model's refs
// ("" when it may be): MaaS's gateway (the MaaS option routes through it,
// and mixing it with another gateway on one model makes direct calls fail
// with 500, maas_routing.go), and the operator's gateway for its own UIs.
func gatewayExclusion(g GatewayObject) string {
	if g.Metadata.Namespace == inferenceGatewayNamespace && g.Metadata.Name == MaaSGatewayName {
		return "MaaS's gateway (choose Through MaaS)"
	}
	if g.Metadata.Name == dataScienceGatewayName {
		return "the RHOAI operator's gateway for its own pages"
	}
	for _, o := range g.Metadata.OwnerReferences {
		if o.Kind == gatewayConfigKind {
			return "managed by the RHOAI operator's GatewayConfig"
		}
	}
	return ""
}

// gatewayProblem says why a gateway cannot carry a model now ("" when it
// is accepted and programmed).
func gatewayProblem(g GatewayObject) string {
	if g.Metadata.Terminating() {
		return "it is being deleted"
	}
	if cond, ok := kube.FindCondition(g.Status.Conditions, "Accepted"); ok && cond.Status == "False" {
		return "its gateway controller does not accept it (" + kube.FirstNonEmpty(kube.TruncateText(cond.Message, 300), cond.Reason) + ")"
	}
	cond, ok := kube.FindCondition(g.Status.Conditions, "Programmed")
	switch {
	case !ok:
		return "it does not report Programmed yet"
	case cond.Status != "True":
		return "it is not programmed (" + kube.FirstNonEmpty(kube.TruncateText(cond.Message, 300), cond.Reason, "no reason given") + ")"
	}
	return ""
}

// gatewayAddress is where a model routed through g answers: its external
// listener's hostname, then /<project>/<model> (KServe's path), or "".
func gatewayAddress(g GatewayObject, project, model string) string {
	if host := g.externalHost(); host != "" {
		return fmt.Sprintf("https://%s/%s/%s", host, project, model)
	}
	return ""
}

// ModelInClusterURL is the model's own in-cluster address among those
// KServe reports (status.addresses). RHOAI 3.6 lists, for a model on a
// gateway, the gateway's external and internal routing bases (".../")
// and the model's paths on each ("/<project>/<model>" and
// "/publishers/<project>/models/<model>"); a model with no route has its
// own Service. The first in-cluster address is the internal routing base,
// which is not the model's (seen live), so the address is chosen by what
// it points at: an in-cluster address of the model's own path, else the
// model's own Service (a name KServe made for the model, childOf: a long
// model name is shortened with a hash); "" when KServe reports neither.
func ModelInClusterURL(m LLMISvcObject) string {
	ns, name := m.Metadata.Namespace, m.Metadata.Name
	service := ""
	for _, a := range m.Status.Addresses {
		if !kube.SnippetURL(a.URL) {
			continue
		}
		u, err := url.Parse(a.URL)
		if err != nil {
			continue
		}
		host := u.Hostname()
		if !strings.HasSuffix(host, ".svc") && !strings.HasSuffix(host, ".svc.cluster.local") {
			continue
		}
		switch path := strings.Trim(u.Path, "/"); {
		case path == ns+"/"+name:
			return a.URL
		case path == "" && service == "" && childOf(strings.SplitN(host, ".", 2)[0], name) && strings.Contains(host, "."+ns+".svc"):
			service = a.URL
		}
	}
	return service
}

// modelServiceURL is the model's own Service among the addresses KServe
// reports (ModelInClusterURL's second choice), never a gateway's path: the
// address a model without a route answers at. "" when KServe does not
// report it (yet).
func modelServiceURL(m LLMISvcObject) string {
	ns, name := m.Metadata.Namespace, m.Metadata.Name
	for _, a := range m.Status.Addresses {
		if !kube.SnippetURL(a.URL) {
			continue
		}
		u, err := url.Parse(a.URL)
		if err != nil || strings.Trim(u.Path, "/") != "" {
			continue
		}
		host := u.Hostname()
		if strings.HasSuffix(host, ".svc.cluster.local") || strings.HasSuffix(host, ".svc") {
			if childOf(strings.SplitN(host, ".", 2)[0], name) && strings.Contains(host, "."+ns+".svc") {
				return a.URL
			}
		}
	}
	return ""
}

// WithServicePort completes an in-cluster address that names a Service with
// no port. KServe reports the model's own Service as "https://<svc>.<ns>.svc
// .cluster.local" while the Service listens on another port (8000 on RHOAI
// 3.6, seen live: the address as reported does not connect), so the port is
// read from the Service: its https port (by appProtocol or name), or its
// only port. An address with a port or a path (a gateway's) is returned as
// it is. "" when the Service cannot be read or names no https port: no
// address is better than one that does not connect.
func WithServicePort(c *kube.Client, address string) string {
	out, _ := ServicePortAddress(c, address)
	return out
}

// ServicePortAddress is WithServicePort with the Service's read error: ""
// and the error when the Service cannot be read, so a check can fail
// closed; "" and nil when it names no port of the address's scheme. The
// port is the Service's port named (or with appProtocol) like the
// address's scheme, or its only port; the scheme's default port (443,
// 80) leaves the address as it is.
func ServicePortAddress(c *kube.Client, address string) (string, error) {
	u, err := url.Parse(address)
	if address == "" || err != nil || u.Port() != "" || strings.Trim(u.Path, "/") != "" {
		return address, nil
	}
	host := strings.TrimSuffix(u.Hostname(), ".cluster.local")
	labels := strings.Split(host, ".")
	if len(labels) != 3 || labels[2] != "svc" {
		return address, nil
	}
	var svc struct {
		Spec struct {
			Ports []struct {
				Name        string `json:"name"`
				AppProtocol string `json:"appProtocol"`
				Port        int    `json:"port"`
			} `json:"ports"`
		} `json:"spec"`
	}
	if err := c.GetInto(rhoai.NamespacedPath("v1", "services", labels[1], labels[0]), &svc); err != nil {
		return "", err
	}
	port := 0
	for _, p := range svc.Spec.Ports {
		if strings.EqualFold(p.AppProtocol, u.Scheme) || strings.EqualFold(p.Name, u.Scheme) {
			port = p.Port
			break
		}
	}
	if port == 0 && len(svc.Spec.Ports) == 1 {
		port = svc.Spec.Ports[0].Port
	}
	defaultPort := 443
	if u.Scheme == "http" {
		defaultPort = 80
	}
	switch port {
	case 0:
		return "", nil
	case defaultPort:
		return address, nil
	}
	u.Host = fmt.Sprintf("%s:%d", u.Hostname(), port)
	return u.String(), nil
}

// PlaygroundNoPortNote says what a model whose in-cluster address does not
// connect as KServe reports it (AddressMissesPort) means for RHOAI's Gen AI
// playground: the dashboard's gen-ai backend writes the reported address
// (plus /v1) into the playground's configuration, with no lookup of the
// Service's port (odh-dashboard packages/gen-ai/bff token_k8s_client.go
// extractEndpointFromLLMInferenceService), so its chat hangs (seen live on
// a model without a route). It says what is observed now: once KServe
// reports the port, AddressMissesPort no longer holds and the note goes.
const PlaygroundNoPortNote = "KServe currently reports its address without the port, so RHOAI's Gen AI playground cannot use it."

// InternalDescription describes a model reached only inside the cluster,
// the same for cluster-admins (the Models tab) and project users.
const InternalDescription = "No outside address. Programs on this cluster (for example a workbench) can call it without a token. " + PlaygroundNoPortNote

// AddressMissesPort reports whether a model's in-cluster address as KServe
// reports it (ModelInClusterURL) is not the address that connects
// (working: WithServicePort of it), because the reported one names the
// model's Service without the port the Service listens on. An address
// that could not be completed (working "": the Service cannot be read, or
// names no https port) is not known not to connect.
func AddressMissesPort(reported, working string) bool {
	return reported != "" && working != "" && reported != working
}

// DropStaleURL clears s.URL for a model with no route: KServe keeps
// status.url from a route it has removed (live, RHOAI 3.6: after a
// MaaS-only model's unpublish it still named the MaaS route), so such a
// model has no outside address.
func DropStaleURL(s *types.ModelState, m LLMISvcObject) {
	if r := m.Spec.Router; r == nil || r.Route == nil {
		s.URL = ""
	}
}

// ModelInClusterAddress is model m's own in-cluster address as it
// connects (WithServicePort of ModelInClusterURL, the Service read with
// c) and whether KServe reports it without that port (AddressMissesPort).
func ModelInClusterAddress(c *kube.Client, m LLMISvcObject) (string, bool) {
	reported := ModelInClusterURL(m)
	working := WithServicePort(c, reported)
	return working, AddressMissesPort(reported, working)
}

// internalAddress is the cluster-internal address KServe gives a model
// without a route (status.addresses): its own Service.
func internalAddress(project, model string) string {
	return fmt.Sprintf("https://%s.%s.svc.cluster.local", workloadServiceName(model), project)
}

// workloadServiceName is the name KServe gives model's own Service:
// kmeta.ChildName(name, "-kserve-workload-svc") (red-hat-data-services/
// kserve rhoai-3.6, pkg/controller/v1alpha2/llmisvc/workload.go:346-347).
func workloadServiceName(model string) string {
	return childName(model, "-kserve-workload-svc")
}

// childName is knative.dev/pkg kmeta.ChildName (kmeta/names.go, the
// version KServe rhoai-3.6 pins) for a suffix shorter than 31 characters:
// parent+suffix while that fits in 63 characters, else the first
// 31-len(suffix) characters of parent, the MD5 of parent in hex, and the
// suffix.
func childName(parent, suffix string) string {
	if len(parent)+len(suffix) <= 63 {
		return parent + suffix
	}
	h := md5.Sum([]byte(parent)) //nolint:gosec // KServe's name rule, not cryptography.
	return parent[:31-len(suffix)] + hex.EncodeToString(h[:]) + suffix
}

// childOf reports whether a name is one kmeta.ChildName made for parent,
// with any suffix shorter than 31 characters that starts with "-" (as
// KServe's do): parent+suffix, or, for a parent too long for that, the
// shortened form childName makes. It needs no suffix list, so a Service
// KServe names with another suffix still matches.
func childOf(child, parent string) bool {
	if strings.HasPrefix(child, parent+"-") && len(child) <= 63 {
		return true
	}
	h := md5.Sum([]byte(parent)) //nolint:gosec // KServe's name rule, not cryptography.
	i := strings.Index(child, hex.EncodeToString(h[:]))
	if i < 0 {
		return false
	}
	suffix := child[i+md5.Size*2:]
	return strings.HasPrefix(suffix, "-") && len(suffix) < 31 && i == 31-len(suffix) && len(parent)+len(suffix) > 63 && strings.HasPrefix(parent, child[:i])
}

// foreignGatewayAdmitReason says that someone else's gateway does not let
// project's routes attach, and the step its owner takes.
func foreignGatewayAdmitReason(g GatewayObject, project string) string {
	return fmt.Sprintf("Gateway %s, which this tool did not create, does not let routes from project %s attach (its listeners' allowedRoutes), and this tool does not change it. Its owner (a cluster admin) adds %s; for a gateway that lists projects by name, as RHOAI documents it, that is the values array of allowedRoutes.namespaces.selector (%s In [...]).",
		gatewayKey(g.Metadata.Namespace, g.Metadata.Name), project, project, namespaceNameLabel)
}

// gatewayAuth is whether calls through a gateway are authenticated
// (authReadiness).
type gatewayAuth struct {
	// installed: Connectivity Link's operator is installed (or Kuadrant's
	// controller is deployed), its AuthPolicy API is served and its
	// Kuadrant CR exists, so KServe starts a model with token
	// authentication; a model inside the cluster keeps it on.
	installed bool
	// ready: installed, and its operator runs (its CSV Succeeded, or the
	// controller has an available replica) and its Kuadrant CR is Ready, as
	// the MaaS status reads them: the gateway's AuthPolicy is enforced.
	ready bool
	// why the gateway's calls are not authenticated yet, in words ("" when
	// ready).
	why string
}

// authReadiness reads whether calls through a gateway can be authenticated:
// Connectivity Link's AuthPolicy API is served (KServe's precondition), its
// operator is installed (a CSV, as the Models prerequisites read it:
// envkit.ReadOperator), or Kuadrant's controller is deployed without one,
// and its Kuadrant CR exists (which enforces the policies). A served API
// alone is not an installed operator: OLM leaves the kuadrant.io CRDs after
// an uninstall (seen live). Ready also needs the operator running and the
// Kuadrant CR Ready: a CSV that has not Succeeded, a controller with no
// available replica, or a Kuadrant that is not Ready is waited for.
func authReadiness(c *kube.Client) (gatewayAuth, error) {
	served, err := GroupServed(c, KuadrantGroup)
	if err != nil {
		return gatewayAuth{}, err
	}
	rhcl, err := envkit.ReadOperator(c, RHCLOperator)
	if err != nil {
		return gatewayAuth{}, err
	}
	runs := rhcl.Installed()
	running := runs && rhcl.Phase == "Succeeded"
	if !runs && served {
		if runs, running, err = envkit.ControllerAvailable(c, KuadrantController); err != nil {
			return gatewayAuth{}, err
		}
	}
	switch {
	case !runs && rhcl.Pending() != nil:
		sub := rhcl.Pending()
		return gatewayAuth{why: fmt.Sprintf("Red Hat Connectivity Link is not installed yet: OLM is installing it from Subscription %s/%s. It authenticates the calls on a gateway, and KServe does not start a model with token authentication until its AuthPolicy API exists.", sub.Metadata.Namespace, sub.Metadata.Name)}, nil
	case !runs && served:
		return gatewayAuth{why: "Red Hat Connectivity Link is not installed (its APIs remain from an earlier install). It authenticates the calls on a gateway; without it nothing enforces the gateway's AuthPolicy."}, nil
	case !runs:
		return gatewayAuth{why: "Red Hat Connectivity Link (Kuadrant) is not installed. It authenticates the calls on a gateway, and KServe does not start a model with token authentication until its AuthPolicy API exists."}, nil
	case !served:
		return gatewayAuth{why: "Red Hat Connectivity Link is installed, but its AuthPolicy API (kuadrant.io) is not served yet, and KServe does not start a model with token authentication until it is."}, nil
	}
	k, err := ReadKuadrant(c)
	if err != nil {
		return gatewayAuth{}, err
	}
	if !k.Found {
		who := "Red Hat Connectivity Link is installed"
		if !rhcl.Installed() {
			who = "Kuadrant's operator is deployed (not installed from OperatorHub)"
		}
		return gatewayAuth{why: who + ", but it has no Kuadrant CR, so the gateway's AuthPolicy is not enforced."}, nil
	}
	switch {
	case !running && rhcl.Installed():
		return gatewayAuth{installed: true, why: fmt.Sprintf("Red Hat Connectivity Link is not running yet (its operator is %s), so the gateway's AuthPolicy may not be enforced. Wait until its operator runs; the Models prerequisites show it.", kube.FirstNonEmpty(rhcl.Phase, "pending"))}, nil
	case !running:
		return gatewayAuth{installed: true, why: fmt.Sprintf("Kuadrant's operator (Deployment %s, not installed from OperatorHub) has no available replica, so the gateway's AuthPolicy may not be enforced. Wait until it runs.", KuadrantController)}, nil
	case !k.Ready:
		return gatewayAuth{installed: true, why: fmt.Sprintf("Red Hat Connectivity Link runs, but its Kuadrant CR is not Ready yet (%s), so the gateway's AuthPolicy may not be enforced. Wait until Kuadrant is Ready.", kube.FirstNonEmpty(k.readyText(), "it reports no Ready condition"))}, nil
	}
	// Ready says Connectivity Link can enforce the gateway's AuthPolicy, not
	// that it does: odh-model-controller creates that policy
	// (<gateway>-authn) only once a model uses the gateway, so before the
	// first model there is nothing to check. What proves enforcement is the
	// call without a token once the model answers (probeWithoutToken), which
	// fails the setup when the gateway does not check who calls, whatever
	// the cause (policy missing, rejected or not enforced). An existing
	// policy's Enforced=False is not a refusal here: Kuadrant also reports it
	// for a policy another one overrides, and while it reconciles.
	return gatewayAuth{installed: true, ready: true}, nil
}

// ExposurePlan is the exposure a model setup writes, decided by the checks
// in planExposures.
type ExposurePlan struct {
	Exposure string
	gwNS     string
	gwName   string
	// toolGateway: the gateway is this tool's inference gateway: the
	// project is added to its list before the model is created.
	toolGateway bool
	// authOff: write security.opendatahub.io/enable-auth "false"
	// (internal only, and only while Connectivity Link is missing).
	authOff bool
	// needsAuth: Connectivity Link must be set up first.
	needsAuth bool
	// authUncertain: whether RHOAI checks the callers' tokens on the
	// gateway is not known: it is labelled opendatahub.io/managed=false
	// (odh-model-controller adds no AuthPolicy), or it is outside
	// openshift-ingress, where this tool cannot read AuthPolicies. Such a
	// gateway is offered, never recommended.
	authUncertain bool
}

// router is the model's spec.router for the plan (nil: no router, the
// model is internal only).
func (e ExposurePlan) router() map[string]any {
	switch e.Exposure {
	case ExposureInternal:
		return nil
	case ExposureMaaS, ExposureGateway:
		return map[string]any{"route": map[string]any{}, "gateway": map[string]any{
			"refs": []any{map[string]any{"name": e.gwName, "namespace": e.gwNS}},
		}}
	}
	// No scheduler: one replica needs no endpoint picker.
	return map[string]any{"route": map[string]any{}, "gateway": map[string]any{}}
}

// ExposureReads are what the options are computed from.
type ExposureReads struct {
	Project string
	labels  map[string]string
	Entry   CatalogModel
	def     KServeGateway
	// defErr: KServe's configuration cannot be read (def is not known).
	defErr  error
	gws     []GatewayObject
	gwsErr  error
	auth    gatewayAuth
	authErr error
	// maas is GetMaaSStatus's verdict: "" ready, else why not.
	maas      string
	maasURL   string
	MaaSKnown bool
	// MaaSWho: who may use this tool's published models when it is not
	// everyone signed in ("" for everyone).
	MaaSWho string
}

func readExposureInputs(c *kube.Client, project string, labels map[string]string, entry CatalogModel, needMaaS bool) ExposureReads {
	r := ExposureReads{Project: project, labels: labels, Entry: entry}
	// KServe's default gateway is used only when its configuration names
	// it: an unreadable or unset one is never taken to be a gateway (a
	// model routed by default could land elsewhere, and its project would
	// be added to a list it does not need).
	r.def, r.defErr = readKServeGateway(c)
	r.gws, r.gwsErr = listAllGateways(c)
	r.auth, r.authErr = authReadiness(c)
	if needMaaS && entry.Type == ModelTypeChat {
		r.MaaSKnown = true
		st, err := GetMaaSStatus(c)
		switch {
		case err != nil:
			r.maas = "The MaaS platform's state cannot be read: " + err.Error()
		case st.Blocked != nil:
			r.maas = st.Blocked.Reason
		case !st.Platform.Ready && !st.Platform.Deployed:
			r.maas = "MaaS isn't set up yet."
			for _, p := range st.Parts {
				if p.State == "missing" {
					r.maas = fmt.Sprintf("MaaS isn't set up yet (%s is missing).", p.Title)
					break
				}
			}
		case !st.Platform.Ready:
			r.maas = maasNotReadyReason(st)
		default:
			r.maasURL = st.URL
		}
		// Publish keeps the audience of this tool's subscription: who can
		// already use its published models (everyone, when none is).
		if err == nil && st.Access != nil && !st.Access.Everyone {
			if aud, problem := ParseMaaSAudience(&st.Access.MaaSAudience); problem == "" {
				r.MaaSWho = aud.Text()
			}
		}
	}
	return r
}

// gatewayOption evaluates a gateway (KServe's default, or one a model
// refers to) for the project.
func (r ExposureReads) gatewayOption(opt *types.ModelExposureOption, plan *ExposurePlan, g GatewayObject) {
	ns, name := g.Metadata.Namespace, g.Metadata.Name
	plan.gwNS, plan.gwName = ns, name
	opt.Address = gatewayAddress(g, r.Project, r.Entry.Name)
	if why := gatewayProblem(g); why != "" {
		opt.Reason = fmt.Sprintf("Gateway %s cannot carry a model now: %s.", gatewayKey(ns, name), why)
		return
	}
	if ns == inferenceGatewayNamespace && name == inferenceGatewayName && gatewayOwned(g.Metadata) {
		plan.toolGateway = true
		if g.Admits(r.Project, r.labels) != "yes" {
			opt.Changes = append(opt.Changes, fmt.Sprintf("Gateway %s (this tool's): %s is added to the projects it allows. Anyone who can edit %s can then attach routes to this shared gateway.", gatewayKey(ns, name), r.Project, r.Project))
		}
	} else {
		switch g.Admits(r.Project, r.labels) {
		case "no":
			opt.Reason = foreignGatewayAdmitReason(g, r.Project)
			return
		case "unknown":
			opt.Warning = fmt.Sprintf("Gateway %s chooses the projects it admits with expressions this tool does not evaluate: if the model does not become ready, check that it admits %s.", gatewayKey(ns, name), r.Project)
		}
	}
	switch {
	case g.Metadata.Labels[ODHManagedLabel] == "false":
		plan.authUncertain = true
		opt.Warning = strings.TrimSpace(opt.Warning + fmt.Sprintf(" Gateway %s is labelled %s=false, so RHOAI does not add its token authentication: whoever owns the gateway decides who may call.", gatewayKey(ns, name), ODHManagedLabel))
	case ns != inferenceGatewayNamespace:
		// RHOAI adds its AuthPolicy there too, but this tool reads
		// AuthPolicies only in openshift-ingress, so it cannot tell.
		plan.authUncertain = true
	}
	opt.Available = true
	if !r.auth.ready {
		opt.NeedsAuth, plan.needsAuth = true, true
	}
}

// planExposures computes the options for a model of the catalog in
// project, and the recommended one. needMaaS reads the MaaS platform (the
// MaaS option); without it that option is unknown.
func planExposures(c *kube.Client, project string, labels map[string]string, entry CatalogModel, needMaaS bool) (*types.ModelExposures, map[string]ExposurePlan) {
	r := readExposureInputs(c, project, labels, entry, needMaaS)
	return r.Options()
}

func (r ExposureReads) Options() (*types.ModelExposures, map[string]ExposurePlan) {
	out := &types.ModelExposures{Project: r.Project, Model: r.Entry.Name, KServeDefaultGateway: gatewayKey(r.def.Namespace, r.def.Name), AuthReady: r.auth.ready}
	plans := map[string]ExposurePlan{}
	authWords := r.auth.why
	if r.authErr != nil {
		authWords = "Whether Red Hat Connectivity Link is installed cannot be read: " + r.authErr.Error()
	}

	// (a) KServe's default gateway.
	defKey := gatewayKey(r.def.Namespace, r.def.Name)
	a := types.ModelExposureOption{Key: ExposureDefault, Exposure: ExposureDefault,
		Title: "Through the cluster's default inference gateway"}
	ap := ExposurePlan{Exposure: ExposureDefault}
	switch {
	case r.defErr != nil:
		a.Reason = fmt.Sprintf("KServe's default gateway cannot be read (%v), so a model cannot be routed through it. Choose another way.", r.defErr)
	case !r.def.Known:
		a.Reason = "KServe's configuration names no default gateway, so a model cannot be routed through it. Choose another way."
	case r.gwsErr != nil:
		a.Reason = fmt.Sprintf("The gateways cannot be read, so whether %s exists is unknown: %v.", defKey, r.gwsErr)
	default:
		if g, ok := findGateway(r.gws, r.def.Namespace, r.def.Name); ok {
			r.gatewayOption(&a, &ap, g)
		} else if r.def.isInferenceGateway() {
			a.Reason = "The inference gateway isn't set up yet. Set it up below, or choose another way."
			a.Fix = "inference-gateway"
		} else {
			a.Reason = fmt.Sprintf("Gateway %s, which KServe's configuration names as its default, does not exist. Its owner creates it, or choose another way.", defKey)
		}
	}
	a.Description = fmt.Sprintf("Reachable from outside the cluster at %s. Each call needs an OpenShift token that can see %s.", kube.FirstNonEmpty(a.Address, "https://inference.<apps domain>/"+r.Project+"/"+r.Entry.Name), r.Project)
	if a.NeedsAuth {
		a.Warning = strings.TrimSpace(a.Warning + " " + authWords + " Set up installs it first.")
	}
	out.Options = append(out.Options, a)
	plans[a.Key] = ap

	// (b) MaaS only.
	b := types.ModelExposureOption{Key: ExposureMaaS, Exposure: ExposureMaaS, GatewayRef: gatewayKey(inferenceGatewayNamespace, MaaSGatewayName),
		Title:       "Through MaaS only",
		Description: "Published to Models as a Service: anyone signed in to the cluster can call it with a MaaS API key, within their subscription's token limit. The dashboard's playground lists it as a MaaS model."}
	if r.MaaSWho != "" {
		b.Description = fmt.Sprintf("Published to Models as a Service: the same people as this tool's other published models (%s) can call it with a MaaS API key, within their subscription's token limit. The dashboard's playground lists it as a MaaS model.", r.MaaSWho)
	}
	bp := ExposurePlan{Exposure: ExposureMaaS, gwNS: inferenceGatewayNamespace, gwName: MaaSGatewayName}
	switch {
	case r.Entry.Type != ModelTypeChat:
		b.Reason = "Only chat models are published to MaaS."
	case !r.MaaSKnown:
		b.Reason = "Whether MaaS is set up could not be checked yet."
	case r.maas != "":
		b.Reason = r.maas
		b.Fix = "maas-tab"
	default:
		b.Available = true
		b.Changes = []string{
			fmt.Sprintf("Gateway %s: admits routes from %s.", gatewayKey(inferenceGatewayNamespace, MaaSGatewayName), r.Project),
			fmt.Sprintf("Published to MaaS: MaaSModelRef %s in %s, and this tool's subscription and authorization policy list the model.", r.Entry.Name, r.Project),
		}
		if r.maasURL != "" {
			b.Address = r.maasURL
		}
	}
	out.Options = append(out.Options, b)
	plans[b.Key] = bp

	// (c) Another gateway that admits the project.
	var others []types.ModelExposureOption
	if r.gwsErr == nil {
		for _, g := range r.gws {
			ns, name := g.Metadata.Namespace, g.Metadata.Name
			if (r.def.Known && ns == r.def.Namespace && name == r.def.Name) || gatewayExclusion(g) != "" || gatewayProblem(g) != "" {
				continue
			}
			key := ExposureGateway + ":" + gatewayKey(ns, name)
			o := types.ModelExposureOption{Key: key, Exposure: ExposureGateway, GatewayRef: gatewayKey(ns, name),
				Title:       "Through another gateway: " + gatewayKey(ns, name),
				Description: "Uses a gateway someone else runs; this tool doesn't change it. RHOAI adds token checks."}
			if g.Metadata.Labels[ODHManagedLabel] == "false" {
				o.Description = "Uses a gateway someone else runs; this tool doesn't change it. RHOAI adds no token checks to it."
			}
			if ns == inferenceGatewayNamespace && name == inferenceGatewayName && gatewayOwned(g.Metadata) {
				o.Title = "Through the inference gateway, by name: " + gatewayKey(ns, name)
				o.Description = "Names this tool's inference gateway on the model, because KServe's default gateway isn't known. Each call needs an OpenShift token that can see " + r.Project + "."
			}
			op := ExposurePlan{Exposure: ExposureGateway}
			r.gatewayOption(&o, &op, g)
			if o.NeedsAuth {
				o.Warning = strings.TrimSpace(o.Warning + " " + authWords + " Set up installs it first.")
			}
			others = append(others, o)
			plans[key] = op
		}
	}
	sort.SliceStable(others, func(i, j int) bool {
		if others[i].Available != others[j].Available {
			return others[i].Available
		}
		return others[i].Key < others[j].Key
	})
	out.Options = append(out.Options, others...)

	// (e) Inside the cluster only.
	e := types.ModelExposureOption{Key: ExposureInternal, Exposure: ExposureInternal, Available: true,
		Title:       "Only inside the cluster",
		Description: InternalDescription,
		// No Address: the port of the model's Service is known only once
		// KServe has made it (WithServicePort).
		Warning: "Calls to the in-cluster address are not authenticated: any pod on the cluster whose network can reach the project can use the model."}
	ep := ExposurePlan{Exposure: ExposureInternal}
	if internalAuthOff(r.auth, r.authErr) {
		ep.authOff = true
		e.Warning += " Red Hat Connectivity Link is not installed, so the model's token authentication is turned off (security.opendatahub.io/enable-auth: \"false\"): with it on, KServe would not start the model until Connectivity Link's AuthPolicy API exists."
	}
	out.Options = append(out.Options, e)
	plans[e.Key] = ep

	// The recommendation: never a gateway whose token checks are not known
	// (labelled managed=false, or outside openshift-ingress): those are
	// offered for an explicit choice only.
	switch {
	case a.Available && !ap.authUncertain:
		out.Default = a.Key
		out.DefaultReason = "works from your laptop with an OpenShift token, the way the dashboard deploys models."
	case b.Available:
		out.Default = b.Key
		out.DefaultReason = "MaaS is set up and the inference gateway can't be used: callers use a MaaS API key."
	default:
		for _, o := range others {
			if o.Available && !plans[o.Key].authUncertain {
				out.Default = o.Key
				out.DefaultReason = fmt.Sprintf("works from your laptop with an OpenShift token, through gateway %s (KServe's default gateway can't be used).", o.GatewayRef)
				break
			}
		}
	}
	if !a.Available && r.gwsErr == nil {
		if _, found := findGateway(r.gws, inferenceGatewayNamespace, inferenceGatewayName); !found {
			out.RecommendGateway = true
			out.RecommendGatewayReason = "Set up the inference gateway to reach models from outside the cluster with an OpenShift token, as the dashboard does."
		}
	}
	return out, plans
}

// internalAuthOff is the "Only inside the cluster" exposure's choice of
// token authentication: off (security.opendatahub.io/enable-auth "false")
// only while Connectivity Link is known to be missing, since KServe would
// not start the model with it on; on when that cannot be read, and while
// an installed Connectivity Link is not running or Ready yet.
func internalAuthOff(auth gatewayAuth, authErr error) bool {
	return !auth.installed && authErr == nil
}

// exposureKey is the option key of a request's exposure.
func exposureKey(exposure, ref string) string {
	if exposure == ExposureGateway {
		return ExposureGateway + ":" + ref
	}
	return exposure
}

// GetModelExposures reports the ways a catalog model can be reached from a
// project (GET /api/resources/models/exposures).
func GetModelExposures(c *kube.Client, project, model string) (*types.ModelExposures, string, string) {
	entry, ok := CatalogEntry(model)
	if !ok {
		return nil, "unknown model", "validation"
	}
	labels, msg, code := ProjectNamespace(c, project)
	if msg != "" {
		return nil, msg, code
	}
	out, _ := planExposures(c, project, labels, entry, true)
	return out, "", ""
}

// authNeededRefusal is why a setup through a gateway stops while
// Connectivity Link is missing or not ready (authReadiness).
func authNeededRefusal(gateway, why string) string {
	return fmt.Sprintf("Calls through gateway %s are authenticated by Red Hat Connectivity Link, which is not ready: %s Set up the Models prerequisites for this choice first (the Models tab's Set up does it), or choose 'Only inside the cluster'. Nothing was changed.", gateway, strings.TrimSpace(why))
}

// planModelExposure decides how the model is reached: for a model that
// exists, how it is reached now (a change is refused: deleting it and
// setting it up again changes it); for a new one, the requested option, or
// the recommended one. gw is the inference gateway set up in the same
// request (Gateway with a project): the model takes KServe's default route
// through it.
func (m *modelsRun) planModelExposure(req types.ModelsRequest, labels map[string]string, entry CatalogModel, gw *gatewayPlan, existing LLMISvcObject, found bool) (ExposurePlan, string, string) {
	c := m.c
	auth := func() (gatewayAuth, string, string) {
		a, err := authReadiness(c)
		if err != nil {
			return gatewayAuth{}, fmt.Sprintf("Cannot tell whether Red Hat Connectivity Link is set up, which authenticates the model's calls; nothing was changed: %v.%s", err, kube.TemplateHint(err)), kube.ErrorCodeFromK8sErr(err)
		}
		return a, a.why, ""
	}
	if gw != nil && !found {
		def, err := readKServeGateway(c)
		switch {
		case err != nil:
			return ExposurePlan{}, fmt.Sprintf("KServe's default gateway cannot be read (%v), so the model may not route through the inference gateway this request sets up. Set the inference gateway up on its own, then choose it by name for the model. Nothing was changed.", err), kube.ErrorCodeFromK8sErr(err)
		case !def.Known:
			return ExposurePlan{}, "KServe's configuration names no default gateway, so the model would not route through the inference gateway this request sets up. Set the inference gateway up on its own, then choose it by name for the model. Nothing was changed.", "prerequisites"
		case !def.isInferenceGateway():
			return ExposurePlan{}, fmt.Sprintf("KServe's default gateway is %s, not the inference gateway this request sets up, so the model would not route through it. Set the inference gateway up on its own, then choose 'Through gateway %s' for the model. Nothing was changed.", def, gatewayKey(inferenceGatewayNamespace, inferenceGatewayName)), "prerequisites"
		}
		if gw.foreign && gw.gateway.Admits(req.Project, labels) == "no" {
			return ExposurePlan{}, foreignGatewayRefusal(req.Project), "prerequisites"
		}
		a, why, code := auth()
		if code != "" {
			return ExposurePlan{}, why, code
		}
		if !a.ready {
			return ExposurePlan{}, authNeededRefusal(gatewayKey(inferenceGatewayNamespace, inferenceGatewayName), why), "prerequisites"
		}
		return ExposurePlan{Exposure: ExposureDefault, gwNS: inferenceGatewayNamespace, gwName: inferenceGatewayName, toolGateway: !gw.foreign}, "", ""
	}
	want := exposureKey(req.Exposure, req.GatewayRef)
	if found {
		def, _ := readKServeGateway(c)
		cur, curGW := modelExposureOf(existing, def)
		curKey := cur
		if cur == ExposureGateway {
			curKey = exposureKey(cur, curGW)
		}
		if req.Exposure != "" && want != curKey {
			return ExposurePlan{}, fmt.Sprintf("%s in %s is already set up to be reached %s. To reach it another way, delete it and set it up again with that choice. Nothing was changed.", entry.Name, req.Project, exposureWords(exposurePlanOf(cur, curGW))), "validation"
		}
		switch cur {
		case ExposureMaaS, ExposureGateway:
			// Routed as it is: its gateway is not checked again.
			p := exposurePlanOf(cur, curGW)
			p.toolGateway = curGW == gatewayKey(inferenceGatewayNamespace, inferenceGatewayName)
			return p, "", ""
		case ExposureInternal:
			a, _, code := auth()
			on := a.installed
			if code != "" {
				on = existing.Metadata.Annotations[EnableAuthAnnot] != "false"
			}
			return ExposurePlan{Exposure: ExposureInternal, authOff: !on}, "", ""
		}
		want = ExposureDefault
	}
	r := readExposureInputs(c, req.Project, labels, entry, want == ExposureMaaS || want == "")
	out, plans := r.Options()
	if want == "" {
		want = out.Default
		if want == "" {
			why := strings.TrimSpace(out.Options[0].Reason + " " + out.RecommendGatewayReason)
			if why == "" {
				why = "No gateway can carry a model from " + req.Project + " now."
			}
			return ExposurePlan{}, why + " Or choose 'Only inside the cluster'. Nothing was changed.", "prerequisites"
		}
		m.step("check", "running", "How it is reached: "+out.DefaultReason)
	}
	var opt *types.ModelExposureOption
	for i := range out.Options {
		if out.Options[i].Key == want {
			opt = &out.Options[i]
		}
	}
	if opt == nil {
		why := fmt.Sprintf("Gateway %s does not exist.", req.GatewayRef)
		if r.gwsErr != nil {
			why = fmt.Sprintf("The gateways cannot be read: %v.", r.gwsErr)
		} else if ns, name, _ := strings.Cut(req.GatewayRef, "/"); ns != "" {
			if g, ok := findGateway(r.gws, ns, name); ok {
				switch {
				case gatewayExclusion(g) != "":
					why = fmt.Sprintf("Gateway %s is %s, so this tool does not route models through it.", req.GatewayRef, gatewayExclusion(g))
				case gatewayProblem(g) != "":
					why = fmt.Sprintf("Gateway %s cannot carry a model now: %s.", req.GatewayRef, gatewayProblem(g))
				case ns == r.def.Namespace && name == r.def.Name:
					why = fmt.Sprintf("Gateway %s is KServe's default: choose 'Through the cluster's default inference gateway'.", req.GatewayRef)
				}
			}
		}
		return ExposurePlan{}, why + " Nothing was changed.", "prerequisites"
	}
	if !opt.Available {
		return ExposurePlan{}, opt.Reason + " Nothing was changed.", "prerequisites"
	}
	plan := plans[want]
	if plan.needsAuth {
		why := r.auth.why
		if r.authErr != nil {
			why = r.authErr.Error() + "."
		}
		return ExposurePlan{}, authNeededRefusal(gatewayKey(plan.gwNS, plan.gwName), why), "prerequisites"
	}
	if opt.Warning != "" {
		m.step("check", "running", opt.Warning)
	}
	return plan, "", ""
}

// exposurePlanOf is the plan of an exposure as read from a model.
func exposurePlanOf(exposure, gateway string) ExposurePlan {
	ns, name, _ := strings.Cut(gateway, "/")
	return ExposurePlan{Exposure: exposure, gwNS: ns, gwName: name}
}

// exposureWords says how a model is reached, as part of a sentence
// ("through gateway openshift-ingress/openshift-ai-inference, KServe's
// default").
func exposureWords(e ExposurePlan) string {
	switch e.Exposure {
	case ExposureMaaS:
		return "through MaaS only (gateway " + gatewayKey(inferenceGatewayNamespace, MaaSGatewayName) + ")"
	case ExposureGateway:
		return "through gateway " + gatewayKey(e.gwNS, e.gwName)
	case ExposureInternal:
		if e.authOff {
			return "only inside the cluster (no route; token authentication off, as Connectivity Link is not installed)"
		}
		return "only inside the cluster (no route)"
	}
	if e.gwName == "" {
		return "through KServe's default gateway"
	}
	return "through gateway " + gatewayKey(e.gwNS, e.gwName) + ", KServe's default"
}

// publishToMaaS publishes a model just set up to be reached through MaaS
// only, with the MaaS tab's own publish (step "publish"): the MaaS gateway
// admits the project, then the model reference, subscription and access
// policy list it. starting: its server has not rolled out yet.
func (m *modelsRun) publishToMaaS(project, name string, starting bool) (*types.OperationResponse, error) {
	m.step("publish", "running", "Publishing the model to MaaS (its route is on the MaaS gateway alone)")
	pub := &Run{Client: m.c, Activity: "publish-maas", Target: fmt.Sprintf("model %s in %s", name, project), newModel: true, starting: starting}
	pub.Emit = m.innerSteps("publish")
	// No audience of its own: the subscription keeps who can use the
	// published models (everyone signed in, when it is the first). The limit
	// is the Publish dialog's default, the MaaS docs' premium example
	// (100,000 tokens a day); both change on the MaaS tab.
	res, err := pub.publish(project, name, nil, &types.MaaSLimit{Preset: "premium"})
	if err != nil {
		return nil, err
	}
	m.logs = append(m.logs, res.Logs...)
	if !res.Success {
		return m.fail("publish", fmt.Sprintf("The model was created, but publishing it to MaaS stopped: %s Set it up again on the Models tab to publish it, or delete the model.", res.Message), kube.FirstNonEmpty(res.ErrorCode, "partial_failure"), "publish failed")
	}
	m.step("publish", "success", res.Message)
	return nil, nil
}

// AddModelRouting adds how a model is reached to its state: the exposure
// and gateway, the authentication on that gateway (auth caches it by
// gateway), its in-cluster address, the name it serves, and the last
// "Can it be called?" check.
func AddModelRouting(c *kube.Client, s *types.ModelState, m LLMISvcObject, def KServeGateway, auth map[string]string) {
	s.Exposure, s.Gateway = modelExposureOf(m, def)
	if served := kube.FirstNonEmpty(m.Spec.Model.Name, m.Metadata.Name); SafeServedName(served) {
		s.ServedName = served
	} else {
		s.ServedNameWithheld = true
		s.Warning = strings.TrimSpace(s.Warning + " " + unsafeServedNameWarning)
	}
	s.InternalURL, _ = ModelInClusterAddress(c, m)
	DropStaleURL(s, m)
	switch s.Exposure {
	case ExposureMaaS:
		s.GatewayAuth = "maas"
	case ExposureDefault, ExposureGateway:
		if _, done := auth[s.Gateway]; !done {
			ns, name, _ := strings.Cut(s.Gateway, "/")
			auth[s.Gateway] = authPolicyStateOf(c, ns, name)
		}
		s.GatewayAuth = auth[s.Gateway]
	}
	s.CallCheck = lastCallCheck(c, m.Metadata.Namespace, m.Metadata.Name, m.Metadata.UID)
}

// modelExposureOf reads how an existing model is reached (ModelState
// Exposure and Gateway) from its spec.router and KServe's default gateway.
// ModelExposureKind is how model m is reached (ExposureInternal,
// ExposureDefault, ExposureGateway or ExposureMaaS), from its spec alone:
// no read, so a project user's status says it without the cluster's
// gateway settings (which gateway is the default needs them; the kind
// does not).
func ModelExposureKind(m LLMISvcObject) string {
	kind, _ := modelExposureOf(m, KServeGateway{})
	return kind
}

func modelExposureOf(m LLMISvcObject, def KServeGateway) (string, string) {
	r := m.Spec.Router
	if r == nil || r.Route == nil {
		return ExposureInternal, ""
	}
	if r.Gateway == nil || len(r.Gateway.Refs) == 0 {
		if !def.Known {
			return ExposureDefault, gatewayKey(inferenceGatewayNamespace, inferenceGatewayName)
		}
		return ExposureDefault, def.String()
	}
	ref := r.Gateway.Refs[0]
	ns := kube.FirstNonEmpty(ref.Namespace, m.Metadata.Namespace)
	for _, x := range r.Gateway.Refs {
		if isMaaSGatewayRef(x.Name, kube.FirstNonEmpty(x.Namespace, m.Metadata.Namespace)) {
			return ExposureMaaS, gatewayKey(inferenceGatewayNamespace, MaaSGatewayName)
		}
	}
	return ExposureGateway, gatewayKey(ns, ref.Name)
}

var ProjectNameRegex = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
