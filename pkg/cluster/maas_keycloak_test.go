package cluster

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/authz"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

const (
	kcNS        = "/api/v1/namespaces/" + serving.KeycloakNamespace
	kcSub       = "/apis/operators.coreos.com/v1alpha1/namespaces/" + serving.KeycloakNamespace + "/subscriptions/rhbk-operator"
	kcCSV       = "/apis/operators.coreos.com/v1alpha1/namespaces/" + serving.KeycloakNamespace + "/clusterserviceversions/rhbk-operator.v26.6.9-opr.2"
	kcAPI       = "/apis/k8s.keycloak.org/v2beta1/namespaces/" + serving.KeycloakNamespace
	kcCR        = kcAPI + "/keycloaks/keycloak"
	kcImport    = kcAPI + "/keycloakrealmimports/rnu-maas-test"
	kcSecrets   = "/api/v1/namespaces/" + serving.KeycloakNamespace + "/secrets"
	kcDB        = "/apis/apps/v1/namespaces/" + serving.KeycloakNamespace + "/statefulsets/keycloak-db"
	kcDBSvc     = "/api/v1/namespaces/" + serving.KeycloakNamespace + "/services/keycloak-db"
	kcTenant    = "/apis/maas.opendatahub.io/v1alpha1/namespaces/ai-tenants/aitenants/models-as-a-service"
	kcLegacy    = "/apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/tenants/default-tenant"
	kcTenantSec = "/api/v1/namespaces/models-as-a-service/secrets/rhoai-nightly-updater-keycloak-client"
	kcAuth      = "/apis/kuadrant.io/v1/namespaces/openshift-ingress/authpolicies/maas-gateway-auth"
	kcGateway   = "/apis/gateway.networking.k8s.io/v1/namespaces/openshift-ingress/gateways/maas-default-gateway"
	kcRoute     = "/apis/route.openshift.io/v1/namespaces/" + serving.KeycloakNamespace + "/routes/keycloak-ingress-x7k2p"
	kcAccess    = "/apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/maasauthpolicies/rhoai-nightly-updater-access"
)

// kcIdP fakes Keycloak's token endpoint and the MaaS gateway on one https
// host: tokens for the realm's users (checked against the realm Secret's
// passwords), the model list, and each user's own API keys.
type kcIdP struct {
	t      *testing.T
	f      *resourceFake
	host   string
	mu     sync.Mutex
	keys   map[string][]string // user -> active key IDs
	bearer []string            // every Authorization header the gateway saw
	events []string            // "revoke <user> <id>" and "token <user>"
	tokens []string            // every token issued
	// searchStatus, when set, answers the key search with it.
	searchStatus int
	// realmReady: the realm was imported (its discovery document answers).
	realmReady bool
	// foreignKey adds another user's key to every key list.
	foreignKey bool
	// refuseGrant answers every password grant 401 with a description that
	// quotes the password sent; refuseCode is its error field ("" the
	// standard invalid_grant).
	refuseGrant bool
	refuseCode  string
	// configStatus, when set, answers the strict-auth route with it (the
	// gateway did not authenticate the token) while the search still
	// answers an empty list, as maas-api's optional-auth search does.
	configStatus int
	// timeline is every gateway and Keycloak request and the cluster
	// writes that matter, in the order they happened.
	timeline []string
	// keepsAccepting: the gateway accepts the realm's tokens whatever the
	// tenant says (Authorino has not applied the removal).
	keepsAccepting bool
	// detachedConfig answers the config route once the tenant no longer
	// names the realm, one status per call (the last one repeats).
	detachedConfig []int
}

func (idp *kcIdP) note(s string) {
	idp.mu.Lock()
	idp.timeline = append(idp.timeline, s)
	idp.mu.Unlock()
}

// acceptsRealm: the tenant's spec.oidc names the realm, as the gateway's
// AuthPolicy then accepts its tokens (it stops once Clean up removed it).
func (idp *kcIdP) acceptsRealm() bool {
	if idp.keepsAccepting {
		return true
	}
	ten := idp.f.get(kcTenant)
	oidc, _ := ensureMap(ten, "spec")["oidc"].(map[string]any)
	return oidc["issuerUrl"] == "https://"+idp.host+"/realms/rnu-maas-test"
}

func newKCIdP(t *testing.T, f *resourceFake) *kcIdP {
	idp := &kcIdP{t: t, f: f, keys: map[string][]string{}}
	srv := newFakeServer(http.HandlerFunc(idp.serve))
	t.Cleanup(srv.Close)
	idp.host = strings.TrimPrefix(srv.URL, "https://")
	t.Cleanup(serving.SetKeycloakHTTPClientForTest(srv.Client()))
	return idp
}

func (idp *kcIdP) secret(key string) string {
	obj := idp.f.get(kcSecrets + "/keycloak-realm-secrets")
	if obj == nil {
		return ""
	}
	b, _ := base64.StdEncoding.DecodeString(fmt.Sprint(ensureMap(obj, "data")[key]))
	return string(b)
}

func jwtOf(claims map[string]any) string {
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	return enc(map[string]any{"alg": "RS256"}) + "." + enc(claims) + ".c2ln"
}

func (idp *kcIdP) userOf(bearer string) string {
	idp.mu.Lock()
	defer idp.mu.Unlock()
	for _, tok := range idp.tokens {
		if "Bearer "+tok == bearer {
			parts := strings.Split(tok, ".")
			raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
			var c map[string]any
			_ = json.Unmarshal(raw, &c)
			return fmt.Sprint(c["preferred_username"])
		}
	}
	return ""
}

