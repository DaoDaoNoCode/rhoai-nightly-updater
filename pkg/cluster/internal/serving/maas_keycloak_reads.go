package serving

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/authz"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The test sign-in's reads. Each refuses a client that does not act with
// the signed-in user's own token (authz.ErrNotUserClient), so the API
// server checks them against the admin's RBAC and the ServiceAccount is
// granted none of them (pkg/cluster rbac_coverage_test.go,
// rbacUserTokenReads). Only this tool's record is read with the
// ServiceAccount (c.Bookkeeping()).

func keycloakUserOnly(c *kube.Client) error {
	if !c.ActsAsUser() {
		return authz.ErrNotUserClient
	}
	return nil
}

// keycloakServedVersion is the newest version of k8s.keycloak.org (only
// the version, "v2beta1") the API server serves (the CRD's preferred one; RHBK 26.6 serves v2beta1 and
// v2alpha1, 26.4 v2alpha1 only), "" when the group is not served (the
// operator is not installed yet). Any other failure is an error.
func keycloakServedVersion(c *kube.Client) (string, error) {
	if err := keycloakUserOnly(c); err != nil {
		return "", err
	}
	body, found, err := c.GetOptional("/apis/" + keycloakGroup)
	if err != nil {
		return "", fmt.Errorf("read the API group %s: %w", keycloakGroup, err)
	}
	if !found {
		return "", nil
	}
	var doc rhoai.APIGroupDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", fmt.Errorf("parse the API group %s: %w", keycloakGroup, err)
	}
	if v := doc.OrderedVersions(); len(v) > 0 {
		return v[0], nil
	}
	return "", nil
}

func keycloakNamespacePath() string { return "/api/v1/namespaces/" + KeycloakNamespace }

// readKeycloakNamespace reads the tool's namespace.
func readKeycloakNamespace(c *kube.Client) (kube.ObjectMeta, bool, error) {
	if err := keycloakUserOnly(c); err != nil {
		return kube.ObjectMeta{}, false, err
	}
	var obj keycloakMetaOnly
	found, err := c.GetIntoOptional(keycloakNamespacePath(), &obj)
	return obj.Metadata, found, err
}

// keycloakMetaOnly is an object read for its metadata only.
type keycloakMetaOnly struct {
	Metadata kube.ObjectMeta `json:"metadata"`
}

// keycloakSubscription is Subscription rhbk-operator as read.
type keycloakSubscription struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Status   struct {
		InstalledCSV string           `json:"installedCSV"`
		CurrentCSV   string           `json:"currentCSV"`
		State        string           `json:"state"`
		Conditions   []kube.Condition `json:"conditions"`
	} `json:"status"`
}

func readKeycloakSubscription(c *kube.Client) (keycloakSubscription, bool, error) {
	if err := keycloakUserOnly(c); err != nil {
		return keycloakSubscription{}, false, err
	}
	var sub keycloakSubscription
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", KeycloakNamespace, keycloakSubName), &sub)
	return sub, found, err
}

// readKeycloakCSVPhase is the phase of the operator's installed CSV and
// its status message.
func readKeycloakCSVPhase(c *kube.Client, csv string) (string, string, error) {
	if err := keycloakUserOnly(c); err != nil {
		return "", "", err
	}
	var obj struct {
		Status struct {
			Phase   string `json:"phase"`
			Message string `json:"message"`
		} `json:"status"`
	}
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", KeycloakNamespace, csv), &obj)
	if err != nil || !found {
		return "", "", err
	}
	return obj.Status.Phase, obj.Status.Message, nil
}

// readKeycloakSecret reads one of the tool's Secrets in its namespace: the
// database login or the realm's secrets. Only with the user's token: the
// ServiceAccount never reads them.
func readKeycloakSecret(c *kube.Client, name string) (kube.ObjectMeta, map[string]string, bool, error) {
	if err := keycloakUserOnly(c); err != nil {
		return kube.ObjectMeta{}, nil, false, err
	}
	var path string
	switch name {
	case keycloakDBSecret:
		path = rhoai.NamespacedPath("v1", "secrets", KeycloakNamespace, keycloakDBSecret)
	case keycloakRealmSecret:
		path = rhoai.NamespacedPath("v1", "secrets", KeycloakNamespace, keycloakRealmSecret)
	default:
		return kube.ObjectMeta{}, nil, false, fmt.Errorf("not a Secret of the test sign-in: %s", name)
	}
	var obj struct {
		Metadata kube.ObjectMeta   `json:"metadata"`
		Data     map[string]string `json:"data"`
	}
	found, err := c.GetIntoOptional(path, &obj)
	if err != nil || !found {
		return kube.ObjectMeta{}, nil, found, err
	}
	data := map[string]string{}
	for k, v := range obj.Data {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return obj.Metadata, nil, true, fmt.Errorf("secret %s/%s key %s is not base64", KeycloakNamespace, name, k)
		}
		data[k] = string(b)
	}
	return obj.Metadata, data, true, nil
}

