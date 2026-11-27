package cluster

import (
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
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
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
		writeJSON(w, map[string]any{"issuer": issuer})
	case r.URL.Path == "/realms/rnu-maas-test/protocol/openid-connect/token":
		_ = r.ParseForm()
		user := r.PostForm.Get("username")
		key := map[string]string{"rnu-kc-org-admin": "password-org-admin", "rnu-kc-org-member": "password-org-member", "rnu-kc-no-org": "password-no-org"}[user]
		if r.PostForm.Get("grant_type") != "password" || r.PostForm.Get("client_id") != serving.KeycloakClientID || r.PostForm.Get("client_secret") != idp.secret("client-secret") || key == "" || r.PostForm.Get("password") != idp.secret(key) {
			w.WriteHeader(http.StatusUnauthorized)
			writeJSON(w, map[string]any{"error": "invalid_grant"})
			return
		}
		claims := map[string]any{"iss": issuer, "azp": serving.KeycloakClientID, "aud": []any{serving.KeycloakClientID, "account"}, "token_use": "access",
			"preferred_username": user, "email_verified": true, "groups": []any{"maas-users"}}
		if user != "rnu-kc-no-org" {
			claims["org_id"], claims["org_name"] = "7c1e5f0a-2b3d-4e6f-8a9b-0c1d2e3f4a5b", "rnu-test-org"
		}
		if user == "rnu-kc-org-admin" {
			claims["roles"] = []any{"admins"}
		}
		tok := jwtOf(claims)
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
		if user == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		idp.mu.Lock()
		defer idp.mu.Unlock()
		switch {
		case r.URL.Path == "/maas-api/v1/models":
			writeJSON(w, map[string]any{"data": []any{map[string]any{"id": "qwen"}}})
		case r.URL.Path == "/maas-api/v1/api-keys/search" && r.Method == http.MethodPost:
			if idp.searchStatus != 0 {
				w.WriteHeader(idp.searchStatus)
				return
			}
			data := []any{}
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
}

func newKCCluster(t *testing.T) *kcCluster {
	t.Helper()
	f, sa := newResourceFake(t)
	t.Setenv("NAMESPACE", "rhoai-nightly-updater")
	k := &kcCluster{f: f, sa: sa, reads: map[string]int{}}
	k.idp = newKCIdP(t, f)
	k.u = userClientOf(sa, fakeUserToken)
	k.u.SetUsername("kube:admin")
	f.groups = map[string]string{"/apis/k8s.keycloak.org": `{"name":"k8s.keycloak.org","versions":[{"version":"v2beta1"},{"version":"v2alpha1"}],"preferredVersion":{"version":"v2beta1"}}`}
	f.putJSON(kcTenant, `{"metadata":{"name":"models-as-a-service","resourceVersion":"7"},"spec":{},"status":{"tenantNamespace":"models-as-a-service","conditions":[{"type":"Ready","status":"True"}]}}`)
	f.putJSON(kcGateway, `{"spec":{"listeners":[{"name":"https","hostname":"`+k.idp.host+`"}]},"status":{"conditions":[{"type":"Programmed","status":"True"}]}}`)
	f.putJSON(kcAuth, `{"metadata":{"labels":{"app.kubernetes.io/managed-by":"maas-controller"}},"spec":{"targetRef":{"kind":"Gateway","name":"maas-default-gateway"},"defaults":{"rules":{"authentication":{"api-keys":{},"openshift-identities":{"kubernetesTokenReview":{}}}}}}}`)
	f.putJSON("/apis/packages.operators.coreos.com/v1/namespaces/openshift-marketplace/packagemanifests/rhbk-operator", `{"metadata":{"labels":{"catalog":"redhat-operators"}},
		"status":{"packageName":"rhbk-operator","catalogSource":"redhat-operators","catalogSourceNamespace":"openshift-marketplace","defaultChannel":"stable-v26.6",
		"channels":[{"name":"stable-v26.6","currentCSV":"rhbk-operator.v26.6.9-opr.2","currentCSVDesc":{"version":"26.6.9-opr.2","installModes":[{"type":"OwnNamespace","supported":true},{"type":"AllNamespaces","supported":false}]}}]}}`)
	f.putJSON(kcCSV, `{"status":{"phase":"Succeeded"}}`)
	f.listOnGet = map[string]bool{"authpolicies": true}
	f.onGet = func(key fakeKey, obj map[string]any) {
		path := fakePath(key)
		k.reads[path]++
		status := ensureMap(obj, "status")
		switch path {
		case kcSub:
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
			}
		case kcImport:
			if k.reads[path] >= 2 {
				status["conditions"] = []any{map[string]any{"type": "Done", "status": "True"}}
				k.note("realm done")
			}
		case kcAuth:
			ten := f.objects[fakeKey{gv: "maas.opendatahub.io/v1alpha1", ns: "ai-tenants", plural: "aitenants", name: "models-as-a-service"}]
			oidc, _ := ensureMap(ten, "spec")["oidc"].(map[string]any)
			auth := ensureMap(ensureMap(ensureMap(ensureMap(obj, "spec"), "defaults"), "rules"), "authentication")
			if iss, _ := oidc["issuerUrl"].(string); iss != "" {
				auth["oidc-identities"] = map[string]any{"jwt": map[string]any{"issuerUrl": iss}}
				k.note("auth has issuer")
			} else {
				k.note("auth without issuer")
			}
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
	if strings.Join(k.seen, ",") != "auth without issuer,db ready,keycloak ready,realm done,auth has issuer" && strings.Join(k.seen, ",") != "db ready,keycloak ready,realm done,auth has issuer" {
		t.Fatalf("observed: %v", k.seen)
	}
	// Each create came after the read that showed what it needs ready.
	reqs := k.f.requests
	firstAfter := func(req string) int { return slices.Index(reqs, req) }
	if firstAfter("POST "+kcAPI+"/keycloaks") < lastIndex(reqs, "GET "+kcDB) || firstAfter("POST "+kcAPI+"/keycloakrealmimports") < lastIndex(reqs, "GET "+kcCR) || firstAfter("PATCH "+kcTenant) < firstAfter("DELETE "+kcImport) {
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

func lastIndex(list []string, s string) int {
	for i := len(list) - 1; i >= 0; i-- {
		if list[i] == s {
			return i
		}
	}
	return -1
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
// the namespace and the operator.
func TestKeycloakCleanupOrder(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.keys = map[string][]string{"rnu-kc-org-admin": {"k1", "k2"}, "rnu-kc-no-org": {"k3"}}
	before := len(k.f.mutations())
	res, events := k.run(t, "teardown")
	if !res.Success {
		t.Fatalf("teardown: %s\n%s", res.Message, strings.Join(res.Logs, "\n"))
	}
	if len(k.idp.keys["rnu-kc-org-admin"])+len(k.idp.keys["rnu-kc-no-org"]) != 0 {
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
		if e.Step == "keycloak-keys" && e.Status == "success" && revokeStep < 0 {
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
	if rec := k.record(t); !rec.Empty() || rec.Issuer != "" {
		t.Fatalf("record: %+v", rec)
	}
	if !strings.Contains(res.Message, "oc delete namespace "+serving.KeycloakNamespace) {
		t.Fatalf("message: %s", res.Message)
	}
	k.assertOnlyTheUsersToken(t)
}

// A self-revocation that fails does not stop Clean up: the step says which
// keys may be left and gives the admin's commands, which name the risk of
// sending an OpenShift token to the gateway.
func TestKeycloakCleanupSelfRevocationFallback(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.idp.keys = map[string][]string{"rnu-kc-org-member": {"k9"}}
	k.idp.searchStatus = http.StatusNotFound
	res, events := k.run(t, "teardown")
	if !res.Success || !strings.Contains(res.Message, "rnu-kc-org-member") {
		t.Fatalf("teardown: %+v", res)
	}
	var detail string
	for _, e := range events {
		if e.Step == "keycloak-keys" && e.Detail != "" {
			detail = e.Detail
		}
	}
	if !strings.Contains(detail, "oc whoami -t") || !strings.Contains(detail, "/maas-api/v1/api-keys/search") || !strings.Contains(detail, "SECURITY.md") {
		t.Fatalf("detail: %q", detail)
	}
	if k.f.has(kcCR) || ensureMap(k.f.get(kcTenant), "spec")["oidc"] != nil {
		t.Fatal("Clean up stopped after the failed revocation")
	}
	k.assertOnlyTheUsersToken(t)
}

// A spec.oidc that carries the mark but names another issuer is left as it
// is, with the client secret's copy it may name; the rest is deleted.
func TestKeycloakCleanupLeavesDriftedOIDC(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	mergePatch(k.f.get(kcTenant), map[string]any{"spec": map[string]any{"oidc": map[string]any{"issuerUrl": "https://other.example.com/realms/x"}}})
	before := len(k.f.mutations())
	res, events := k.run(t, "teardown")
	if !res.Success || !strings.Contains(res.Message, "other.example.com") {
		t.Fatalf("teardown: %+v", res)
	}
	muts := k.f.mutations()[before:]
	if slices.Contains(muts, "PATCH "+kcTenant) || slices.Contains(muts, "DELETE "+kcTenantSec) || !slices.Contains(muts, "DELETE "+kcCR) {
		t.Fatalf("writes: %v", muts)
	}
	if lastStatus(events, "keycloak-tenant") != "skipped" || lastStatus(events, "keycloak-keys") != "skipped" {
		t.Fatalf("events: %+v", events)
	}
	if ensureMap(k.f.get(kcTenant), "spec")["oidc"] == nil {
		t.Fatal("the changed spec.oidc was removed")
	}
}

// Nothing is deleted but the object Set up recorded: an object of the same
// name made since (another UID) is kept, and Clean up says so.
func TestKeycloakCleanupDeletesOnlyByRecordedUID(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.f.putJSON(kcDBSvc, `{"metadata":{"uid":"someone-elses"},"spec":{"type":"ClusterIP"}}`)
	res, _ := k.run(t, "teardown")
	if !res.Success || !strings.Contains(res.Message, "Service keycloak-db in "+serving.KeycloakNamespace+" (another object of that name now)") {
		t.Fatalf("teardown: %+v", res)
	}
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

// Check answers decoded claims next to MaaS's requirements and the models
// call's status; the token, the passwords and the client secret are not in
// its answer.
func TestKeycloakCheckNeverReturnsTheToken(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	for _, user := range []string{"rnu-kc-org-admin", "rnu-kc-org-member", "rnu-kc-no-org"} {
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
	if _, err := RevealKeycloakPassword(k.u, "rnu-kc-no-org"); err == nil {
		t.Fatal("a password was read before Set up")
	}
	k.setUp(t)
	pw, err := RevealKeycloakPassword(k.u, "rnu-kc-no-org")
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
	if _, err := CheckKeycloakUser(k.sa, "rnu-kc-no-org"); !errors.Is(err, authz.ErrNotUserClient) {
		t.Fatalf("check: %v", err)
	}
	if _, err := RevealKeycloakPassword(k.sa, "rnu-kc-no-org"); !errors.Is(err, authz.ErrNotUserClient) {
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
	if annotationOf(k.f.get(kcCR), record.CreateIDAnnotation) == "" {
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