func (idp *kcIdP) serve(w http.ResponseWriter, r *http.Request) {
	issuer := "https://" + idp.host + "/realms/rnu-maas-test"
	switch {
	case r.URL.Path == "/realms/rnu-maas-test/.well-known/openid-configuration":
		// As Keycloak: the realm's discovery document exists once the
		// realm is imported.
		idp.note("discovery")
		idp.mu.Lock()
		ready := idp.realmReady
		idp.mu.Unlock()
		if !ready {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"issuer": issuer})
	case r.URL.Path == "/realms/rnu-maas-test/protocol/openid-connect/token":
		_ = r.ParseForm()
		user := r.PostForm.Get("username")
		key := map[string]string{"rnu-kc:org-admin": "password-org-admin", "rnu-kc:org-member": "password-org-member", "rnu-kc:no-org": "password-no-org",
			// A realm an earlier build imported.
			"rnu-kc-org-admin": "password-org-admin", "rnu-kc-org-member": "password-org-member", "rnu-kc-no-org": "password-no-org"}[user]
		if idp.refuseGrant {
			w.WriteHeader(http.StatusUnauthorized)
			code := "invalid_grant"
			if idp.refuseCode != "" {
				code = idp.refuseCode + r.PostForm.Get("password")
			}
			writeJSON(w, map[string]any{"error": code, "error_description": "Invalid user credentials: " + r.PostForm.Get("password") + " / " + r.PostForm.Get("client_secret")})
			return
		}
		if r.PostForm.Get("grant_type") != "password" || r.PostForm.Get("client_id") != serving.KeycloakClientID || r.PostForm.Get("client_secret") != idp.secret("client-secret") || key == "" || r.PostForm.Get("password") != idp.secret(key) {
			w.WriteHeader(http.StatusUnauthorized)
			writeJSON(w, map[string]any{"error": "invalid_grant"})
			return
		}
		claims := map[string]any{"iss": issuer, "azp": serving.KeycloakClientID, "aud": []any{serving.KeycloakClientID, "account"}, "token_use": "access",
			"preferred_username": user, "email_verified": true, "groups": []any{"maas-users"}}
		if user != "rnu-kc:no-org" {
			claims["org_id"], claims["org_name"] = "7c1e5f0a-2b3d-4e6f-8a9b-0c1d2e3f4a5b", "rnu-test-org"
		}
		if user == "rnu-kc:org-admin" {
			claims["roles"] = []any{"admins"}
		}
		tok := jwtOf(claims)
		idp.note("token " + user)
		idp.mu.Lock()
		idp.tokens = append(idp.tokens, tok)
		idp.events = append(idp.events, "token "+user)
		idp.mu.Unlock()
		writeJSON(w, map[string]any{"access_token": tok, "token_type": "Bearer"})
	case strings.HasPrefix(r.URL.Path, "/maas-api/"):
		auth := r.Header.Get("Authorization")
		idp.mu.Lock()
		idp.bearer = append(idp.bearer, auth)
		idp.mu.Unlock()
		user := idp.userOf(auth)
		idp.mu.Lock()
		seq := idp.detachedConfig
		if r.URL.Path == "/maas-api/v1/api-keys/config" && len(seq) > 0 && user != "" && !idp.acceptsRealm() {
			status := seq[0]
			if len(seq) > 1 {
				idp.detachedConfig = seq[1:]
			}
			idp.mu.Unlock()
			idp.note(fmt.Sprintf("%d GET /maas-api/v1/api-keys/config", status))
			w.WriteHeader(status)
			return
		}
		idp.mu.Unlock()
		if user == "" || !idp.acceptsRealm() {
			idp.note("401 " + r.Method + " " + r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		idp.mu.Lock()
		defer idp.mu.Unlock()
		switch {
		case r.URL.Path == "/maas-api/v1/api-keys/config":
			if idp.configStatus != 0 {
				w.WriteHeader(idp.configStatus)
				return
			}
			writeJSON(w, map[string]any{"maxExpirationDays": 90})
		case r.URL.Path == "/maas-api/v1/models":
			writeJSON(w, map[string]any{"data": []any{map[string]any{"id": "qwen"}}})
		case r.URL.Path == "/maas-api/v1/api-keys/search" && r.Method == http.MethodPost:
			if idp.searchStatus != 0 {
				w.WriteHeader(idp.searchStatus)
				return
			}
			var req struct {
				Filters struct {
					Username string `json:"username"`
				} `json:"filters"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Filters.Username != user {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			data := []any{}
			if idp.foreignKey {
				data = append(data, map[string]any{"id": "theirs", "username": "kube:admin", "status": "active"})
			}
			for _, id := range idp.keys[user] {
				data = append(data, map[string]any{"id": id, "username": user, "status": "active"})
			}
			writeJSON(w, map[string]any{"object": "list", "data": data})
		case strings.HasPrefix(r.URL.Path, "/maas-api/v1/api-keys/") && r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/maas-api/v1/api-keys/")
			if !slices.Contains(idp.keys[user], id) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			idp.keys[user] = slices.DeleteFunc(idp.keys[user], func(k string) bool { return k == id })
			idp.events = append(idp.events, "revoke "+user+" "+id)
			idp.timeline = append(idp.timeline, "revoke "+user+" "+id)
			writeJSON(w, map[string]any{"id": id, "status": "revoked"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// kcCluster is a cluster with MaaS's tenant Ready and the operators the
// test sign-in's Set up waits for acting on what it creates: OLM installs
// the CSV, PostgreSQL becomes ready, Keycloak Ready (after a few reads, so
// a wait is observed), the realm import Done, and maas-controller puts the
// tenant's issuer on the gateway's AuthPolicy.
type kcCluster struct {
	f   *resourceFake
	sa  *Client
	u   *Client
	idp *kcIdP
	// reads counts the GETs of each object; seen records what the code
	// observed ready, in order.
	reads map[string]int
	seen  []string
	// route: OpenShift makes the Route of Keycloak's Ingress, admitted by
	// the default router, once Keycloak is Ready.
	route bool
	// authKeeps: the AuthPolicy keeps naming this issuer (maas-controller
	// does not reconcile).
	authKeeps string
	// authNotEnforced: Kuadrant does not report the AuthPolicy Enforced
	// (it reports Enforced True at its generation otherwise).
	authNotEnforced bool
	// authStale: Kuadrant's Enforced is for an older generation.
	authStale bool
	// authFrozen: maas-controller does not rewrite the AuthPolicy (it has
	// no access policy to reconcile): it stays as it is.
	authFrozen bool
	// subStatus, when set, is the Subscription's status at its n-th read.
	subStatus func(n int) map[string]any
}

func newKCCluster(t *testing.T) *kcCluster {
	t.Helper()
	f, sa := newResourceFake(t)
	t.Setenv("NAMESPACE", "rhoai-nightly-updater")
	k := &kcCluster{f: f, sa: sa, reads: map[string]int{}, route: true}
	k.idp = newKCIdP(t, f)
	k.u = userClientOf(sa, fakeUserToken)
	k.u.SetUsername("kube:admin")
	f.groups = map[string]string{"/apis/k8s.keycloak.org": `{"name":"k8s.keycloak.org","versions":[{"version":"v2beta1"},{"version":"v2alpha1"}],"preferredVersion":{"version":"v2beta1"}}`}
	f.putJSON(kcTenant, `{"metadata":{"name":"models-as-a-service","resourceVersion":"7"},"spec":{},"status":{"tenantNamespace":"models-as-a-service","conditions":[{"type":"Ready","status":"True"}]}}`)
	// An access policy (a model published through MaaS): maas-controller
	// writes spec.oidc into the gateway's AuthPolicy when it reconciles one.
	f.putJSON(kcAccess, `{"metadata":{"name":"rhoai-nightly-updater-access","namespace":"models-as-a-service"}}`)
	// maas-api's namespace for the manual key commands, as RHOAI 3.7 reports it.
	f.putJSON("/apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/maastenantconfigs/default-tenant", `{"status":{"infraNamespace":"redhat-ai-gateway-infra"}}`)
	f.putJSON(kcGateway, `{"spec":{"listeners":[{"name":"https","hostname":"`+k.idp.host+`"}]},"status":{"conditions":[{"type":"Programmed","status":"True"}]}}`)
	f.putJSON(kcAuth, `{"metadata":{"labels":{"app.kubernetes.io/managed-by":"maas-controller"}},"spec":{"targetRef":{"kind":"Gateway","name":"maas-default-gateway"},"defaults":{"rules":{"authentication":{"api-keys":{},"openshift-identities":{"kubernetesTokenReview":{}}}}}}}`)
	f.putJSON("/apis/packages.operators.coreos.com/v1/namespaces/openshift-marketplace/packagemanifests/rhbk-operator", `{"metadata":{"labels":{"catalog":"redhat-operators"}},
		"status":{"packageName":"rhbk-operator","catalogSource":"redhat-operators","catalogSourceNamespace":"openshift-marketplace","defaultChannel":"stable-v26.6",
		"channels":[{"name":"stable-v26.6","currentCSV":"rhbk-operator.v26.6.9-opr.2","currentCSVDesc":{"version":"26.6.9-opr.2","installModes":[{"type":"OwnNamespace","supported":true},{"type":"AllNamespaces","supported":false}]}}]}}`)
	f.putJSON(kcCSV, `{"status":{"phase":"Succeeded"}}`)
	f.listOnGet = map[string]bool{"authpolicies": true}
	f.beforeServe = func(method, path string) {
		if (method == http.MethodPatch && path == kcTenant) || (method == http.MethodDelete && (path == kcCR || path == kcImport)) {
			k.idp.note(method + " " + path)
		}
	}
	f.onGet = func(key fakeKey, obj map[string]any) {
		path := fakePath(key)
		k.reads[path]++
		status := ensureMap(obj, "status")
		switch path {
		case kcSub:
			if k.subStatus != nil {
				for key, v := range k.subStatus(k.reads[path]) {
					status[key] = v
				}
				break
			}
			status["installedCSV"], status["currentCSV"], status["state"] = "rhbk-operator.v26.6.9-opr.2", "rhbk-operator.v26.6.9-opr.2", "AtLatestKnown"
		case kcDB:
			if k.reads[path] >= 2 {
				status["readyReplicas"] = 1
				k.note("db ready")
			}
		case kcCR:
			if k.reads[path] >= 3 {
				ensureMap(ensureMap(obj, "spec"), "hostname")["hostname"] = k.idp.host
				status["conditions"] = []any{map[string]any{"type": "Ready", "status": "True"}}
				k.note("keycloak ready")
				if k.route {
					rk, _ := parseFakePath(kcRoute)
					if f.objects[rk] == nil {
						f.putLocked(kcRoute, map[string]any{
							"metadata": map[string]any{"ownerReferences": []any{map[string]any{"kind": "Ingress", "name": "keycloak-ingress", "uid": "ing-1"}}},
							"spec":     map[string]any{"host": k.idp.host},
							"status": map[string]any{"ingress": []any{map[string]any{"host": k.idp.host, "routerName": "default",
								"conditions": []any{map[string]any{"type": "Admitted", "status": "True"}}}}},
						})
					}
				}
			}
		case kcImport:
			if k.reads[path] >= 2 {
				status["conditions"] = []any{map[string]any{"type": "Done", "status": "True"}}
				k.note("realm done")
				k.idp.mu.Lock()
				k.idp.realmReady = true
				k.idp.mu.Unlock()
			}
		case kcAuth:
			if k.authFrozen {
				break
			}
			ten := f.objects[fakeKey{gv: "maas.opendatahub.io/v1alpha1", ns: "ai-tenants", plural: "aitenants", name: "models-as-a-service"}]
			oidc, _ := ensureMap(ten, "spec")["oidc"].(map[string]any)
			auth := ensureMap(ensureMap(ensureMap(ensureMap(obj, "spec"), "defaults"), "rules"), "authentication")
			if k.authKeeps != "" {
				auth["oidc-identities"] = map[string]any{"jwt": map[string]any{"issuerUrl": k.authKeeps}}
			} else if iss, _ := oidc["issuerUrl"].(string); iss != "" {
				auth["oidc-identities"] = map[string]any{"jwt": map[string]any{"issuerUrl": iss}}
				k.note("auth has issuer")
			} else {
				k.note("auth without issuer")
			}
			enforced := "True"
			if k.authNotEnforced {
				enforced = "False"
			}
			status["observedGeneration"] = ensureMap(obj, "metadata")["generation"]
			if k.authStale {
				ensureMap(obj, "metadata")["generation"] = 2
				status["observedGeneration"] = 1
			}
			status["conditions"] = []any{map[string]any{"type": "Enforced", "status": enforced}}
		}
	}
	return k
}

func (k *kcCluster) note(s string) {
	if len(k.seen) == 0 || k.seen[len(k.seen)-1] != s {
		k.seen = append(k.seen, s)
	}
}

func (k *kcCluster) run(t *testing.T, action string) (*types.OperationResponse, []UpdateStepEvent) {
	t.Helper()
	var events []UpdateStepEvent
	res, err := RunKeycloak(k.u, types.KeycloakRequest{Action: action}, func(e UpdateStepEvent) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	return res, events
}

// finish confirms the test users' keys revoked, as the admin does after
// listing them by hand, and expects the clean-up to end.
func (k *kcCluster) finish(t *testing.T) *types.OperationResponse {
	t.Helper()
	res, err := RunKeycloak(k.u, types.KeycloakRequest{Action: "teardown", ConfirmKeysRevoked: true}, func(UpdateStepEvent) {})
	if err != nil || !res.Success {
		t.Fatalf("confirmed teardown: %+v %v", res, err)
	}
	return res
}

func (k *kcCluster) setUp(t *testing.T) {
	t.Helper()
	if res, _ := k.run(t, "setup"); !res.Success {
		t.Fatalf("setup: %s\n%s", res.Message, strings.Join(res.Logs, "\n"))
	}
}

func (k *kcCluster) record(t *testing.T) serving.KeycloakRecord {
	t.Helper()
	rec, err := serving.ReadKeycloakRecord(k.u)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// Set up creates each piece only after it observed the one it needs ready
// (the CSV, PostgreSQL, Keycloak, the realm import), in the spike's order,
// deletes the realm import once Done, and connects the tenant last, with
// spec.oidc and the mark in one merge patch at the read resourceVersion.
func TestKeycloakSetupOrderAndWaitsByObservation(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	muts := k.f.mutations()
	want := []string{
		"POST /api/v1/namespaces",
		"POST /apis/operators.coreos.com/v1/namespaces/" + serving.KeycloakNamespace + "/operatorgroups",
		"POST /apis/operators.coreos.com/v1alpha1/namespaces/" + serving.KeycloakNamespace + "/subscriptions",
		"POST " + kcSecrets, "POST " + kcSecrets,
		"POST /apis/apps/v1/namespaces/" + serving.KeycloakNamespace + "/statefulsets",
		"POST /api/v1/namespaces/" + serving.KeycloakNamespace + "/services",
		"POST " + kcAPI + "/keycloaks",
		"POST " + kcAPI + "/keycloakrealmimports",
		"DELETE " + kcImport,
		"POST /api/v1/namespaces/models-as-a-service/secrets",
		"PATCH " + kcTenant,
	}
	if strings.Join(muts, "\n") != strings.Join(want, "\n") {
		t.Fatalf("writes:\n%s\nwant:\n%s", strings.Join(muts, "\n"), strings.Join(want, "\n"))
	}
	var first []string
	for _, e := range k.seen {
		if e != "auth without issuer" && !slices.Contains(first, e) {
			first = append(first, e)
		}
	}
	if strings.Join(first, ",") != "db ready,keycloak ready,realm done,auth has issuer" {
		t.Fatalf("observed: %v", k.seen)
	}
	// Each create came after the read that showed what it needs ready.
	reqs := k.f.requests
	firstAfter := func(req string) int { return slices.Index(reqs, req) }
	nth := func(req string, n int) int {
		for i, r := range reqs {
			if r == req {
				if n--; n == 0 {
					return i
				}
			}
		}
		return len(reqs)
	}
	// PostgreSQL reads ready on its 2nd read, Keycloak on its 3rd, the
	// realm import on its 2nd.
	if firstAfter("POST "+kcAPI+"/keycloaks") < nth("GET "+kcDB, 2) || firstAfter("POST "+kcAPI+"/keycloakrealmimports") < nth("GET "+kcCR, 3) ||
		firstAfter("DELETE "+kcImport) < nth("GET "+kcImport, 2) || firstAfter("PATCH "+kcTenant) < firstAfter("DELETE "+kcImport) {
		t.Fatalf("order of reads and writes:\n%s", strings.Join(reqs, "\n"))
	}
	var patch fakeCall
	for _, c := range k.f.calls {
		if c.Method == http.MethodPatch && c.Path == kcTenant {
			patch = c
		}
	}
	var body struct {
		Metadata struct {
			ResourceVersion string            `json:"resourceVersion"`
			Annotations     map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			OIDC map[string]any `json:"oidc"`
		} `json:"spec"`
	}
	_ = json.Unmarshal([]byte(patch.Body), &body)
	issuer := "https://" + k.idp.host + "/realms/rnu-maas-test"
	if patch.ContentType != "application/merge-patch+json" || body.Metadata.ResourceVersion != "7" || body.Metadata.Annotations[serving.KeycloakIssuerAnnotation] != issuer ||
		body.Spec.OIDC["issuerUrl"] != issuer || body.Spec.OIDC["clientId"] != serving.KeycloakClientID || body.Spec.OIDC["audience"] != serving.KeycloakClientID ||
		body.Spec.OIDC["accessTokenPurposeClaim"] != "token_use" || body.Spec.OIDC["accessTokenPurpose"] != "access" {
		t.Fatalf("tenant patch %s: %s", patch.ContentType, patch.Body)
	}
	rec := k.record(t)
	if rec.Issuer != issuer || !rec.RealmDone || rec.RealmImportUID != "" || rec.KeycloakUID == "" || rec.DBUID == "" || rec.DBServiceUID == "" || rec.DBSecretUID == "" ||
		rec.RealmSecretUID == "" || rec.TenantSecretUID == "" || !rec.TenantPatched || rec.NamespaceUID == "" || rec.SubscriptionUID == "" || rec.TrustWarning != "" {
		t.Fatalf("record: %+v", rec)
	}
	// The realm import holds placeholders, never a password; every realm
	// string is a JSON string ("No" stays a first name).
	for _, c := range k.f.calls {
		if c.Method == http.MethodPost && c.Path == kcAPI+"/keycloakrealmimports" {
			for _, key := range []string{"client-secret", "password-org-admin", "password-org-member", "password-no-org"} {
				if v := k.idp.secret(key); v == "" || strings.Contains(c.Body, v) {
					t.Fatalf("the realm import quotes %s", key)
				}
			}
			if !strings.Contains(c.Body, `"firstName":"No"`) || !strings.Contains(c.Body, "https://"+k.idp.host+"/oauth2/callback") {
				t.Fatalf("realm import: %s", c.Body)
			}
		}
		if c.Method == http.MethodPost && strings.HasSuffix(c.Path, "/statefulsets") && !strings.Contains(c.Body, `"whenDeleted":"Delete"`) {
			t.Fatalf("database: %s", c.Body)
		}
	}
	k.assertOnlyTheUsersToken(t)
}

// Every request but the tool's own record carries the admin's own token,
// and the MaaS gateway never sees an OpenShift token.
func (k *kcCluster) assertOnlyTheUsersToken(t *testing.T) {
	t.Helper()
	for _, c := range k.f.calls {
		if strings.Contains(c.Path, "/configmaps") {
			continue
		}
		if c.Token != fakeUserToken {
			t.Fatalf("%s %s sent with token %q", c.Method, c.Path, c.Token)
		}
	}
	for _, b := range k.idp.bearer {
		if strings.Contains(b, fakeUserToken) || strings.Contains(b, fakeSAToken) {
			t.Fatalf("an OpenShift token reached the MaaS gateway: %q", b)
		}
	}
}

// Set up refuses, before any write, a tenant whose spec.oidc someone else
// set (no mark), one whose marked issuer changed, and a legacy Tenant with
// externalOIDC.
func TestKeycloakSetupRefusesForeignOIDC(t *testing.T) {
	for name, fix := range map[string]func(k *kcCluster){
		"foreign": func(k *kcCluster) {
			mergePatch(k.f.get(kcTenant), map[string]any{"spec": map[string]any{"oidc": map[string]any{"issuerUrl": "https://idp.example.com/realms/x", "clientId": "x"}}})
		},
		"drifted": func(k *kcCluster) {
			mergePatch(k.f.get(kcTenant), map[string]any{"metadata": map[string]any{"annotations": map[string]any{serving.KeycloakIssuerAnnotation: "https://a.example.com/realms/rnu-maas-test"}},
				"spec": map[string]any{"oidc": map[string]any{"issuerUrl": "https://b.example.com/realms/x", "clientId": "x"}}})
		},
		"legacy": func(k *kcCluster) {
			k.f.putJSON(kcLegacy, `{"spec":{"externalOIDC":{"issuerUrl":"https://idp.example.com/realms/x","clientId":"x"}}}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			k := newKCCluster(t)
			fix(k)
			res, events := k.run(t, "setup")
			if res.Success || res.ErrorCode != "not_managed" || !strings.Contains(res.Message, "Nothing was changed") {
				t.Fatalf("result: %+v", res)
			}
			if muts := k.f.mutations(); len(muts) != 0 {
				t.Fatalf("wrote %v", muts)
			}
			if lastStatus(events, "keycloak-check") != "failed" {
				t.Fatalf("events: %+v", events)
			}
			st, err := GetKeycloakStatus(k.u)
			if err != nil || st.SetupBlockedReason == "" {
				t.Fatalf("status: %+v %v", st, err)
			}
		})
	}
}

// Clean up revokes each test user's MaaS API keys with that user's own
// token before it clears spec.oidc, then deletes the tenant Secret,
// Keycloak, the database and the Secrets by their recorded UIDs, and keeps
// the namespace and the operator. The keys stay unverified (a key made
// before the gateway refused the realm cannot be ruled out) until the admin
// confirms them.
func TestKeycloakCleanupOrder(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.keys = map[string][]string{"rnu-kc:org-admin": {"k1", "k2"}, "rnu-kc:no-org": {"k3"}}
	before := len(k.f.mutations())
	res, events := k.run(t, "teardown")
	if res.Success || res.ErrorCode != "keys_unverified" || !strings.Contains(res.Message, "rnu-kc:org-admin: 2 revoked") || !strings.Contains(res.Message, "cannot be ruled out") {
		t.Fatalf("teardown: %s\n%s", res.Message, strings.Join(res.Logs, "\n"))
	}
	if len(k.idp.keys["rnu-kc:org-admin"])+len(k.idp.keys["rnu-kc:no-org"]) != 0 {
		t.Fatalf("keys left: %v", k.idp.keys)
	}
	muts := k.f.mutations()[before:]
	want := []string{
		"PATCH " + kcTenant,
		"DELETE " + kcTenantSec,
		"DELETE " + kcCR,
		"DELETE " + kcDB,
		"DELETE " + kcDBSvc,
		"DELETE " + kcSecrets + "/keycloak-db-secret",
		"DELETE " + kcSecrets + "/keycloak-realm-secrets",
	}
	if strings.Join(muts, "\n") != strings.Join(want, "\n") {
		t.Fatalf("writes:\n%s\nwant:\n%s", strings.Join(muts, "\n"), strings.Join(want, "\n"))
	}
	// Every key was revoked before the tenant's patch went out.
	revokeStep, tenantStep := -1, -1
	for i, e := range events {
		if e.Step == "keycloak-keys" && e.ErrorCode == "keys_unverified" && revokeStep < 0 {
			revokeStep = i
		}
		if e.Step == "keycloak-tenant" && e.Status == "running" && tenantStep < 0 {
			tenantStep = i
		}
	}
	if revokeStep < 0 || tenantStep < revokeStep || len(k.idp.events) == 0 {
		t.Fatalf("events: %+v; idp: %v", events, k.idp.events)
	}
	ten := k.f.get(kcTenant)
	if ensureMap(ten, "spec")["oidc"] != nil || ensureMap(ensureMap(ten, "metadata"), "annotations")[serving.KeycloakIssuerAnnotation] != nil {
		t.Fatalf("tenant: %v", ten)
	}
	for _, kept := range []string{kcNS, kcSub} {
		if !k.f.has(kept) {
			t.Fatalf("%s was deleted", kept)
		}
	}
	for _, c := range k.f.calls {
		if c.Method == http.MethodDelete && !strings.Contains(c.Body, `"uid"`) {
			t.Fatalf("%s deleted without a UID precondition", c.Path)
		}
	}
	if rec := k.record(t); len(rec.KeysUnverified) != 3 || !rec.WasConnected || rec.Issuer == "" || rec.KeycloakUID != "" {
		t.Fatalf("record: %+v", rec)
	}
	if !strings.Contains(res.Message, "oc delete namespace "+serving.KeycloakNamespace) || !strings.Contains(strings.Join(res.Logs, "\n"), "X-MaaS-Username: rnu-kc:org-admin") {
		t.Fatalf("message: %s", res.Message)
	}
	// What is left to do comes first, then what was revoked, then what stays.
	revoked, stays := strings.Index(res.Message, "rnu-kc:org-admin: 2 revoked"), strings.Index(res.Message, "Kept: namespace")
	if !strings.HasPrefix(res.Message, "One step left: confirm that the MaaS API keys of ") || strings.Contains(res.Message, "is cleaned up") || revoked < 0 || stays < revoked {
		t.Fatalf("message order: %s", res.Message)
	}
	k.finish(t)
	if rec := k.record(t); !rec.Empty() || rec.Issuer != "" {
		t.Fatalf("record: %+v", rec)
	}
	k.assertOnlyTheUsersToken(t)
}

// A spec.oidc that carries the mark but names another issuer is left as it
// is, with the client secret's copy it still names; the keys cannot be
// verified (the gateway no longer accepts the realm), so Clean up says so;
// the rest is deleted. A second Clean up finds the same, and the record
// keeps the copy's namespace and UID together.
func TestKeycloakCleanupLeavesDriftedOIDC(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	mergePatch(k.f.get(kcTenant), map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{serving.KeycloakIssuerAnnotation: "https://other.example.com/realms/x"}},
		"spec":     map[string]any{"oidc": map[string]any{"issuerUrl": "https://other.example.com/realms/x"}},
	})
	for round := range 2 {
		before := len(k.f.mutations())
		res, events := k.run(t, "teardown")
		if res.Success || res.ErrorCode != "keys_unverified" || !strings.Contains(res.Message, "other.example.com") || !strings.Contains(res.Message, "which the tenant's spec.oidc still names") {
			t.Fatalf("round %d: %+v", round, res)
		}
		muts := k.f.mutations()[before:]
		if slices.Contains(muts, "PATCH "+kcTenant) || slices.Contains(muts, "DELETE "+kcTenantSec) {
			t.Fatalf("round %d writes: %v", round, muts)
		}
		if round == 0 && !slices.Contains(muts, "DELETE "+kcCR) {
			t.Fatalf("Keycloak kept: %v", muts)
		}
		if lastStatus(events, "keycloak-tenant") != "skipped" || lastStatus(events, "keycloak-tenant-secret") != "skipped" {
			t.Fatalf("events: %+v", events)
		}
		rec := k.record(t)
		if rec.TenantSecretUID == "" || rec.TenantNamespace != "models-as-a-service" || rec.Issuer == "" || rec.KeycloakUID != "" {
			t.Fatalf("round %d record: %+v", round, rec)
		}
	}
	if ensureMap(k.f.get(kcTenant), "spec")["oidc"] == nil || !k.f.has(kcTenantSec) {
		t.Fatal("the changed spec.oidc or the Secret it names was removed")
	}
}