// readKeycloakTenantSecret reads the metadata of the client secret's copy
// in the tenant namespace (never its value).
func readKeycloakTenantSecret(c *kube.Client, ns string) (kube.ObjectMeta, bool, error) {
	if err := keycloakUserOnly(c); err != nil {
		return kube.ObjectMeta{}, false, err
	}
	var obj keycloakMetaOnly
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("v1", "secrets", ns, keycloakTenantSecret), &obj)
	return obj.Metadata, found, err
}

// keycloakDB is the database's StatefulSet as read.
type keycloakDB struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Status   struct {
		ReadyReplicas int `json:"readyReplicas"`
	} `json:"status"`
}

func readKeycloakDB(c *kube.Client) (keycloakDB, bool, error) {
	if err := keycloakUserOnly(c); err != nil {
		return keycloakDB{}, false, err
	}
	var db keycloakDB
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("apps/v1", "statefulsets", KeycloakNamespace, keycloakDBName), &db)
	return db, found, err
}

func readKeycloakDBService(c *kube.Client) (kube.ObjectMeta, bool, error) {
	if err := keycloakUserOnly(c); err != nil {
		return kube.ObjectMeta{}, false, err
	}
	var obj keycloakMetaOnly
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("v1", "services", KeycloakNamespace, keycloakDBName), &obj)
	return obj.Metadata, found, err
}

// keycloakCR is the Keycloak CR or the realm import as read: the operator
// reports Ready (the server) or Done (the import), and HasErrors.
type keycloakCR struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Spec     struct {
		Hostname struct {
			Hostname string `json:"hostname"`
		} `json:"hostname"`
	} `json:"spec"`
	Status struct {
		Conditions []kube.Condition `json:"conditions"`
	} `json:"status"`
}

func (k keycloakCR) condition(typ string) (string, string) {
	if cond, ok := kube.FindCondition(k.Status.Conditions, typ); ok {
		return cond.Status, kube.FirstNonEmpty(cond.Message, cond.Reason)
	}
	return "", ""
}

// errorText is the operator's HasErrors message, "" without errors.
func (k keycloakCR) errorText() string {
	if s, msg := k.condition("HasErrors"); s == "True" {
		return kube.FirstNonEmpty(msg, "the operator reports errors")
	}
	return ""
}

// readKeycloakCR reads the Keycloak CR at version api of k8s.keycloak.org.
func readKeycloakCR(c *kube.Client, api string) (keycloakCR, bool, error) {
	if err := keycloakUserOnly(c); err != nil {
		return keycloakCR{}, false, err
	}
	var k keycloakCR
	found, err := c.GetIntoOptional(rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloaks", KeycloakNamespace, keycloakCRName), &k)
	return k, found, err
}

func readKeycloakRealmImport(c *kube.Client, api string) (keycloakCR, bool, error) {
	if err := keycloakUserOnly(c); err != nil {
		return keycloakCR{}, false, err
	}
	var k keycloakCR
	found, err := c.GetIntoOptional(rhoai.NamespacedPath(keycloakGroup+"/"+api, "keycloakrealmimports", KeycloakNamespace, keycloakImportCR), &k)
	return k, found, err
}

// keycloakTenant is AITenant ai-tenants/models-as-a-service as read.
type keycloakTenant struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Spec     struct {
		OIDC map[string]any `json:"oidc"`
	} `json:"spec"`
	Status struct {
		TenantNamespace string           `json:"tenantNamespace"`
		Conditions      []kube.Condition `json:"conditions"`
	} `json:"status"`
}

func (t keycloakTenant) issuer() string {
	s, _ := t.Spec.OIDC["issuerUrl"].(string)
	return s
}

func (t keycloakTenant) mark() string { return t.Metadata.Annotations[KeycloakIssuerAnnotation] }

// ready: the tenant's Ready condition, and its message.
func (t keycloakTenant) ready() (bool, string) {
	cond, ok := kube.FindCondition(t.Status.Conditions, "Ready")
	if !ok {
		return false, "MaaS has not reported the tenant Ready yet"
	}
	return cond.Status == "True", kube.FirstNonEmpty(cond.Message, cond.Reason)
}

// oidcOwner classifies the tenant's spec.oidc for issuer (this tool's,
// "" when unknown): "none" (unset), "ours" (set, with this tool's mark,
// naming the marked issuer, which is issuer when known), "drifted" (marked,
// but naming another issuer) or "foreign" (set without the mark).
func (t keycloakTenant) oidcOwner(issuer string) string {
	switch {
	case len(t.Spec.OIDC) == 0:
		return "none"
	case t.mark() == "":
		return "foreign"
	case t.issuer() != t.mark() || (issuer != "" && t.issuer() != issuer):
		return "drifted"
	}
	return "ours"
}