// Nothing is deleted but the object Set up recorded: an object of the same
// name made since (another UID) is kept, and Clean up says so.
func TestKeycloakCleanupDeletesOnlyByRecordedUID(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.f.putJSON(kcDBSvc, `{"metadata":{"uid":"someone-elses"},"spec":{"type":"ClusterIP"}}`)
	res, _ := k.run(t, "teardown")
	if res.ErrorCode != "keys_unverified" || !strings.Contains(res.Message, "Service keycloak-db in "+serving.KeycloakNamespace+" (another object of that name now)") {
		t.Fatalf("teardown: %+v", res)
	}
	// The summary of what was deleted names only what this run deleted: not the Service of the same name it kept.
	_, deletedText, _ := strings.Cut(res.Message, " Deleted: ")
	deletedText, _, _ = strings.Cut(deletedText, ". Kept:")
	if !strings.Contains(deletedText, "StatefulSet keycloak-db") || strings.Contains(deletedText, "Service keycloak-db") {
		t.Fatalf("deleted summary %q in %s", deletedText, res.Message)
	}
	k.finish(t)
	if obj := k.f.get(kcDBSvc); obj == nil || ensureMap(obj, "metadata")["uid"] != "someone-elses" {
		t.Fatalf("service: %v", obj)
	}
	// Nothing recorded: nothing to do, nothing written.
	before := len(k.f.mutations())
	res, _ = k.run(t, "teardown")
	if !res.Success || len(k.f.mutations()) != before {
		t.Fatalf("second teardown: %+v, writes %v", res, k.f.mutations()[before:])
	}
}

// An object Set up recorded that is already gone when Clean up runs is
// said to be already gone, not deleted.
func TestKeycloakCleanupSaysWhatWasAlreadyGone(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.f.deleteObject(kcDBSvc)
	k.f.deleteObject(kcTenantSec)
	res, events := k.run(t, "teardown")
	if res.ErrorCode != "keys_unverified" || !strings.Contains(res.Message, " Already gone: Service keycloak-db.") {
		t.Fatalf("teardown: %+v", res)
	}
	_, deletedText, _ := strings.Cut(res.Message, " Deleted: ")
	deletedText, _, _ = strings.Cut(deletedText, ".")
	if !strings.Contains(deletedText, "StatefulSet keycloak-db") || strings.Contains(deletedText, "Service keycloak-db") {
		t.Fatalf("deleted summary %q in %s", deletedText, res.Message)
	}
	var step, tenantSecret string
	for _, e := range events {
		if e.Step == "keycloak-server" && e.Status == "success" {
			step = e.Message
		}
		if e.Step == "keycloak-tenant-secret" && e.Status == "success" {
			tenantSecret = e.Message
		}
	}
	if !strings.HasSuffix(tenantSecret, "/rhoai-nightly-updater-keycloak-client was already gone") {
		t.Fatalf("keycloak-tenant-secret step %q", tenantSecret)
	}
	if !strings.Contains(step, "Already gone: Service keycloak-db") || strings.Contains(strings.SplitN(step, "Already gone", 2)[0], "Service keycloak-db") {
		t.Fatalf("keycloak-server step %q", step)
	}
}

// Check answers decoded claims next to MaaS's requirements and the models
// call's status; the token, the passwords and the client secret are not in
// its answer.
func TestKeycloakCheckNeverReturnsTheToken(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	for _, user := range []string{"rnu-kc:org-admin", "rnu-kc:org-member", "rnu-kc:no-org"} {
		res, err := CheckKeycloakUser(k.u, user)
		if err != nil {
			t.Fatal(err)
		}
		if !res.OK || res.ModelsStatus != http.StatusOK || res.TokenProblem != "" {
			t.Fatalf("%s: %+v", user, res)
		}
		raw, _ := json.Marshal(res)
		k.idp.mu.Lock()
		tokens := slices.Clone(k.idp.tokens)
		k.idp.mu.Unlock()
		for _, tok := range tokens {
			for _, part := range strings.Split(tok, ".") {
				if len(part) > 8 && strings.Contains(string(raw), part) {
					t.Fatalf("%s: the check's answer holds the token: %s", user, raw)
				}
			}
		}
		for _, key := range []string{"client-secret", "password-org-admin", "password-org-member", "password-no-org"} {
			if strings.Contains(string(raw), k.idp.secret(key)) {
				t.Fatalf("%s: the answer holds %s", user, key)
			}
		}
	}
	if _, err := CheckKeycloakUser(k.u, "kube:admin"); err == nil {
		t.Fatal("an unknown user was checked")
	}
	k.assertOnlyTheUsersToken(t)
}

// Reveal reads one test user's password with the admin's token and gives
// the oc command that reads it the same way.
func TestKeycloakRevealPassword(t *testing.T) {
	k := newKCCluster(t)
	if _, err := RevealKeycloakPassword(k.u, "rnu-kc:no-org"); err == nil {
		t.Fatal("a password was read before Set up")
	}
	k.setUp(t)
	pw, err := RevealKeycloakPassword(k.u, "rnu-kc:no-org")
	if err != nil || pw.Password != k.idp.secret("password-no-org") || !strings.Contains(pw.Command, "{.data.password-no-org}") {
		t.Fatalf("%+v %v", pw, err)
	}
	k.assertOnlyTheUsersToken(t)
}

// The status, Check, Reveal and the operations refuse the ServiceAccount's
// client before any request.
func TestKeycloakRefusesTheServiceAccount(t *testing.T) {
	k := newKCCluster(t)
	if _, err := GetKeycloakStatus(k.sa); !errors.Is(err, authz.ErrNotUserClient) {
		t.Fatalf("status: %v", err)
	}
	if _, err := CheckKeycloakUser(k.sa, "rnu-kc:no-org"); !errors.Is(err, authz.ErrNotUserClient) {
		t.Fatalf("check: %v", err)
	}
	if _, err := RevealKeycloakPassword(k.sa, "rnu-kc:no-org"); !errors.Is(err, authz.ErrNotUserClient) {
		t.Fatalf("reveal: %v", err)
	}
	for _, action := range []string{"setup", "teardown"} {
		res, _ := RunKeycloak(k.sa, types.KeycloakRequest{Action: action}, nil)
		if res.Success {
			t.Fatalf("%s ran with the ServiceAccount", action)
		}
	}
	for _, c := range k.f.calls {
		if !strings.Contains(c.Path, "/configmaps") {
			t.Fatalf("request with the ServiceAccount: %s %s", c.Method, c.Path)
		}
	}
}

// The status says what Set up does and whether it may, then what is set up.
func TestKeycloakStatus(t *testing.T) {
	k := newKCCluster(t)
	st, err := GetKeycloakStatus(k.u)
	if err != nil || !st.TenantReady || st.SetupBlockedReason != "" || len(st.SetupPlan) < 5 || st.Recorded || st.Connected || len(st.Parts) != 5 || len(st.Users) != 3 || st.GatewayHost != k.idp.host {
		t.Fatalf("before: %+v %v", st, err)
	}
	k.setUp(t)
	st, err = GetKeycloakStatus(k.u)
	if err != nil || !st.Recorded || !st.Connected || len(st.SetupPlan) != 0 || len(st.CleanupPlan) == 0 || st.ReadProblem != "" {
		t.Fatalf("after: %+v %v", st, err)
	}
	for _, p := range st.Parts {
		if p.State != "ready" {
			t.Fatalf("part %s: %s %s", p.ID, p.State, p.Message)
		}
	}
	// A tenant that is not Ready blocks Set up.
	k.f.putJSON(kcTenant, `{"status":{"conditions":[{"type":"Ready","status":"False","message":"reconciling"}]}}`)
	if st, _ := GetKeycloakStatus(k.u); st.SetupBlockedReason == "" || st.TenantReady {
		t.Fatalf("not ready: %+v", st)
	}
	k.assertOnlyTheUsersToken(t)
}

// The Keycloak CR created but neither recorded nor deleted again stays as a
// pending create (the status says so), and the next Set up adopts it by its
// create-id: nothing is created twice and the run goes on.
func TestKeycloakPendingCreateKeptThenAdopted(t *testing.T) {
	k := newKCCluster(t)
	armAfterCreate(k.f, kcAPI+"/keycloaks", func() {
		k.f.fail["PATCH "+snapshotPathForTest()] = http.StatusInternalServerError
		k.f.fail["DELETE "+kcCR] = http.StatusInternalServerError
	})
	res, _ := k.run(t, "setup")
	if res.Success || !strings.Contains(res.Message, "remembered as a pending create") {
		t.Fatalf("%+v", res)
	}
	clearFailures(k.f)
	k.f.beforeRequest = nil
	crUID := k.f.get(kcCR)["metadata"].(map[string]any)["uid"]
	if createIDOf(k.f.get(kcCR)) == "" {
		t.Fatal("the Keycloak CR has no create-id")
	}
	if st, err := GetKeycloakStatus(k.u); err != nil || !strings.Contains(st.Pending, "not recorded yet") {
		t.Fatalf("status: %+v %v", st, err)
	}
	k.setUp(t)
	if got := k.record(t).KeycloakUID; got != crUID {
		t.Fatalf("Keycloak %v recorded %q", crUID, got)
	}
	if n := creates(k.f, kcAPI+"/keycloaks"); n != 1 {
		t.Fatalf("Keycloak created %d times", n)
	}
	if p := pendingEntries(t, k.u); len(p) != 0 {
		t.Fatalf("pending left %+v", p)
	}
	if st, _ := GetKeycloakStatus(k.u); st.Pending != "" {
		t.Fatalf("pending line: %q", st.Pending)
	}
}

// The mark removed while spec.oidc still names the realm: the keys can
// still be revoked (the gateway accepts the realm), but spec.oidc is not
// this tool's to remove, so the Secret it names and Keycloak stay, twice,
// with the record unchanged.
func TestKeycloakCleanupAfterMarkRemoval(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	delete(ensureMap(ensureMap(k.f.get(kcTenant), "metadata"), "annotations"), serving.KeycloakIssuerAnnotation)
	k.idp.keys = map[string][]string{"rnu-kc:org-admin": {"k1"}}
	for round := range 2 {
		res, _ := k.run(t, "teardown")
		if res.Success || res.ErrorCode != "not_managed" || !strings.Contains(res.Message, "still names this realm") {
			t.Fatalf("round %d: %+v", round, res)
		}
		if !k.f.has(kcCR) || !k.f.has(kcTenantSec) || ensureMap(k.f.get(kcTenant), "spec")["oidc"] == nil {
			t.Fatalf("round %d deleted what MaaS still uses", round)
		}
		rec := k.record(t)
		// The realm is still accepted: a key can be made at any time.
		if rec.TenantSecretUID == "" || rec.TenantNamespace == "" || rec.KeycloakUID == "" || rec.Issuer == "" || len(rec.KeysUnverified) != 3 {
			t.Fatalf("round %d record: %+v", round, rec)
		}
	}
	if len(k.idp.keys["rnu-kc:org-admin"]) != 0 {
		t.Fatalf("keys left: %v", k.idp.keys)
	}
}

// The real request timeline: every key is revoked with the test user's
// own token while the gateway accepts the realm, before the tenant patch;
// after the patch only one token is asked for, and sent only to the
// read-only config route, which the gateway refuses, before Keycloak is
// deleted. No key is revoked or made after the patch.
func TestKeycloakCleanupTimeline(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.keys = map[string][]string{"rnu-kc:org-admin": {"k1", "k2"}, "rnu-kc:no-org": {"k3"}}
	k.idp.mu.Lock()
	k.idp.timeline = nil
	k.idp.mu.Unlock()
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" {
		t.Fatalf("%+v", res)
	}
	tl := k.idp.timeline
	patch, del := slices.Index(tl, "PATCH "+kcTenant), slices.Index(tl, "DELETE "+kcCR)
	if patch < 0 || del < patch {
		t.Fatalf("timeline: %v", tl)
	}
	for _, e := range []string{"revoke rnu-kc:org-admin k1", "revoke rnu-kc:org-admin k2", "revoke rnu-kc:no-org k3"} {
		if i := slices.Index(tl, e); i < 0 || i > patch {
			t.Fatalf("%s not before the patch: %v", e, tl)
		}
	}
	var after []string
	for _, e := range tl[patch+1 : del] {
		if e != "auth without issuer" {
			after = append(after, e)
		}
	}
	if strings.Join(after, "|") != "token rnu-kc:org-admin|401 GET /maas-api/v1/api-keys/config" {
		t.Fatalf("after the patch, before Keycloak's delete: %v", after)
	}
	for _, e := range tl[del:] {
		if strings.HasPrefix(e, "token ") || strings.HasPrefix(e, "revoke ") || strings.Contains(e, "/maas-api/") {
			t.Fatalf("a gateway or token request after Keycloak's delete: %v", tl)
		}
	}
	// The gateway now refuses the realm's tokens.
	k.idp.mu.Lock()
	tok := k.idp.tokens[0]
	k.idp.mu.Unlock()
	if status, _ := serving.KeycloakModelsCallForTest(k.idp.host, tok); status != http.StatusUnauthorized {
		t.Fatalf("after detach: %d", status)
	}
}

// Another user's key in a test user's list stops the revocation: it is
// not verified, and nothing of that other user is touched.
func TestKeycloakCleanupAnotherUsersKey(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.foreignKey = true
	k.idp.keys = map[string][]string{"rnu-kc:org-admin": {"k1"}}
	res, _ := k.run(t, "teardown")
	if res.Success || res.ErrorCode != "keys_unverified" || !strings.Contains(strings.Join(res.Logs, "\n"), "not this test user's") {
		t.Fatalf("%+v", res)
	}
	for _, e := range k.idp.events {
		if strings.Contains(e, "theirs") {
			t.Fatalf("revoked another user's key: %v", k.idp.events)
		}
	}
}

// The gateway's AuthPolicy keeps the issuer: Clean up fails before it
// deletes Keycloak, and the next attempt waits for it again instead of
// going on (the outstanding wait is recorded).
func TestKeycloakCleanupWaitsForTheAuthPolicy(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	issuer := "https://" + k.idp.host + "/realms/rnu-maas-test"
	k.authKeeps = issuer
	for round := range 2 {
		res, _ := k.run(t, "teardown")
		if res.Success || res.ErrorCode != "timeout" || !strings.Contains(res.Message, "AuthPolicy still names the realm") {
			t.Fatalf("round %d: %+v", round, res)
		}
		if !k.f.has(kcCR) || !k.f.has(kcSecrets+"/keycloak-realm-secrets") {
			t.Fatalf("round %d deleted Keycloak while MaaS trusts it", round)
		}
		if rec := k.record(t); rec.AuthIssuerPending != issuer {
			t.Fatalf("round %d record: %+v", round, rec)
		}
	}
	if st, _ := GetKeycloakStatus(k.u); !st.GatewayNamesRealm {
		t.Fatalf("status: %+v", st)
	}
	k.authKeeps = ""
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" || k.f.has(kcCR) {
		t.Fatalf("after reconcile: %+v", res)
	}
	k.finish(t)
}