func readKeycloakTenant(c *kube.Client) (keycloakTenant, bool, error) {
	if err := keycloakUserOnly(c); err != nil {
		return keycloakTenant{}, false, err
	}
	var t keycloakTenant
	found, err := c.GetIntoOptional(rhoai.NamespacedPath(MaaSAPI(c), "aitenants", maasAITenantNamespace, keycloakAITenant), &t)
	return t, found, err
}

// readLegacyTenantOIDC says whether the legacy Tenant
// models-as-a-service/default-tenant has spec.externalOIDC (MaaS migrates
// it to the AITenant, external-oidc.md "legacy unmanaged tenants"). This
// tool never writes it, so one that is set is someone else's. A Tenant
// API that is not served reads as not set.
func readLegacyTenantOIDC(c *kube.Client) (bool, error) {
	if err := keycloakUserOnly(c); err != nil {
		return false, err
	}
	var t struct {
		Spec struct {
			ExternalOIDC map[string]any `json:"externalOIDC"`
		} `json:"spec"`
	}
	found, err := c.GetIntoOptional(rhoai.NamespacedPath(MaaSAPI(c), "tenants", MaaSTenantNamespace, "default-tenant"), &t)
	if err != nil {
		return false, err
	}
	return found && len(t.Spec.ExternalOIDC) > 0, nil
}

// keycloakGatewayNames says whether maas-controller's AuthPolicy on the
// MaaS gateway names issuer (readKeycloakGatewayAuth).
func keycloakGatewayNames(c *kube.Client, issuer string) (hasIssuer bool, err error) {
	st, err := readKeycloakGatewayAuth(c, []string{issuer})
	return st.names, err
}

// keycloakGatewayAuth is maas-controller's AuthPolicy on the MaaS gateway
// as read for some issuers.
type keycloakGatewayAuth struct {
	// names: one of its authentication methods is a JWT method for one of
	// the issuers.
	names bool
	// enforced: at least one such policy was found, and each reports
	// Enforced True for its current generation. Kuadrant writes
	// status.observedGeneration with the conditions it computed for that
	// generation, and Enforced True only once the Authorino AuthConfigs
	// built from it are Ready, an AuthConfig it just changed counting as not
	// Ready (kuadrant-operator v1.5.4
	// internal/controller/auth_policy_status_updater.go L95-120, L296-367,
	// L388-406).
	enforced bool
}