// Keycloak's delete is waited for: the database stays until the CR is gone.
func TestKeycloakCleanupWaitsForKeycloakGone(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	mergePatch(k.f.get(kcCR), map[string]any{"metadata": map[string]any{"finalizers": []any{"keycloak.org/cleanup"}}})
	prev := k.f.onGet
	k.f.onGet = func(key fakeKey, obj map[string]any) {
		prev(key, obj)
		if fakePath(key) == kcCR && ensureMap(obj, "metadata")["deletionTimestamp"] != nil && k.reads[kcCR] > 8 {
			delete(k.f.objects, key)
		}
	}
	early := false
	prevServe := k.f.beforeServe
	k.f.beforeServe = func(method, path string) {
		prevServe(method, path)
		if method == http.MethodDelete && path == kcDB && k.f.has(kcCR) {
			early = true
		}
	}
	res, _ := k.run(t, "teardown")
	if res.ErrorCode != "keys_unverified" || early || k.f.has(kcDB) {
		t.Fatalf("the database was deleted before Keycloak was gone (%v): %+v", early, res)
	}
}

// A cancel between steps stops Set up there: nothing after it is created.
func TestKeycloakSetupCancelBetweenSteps(t *testing.T) {
	k := newKCCluster(t)
	u := *k.u
	cu := u.WithContext(WithCancelCheck(context.Background(), func() *ActionCancelledError {
		if k.f.has(kcDBSvc) {
			return &ActionCancelledError{}
		}
		return nil
	}))
	res, events := RunKeycloak(cu, types.KeycloakRequest{Action: "setup"}, nil)
	_ = events
	if res.Success || res.ErrorCode != "cancelled" {
		t.Fatalf("%+v", res)
	}
	if creates(k.f, kcAPI+"/keycloaks") != 0 || !k.f.has(kcDB) {
		t.Fatalf("writes: %v", k.f.mutations())
	}
}

// A same-name object, namespace or Subscription someone else made is
// refused as not_managed, before anything of that kind is written.
func TestKeycloakSetupRefusesForeignObjects(t *testing.T) {
	for name, fix := range map[string]func(k *kcCluster){
		"namespace": func(k *kcCluster) { k.f.putJSON(kcNS, `{"metadata":{"labels":{}}}`) },
		"subscription": func(k *kcCluster) {
			k.f.putJSON(kcNS, `{"metadata":{"labels":`+toolLabelJSON+`}}`)
			k.f.putJSON(kcSub, `{"spec":{"name":"rhbk-operator"}}`)
		},
		"service": func(k *kcCluster) { k.f.putJSON(kcDBSvc, `{"spec":{"type":"ClusterIP"}}`) },
	} {
		t.Run(name, func(t *testing.T) {
			k := newKCCluster(t)
			fix(k)
			res, _ := k.run(t, "setup")
			if res.Success || res.ErrorCode != "not_managed" {
				t.Fatalf("%+v", res)
			}
			if creates(k.f, kcAPI+"/keycloaks") != 0 {
				t.Fatal("went on after a foreign object")
			}
		})
	}
}

// Set up, Clean up, Set up: the kept namespace and operator are used
// again, and everything else is made anew.
func TestKeycloakSetupCleanupSetup(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" {
		t.Fatalf("teardown: %+v", res)
	}
	k.finish(t)
	k.reads = map[string]int{}
	rk, _ := parseFakePath(kcRoute)
	k.f.mu.Lock()
	delete(k.f.objects, rk)
	k.f.mu.Unlock()
	k.setUp(t)
	if n := creates(k.f, "/api/v1/namespaces"); n != 1 {
		t.Fatalf("namespace created %d times", n)
	}
	if n := creates(k.f, kcAPI+"/keycloaks"); n != 2 {
		t.Fatalf("Keycloak created %d times", n)
	}
	if st, _ := GetKeycloakStatus(k.u); !st.Connected {
		t.Fatalf("%+v", st)
	}
}

// A host someone else claimed first: OpenShift's Route for Keycloak's
// Ingress is not admitted, so Set up stops before the tenant patch; and a
// Check or Clean up after the Route lost its admission sends no password.
func TestKeycloakHostClaimedElsewhere(t *testing.T) {
	k := newKCCluster(t)
	k.route = false
	k.f.putJSON(kcRoute, `{"metadata":{"ownerReferences":[{"kind":"Ingress","name":"keycloak-ingress"}]},"spec":{"host":"x"},"status":{}}`)
	res, _ := k.run(t, "setup")
	if res.Success || res.ErrorCode != "not_managed" || slices.Contains(k.f.mutations(), "PATCH "+kcTenant) {
		t.Fatalf("%+v %v", res, k.f.mutations())
	}

	k = newKCCluster(t)
	k.setUp(t)
	route := k.f.get(kcRoute)
	ensureMap(route, "status")["ingress"] = []any{map[string]any{"host": k.idp.host, "routerName": "default",
		"conditions": []any{map[string]any{"type": "Admitted", "status": "False", "reason": "HostAlreadyClaimed"}}}}
	k.idp.mu.Lock()
	k.idp.events = nil
	k.idp.mu.Unlock()
	if _, err := CheckKeycloakUser(k.u, "rnu-kc:org-admin"); err == nil || !strings.Contains(err.Error(), "HostAlreadyClaimed") {
		t.Fatalf("check: %v", err)
	}
	if res, _ := k.run(t, "teardown"); res.Success || res.ErrorCode != "keys_unverified" {
		t.Fatalf("teardown: %+v", res)
	}
	for _, e := range k.idp.events {
		if strings.HasPrefix(e, "token ") {
			t.Fatalf("a password went to an unverified issuer: %v", k.idp.events)
		}
	}
}

// The issuer is taken from the live CR: a host name changed under the
// record refuses Check.
func TestKeycloakIssuerFromTheLiveCR(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	prev := k.f.onGet
	k.f.onGet = func(key fakeKey, obj map[string]any) {
		prev(key, obj)
		if fakePath(key) == kcCR {
			ensureMap(ensureMap(obj, "spec"), "hostname")["hostname"] = "evil.example.com"
		}
	}
	if _, err := CheckKeycloakUser(k.u, "rnu-kc:no-org"); err == nil || !strings.Contains(err.Error(), "evil.example.com") {
		t.Fatalf("check: %v", err)
	}
}

// The legacy Tenant gets externalOIDC while Set up runs: the final patch
// is refused.
func TestKeycloakSetupRechecksTheLegacyTenant(t *testing.T) {
	for _, fail := range []bool{false, true} {
		k := newKCCluster(t)
		armAfterCreate(k.f, "/api/v1/namespaces/models-as-a-service/secrets", func() {
			if fail {
				k.f.fail["GET "+kcLegacy] = http.StatusInternalServerError
			} else {
				k.f.putLocked(kcLegacy, map[string]any{"spec": map[string]any{"externalOIDC": map[string]any{"issuerUrl": "https://idp.example.com/x"}}})
			}
		})
		res, _ := k.run(t, "setup")
		if res.Success || slices.Contains(k.f.mutations(), "PATCH "+kcTenant) {
			t.Fatalf("fail %v: %+v", fail, res)
		}
	}
}

// A refused Secret create quotes what was sent (as an API server's
// validation message can): no generated value reaches the result, the
// stream or the activity.
func TestKeycloakSecretCreateErrorsAreRedacted(t *testing.T) {
	for _, path := range []string{"POST " + kcSecrets, "POST /api/v1/namespaces/models-as-a-service/secrets"} {
		k := newKCCluster(t)
		if strings.Contains(path, "models-as-a-service") {
			k.setUp(t)
			k.run(t, "teardown")
			k.finish(t)
			k.reads = map[string]int{}
		}
		k.f.failEcho[path] = http.StatusUnprocessableEntity
		res, events := k.run(t, "setup")
		// The activity entry and the records: every ConfigMap write.
		var activity []string
		for _, c := range k.f.calls {
			if strings.Contains(c.Path, "/configmaps") && c.Method != http.MethodGet {
				activity = append(activity, c.Body)
			}
		}
		if res.Success || len(k.f.echoed) == 0 {
			t.Fatalf("%s: %+v", path, res)
		}
		var sent struct {
			StringData map[string]string `json:"stringData"`
		}
		_ = json.Unmarshal([]byte(k.f.echoed[0]), &sent)
		out, _ := json.Marshal([]any{res, events, activity})
		for key, v := range sent.StringData {
			if key != "username" && strings.Contains(string(out), v) {
				t.Fatalf("%s: the value of %s leaked", path, key)
			}
		}
	}
}

// The token endpoint's free-form text never reaches a result: only the
// HTTP status and an OAuth error code.
func TestKeycloakTokenErrorsAreNotEchoed(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.refuseGrant = true
	res, err := CheckKeycloakUser(k.u, "rnu-kc:no-org")
	if err != nil || res.TokenProblem == "" {
		t.Fatalf("%+v %v", res, err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), k.idp.secret("password-no-org")) || strings.Contains(string(raw), k.idp.secret("client-secret")) ||
		strings.Contains(string(raw), "Invalid user credentials") || !strings.Contains(res.TokenProblem, "HTTP 401 invalid_grant") {
		t.Fatalf("%s", raw)
	}
	// A non-standard error field that quotes the password is not shown.
	k.idp.refuseCode = "bad:"
	res, err = CheckKeycloakUser(k.u, "rnu-kc:no-org")
	raw, _ = json.Marshal(res)
	if err != nil || strings.Contains(string(raw), k.idp.secret("password-no-org")) || !strings.Contains(res.TokenProblem, "HTTP 401)") {
		t.Fatalf("%s %v", raw, err)
	}
}