// readKeycloakGatewayAuth reads maas-controller's AuthPolicy on the
// MaaS gateway (found by its target and maas-controller's label, as
// MaaSGatewayAuth does): whether one of its authentication methods is a
// JWT method for one of issuers (maas-controller's oidc-identities,
// maasauthpolicy_controller.go: jwt.issuerUrl), in spec.rules,
// spec.defaults.rules or spec.overrides.rules, and whether Kuadrant reports
// it enforced at its generation.
func readKeycloakGatewayAuth(c *kube.Client, issuers []string) (keycloakGatewayAuth, error) {
	var out keycloakGatewayAuth
	if err := keycloakUserOnly(c); err != nil {
		return out, err
	}
	version := rhoai.ServedVersions(c, KuadrantGroup, []string{"v1"}).Versions[0]
	type rules struct {
		Authentication map[string]struct {
			JWT *struct {
				IssuerURL string `json:"issuerUrl"`
			} `json:"jwt"`
		} `json:"authentication"`
	}
	var list struct {
		Items []struct {
			Metadata kube.ObjectMeta `json:"metadata"`
			Spec     struct {
				TargetRef struct {
					Kind string `json:"kind"`
					Name string `json:"name"`
				} `json:"targetRef"`
				Rules    *rules `json:"rules"`
				Defaults *struct {
					Rules *rules `json:"rules"`
				} `json:"defaults"`
				Overrides *struct {
					Rules *rules `json:"rules"`
				} `json:"overrides"`
			} `json:"spec"`
			Status struct {
				ObservedGeneration int64            `json:"observedGeneration"`
				Conditions         []kube.Condition `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := c.GetInto("/apis/"+KuadrantGroup+"/"+version+"/namespaces/"+inferenceGatewayNamespace+"/authpolicies", &list); err != nil {
		return out, fmt.Errorf("list the AuthPolicies in %s: %w", inferenceGatewayNamespace, err)
	}
	found, enforced := false, true
	for _, it := range list.Items {
		if it.Spec.TargetRef.Kind != "Gateway" || it.Spec.TargetRef.Name != MaaSGatewayName || it.Metadata.Labels[kube.ManagedByLabelKey] != maasControllerLabel {
			continue
		}
		found = true
		cond, ok := kube.FindCondition(it.Status.Conditions, "Enforced")
		enforced = enforced && ok && cond.Status == "True" && it.Status.ObservedGeneration == it.Metadata.Generation
		all := []*rules{it.Spec.Rules}
		if it.Spec.Defaults != nil {
			all = append(all, it.Spec.Defaults.Rules)
		}
		if it.Spec.Overrides != nil {
			all = append(all, it.Spec.Overrides.Rules)
		}
		for _, r := range all {
			if r == nil {
				continue
			}
			for _, m := range r.Authentication {
				if m.JWT != nil && slices.Contains(issuers, m.JWT.IssuerURL) {
					out.names = true
				}
			}
		}
	}
	out.enforced = found && enforced
	return out, nil
}

// keycloakNoAccessPolicy says why MaaS's gateway does not change with the
// tenant's spec.oidc while MaaS has no access policy: maas-controller
// writes the gateway's AuthPolicy, oidc-identities included, when it
// reconciles a MaaSAuthPolicy (models-as-a-service rhoai-3.7-ea.1
// maasauthpolicy_controller.go Reconcile L557, reconcileGatewayAuthPolicyWithHeaders
// L1730-1750); with none, only an IPP ExternalModel change syncs it
// (L2685-2697, L2704-2727). Seen live on RHOAI 3.7.0-ea.1 (2026-11-30):
// spec.oidc set, the AuthPolicy stayed at generation 1 without the realm
// until a model was published through MaaS.
const keycloakNoAccessPolicy = "MaaS adds a sign-in to its gateway only once it has an access policy: publish a model through MaaS first (Models as a Service tab), then Set up again."

// readKeycloakAccessPolicies counts MaaS's access policies (MaaSAuthPolicy
// in the tenant namespace), with the admin's own token.
func readKeycloakAccessPolicies(c *kube.Client) (int, error) {
	if err := keycloakUserOnly(c); err != nil {
		return 0, err
	}
	var items []struct {
		Metadata kube.ObjectMeta `json:"metadata"`
	}
	if err := c.ListInto(rhoai.NamespacedPath(MaaSAPI(c), "maasauthpolicies", MaaSTenantNamespace, ""), &items); err != nil {
		return 0, fmt.Errorf("list the MaaSAuthPolicies in %s: %w", MaaSTenantNamespace, err)
	}
	return len(items), nil
}

// keycloakNoAccessPolicyNow: MaaS has no access policy, which Set up
// refuses on (keycloakNoAccessPolicy). Counted as Set up counts them
// (everyone's); a read that fails is not a reason here: Set up reads them
// again and says what it could not read.
func keycloakNoAccessPolicyNow(c *kube.Client) bool {
	n, err := readKeycloakAccessPolicies(c)
	if err != nil {
		slog.Debug("cannot count MaaS's access policies for the test sign-in", "error", err)
		return false
	}
	return n == 0
}

// keycloakGatewayHost is the MaaS gateway's host name (its listener's), the
// client's redirect host and where the models call goes.
func keycloakGatewayHost(c *kube.Client) (string, error) {
	gw, err := readMaaSGateway(c)
	if err != nil {
		return "", err
	}
	if !gw.found {
		return "", nil
	}
	for _, l := range gw.gw.Spec.Listeners {
		if l.Hostname != "" && !strings.HasPrefix(l.Hostname, "*") {
			return l.Hostname, nil
		}
	}
	return "", nil
}

// --- status ----------------------------------------------------------------------

// KeycloakCleanupCommands removes by hand what Clean up keeps: the
// namespace (OLM then removes the operator, its Subscription and CSV). The
// CRDs and OLM's aggregated ClusterRoles stay, as OLM always leaves them.
func KeycloakCleanupCommands() string {
	return "# After Clean up: the namespace with the RHBK operator, its Subscription and CSV\n" +
		"oc delete namespace " + KeycloakNamespace + "\n" +
		"# The CRDs stay (OLM never deletes them). Only when no other Keycloak uses them:\n" +
		"# oc delete crd keycloaks." + keycloakGroup + " keycloakrealmimports." + keycloakGroup
}

// GetKeycloakStatus reads the test sign-in, every part with c, the signed-in
// admin's own client (a client that is not is refused).
func GetKeycloakStatus(c *kube.Client) (*types.KeycloakStatus, error) {
	if err := keycloakUserOnly(c); err != nil {
		return nil, err
	}
	rec, err := ReadKeycloakRecord(c)
	if err != nil {
		return nil, err
	}
	st := &types.KeycloakStatus{
		Namespace: KeycloakNamespace, ClientID: KeycloakClientID, Users: KeycloakUsers(),
		Recorded: !rec.Empty(), Issuer: rec.Issuer, Warning: rec.TrustWarning,
		SetupPlan: []string{}, CleanupPlan: []string{}, CleanupCommands: KeycloakCleanupCommands(),
		CleanupKept: []string{
			"Namespace " + KeycloakNamespace + " with the RHBK operator (Subscription " + keycloakSubName + "), like this tool's other prerequisite operators",
			"The CRDs " + "keycloaks." + keycloakGroup + " and keycloakrealmimports." + keycloakGroup + " and OLM's ClusterRoles for them, which OLM always leaves",
		},
	}
	var problems []string
	problem := func(what string, err error) {
		problems = append(problems, what+": "+err.Error())
	}

	// The tenant.
	ten, tenFound, tenErr := readKeycloakTenant(c)
	tenantPart := types.KeycloakPart{ID: "tenant", Title: "MaaS tenant sign-in (spec.oidc)"}
	switch {
	case tenErr != nil:
		problem("AITenant "+maasAITenantNamespace+"/"+keycloakAITenant, tenErr)
		st.TenantMessage = "Cannot read the MaaS tenant"
		tenantPart.State, tenantPart.Message = "unknown", "Cannot read AITenant "+maasAITenantNamespace+"/"+keycloakAITenant
	case !tenFound:
		st.TenantMessage = "MaaS has no tenant yet (AITenant " + maasAITenantNamespace + "/" + keycloakAITenant + "): set up MaaS first"
		tenantPart.State, tenantPart.Message = "missing", st.TenantMessage
	default:
		st.TenantReady, st.TenantMessage = ten.ready()
		st.TenantNamespace = ten.Status.TenantNamespace
		switch ten.oidcOwner(rec.Issuer) {
		case "none":
			tenantPart.State, tenantPart.Message = "missing", "The tenant has no external OIDC sign-in. Set up sets spec.oidc, which changes sign-in for the whole tenant: every MaaS user can then also sign in with this realm's users."
		case "ours":
			st.Connected = rec.Issuer != ""
			tenantPart.State, tenantPart.Message = "ready", "spec.oidc names this realm ("+ten.issuer()+"); OpenShift sign-in keeps working next to it."
		case "drifted":
			st.Drifted = "The tenant's spec.oidc carries this tool's mark but names issuer " + ten.issuer() + ", not " + kube.FirstNonEmpty(rec.Issuer, ten.mark()) + ": someone changed it. This tool leaves it as it is."
			tenantPart.State, tenantPart.Message = "problem", st.Drifted
		default:
			st.ForeignOIDC = "The tenant's spec.oidc was set by someone else (issuer " + ten.issuer() + "). This tool does not change another sign-in setup."
			tenantPart.State, tenantPart.Message = "problem", st.ForeignOIDC
		}
		if st.ForeignOIDC == "" && !st.Connected {
			legacy, err := readLegacyTenantOIDC(c)
			switch {
			case err != nil:
				problem("Tenant "+MaaSTenantNamespace+"/default-tenant", err)
			case legacy:
				st.ForeignOIDC = "The legacy Tenant " + MaaSTenantNamespace + "/default-tenant has spec.externalOIDC, which MaaS migrates to the AITenant. This tool does not change another sign-in setup."
				tenantPart.State, tenantPart.Message = "problem", st.ForeignOIDC
			}
		}
	}
	if host, err := keycloakGatewayHost(c); err != nil {
		problem("Gateway "+inferenceGatewayNamespace+"/"+MaaSGatewayName, err)
	} else {
		st.GatewayHost = host
	}

	// The operator.
	opPart := types.KeycloakPart{ID: "operator", Title: "Red Hat build of Keycloak operator (rhbk-operator)"}
	ns, nsFound, nsErr := readKeycloakNamespace(c)
	sub, subFound, subErr := keycloakSubscription{}, false, error(nil)
	if nsErr == nil && nsFound {
		sub, subFound, subErr = readKeycloakSubscription(c)
	}
	switch {
	case nsErr != nil:
		problem("Namespace "+KeycloakNamespace, nsErr)
		opPart.State, opPart.Message = "unknown", "Cannot read namespace "+KeycloakNamespace
	case nsFound && !ns.HasToolLabel():
		opPart.State, opPart.Message = "problem", "Namespace "+KeycloakNamespace+" exists and was not created by this tool. Set up does not use it."
		st.SetupBlockedReason = opPart.Message
	case nsFound && ns.Terminating():
		opPart.State, opPart.Message = "waiting", keycloakNamespaceTerminating
		st.SetupBlockedReason = keycloakNamespaceTerminating
	case subErr != nil:
		problem("Subscription "+KeycloakNamespace+"/"+keycloakSubName, subErr)
		opPart.State, opPart.Message = "unknown", "Cannot read Subscription "+keycloakSubName
	case !subFound:
		opPart.State, opPart.Message = "missing", "Set up installs it from "+keycloakSource+" (the catalog's default channel) in "+KeycloakNamespace+", for that namespace only"
		st.SetupPlan = append(st.SetupPlan, "Namespace "+KeycloakNamespace+", an OperatorGroup for it and Subscription "+keycloakSubName+" ("+keycloakSource+", default channel)")
	case sub.Status.InstalledCSV == "":
		opPart.State, opPart.Message = "waiting", "OLM is installing it ("+kube.FirstNonEmpty(sub.Status.State, "no state yet")+")"
	default:
		phase, _, err := readKeycloakCSVPhase(c, sub.Status.InstalledCSV)
		switch {
		case err != nil:
			problem("CSV "+sub.Status.InstalledCSV, err)
			opPart.State, opPart.Message = "unknown", "Cannot read CSV "+sub.Status.InstalledCSV
		case phase == "Succeeded":
			opPart.State, opPart.Message = "ready", sub.Status.InstalledCSV+" in "+KeycloakNamespace
		default:
			opPart.State, opPart.Message = "waiting", sub.Status.InstalledCSV+": "+kube.FirstNonEmpty(phase, "being created")
		}
	}

	// The database, Keycloak and the realm (only once the namespace is the tool's).
	dbPart := types.KeycloakPart{ID: "database", Title: "PostgreSQL for Keycloak (StatefulSet " + keycloakDBName + ", " + keycloakDBStorage + ")"}
	kcPart := types.KeycloakPart{ID: "keycloak", Title: "Keycloak server (Keycloak " + keycloakCRName + ")"}
	realmPart := types.KeycloakPart{ID: "realm", Title: "Realm " + keycloakRealm + " with client " + KeycloakClientID + " and three test users"}
	dbPart.State, kcPart.State, realmPart.State = "missing", "missing", "missing"
	if nsFound && ns.HasToolLabel() {
		db, found, err := readKeycloakDB(c)
		switch {
		case err != nil:
			problem("StatefulSet "+keycloakDBName, err)
			dbPart.State = "unknown"
		case !found:
		case db.Metadata.UID != rec.DBUID:
			dbPart.State, dbPart.Message = "problem", "StatefulSet "+keycloakDBName+" was not created by this tool's Set up"
		case db.Status.ReadyReplicas > 0:
			dbPart.State, dbPart.Message = "ready", "Running, with a "+keycloakDBStorage+" volume that Clean up deletes"
		default:
			dbPart.State, dbPart.Message = "waiting", "Starting"
		}
		api, err := keycloakServedVersion(c)
		if err != nil {
			problem("API group "+keycloakGroup, err)
		}
		if api != "" {
			kc, found, err := readKeycloakCR(c, api)
			switch {
			case err != nil:
				problem("Keycloak "+keycloakCRName, err)
				kcPart.State = "unknown"
			case !found:
			case kc.Metadata.UID != rec.KeycloakUID:
				kcPart.State, kcPart.Message = "problem", "Keycloak "+keycloakCRName+" was not created by this tool's Set up"
			case kc.errorText() != "":
				kcPart.State, kcPart.Message = "problem", kube.TruncateText(kc.errorText(), 300)
			default:
				if s, msg := kc.condition("Ready"); s == "True" {
					kcPart.State, kcPart.Message = "ready", "Serving https://"+kc.Spec.Hostname.Hostname
				} else {
					kcPart.State, kcPart.Message = "waiting", kube.FirstNonEmpty(msg, "Starting")
				}
			}
			imp, found, err := readKeycloakRealmImport(c, api)
			switch {
			case err != nil:
				problem("KeycloakRealmImport "+keycloakImportCR, err)
			case found && imp.errorText() != "":
				realmPart.State, realmPart.Message = "problem", kube.TruncateText(imp.errorText(), 300)
			case found:
				realmPart.State, realmPart.Message = "waiting", "Importing"
			}
		}
		if rec.RealmDone && realmPart.State == "missing" {
			realmPart.State, realmPart.Message = "ready", "Imported (issuer "+rec.Issuer+")"
		}
	}
	if dbPart.State == "missing" {
		dbPart.Message = "Set up runs PostgreSQL 16 (RHOAI's own image) with a " + keycloakDBStorage + " volume and a ClusterIP Service"
		st.SetupPlan = append(st.SetupPlan, "Secrets "+keycloakDBSecret+" and "+keycloakRealmSecret+" with generated passwords and the client secret", "StatefulSet and Service "+keycloakDBName+" (PostgreSQL 16, "+keycloakDBStorage+" volume)")
	}
	if kcPart.State == "missing" {
		kcPart.Message = "Set up creates it with no host name, so the operator names one under the cluster's apps domain (an edge Route on the router's certificate)"
		st.SetupPlan = append(st.SetupPlan, "Keycloak "+keycloakCRName+" (one instance)")
	}
	if realmPart.State == "missing" {
		realmPart.Message = "Set up imports it once, then deletes the import"
		st.SetupPlan = append(st.SetupPlan, "KeycloakRealmImport "+keycloakImportCR+": realm "+keycloakRealm+", client "+KeycloakClientID+" (redirect https://"+kube.FirstNonEmpty(st.GatewayHost, "<MaaS gateway host>")+"/oauth2/callback) and users "+strings.Join(keycloakUserNames(), ", ")+"; deleted once imported")
	}
	if tenantPart.State == "missing" && tenErr == nil && tenFound {
		st.SetupPlan = append(st.SetupPlan, "Secret "+keycloakTenantSecret+" in "+kube.FirstNonEmpty(st.TenantNamespace, "the tenant namespace")+" (a copy of the client secret), then AITenant "+maasAITenantNamespace+"/"+keycloakAITenant+": spec.oidc and annotation "+KeycloakIssuerAnnotation+" in one merge patch")
	}
	st.Parts = []types.KeycloakPart{opPart, dbPart, kcPart, realmPart, tenantPart}

	switch {
	case st.SetupBlockedReason != "":
	case keycloakLegacyRealm(rec):
		st.SetupBlockedReason = keycloakLegacyRealmReason
	case !st.TenantReady:
		st.SetupBlockedReason = "MaaS's tenant is not Ready: " + kube.FirstNonEmpty(st.TenantMessage, "not reported")
	case st.ForeignOIDC != "":
		st.SetupBlockedReason = st.ForeignOIDC
	case st.Drifted != "":
		st.SetupBlockedReason = st.Drifted
	case keycloakNoAccessPolicyNow(c):
		st.SetupBlockedReason = keycloakNoAccessPolicy
	case st.GatewayHost == "":
		st.SetupBlockedReason = "The MaaS gateway has no host name yet, which the client's redirect needs"
	}
	if st.Recorded {
		if st.Connected {
			st.CleanupPlan = append(st.CleanupPlan, "Revoke the MaaS API keys of the three test users, each with its own Keycloak token (never your OpenShift token)",
				"AITenant "+maasAITenantNamespace+"/"+keycloakAITenant+": spec.oidc and this tool's mark removed (one merge patch, only while they are this tool's), then wait until the gateway's AuthPolicy drops the realm and the gateway refuses a test user's token",
				"A key a test user makes between the revocation and the gateway refusing the realm cannot be ruled out: Clean up ends with the commands that list the test users' keys without crossing the MaaS gateway, and you confirm once you checked them")
		}
		if rec.TenantSecretUID != "" {
			st.CleanupPlan = append(st.CleanupPlan, "Secret "+keycloakTenantSecret+" in "+rec.TenantNamespace)
		}
		st.CleanupPlan = append(st.CleanupPlan, "Keycloak "+keycloakCRName+" (the operator deletes its pods, Service, Ingress and Route) and any realm import left, then StatefulSet "+keycloakDBName+" with its volume, Service "+keycloakDBName+" and Secrets "+keycloakDBSecret+" and "+keycloakRealmSecret+": each only with the UID this tool recorded")
	}
	// What Clean up still owes: a stale mark, the gateway's reconciliation,
	// and keys whose revocation is not verified.
	st.StaleMark = tenErr == nil && tenFound && len(ten.Spec.OIDC) == 0 && ten.mark() != ""
	var gatewayNamesIssuer, gatewayRead bool
	var gatewayErr error
	if !st.Connected {
		for _, i := range []string{rec.AuthIssuerPending, rec.Issuer} {
			if i == "" {
				continue
			}
			has, err := keycloakGatewayNames(c, i)
			if err != nil {
				problem("the MaaS gateway's AuthPolicy", err)
				gatewayErr = err
				break
			}
			gatewayRead = true
			st.GatewayNamesRealm = st.GatewayNamesRealm || has
			if i == rec.Issuer {
				gatewayNamesIssuer = has
			}
		}
	}
	// A connected tenant is ready once the gateway takes the realm, not
	// when its spec names it: the AuthPolicy maas-controller writes from it
	// names the issuer, and Kuadrant enforces that generation.
	if st.Connected && tenantPart.State == "ready" {
		ga, err := readKeycloakGatewayAuth(c, []string{rec.Issuer})
		switch {
		case err != nil:
			problem("the MaaS gateway's AuthPolicy", err)
			tenantPart.State, tenantPart.Message = "unknown", "spec.oidc names this realm ("+ten.issuer()+"), but whether the MaaS gateway takes it cannot be read."
		case !ga.names:
			tenantPart.State, tenantPart.Message = "waiting", "spec.oidc names this realm ("+ten.issuer()+"), but the MaaS gateway's AuthPolicy does not take it yet: maas-controller has not reconciled it."
		case !ga.enforced:
			tenantPart.State, tenantPart.Message = "waiting", "spec.oidc names this realm ("+ten.issuer()+") and the MaaS gateway's AuthPolicy takes it, but Kuadrant does not report it enforced yet."
		default:
			tenantPart.Message = "spec.oidc names this realm (" + ten.issuer() + "), and the MaaS gateway's AuthPolicy takes it, enforced by Kuadrant; OpenShift sign-in keeps working next to it."
		}
		st.Parts[len(st.Parts)-1] = tenantPart
	}
	if st.GatewayNamesRealm {
		tenantPart.State = "waiting"
		tenantPart.Message = "The tenant no longer names the realm, but the MaaS gateway's AuthPolicy still does: maas-controller has not reconciled it yet. Clean up waits for it before it deletes Keycloak."
		st.Parts[len(st.Parts)-1] = tenantPart
	}
	if len(rec.KeysUnverified) > 0 {
		st.KeysUnverified = rec.KeysUnverified
		users := strings.Join(rec.KeysUnverified, ", ")
		// The commands are given only once a Clean up saw the gateway stop
		// accepting the realm (DropVerified) and this read of its AuthPolicy
		// succeeded: a listing before proves nothing.
		readNow := gatewayErr == nil && gatewayRead
		dropped := !st.Connected && rec.AuthIssuerPending == "" && !st.GatewayNamesRealm && readNow && rec.Issuer != "" && rec.DropVerified == rec.Issuer
		line := "Try again to revoke the MaaS API keys of " + users + " (each with its own token); the MaaS gateway still accepts the realm"
		switch {
		case !st.Connected && rec.Issuer == "":
			line = "This tool cannot check yet whether MaaS dropped the realm: no issuer of the realm is recorded. Run Clean up again; the commands that list the keys of " + users + " are shown once it can check"
		case !st.Connected && gatewayErr != nil:
			line = "This tool cannot check whether MaaS dropped the realm now; try again. The commands that list the keys of " + users + " are shown once it can"
		case dropped:
			cmds, noCmds := keycloakKeyCommands(c, rec.KeysUnverified)
			st.KeysCommands = cmds
			line = "List the MaaS API keys of " + users + " with the commands and revoke only keys you can attribute to the test user (made after the realm was connected) (MaaS no longer accepts the realm's tokens, so Clean up cannot check them), then forget them"
			if noCmds != "" {
				line = "The commands that list the MaaS API keys of " + users + " cannot be shown: " + noCmds
			}
		case !st.Connected:
			line = "Run Clean up again: it waits until the MaaS gateway no longer accepts the realm, then gives the commands that list the keys of " + users
		}
		if st.KeysCaution = keycloakLegacyCaution(rec.KeysUnverified); st.KeysCaution != "" {
			line += ". " + st.KeysCaution
		}
		st.CleanupPlan = append([]string{line}, st.CleanupPlan...)
	}
	if st.StaleMark && !st.Recorded {
		st.CleanupPlan = append(st.CleanupPlan, "AITenant "+maasAITenantNamespace+"/"+keycloakAITenant+": this tool's mark "+KeycloakIssuerAnnotation+", left without spec.oidc, removed")
	}
	// What Set up waits for (keycloakSetupWait, which Set up checks again):
	// none is offered meanwhile, so the page never offers to finish setting
	// up what the admin is removing.
	if why := keycloakSetupWait(rec, st.Connected, gatewayNamesIssuer, gatewayErr); why != "" {
		st.SetupPlan = []string{}
		st.SetupBlockedReason = why
		st.SetupWaits = true
	}
	st.ReadProblem = strings.Join(problems, "; ")
	st.Pending = KeycloakPendingNote(c)
	return st, nil
}

// keycloakSetupWait says why Set up waits ("" when it need not): a Clean up
// that has not ended (the gateway still to drop the realm, or keys not
// verified as revoked), or the MaaS gateway still accepting
// this tool's realm while the tenant no longer names it. gatewayNames and
// gatewayErr are the AuthPolicy read for rec.Issuer, used only while the
// tenant is not connected to it. A read error waits too (fail closed): Set
// up cannot tell that it would not undo a Clean up.
func keycloakSetupWait(rec KeycloakRecord, connected, gatewayNames bool, gatewayErr error) string {
	switch {
	case rec.AuthIssuerPending != "":
		return "Clean up is not finished: it waits for the MaaS gateway to stop accepting the realm. Run Clean up again to finish it before you set up the test sign-in again."
	case len(rec.KeysUnverified) > 0:
		return "Clean up is not finished: the MaaS API keys of " + strings.Join(rec.KeysUnverified, ", ") + " are not verified as revoked. Finish it before you set up the test sign-in again."
	case connected || rec.Issuer == "":
		return ""
	case gatewayErr != nil:
		return "Cannot tell whether the MaaS gateway still accepts the realm (" + kube.FactReadProblem(gatewayErr) + "), so Set up waits."
	case gatewayNames:
		return "The tenant no longer names the realm, but the MaaS gateway still accepts it: someone removed spec.oidc outside this tool. Set up waits until maas-controller updates the gateway."
	}
	return ""
}

func keycloakUserNames() []string {
	var out []string
	for _, u := range keycloakUsers {
		out = append(out, u.Username)
	}
	return out
}