// OLM's outcomes as envkit reports them: a failed CSV and a resolution
// that keeps failing stop with prerequisites and OLM's own words; a CSV
// being replaced is waited for until its successor succeeded; a
// Subscription that never resolves stops with timeout.
func TestKeycloakOperatorWait(t *testing.T) {
	const v1, v2 = "rhbk-operator.v26.6.8", "rhbk-operator.v26.6.9-opr.2"
	csv := func(name string) string {
		return "/apis/operators.coreos.com/v1alpha1/namespaces/" + serving.KeycloakNamespace + "/clusterserviceversions/" + name
	}
	for _, tc := range []struct {
		name, code, says string
		status           func(n int) map[string]any
		csvs             map[string]string
	}{
		{"failed CSV", "prerequisites", "install strategy failed: deployment rhbk-operator not available",
			func(int) map[string]any { return map[string]any{"installedCSV": v2, "currentCSV": v2} },
			map[string]string{v2: `{"status":{"phase":"Failed","message":"install strategy failed: deployment rhbk-operator not available"}}`}},
		{"resolution failure", "prerequisites", "constraints not satisfiable",
			func(int) map[string]any {
				return map[string]any{"state": "UpgradePending", "conditions": []any{map[string]any{"type": "ResolutionFailed", "status": "True", "message": "constraints not satisfiable"}}}
			}, nil},
		{"never resolves", "timeout", "OLM is resolving the Subscription",
			func(int) map[string]any { return map[string]any{"state": "UpgradePending"} }, nil},
		{"superseded CSV", "", "",
			func(n int) map[string]any {
				if n < 4 {
					return map[string]any{"installedCSV": v1, "currentCSV": v2}
				}
				return map[string]any{"installedCSV": v2, "currentCSV": v2}
			},
			map[string]string{v1: `{"status":{"phase":"Replacing","message":"being replaced by a CSV"}}`, v2: `{"status":{"phase":"Succeeded"}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := newKCCluster(t)
			k.subStatus = tc.status
			for name, body := range tc.csvs {
				k.f.putJSON(csv(name), body)
			}
			res, events := k.run(t, "setup")
			if tc.code == "" {
				if !res.Success {
					t.Fatalf("%+v", res)
				}
				saw := false
				for _, e := range events {
					saw = saw || (e.Step == "keycloak-operator" && strings.Contains(e.Message, "upgrading to "+v2))
				}
				if !saw {
					t.Fatalf("events: %+v", events)
				}
				return
			}
			if res.Success || res.ErrorCode != tc.code || !strings.Contains(res.Message, tc.says) {
				t.Fatalf("%+v", res)
			}
			if creates(k.f, kcSecrets) != 0 {
				t.Fatal("went on without the operator")
			}
		})
	}
}

// An empty key list proves nothing unless MaaS accepted the token on a
// route that requires it: when it did not, the keys are not verified.
func TestKeycloakCleanupEmptyListNeedsAnAcceptedToken(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.configStatus = http.StatusUnauthorized
	res, _ := k.run(t, "teardown")
	if res.Success || res.ErrorCode != "keys_unverified" || len(k.record(t).KeysUnverified) != 3 {
		t.Fatalf("%+v", res)
	}
}

// setupWrites runs Set up and returns the writes it sent, apart from this
// tool's own records (ConfigMaps): a refused Set up sends none.
func (k *kcCluster) setupWrites(t *testing.T) (*types.OperationResponse, []string) {
	t.Helper()
	var writes []string
	prev := k.f.beforeServe
	k.f.beforeServe = func(method, path string) {
		prev(method, path)
		if method != http.MethodGet && !strings.Contains(path, "/configmaps/") {
			writes = append(writes, method+" "+path)
		}
	}
	defer func() { k.f.beforeServe = prev }()
	res, _ := k.run(t, "setup")
	return res, writes
}

// assertSetupWaits: the status offers no Set up and says why, and Set up
// itself refuses before it writes anything.
func (k *kcCluster) assertSetupWaits(t *testing.T, why string) {
	t.Helper()
	st, err := GetKeycloakStatus(k.u)
	if err != nil || !st.SetupWaits || len(st.SetupPlan) != 0 || !strings.Contains(st.SetupBlockedReason, why) {
		t.Fatalf("status: %+v %v", st, err)
	}
	res, writes := k.setupWrites(t)
	if res.Success || res.ErrorCode != "cleanup_unfinished" || !strings.Contains(res.Message, why) || !strings.Contains(res.Message, "Nothing was changed.") || len(writes) != 0 {
		t.Fatalf("setup: %+v writes %v", res, writes)
	}
}

// Keys a Clean up could not verify as revoked: Set up waits for the clean-up.
func TestKeycloakSetupWaitsForUnverifiedKeys(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.configStatus = http.StatusUnauthorized
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" {
		t.Fatalf("teardown: %+v", res)
	}
	k.assertSetupWaits(t, "are not verified as revoked")
}

// A Clean up still waiting for the gateway to drop the realm: Set up waits.
func TestKeycloakSetupWaitsForTheAuthPolicyDrop(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.authKeeps = "https://" + k.idp.host + "/realms/rnu-maas-test"
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "timeout" || k.record(t).AuthIssuerPending == "" {
		t.Fatalf("teardown: %+v", res)
	}
	k.assertSetupWaits(t, "it waits for the MaaS gateway to stop accepting the realm")
}

// Someone removed spec.oidc outside this tool while the gateway still
// accepts the realm (no Clean up recorded): Set up waits, and says so.
func TestKeycloakSetupWaitsWhileTheGatewayAcceptsTheRealm(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.authKeeps = "https://" + k.idp.host + "/realms/rnu-maas-test"
	k.f.putJSON(kcTenant, `{"metadata":{"name":"models-as-a-service","resourceVersion":"9"},"spec":{},"status":{"tenantNamespace":"models-as-a-service","conditions":[{"type":"Ready","status":"True"}]}}`)
	k.assertSetupWaits(t, "someone removed spec.oidc outside this tool")
}

// The gateway's AuthPolicy cannot be read while the tenant does not name
// the recorded realm: Set up cannot tell, so it waits (fail closed).
func TestKeycloakSetupWaitsWhenTheGatewayCannotBeRead(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.f.putJSON(kcTenant, `{"metadata":{"name":"models-as-a-service","resourceVersion":"9"},"spec":{},"status":{"tenantNamespace":"models-as-a-service","conditions":[{"type":"Ready","status":"True"}]}}`)
	k.f.fail["GET /apis/kuadrant.io/v1/namespaces/openshift-ingress/authpolicies"] = http.StatusInternalServerError
	k.assertSetupWaits(t, "Cannot tell whether the MaaS gateway still accepts the realm")
}

// A clean-up that is not finished (keys not verified as revoked) offers no
// Set up: the status plans none and says why, so the page does not show
// "Finish setting up" for what the admin just removed. Once the admin
// confirms the keys revoked and the clean-up ends, Set up is offered again.
func TestKeycloakStatusAfterAnUnfinishedCleanup(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.configStatus = http.StatusUnauthorized
	if res, _ := k.run(t, "teardown"); res.Success || res.ErrorCode != "keys_unverified" {
		t.Fatalf("teardown: %+v", res)
	}
	st, err := GetKeycloakStatus(k.u)
	if err != nil || len(st.KeysUnverified) != 3 || len(st.SetupPlan) != 0 || !strings.Contains(st.SetupBlockedReason, "Clean up is not finished") || len(st.CleanupPlan) == 0 {
		t.Fatalf("unfinished: %+v %v", st, err)
	}
	res, err := RunKeycloak(k.u, types.KeycloakRequest{Action: "teardown", ConfirmKeysRevoked: true}, func(UpdateStepEvent) {})
	if err != nil || !res.Success {
		t.Fatalf("confirmed: %+v %v", res, err)
	}
	st, err = GetKeycloakStatus(k.u)
	if err != nil || st.Recorded || len(st.KeysUnverified) != 0 || len(st.SetupPlan) == 0 || st.SetupBlockedReason != "" {
		t.Fatalf("after: %+v %v", st, err)
	}
}

// The public-trust check runs once the realm exists (after its import is
// Done and deleted): before, its discovery document is a 404 that says
// nothing about trust, and a live Set up showed a false warning for it.
func TestKeycloakTrustCheckAfterTheImport(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	tl := k.idp.timeline
	disc, imp := slices.Index(tl, "discovery"), slices.Index(tl, "DELETE "+kcImport)
	if disc < 0 || imp < 0 || disc < imp {
		t.Fatalf("timeline: %v", tl)
	}
	if w := k.record(t).TrustWarning; w != "" {
		t.Fatalf("warning: %q", w)
	}
	if st, _ := GetKeycloakStatus(k.u); st.Warning != "" {
		t.Fatalf("status warning: %q", st.Warning)
	}
}

// A test user makes a key after Clean up's sweep, before the gateway stops
// accepting the realm: the tool cannot list it any more, so Clean up never
// reports the keys verified. Every test user stays unverified, with the
// commands that list their keys without crossing the gateway.
func TestKeycloakCleanupKeyMadeAfterTheSweep(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.keys = map[string][]string{"rnu-kc:org-admin": {"k1"}}
	prev := k.f.beforeServe
	k.f.beforeServe = func(method, path string) {
		prev(method, path)
		if method == http.MethodPatch && path == kcTenant {
			k.idp.mu.Lock()
			k.idp.keys["rnu-kc:org-member"] = append(k.idp.keys["rnu-kc:org-member"], "late")
			k.idp.mu.Unlock()
		}
	}
	res, _ := k.run(t, "teardown")
	if res.Success || res.ErrorCode != "keys_unverified" || !strings.Contains(res.Message, "cannot be ruled out") || !strings.Contains(res.Message, "rnu-kc:org-admin: 1 revoked") {
		t.Fatalf("%+v", res)
	}
	logs := strings.Join(res.Logs, "\n")
	for _, u := range []string{"rnu-kc:org-admin", "rnu-kc:org-member", "rnu-kc:no-org"} {
		if !strings.Contains(logs, "X-MaaS-Username: "+u) {
			t.Fatalf("no list command for %s: %s", u, logs)
		}
	}
	rec := k.record(t)
	if strings.Join(rec.KeysUnverified, ",") != "rnu-kc:org-admin,rnu-kc:org-member,rnu-kc:no-org" || !rec.WasConnected || rec.Issuer == "" {
		t.Fatalf("record: %+v", rec)
	}
	if !slices.Contains(k.idp.keys["rnu-kc:org-member"], "late") {
		t.Fatalf("keys: %v", k.idp.keys)
	}
	if st, _ := GetKeycloakStatus(k.u); len(st.KeysUnverified) != 3 || !strings.HasPrefix(st.CleanupPlan[0], "List the MaaS API keys of") {
		t.Fatalf("status: %+v", st)
	}
	k.assertOnlyTheUsersToken(t)
}

// The admin's confirmation counts only once the gateway was seen to stop
// accepting the realm: while the tenant still names it, or the gateway was
// not yet seen to drop it, a key could be made after the admin listed them,
// so the keys are checked again and stay unverified.
func TestKeycloakConfirmCountsOnlyOnceTheRealmIsDropped(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.f.fail["PATCH "+kcTenant] = http.StatusConflict
	if res, _ := k.run(t, "teardown"); res.Success || !strings.Contains(res.Message, "Cannot remove the tenant's spec.oidc") || len(k.record(t).KeysUnverified) != 3 {
		t.Fatalf("teardown: %+v", res)
	}
	delete(k.f.fail, "PATCH "+kcTenant)
	confirm := func() (*types.OperationResponse, []UpdateStepEvent) {
		var events []UpdateStepEvent
		res, err := RunKeycloak(k.u, types.KeycloakRequest{Action: "teardown", ConfirmKeysRevoked: true}, func(e UpdateStepEvent) { events = append(events, e) })
		if err != nil {
			t.Fatal(err)
		}
		return res, events
	}
	k.authKeeps = "https://" + k.idp.host + "/realms/rnu-maas-test"
	res, events := confirm()
	if res.Success || res.ErrorCode != "timeout" || !slices.ContainsFunc(events, func(e UpdateStepEvent) bool {
		return strings.Contains(e.Message, "Your confirmation is not used: the tenant still accepts the realm's tokens")
	}) {
		t.Fatalf("connected: %+v %+v", res, events)
	}
	if rec := k.record(t); len(rec.KeysUnverified) != 3 || rec.AuthIssuerPending == "" {
		t.Fatalf("record: %+v", rec)
	}
	res, events = confirm()
	if res.Success || !slices.ContainsFunc(events, func(e UpdateStepEvent) bool {
		return strings.Contains(e.Message, "Your confirmation is not used: the MaaS gateway was not yet seen to stop accepting the realm")
	}) || len(k.record(t).KeysUnverified) != 3 {
		t.Fatalf("pending: %+v %+v", res, events)
	}
	k.authKeeps = ""
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" {
		t.Fatalf("dropped: %+v", res)
	}
	k.finish(t)
	if rec := k.record(t); !rec.Empty() {
		t.Fatalf("record: %+v", rec)
	}
}

// The gateway's AuthPolicy dropped the realm and Kuadrant reports it
// enforced, but the gateway still accepts a test user's token: Keycloak
// stays (MaaS still trusts it) until the gateway refuses the token.
func TestKeycloakCleanupWaitsUntilTheGatewayRefusesTheToken(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.keepsAccepting = true
	res, _ := k.run(t, "teardown")
	if res.Success || res.ErrorCode != "timeout" || !strings.Contains(res.Message, "still accepts a test user's token (HTTP 200)") {
		t.Fatalf("%+v", res)
	}
	if !k.f.has(kcCR) || k.record(t).AuthIssuerPending == "" {
		t.Fatalf("Keycloak deleted while the gateway accepts the realm: %+v", k.record(t))
	}
	k.idp.keepsAccepting = false
	res, events := k.run(t, "teardown")
	if res.ErrorCode != "keys_unverified" || k.f.has(kcCR) || !slices.ContainsFunc(events, func(e UpdateStepEvent) bool {
		return e.Step == "keycloak-tenant" && strings.Contains(e.Message, "Kuadrant reports its AuthPolicy enforced without the realm")
	}) {
		t.Fatalf("%+v %+v", res, events)
	}
	k.assertOnlyTheUsersToken(t)
}

// Kuadrant's status and the token probe: either shows the gateway applied
// the removal; with neither (no Enforced status, no token from Keycloak)
// Clean up keeps Keycloak and says so.
func TestKeycloakCleanupGatewayEvidence(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.authNotEnforced = true
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" || k.f.has(kcCR) {
		t.Fatalf("probe only: %+v", res)
	}

	k = newKCCluster(t)
	k.setUp(t)
	k.authNotEnforced = true
	k.idp.refuseGrant = true
	res, _ := k.run(t, "teardown")
	if res.ErrorCode != "timeout" || !strings.Contains(res.Message, "Kuadrant does not report it enforced") || !strings.Contains(res.Message, "keycloak issued no token (HTTP 401 invalid_grant)") || !k.f.has(kcCR) {
		t.Fatalf("neither: %+v", res)
	}
	k.authNotEnforced = false
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" || k.f.has(kcCR) {
		t.Fatalf("status only: %+v", res)
	}
}

// A record an earlier build wrote names its test users rnu-kc-<kind>: it
// is still read, and those names stay unverified (with their commands)
// until the admin confirms them.
func TestKeycloakCleanupKeepsEarlierUserNames(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	rec := k.record(t)
	rec.KeysUnverified = []string{"rnu-kc-org-admin", "x' -H 'X-Evil: 1"}
	rec.WasConnected = true
	data, _ := json.Marshal(rec)
	if err := serving.WriteKeycloakRecordForTest(k.u, string(data)); err != nil {
		t.Fatal(err)
	}
	res, _ := k.run(t, "teardown")
	if res.ErrorCode != "keys_unverified" || !strings.Contains(strings.Join(res.Logs, "\n"), "X-MaaS-Username: rnu-kc-org-admin") {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(strings.Join(res.Logs, "\n"), "X-Evil") {
		t.Fatalf("a name from the record reached the commands: %v", res.Logs)
	}
	if got := k.record(t).KeysUnverified; !slices.Contains(got, "rnu-kc-org-admin") || len(got) != 4 {
		t.Fatalf("record: %v", got)
	}
	k.finish(t)
}

// One 401 is not proof: without Kuadrant's Enforced status, a config route
// that refused a test user's token once and then accepts it again keeps
// Keycloak, and no key commands are given before the drop is verified.
func TestKeycloakCleanupOneRefusalIsNotProof(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.authNotEnforced = true
	k.idp.detachedConfig = []int{http.StatusUnauthorized, http.StatusOK}
	res, events := k.run(t, "teardown")
	if res.ErrorCode != "timeout" || !k.f.has(kcCR) || k.record(t).AuthIssuerPending == "" {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(strings.Join(res.Logs, "\n"), "X-MaaS-Username") || slices.ContainsFunc(events, func(e UpdateStepEvent) bool { return strings.Contains(e.Detail, "X-MaaS-Username") }) {
		t.Fatalf("key commands before the drop was verified: %v", res.Logs)
	}
	if st, _ := GetKeycloakStatus(k.u); st.KeysCommands != "" || !strings.HasPrefix(st.CleanupPlan[0], "Run Clean up again: it waits") {
		t.Fatalf("status: %+v", st)
	}
	// A retry has no baseline (this run's sweep never saw the gateway
	// accept the token): only Kuadrant's status verifies the drop.
	k.idp.detachedConfig = []int{http.StatusUnauthorized}
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "timeout" || !k.f.has(kcCR) {
		t.Fatalf("retry without a baseline: %+v", res)
	}
	k.authNotEnforced = false
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" || k.f.has(kcCR) || !strings.Contains(res.Message, "no longer accepts the realm") {
		t.Fatalf("%+v", res)
	}
}

// A stale Enforced (for an older generation) with no token to probe with:
// Clean up keeps waiting.
func TestKeycloakCleanupStaleEnforcedWaits(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.authStale = true
	k.idp.refuseGrant = true
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "timeout" || !k.f.has(kcCR) {
		t.Fatalf("%+v", res)
	}
}

// spec.oidc removed outside this tool (nothing pending) after the realm was
// connected: the same evidence is needed before Keycloak goes, and the
// admin's confirmation counts only after a Clean up verified the drop.
func TestKeycloakExternalDetachNeedsTheSameEvidence(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.f.putJSON(kcTenant, `{"metadata":{"name":"models-as-a-service","resourceVersion":"9"},"spec":{},"status":{"tenantNamespace":"models-as-a-service","conditions":[{"type":"Ready","status":"True"}]}}`)
	k.authNotEnforced = true
	k.idp.refuseGrant = true
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "timeout" || !k.f.has(kcCR) {
		t.Fatalf("detached: %+v", res)
	}
	// A confirmation now is not used: no Clean up saw the drop yet.
	k.authNotEnforced, k.idp.refuseGrant = false, false
	var events []UpdateStepEvent
	res, err := RunKeycloak(k.u, types.KeycloakRequest{Action: "teardown", ConfirmKeysRevoked: true}, func(e UpdateStepEvent) { events = append(events, e) })
	if err != nil || res.ErrorCode != "keys_unverified" || !slices.ContainsFunc(events, func(e UpdateStepEvent) bool {
		return strings.Contains(e.Message, "the MaaS gateway was not yet seen to stop accepting the realm")
	}) {
		t.Fatalf("early confirmation: %+v %v", res, err)
	}
	if rec := k.record(t); rec.DropVerified == "" || len(rec.KeysUnverified) != 3 {
		t.Fatalf("record: %+v", rec)
	}
	k.finish(t)
}

// A connected realm an earlier build imported (users rnu-kc-<kind>, keys
// active, nothing recorded as unverified): Set up refuses to go on with it,
// and Clean up lists those users' keys with their own tokens but revokes
// none (the name can be an OpenShift user's), and gives their commands.
func TestKeycloakLegacyRealmKeysListedNotRevoked(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	rec := k.record(t)
	rec.UserScheme = ""
	data, _ := json.Marshal(rec)
	if err := serving.WriteKeycloakRecordForTest(k.u, string(data)); err != nil {
		t.Fatal(err)
	}
	k.idp.keys = map[string][]string{"rnu-kc-org-admin": {"k1"}}
	if res, _ := k.run(t, "setup"); res.Success || !strings.Contains(res.Message, "earlier build") {
		t.Fatalf("setup: %+v", res)
	}
	res, _ := k.run(t, "teardown")
	logs := strings.Join(res.Logs, "\n")
	if res.ErrorCode != "keys_unverified" || !strings.Contains(logs, "1 active key(s) listed, none revoked") || !strings.Contains(logs, "X-MaaS-Username: rnu-kc-org-admin") {
		t.Fatalf("%+v", res)
	}
	if !slices.Contains(k.idp.keys["rnu-kc-org-admin"], "k1") || slices.ContainsFunc(k.idp.events, func(e string) bool { return strings.HasPrefix(e, "revoke ") }) {
		t.Fatalf("a legacy name's key was revoked: %v", k.idp.events)
	}
	if got := k.record(t).KeysUnverified; strings.Join(got, ",") != "rnu-kc-org-admin,rnu-kc-org-member,rnu-kc-no-org" {
		t.Fatalf("record: %v", got)
	}
	k.finish(t)
}

// Two refusals, then the confirming read of the AuthPolicy names the realm
// again: the refusals count for nothing, and one more refusal after the
// policy drops the realm again is not proof either.
func TestKeycloakCleanupReReadSeesTheIssuer(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	issuer := "https://" + k.idp.host + "/realms/rnu-maas-test"
	k.authNotEnforced = true
	k.idp.detachedConfig = []int{http.StatusUnauthorized, http.StatusUnauthorized, http.StatusUnauthorized, http.StatusOK}
	reads := 0
	prev := k.f.onGet
	k.f.onGet = func(key fakeKey, obj map[string]any) {
		// Under the fake's lock: the tenant is read from its objects.
		ten := k.f.objects[fakeKey{gv: "maas.opendatahub.io/v1alpha1", ns: "ai-tenants", plural: "aitenants", name: "models-as-a-service"}]
		if fakePath(key) == kcAuth && ensureMap(ten, "spec")["oidc"] == nil {
			reads++
			k.authKeeps = ""
			if reads == 3 {
				k.authKeeps = issuer
			}
		}
		prev(key, obj)
	}
	res, _ := k.run(t, "teardown")
	if res.ErrorCode != "timeout" || !k.f.has(kcCR) || k.record(t).DropVerified != "" {
		t.Fatalf("verified after the AuthPolicy named the realm again: %+v (reads %d)", res, reads)
	}
}

// A legacy realm's Clean up keeps its names after the realm is deleted: a
// retry lists the same three legacy names only, with the caution that a
// same-named OpenShift user's keys show too, and a full page is "at least".
func TestKeycloakLegacyRealmRetryKeepsTheNames(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	rec := k.record(t)
	rec.UserScheme = ""
	data, _ := json.Marshal(rec)
	if err := serving.WriteKeycloakRecordForTest(k.u, string(data)); err != nil {
		t.Fatal(err)
	}
	var many []string
	for i := range 100 {
		many = append(many, fmt.Sprintf("m%d", i))
	}
	k.idp.keys = map[string][]string{"rnu-kc-org-member": many}
	res, _ := k.run(t, "teardown")
	if res.ErrorCode != "keys_unverified" || k.f.has(kcCR) || !strings.Contains(strings.Join(res.Logs, "\n"), "at least 100 active key(s) listed") ||
		!strings.Contains(res.Message, "Caution: listing the keys of rnu-kc-org-admin, rnu-kc-org-member, rnu-kc-no-org shows every key owned by that user name") ||
		!strings.Contains(strings.Join(res.Logs, "\n"), "# Caution: this lists every key owned by the name rnu-kc-org-admin") ||
		!strings.Contains(res.Message, "revoke only keys you can attribute to the test user (made after the realm was connected)") || strings.Contains(res.Message, "revoke any listed") ||
		!strings.Contains(strings.Join(res.Logs, "\n"), "# rnu-kc-org-admin: list its active keys, then revoke only keys you can attribute") {
		t.Fatalf("first: %+v", res)
	}
	res, _ = k.run(t, "teardown")
	want := "rnu-kc-org-admin,rnu-kc-org-member,rnu-kc-no-org"
	if got := strings.Join(k.record(t).KeysUnverified, ","); res.ErrorCode != "keys_unverified" || got != want {
		t.Fatalf("retry: %s %+v", got, res)
	}
	if st, _ := GetKeycloakStatus(k.u); !strings.HasPrefix(st.KeysCaution, "Caution:") || !strings.Contains(st.CleanupPlan[0], "Caution:") {
		t.Fatalf("status: %+v", st)
	}
	k.finish(t)
	if rec := k.record(t); rec.LegacyUsers || len(rec.KeysUnverified) != 0 {
		t.Fatalf("record: %+v", rec)
	}
}

// The status gives the key commands (and so the confirmation) only when
// its own read of the AuthPolicy succeeded: a failed read hides them.
func TestKeycloakStatusHidesKeyCommandsWithoutAGatewayRead(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" {
		t.Fatalf("%+v", res)
	}
	if st, _ := GetKeycloakStatus(k.u); st.KeysCommands == "" {
		t.Fatalf("verified drop: %+v", st)
	}
	k.f.fail["GET /apis/kuadrant.io/v1/namespaces/openshift-ingress/authpolicies"] = http.StatusInternalServerError
	st, _ := GetKeycloakStatus(k.u)
	if st.KeysCommands != "" || !strings.HasPrefix(st.CleanupPlan[0], "This tool cannot check whether MaaS dropped the realm now; try again") {
		t.Fatalf("failed read: %+v", st)
	}
}

// Keys unverified with no issuer recorded: the status cannot check that
// MaaS dropped the realm, so it gives no commands (and so no confirmation),
// with or without a read of the AuthPolicy; the run refuses a confirmation.
// An issuer Clean up recovers from the tenant's mark is recorded.
func TestKeycloakNoIssuerNoKeyCommands(t *testing.T) {
	// Keycloak still there, the tenant detached without the mark, no
	// issuer recorded: Clean up stops before it deletes anything, gives no
	// commands and does not say MaaS dropped the realm.
	k := newKCCluster(t)
	k.setUp(t)
	rec0 := k.record(t)
	rec0.Issuer, rec0.KeysUnverified = "", []string{"rnu-kc:org-admin"}
	data0, _ := json.Marshal(rec0)
	if err := serving.WriteKeycloakRecordForTest(k.u, string(data0)); err != nil {
		t.Fatal(err)
	}
	k.f.putJSON(kcTenant, `{"metadata":{"name":"models-as-a-service","resourceVersion":"9"},"spec":{},"status":{"tenantNamespace":"models-as-a-service","conditions":[{"type":"Ready","status":"True"}]}}`)
	before := len(k.f.mutations())
	res0, _ := k.run(t, "teardown")
	out0, _ := json.Marshal(res0)
	if res0.ErrorCode != "keys_unverified" || strings.Contains(string(out0), "X-MaaS-Username") || strings.Contains(res0.Message, "no longer accepts the realm") || !k.f.has(kcCR) ||
		slices.ContainsFunc(k.f.mutations()[before:], func(m string) bool { return strings.HasPrefix(m, "DELETE ") }) {
		t.Fatalf("no issuer: %+v %v", res0, k.f.mutations()[before:])
	}

	k = newKCCluster(t)
	k.setUp(t)
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" {
		t.Fatalf("%+v", res)
	}
	rec := k.record(t)
	rec.Issuer = ""
	data, _ := json.Marshal(rec)
	if err := serving.WriteKeycloakRecordForTest(k.u, string(data)); err != nil {
		t.Fatal(err)
	}
	for _, fail := range []bool{false, true} {
		if fail {
			k.f.fail["GET /apis/kuadrant.io/v1/namespaces/openshift-ingress/authpolicies"] = http.StatusInternalServerError
		}
		st, _ := GetKeycloakStatus(k.u)
		if st.KeysCommands != "" || !strings.HasPrefix(st.CleanupPlan[0], "This tool cannot check yet whether MaaS dropped the realm") {
			t.Fatalf("read failed %v: %+v", fail, st)
		}
	}
	delete(k.f.fail, "GET /apis/kuadrant.io/v1/namespaces/openshift-ingress/authpolicies")
	res, err := RunKeycloak(k.u, types.KeycloakRequest{Action: "teardown", ConfirmKeysRevoked: true}, func(UpdateStepEvent) {})
	if err != nil || res.Success || len(k.record(t).KeysUnverified) != 3 {
		t.Fatalf("confirmed without an issuer: %+v %v", res, err)
	}
}

// Clean up records the issuer it recovers from the tenant's mark.
func TestKeycloakCleanupRecordsTheIssuerFromTheMark(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	rec := k.record(t)
	issuer := rec.Issuer
	rec.Issuer = ""
	data, _ := json.Marshal(rec)
	if err := serving.WriteKeycloakRecordForTest(k.u, string(data)); err != nil {
		t.Fatal(err)
	}
	if res, _ := k.run(t, "teardown"); res.ErrorCode != "keys_unverified" || k.record(t).Issuer != issuer {
		t.Fatalf("%+v %+v", res, k.record(t))
	}
	if st, _ := GetKeycloakStatus(k.u); st.KeysCommands == "" {
		t.Fatalf("status: %+v", st)
	}
	k.finish(t)
}

// MaaS writes a tenant's spec.oidc into its gateway only when it reconciles
// an access policy: with none, Set up refuses before it writes anything, and
// a failed read of them refuses too.
func TestKeycloakSetupNeedsAnAccessPolicy(t *testing.T) {
	k := newKCCluster(t)
	k.f.mu.Lock()
	ak, _ := parseFakePath(kcAccess)
	delete(k.f.objects, ak)
	k.f.mu.Unlock()
	// Writes apart from this tool's activity and records (ConfigMaps).
	kcWrites := func(writes []string) []string {
		return slices.DeleteFunc(writes, func(w string) bool { return strings.HasSuffix(w, "/configmaps") })
	}
	res, writes := k.setupWrites(t)
	if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, "MaaS adds a sign-in to its gateway only once it has an access policy: publish a model through MaaS first") || len(kcWrites(writes)) != 0 {
		t.Fatalf("%+v %v", res, writes)
	}
	k.f.fail["GET /apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/maasauthpolicies"] = http.StatusForbidden
	if res, writes := k.setupWrites(t); res.Success || !strings.Contains(res.Message, "Cannot read MaaS's access policies") || len(kcWrites(writes)) != 0 {
		t.Fatalf("%+v %v", res, writes)
	}
}

// The access policy goes while Set up runs and maas-controller leaves the
// AuthPolicy as it is: the wait for the realm says why.
func TestKeycloakSetupTimeoutSaysWhyWithoutAnAccessPolicy(t *testing.T) {
	k := newKCCluster(t)
	k.authFrozen = true
	prev := k.f.beforeServe
	k.f.beforeServe = func(method, path string) {
		prev(method, path)
		if method == http.MethodPatch && path == kcTenant {
			ak, _ := parseFakePath(kcAccess)
			delete(k.f.objects, ak)
		}
	}
	res, _ := k.run(t, "setup")
	if res.ErrorCode != "timeout" || !strings.Contains(res.Message, "did not take the realm") || !strings.Contains(res.Message, "publish a model through MaaS first") || strings.Contains(res.Message, "Check the tenant's conditions") {
		t.Fatalf("%+v", res)
	}
}

// All access policies gone when Clean up removes the realm: maas-controller
// leaves the AuthPolicy with the realm, so Clean up never claims the drop,
// keeps Keycloak and says what makes MaaS re-apply its gateway policy.
func TestKeycloakCleanupWithoutAnAccessPolicy(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.authFrozen = true
	// The AuthPolicy as maas-controller last wrote it, with the realm.
	k.f.putJSON(kcAuth, `{"metadata":{"labels":{"app.kubernetes.io/managed-by":"maas-controller"}},"spec":{"targetRef":{"kind":"Gateway","name":"maas-default-gateway"},`+
		`"defaults":{"rules":{"authentication":{"oidc-identities":{"jwt":{"issuerUrl":"https://`+k.idp.host+`/realms/rnu-maas-test"}}}}}},"status":{"conditions":[{"type":"Enforced","status":"True"}]}}`)
	k.f.mu.Lock()
	ak, _ := parseFakePath(kcAccess)
	delete(k.f.objects, ak)
	k.f.mu.Unlock()
	res, _ := k.run(t, "teardown")
	if res.ErrorCode != "timeout" || !strings.Contains(res.Message, "MaaS has not re-applied its gateway policy") || !strings.Contains(res.Message, "Publishing or unpublishing a model through MaaS makes it do so") {
		t.Fatalf("%+v", res)
	}
	if rec := k.record(t); !k.f.has(kcCR) || rec.DropVerified != "" || len(rec.KeysUnverified) != 3 || rec.AuthIssuerPending == "" {
		t.Fatalf("record: %+v", rec)
	}
}

// The issuer counts in each place an AuthPolicy holds its rules: spec.rules,
// spec.defaults.rules (where maas-controller writes it on RHOAI 3.7) and
// spec.overrides.rules.
func TestKeycloakGatewayAuthRuleShapes(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	issuer := "https://" + k.idp.host + "/realms/rnu-maas-test"
	k.f.putJSON(kcTenant, `{"metadata":{"name":"models-as-a-service","resourceVersion":"9"},"spec":{},"status":{"tenantNamespace":"models-as-a-service","conditions":[{"type":"Ready","status":"True"}]}}`)
	k.authFrozen = true
	jwt := `{"authentication":{"oidc-identities":{"jwt":{"issuerUrl":"` + issuer + `"}}}}`
	for shape, spec := range map[string]string{
		"rules":     `"rules":` + jwt,
		"defaults":  `"defaults":{"rules":` + jwt + `}`,
		"overrides": `"overrides":{"rules":` + jwt + `}`,
		"none":      `"defaults":{"rules":{"authentication":{"api-keys":{}}}}`,
	} {
		k.f.putJSON(kcAuth, `{"metadata":{"labels":{"app.kubernetes.io/managed-by":"maas-controller"}},"spec":{"targetRef":{"kind":"Gateway","name":"maas-default-gateway"},`+spec+`}}`)
		st, err := GetKeycloakStatus(k.u)
		if err != nil || st.GatewayNamesRealm != (shape != "none") {
			t.Fatalf("%s: %v %v", shape, st.GatewayNamesRealm, err)
		}
	}
}

// maas-api's namespace goes into the manual commands: one that is not a
// DNS-1123 label, or cannot be read, gives no commands, in the Clean up
// result and in the status, and says so.
func TestKeycloakKeyCommandsNeedAUsableInfraNamespace(t *testing.T) {
	const tc = "/apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/maastenantconfigs/default-tenant"
	for name, setBad := range map[string]func(k *kcCluster){
		"invalid":    func(k *kcCluster) { k.f.putJSON(tc, `{"status":{"infraNamespace":"x; touch /tmp/pwned"}}`) },
		"unreadable": func(k *kcCluster) { k.f.fail["GET "+tc] = http.StatusForbidden },
	} {
		k := newKCCluster(t)
		k.setUp(t)
		setBad(k)
		res, _ := k.run(t, "teardown")
		out, _ := json.Marshal(res)
		// Without the commands no confirmation is offered: the blocker and Clean up again lead, not "One step left".
		if res.ErrorCode != "keys_unverified" || strings.Contains(string(out), "pwned") || strings.Contains(string(out), "port-forward") ||
			!strings.HasPrefix(res.Message, "Not finished: ") || !strings.Contains(res.Message, "the commands that list them cannot be given") ||
			!strings.Contains(res.Message, "Run Clean up again once that is fixed") || strings.Contains(res.Message, "One step left") {
			t.Fatalf("%s result: %+v", name, res)
		}
		st, _ := GetKeycloakStatus(k.u)
		if st.KeysCommands != "" || !strings.Contains(st.CleanupPlan[0], "cannot be shown") {
			t.Fatalf("%s status: %+v", name, st)
		}
	}
}

// A refused read of the access policies is said by its status only: the
// API server's text (a user name, anything it quotes) stays out of the
// result and the stream, and the error still classifies.
func TestKeycloakAccessPolicyReadErrorIsNotEchoed(t *testing.T) {
	k := newKCCluster(t)
	const path = "GET /apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/maasauthpolicies"
	k.f.fail[path] = http.StatusForbidden
	k.f.failMessage[path] = `maasauthpolicies is forbidden: User "alice-secret-user" cannot list MARKER-7f3a`
	res, events := k.run(t, "setup")
	out, _ := json.Marshal([]any{res, events})
	if res.Success || res.ErrorCode == "" || strings.Contains(string(out), "alice-secret-user") || strings.Contains(string(out), "MARKER-7f3a") || !strings.Contains(res.Message, "HTTP 403") {
		t.Fatalf("%s", out)
	}
	st, _ := GetKeycloakStatus(k.u)
	if so, _ := json.Marshal(st); strings.Contains(string(so), "alice-secret-user") || strings.Contains(string(so), "MARKER-7f3a") {
		t.Fatalf("status: %s", so)
	}
}

// The two-refusal fallback needs a baseline: the gateway already refused
// the probe user's token before the realm was removed, so refusals after
// it prove nothing and the drop stays unverified.
func TestKeycloakRefusalsNeedABaseline(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.authNotEnforced = true
	k.idp.configStatus = http.StatusUnauthorized
	k.idp.detachedConfig = []int{http.StatusUnauthorized}
	res, _ := k.run(t, "teardown")
	if res.ErrorCode != "timeout" || k.record(t).DropVerified != "" || !k.f.has(kcCR) {
		t.Fatalf("%+v %+v", res, k.record(t))
	}
}
