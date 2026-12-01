package serving

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Test sign-in (Keycloak): a Red Hat build of Keycloak (RHBK) this tool runs
// as a test identity provider for MaaS's external OIDC sign-in
// (models-as-a-service rhoai-3.7-ea.1
// docs/content/advanced-administration/external-oidc.md, a Tech Preview).
// It is a test identity provider, not a supported production setup: the
// password grant is lab-only (external-oidc.md "password grant in lab
// environments"), and MaaS documents only the community operator's Keycloak.
//
// Every step follows the live spike on RHOAI 3.7.0-ea.1 with RHBK 26.6
// (2026-11-26): RHBK from redhat-operators on the catalog's default channel
// in its own namespace (it supports OwnNamespace and SingleNamespace only),
// a PostgreSQL StatefulSet with a volume (a realm import runs once, so the
// data must outlive a restart), the Keycloak CR with no hostname and
// ingress class openshift-default (the operator then names the host and
// OpenShift publishes it as an edge Route on the router's certificate), a
// KeycloakRealmImport whose passwords and client secret come from a Secret
// (spec.placeholders), and the tenant's spec.oidc.
//
// Every cluster read and change runs with the signed-in cluster-admin's own
// token; the ServiceAccount reads only this tool's record (SECURITY.md,
// "Test sign-in (Keycloak)"). The admin's OpenShift token never goes to the
// MaaS gateway: API keys are revoked with each test user's own Keycloak
// token.

const (
	// KeycloakNamespace holds the operator and everything else this tool
	// runs for the test sign-in, except the client secret's copy in the
	// tenant's namespace.
	KeycloakNamespace = "rhoai-nightly-updater-keycloak"
	keycloakGroup     = "k8s.keycloak.org"
	// keycloakCRName is the Keycloak CR; the operator names its Ingress
	// <name>-ingress and its host <name>-ingress-<namespace>.<apps domain>.
	keycloakCRName    = "keycloak"
	keycloakImportCR  = "rnu-maas-test"
	keycloakRealm     = "rnu-maas-test"
	KeycloakClientID  = "rnu-maas-test"
	keycloakDBName    = "keycloak-db"
	keycloakDBSecret  = "keycloak-db-secret"
	keycloakDBUser    = "keycloak"
	keycloakDatabase  = "keycloak"
	keycloakDBStorage = "2Gi"
	// keycloakRealmSecret holds the client secret and the test users'
	// passwords, which the realm import reads as placeholders.
	keycloakRealmSecret     = "keycloak-realm-secrets"
	keycloakClientSecretKey = "client-secret"
	// keycloakTenantSecret is the copy of the client secret in the tenant's
	// namespace that spec.oidc.clientSecretRef names (credentials.go of
	// ai-gateway-controller reads it there, for the consumer portal).
	keycloakTenantSecret = "rhoai-nightly-updater-keycloak-client"
	keycloakSubName      = "rhbk-operator"
	keycloakPackage      = "rhbk-operator"
	keycloakSource       = "redhat-operators"
	// KeycloakIssuerAnnotation is this tool's mark on the AITenant: the
	// issuer it set in spec.oidc, written in the same patch. Clean up
	// clears spec.oidc only while the mark and the live issuerUrl are both
	// this tool's issuer.
	KeycloakIssuerAnnotation = "rhoai-nightly-updater/keycloak-issuer"
	KeycloakRecordKey        = "keycloak"
	keycloakRecordManager    = "rhoai-nightly-updater-keycloak-record"
	keycloakOrgName          = "rnu-test-org"
	keycloakTokenPurpose     = "access"
	keycloakTokenPurposeKey  = "token_use"
	keycloakUsersGroup       = "maas-users"
	// KeycloakTrustTicket is the RHOAI issue for an issuer whose certificate
	// MaaS's gateway does not trust (no CA field in spec.oidc).
	KeycloakTrustTicket = "RHOAIENG-103684"
	keycloakAITenant    = "models-as-a-service"
)

// keycloakOperator installs RHBK as the spike did: its own namespace with an
// OwnNamespace OperatorGroup and Subscription rhbk-operator on the
// catalog's default channel, read from the PackageManifest at run time.
var keycloakOperator = envkit.OperatorSpec{
	ID: "rhbk", Title: "Red Hat build of Keycloak operator", Pkg: keycloakPackage,
	SubName: keycloakSubName, SubNames: []string{keycloakSubName}, Namespace: KeycloakNamespace,
	Source: keycloakSource, Group: KeycloakNamespace, OwnNamespace: true, API: keycloakGroup,
}

// keycloakTestUser is one of the realm's test users.
//
// MaaS keys an API key to a user name only, with no issuer: the gateway's
// AuthPolicy sends preferred_username (else sub) of an OIDC token as the
// user name, the same header an OpenShift token's TokenReview user name
// fills (models-as-a-service rhoai-3.7-ea.1
// maas-controller/pkg/controller/maas/maasauthpolicy_controller.go L395-403
// celUsername and L1249-1272 X-MaaS-Username; maas-api/db/schema/
// 0001_create_api_keys.up.sql L7 username TEXT; spec.oidc has no username
// claim or prefix field, maas-controller/api/maas/v1alpha1/tenant_types.go
// L85-158). So each test user's name holds a ":", which an OpenShift User
// cannot have unless it starts with "b64:" (openshift/oauth-apiserver
// release-4.22 pkg/user/apis/user/validation/validation.go L79, through
// apiserver-library-go pkg/apivalidation/uservalidation.go L14): no
// OpenShift user signs in to MaaS with a test user's name and owns its
// keys. MaaS takes the name as it is: the header and the verified identity
// are checked for presence and length only (maas-api/internal/token/
// handler.go L83-100, identity.go L209), subscriptions match user names
// exactly (maassubscription_types.go L109-112), and TokenReview names such
// as system:serviceaccount:<ns>:<name> already carry ":". Keycloak refuses
// ":" in a user name only through its username-prohibited-characters
// validator (release/26.6 UsernameProhibitedCharactersValidator.java L44),
// which this realm's user profile replaces with a pattern that allows only
// rnu-kc:<kind>; editUsernameAllowed and registrationAllowed are off. Each email keeps a plain
// local part, since ":" is not allowed there unquoted.
type keycloakTestUser struct {
	Username, Kind, Key, Description string
	First, Last                      string
	Org, Admin                       bool
}

// keycloakUserPrefix starts every test user's name: "rnu-kc:" + Kind.
const keycloakUserPrefix = "rnu-kc:"

var keycloakUsers = []keycloakTestUser{
	{keycloakUserPrefix + "org-admin", "org-admin", "password-org-admin", "In the test organization, with the role admins (MaaS's organization admin)", "Org", "Admin", true, true},
	{keycloakUserPrefix + "org-member", "org-member", "password-org-member", "In the test organization, without a role", "Org", "Member", true, false},
	{keycloakUserPrefix + "no-org", "no-org", "password-no-org", "In no organization: MaaS sees a plain user", "No", "Org", false, false},
}

// keycloakLegacyName is u's name in a realm an earlier build (an alpha.4
// candidate) imported: rnu-kc-<kind>, a name an OpenShift user can have.
func keycloakLegacyName(u keycloakTestUser) string { return "rnu-kc-" + u.Kind }

// keycloakIsLegacyName: name is one of the three earlier test user names.
func keycloakIsLegacyName(name string) bool {
	for _, u := range keycloakUsers {
		if keycloakLegacyName(u) == name {
			return true
		}
	}
	return false
}

// keycloakNamespaceTerminating is why Set up refuses while the tool's
// namespace is being deleted, in the run and in the status.
const keycloakNamespaceTerminating = "Namespace " + KeycloakNamespace + " is being deleted. Set up again once it is gone."

// keycloakLegacyRealmReason is why Set up refuses a realm an earlier build
// imported (keycloakLegacyRealm), in the run and in the status.
const keycloakLegacyRealmReason = "The realm was imported by an earlier build of this tool, whose test users are named rnu-kc-<kind> (a name an OpenShift user can also have). Clean up, then set up again."

// keycloakLegacyRealm: the recorded realm was imported by an earlier build,
// so its test users have the legacy names, or a Clean up of such a realm
// still has their keys to verify. A record without UserScheme was written
// by a build from main, whose realms always had the legacy names: realms
// with rnu-kc:<kind> users were only made by builds that also record
// UserScheme.
func keycloakLegacyRealm(rec KeycloakRecord) bool {
	if rec.UserScheme != "" {
		return false
	}
	if rec.RealmDone || rec.RealmImportUID != "" || rec.LegacyUsers {
		return true
	}
	return slices.ContainsFunc(rec.KeysUnverified, keycloakIsLegacyName)
}

// keycloakLegacyCaution warns about the legacy names among names: MaaS owns
// keys by user name alone, so their listing also shows the keys of an
// OpenShift user of the same name ("" without such names).
func keycloakLegacyCaution(names []string) string {
	var legacy []string
	for _, n := range names {
		if keycloakIsLegacyName(n) {
			legacy = append(legacy, n)
		}
	}
	if len(legacy) == 0 {
		return ""
	}
	return "Caution: listing the keys of " + strings.Join(legacy, ", ") + " shows every key owned by that user name, so the keys of an OpenShift user of the same name appear too (MaaS owns keys by user name alone). Revoke only keys created after the realm was connected (this tool did not record that time) that you know a test user made."
}

// keycloakEmail is a test user's email: its kind under "rnu-kc-".
func keycloakEmail(u keycloakTestUser) string {
	return "rnu-kc-" + u.Kind + "@example.com"
}

func keycloakUser(name string) (keycloakTestUser, bool) {
	for _, u := range keycloakUsers {
		if u.Username == name {
			return u, true
		}
	}
	return keycloakTestUser{}, false
}

// KeycloakUsers lists the realm's test users.
func KeycloakUsers() []types.KeycloakUser {
	out := make([]types.KeycloakUser, 0, len(keycloakUsers))
	for _, u := range keycloakUsers {
		out = append(out, types.KeycloakUser{Username: u.Username, Kind: u.Kind, Description: u.Description, PasswordCommand: KeycloakPasswordCommand(u.Username)})
	}
	return out
}

// ValidateKeycloakUser refuses a name that is not one of the test users.
func ValidateKeycloakUser(name string) string {
	if _, ok := keycloakUser(name); !ok {
		return "user must be " + keycloakUsers[0].Username + ", " + keycloakUsers[1].Username + " or " + keycloakUsers[2].Username
	}
	return ""
}

// ValidateKeycloakRequest refuses an unknown action.
func ValidateKeycloakRequest(req types.KeycloakRequest) string {
	if req.Action != "setup" && req.Action != "teardown" {
		return "action must be setup or teardown"
	}
	return ""
}

// --- record (snapshot key "keycloak") -------------------------------------

// KeycloakRecord is what the test sign-in's Set up created, by UID: Clean
// up deletes only these objects. The namespace and the operator's
// Subscription are recorded too, but Clean up keeps them, like the tool's
// other prerequisite operators.
type KeycloakRecord struct {
	NamespaceUID    string `json:"namespaceUID,omitempty"`
	SubscriptionUID string `json:"subscriptionUID,omitempty"`
	DBSecretUID     string `json:"dbSecretUID,omitempty"`
	RealmSecretUID  string `json:"realmSecretUID,omitempty"`
	DBUID           string `json:"dbUID,omitempty"`
	DBServiceUID    string `json:"dbServiceUID,omitempty"`
	KeycloakUID     string `json:"keycloakUID,omitempty"`
	// KeycloakAPI is the k8s.keycloak.org version the CR was created at ("v2beta1").
	KeycloakAPI    string `json:"keycloakAPI,omitempty"`
	RealmImportUID string `json:"realmImportUID,omitempty"`
	// RealmDone: the realm was imported (its import CR is then deleted).
	RealmDone bool   `json:"realmDone,omitempty"`
	OrgID     string `json:"orgID,omitempty"`
	Issuer    string `json:"issuer,omitempty"`
	// TrustWarning: the issuer's certificate failed the public trust check
	// at Set up.
	TrustWarning    string `json:"trustWarning,omitempty"`
	TenantNamespace string `json:"tenantNamespace,omitempty"`
	TenantSecretUID string `json:"tenantSecretUID,omitempty"`
	// TenantPatched: this tool set spec.oidc and its mark.
	TenantPatched bool `json:"tenantPatched,omitempty"`
	// WasConnected: the tenant accepted the realm's tokens at some point,
	// so test users may have made MaaS API keys. It stays until Clean up
	// verified their revocation (or the admin confirmed it).
	WasConnected bool `json:"wasConnected,omitempty"`
	// KeysUnverified are the test users whose keys Clean up could not
	// verify as revoked.
	KeysUnverified []string `json:"keysUnverified,omitempty"`
	// AuthIssuerPending is the issuer Clean up removed from spec.oidc and
	// has not yet seen leave the gateway's AuthPolicy: every Clean up waits
	// for that before it deletes Keycloak.
	AuthIssuerPending string `json:"authIssuerPending,omitempty"`
	// DropVerified is the issuer a Clean up saw the MaaS gateway stop
	// accepting, with evidence beyond its AuthPolicy's spec
	// (keycloakWaitGatewayDrop); Set up clears it when it connects the
	// realm. The admin's confirmation of the keys counts only with it.
	DropVerified string `json:"dropVerified,omitempty"`
	// UserScheme is the prefix of the realm's test user names
	// (keycloakUserPrefix); a realm an earlier build imported has none and
	// its users are named rnu-kc-<kind> (keycloakLegacyName).
	UserScheme string `json:"userScheme,omitempty"`
	// LegacyUsers: Clean up found a realm with the legacy names; it stays
	// until the keys are no longer unverified, so a retry after the realm
	// is deleted still uses those names.
	LegacyUsers bool   `json:"legacyUsers,omitempty"`
	At          string `json:"at,omitempty"`
	By          string `json:"by,omitempty"`
}

// Empty: nothing Clean up removes is recorded (the namespace and the
// Subscription stay).
func (r KeycloakRecord) Empty() bool {
	return r.DBSecretUID == "" && r.RealmSecretUID == "" && r.DBUID == "" && r.DBServiceUID == "" && r.KeycloakUID == "" &&
		r.RealmImportUID == "" && r.TenantSecretUID == "" && !r.TenantPatched && !r.WasConnected && len(r.KeysUnverified) == 0 && r.AuthIssuerPending == ""
}

// ReadKeycloakRecord reads the record (zero when there is none).
func ReadKeycloakRecord(c *kube.Client) (KeycloakRecord, error) {
	var rec KeycloakRecord
	raw, err := record.ReadSnapshotKey(c, KeycloakRecordKey)
	if err != nil {
		return rec, fmt.Errorf("read this tool's record of its test sign-in: %w", err)
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return rec, fmt.Errorf("parse this tool's record of its test sign-in: %w", err)
		}
	}
	return rec, nil
}

func writeKeycloakRecord(c *kube.Client, rec KeycloakRecord) error {
	rec.At, rec.By = kube.NowRFC3339(), kube.GetUser(c)
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := record.WriteSnapshotKey(c, KeycloakRecordKey, keycloakRecordManager, string(data)); err != nil {
		return fmt.Errorf("record this tool's test sign-in: %w", err)
	}
	return nil
}

// --- the objects -------------------------------------------------------------

// newKeycloakSecret is a generated secret value: 24 random bytes, hex.
func newKeycloakSecret() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// newKeycloakOrgID is the test organization's ID: a random version 4 UUID
// in the lowercase canonical form MaaS requires of org_id (invalid_org_id,
// maasauthpolicy_controller.go).
func newKeycloakOrgID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

func keycloakLabels() map[string]any {
	l := envkit.ToolLabels()
	l["app.kubernetes.io/part-of"] = "rhoai-nightly-updater-keycloak"
	return l
}

// keycloakDBLabels select the database's pod.
func keycloakDBLabels() map[string]any {
	return map[string]any{"app": keycloakDBName}
}

func keycloakSecretObject(ns, name string, data map[string]string) map[string]any {
	sd := map[string]any{}
	for k, v := range data {
		sd[k] = v
	}
	return map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata":   map[string]any{"name": name, "namespace": ns, "labels": keycloakLabels()},
		"stringData": sd,
	}
}

// keycloakDBObject is the spike's PostgreSQL StatefulSet: RHOAI's own
// postgresql-16 image (maasPOCImage), a 2Gi volume that is deleted with the
// StatefulSet (persistentVolumeClaimRetentionPolicy.whenDeleted Delete, so
// Clean up deletes no PVC itself), no security context (OpenShift's
// restricted SCC sets it, as for MaaS's development database).
func keycloakDBObject(image string) map[string]any {
	env := func(name, key string) map[string]any {
		return map[string]any{"name": name, "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": keycloakDBSecret, "key": key}}}
	}
	return map[string]any{
		"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": map[string]any{"name": keycloakDBName, "namespace": KeycloakNamespace, "labels": keycloakLabels()},
		"spec": map[string]any{
			"serviceName":                          keycloakDBName,
			"replicas":                             1,
			"persistentVolumeClaimRetentionPolicy": map[string]any{"whenDeleted": "Delete", "whenScaled": "Retain"},
			"selector":                             map[string]any{"matchLabels": keycloakDBLabels()},
			"template": map[string]any{
				"metadata": map[string]any{"labels": keycloakDBLabels()},
				"spec": map[string]any{
					"containers": []any{map[string]any{
						"name":  "postgresql",
						"image": image,
						"env": []any{
							env("POSTGRESQL_USER", "username"),
							env("POSTGRESQL_PASSWORD", "password"),
							map[string]any{"name": "POSTGRESQL_DATABASE", "value": keycloakDatabase},
						},
						"ports":        []any{map[string]any{"containerPort": 5432}},
						"volumeMounts": []any{map[string]any{"name": "data", "mountPath": "/var/lib/pgsql/data"}},
						"resources": map[string]any{
							"requests": map[string]any{"cpu": "100m", "memory": "256Mi"},
							"limits":   map[string]any{"memory": "512Mi"},
						},
						"readinessProbe": map[string]any{
							"exec":                map[string]any{"command": []any{"/usr/libexec/check-container"}},
							"initialDelaySeconds": 5,
							"periodSeconds":       5,
						},
					}},
				},
			},
			"volumeClaimTemplates": []any{map[string]any{
				"metadata": map[string]any{"name": "data"},
				"spec": map[string]any{
					"accessModes": []any{"ReadWriteOnce"},
					"resources":   map[string]any{"requests": map[string]any{"storage": keycloakDBStorage}},
				},
			}},
		},
	}
}

// keycloakDBServiceObject: ClusterIP only, never a LoadBalancer.
func keycloakDBServiceObject() map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": keycloakDBName, "namespace": KeycloakNamespace, "labels": keycloakLabels()},
		"spec": map[string]any{
			"type":     "ClusterIP",
			"selector": keycloakDBLabels(),
			"ports":    []any{map[string]any{"port": 5432, "targetPort": 5432}},
		},
	}
}

// keycloakObject is the spike's Keycloak CR at version api (the newest
// the CRD serves): the database from the Secret, plain HTTP behind the
// router (http.httpEnabled, proxy.headers xforwarded), and no hostname with
// ingress class openshift-default, so the operator names the host itself
// (operator guide basic-deployment, release/26.6).
func keycloakObject(api string) map[string]any {
	return map[string]any{
		"apiVersion": keycloakGroup + "/" + api, "kind": "Keycloak",
		"metadata": map[string]any{"name": keycloakCRName, "namespace": KeycloakNamespace, "labels": keycloakLabels()},
		"spec": map[string]any{
			"instances": 1,
			"db": map[string]any{
				"vendor": "postgres", "host": keycloakDBName, "database": keycloakDatabase,
				"usernameSecret": map[string]any{"name": keycloakDBSecret, "key": "username"},
				"passwordSecret": map[string]any{"name": keycloakDBSecret, "key": "password"},
			},
			"http":    map[string]any{"httpEnabled": true},
			"proxy":   map[string]any{"headers": "xforwarded"},
			"ingress": map[string]any{"enabled": true, "className": "openshift-default"},
		},
	}
}

// keycloakPlaceholder is the realm import's placeholder for a Secret key.
func keycloakPlaceholder(key string) string {
	switch key {
	case keycloakClientSecretKey:
		return "CLIENT_SECRET"
	case "password-org-admin":
		return "PASSWORD_ORG_ADMIN"
	case "password-org-member":
		return "PASSWORD_ORG_MEMBER"
	}
	return "PASSWORD_NO_ORG"
}

// keycloakUserProfile is the declarative user profile with
// unmanagedAttributePolicy ADMIN_EDIT: the MaaS attributes (maas_org_id
// and the others) are unmanaged, and Keycloak 24 and later put unmanaged
// attributes in tokens only with such a policy (seen in the run log and the
// spike on RHBK 26.6).
const keycloakUserProfile = `{"unmanagedAttributePolicy":"ADMIN_EDIT","attributes":[` +
	`{"name":"username","displayName":"${username}","validations":{"pattern":{"pattern":"^rnu-kc:[a-z-]+$","error-message":"rnu-kc:<kind>"},"length":{"min":3,"max":255},"up-username-not-idn-homograph":{}},"permissions":{"view":["admin","user"],"edit":["admin","user"]},"multivalued":false},` +
	`{"name":"email","displayName":"${email}","validations":{"email":{},"length":{"max":255}},"permissions":{"view":["admin","user"],"edit":["admin","user"]},"multivalued":false},` +
	`{"name":"firstName","displayName":"${firstName}","permissions":{"view":["admin","user"],"edit":["admin","user"]},"multivalued":false},` +
	`{"name":"lastName","displayName":"${lastName}","permissions":{"view":["admin","user"],"edit":["admin","user"]},"multivalued":false}],"groups":[]}`

// keycloakMapper is a protocol mapper that puts a user attribute into the
// access token (and userinfo) as claim.
func keycloakMapper(claim, attribute string, multivalued bool) map[string]any {
	return map[string]any{
		"name": claim, "protocol": "openid-connect", "protocolMapper": "oidc-usermodel-attribute-mapper",
		"config": map[string]any{
			"user.attribute": attribute, "claim.name": claim, "jsonType.label": "String",
			"multivalued": fmt.Sprint(multivalued), "access.token.claim": "true", "id.token.claim": "false", "userinfo.token.claim": "true",
		},
	}
}

// keycloakRealmImportObject is the spike's realm: the user profile above;
// one confidential client, the tenant's clientId, with direct grants on (the
// password grant, test only) and the consumer portal's redirect on the MaaS
// gateway's host; the mappers MaaS reads (groups, org_id, org_name, roles,
// the client as audience, token_use=access; the identity contract of MaaS's
// sample realm tenant-a-realm.json); and the three test users. Every
// password and the client secret are placeholders the operator fills from
// Secret keycloak-realm-secrets (realm-import guide, spec.placeholders), so
// none is in the CR. The object is JSON: every value is a string where
// Keycloak wants one (a YAML manifest turned the first name "No" into a
// boolean in the spike).
func keycloakRealmImportObject(api, gatewayHost, orgID string) map[string]any {
	placeholders := map[string]any{}
	for _, k := range []string{keycloakClientSecretKey, keycloakUsers[0].Key, keycloakUsers[1].Key, keycloakUsers[2].Key} {
		placeholders[keycloakPlaceholder(k)] = map[string]any{"secret": map[string]any{"name": keycloakRealmSecret, "key": k}}
	}
	users := []any{}
	for _, u := range keycloakUsers {
		attrs := map[string]any{"maas_groups": []any{keycloakUsersGroup}}
		if u.Org {
			attrs["maas_org_id"] = []any{orgID}
			attrs["maas_org_name"] = []any{keycloakOrgName}
		}
		if u.Admin {
			attrs["maas_roles"] = []any{"admins"}
		}
		users = append(users, map[string]any{
			"username": u.Username, "enabled": true, "email": keycloakEmail(u), "emailVerified": true,
			"firstName": u.First, "lastName": u.Last,
			"credentials": []any{map[string]any{"type": "password", "value": "${" + keycloakPlaceholder(u.Key) + "}", "temporary": false}},
			"attributes":  attrs,
		})
	}
	return map[string]any{
		"apiVersion": keycloakGroup + "/" + api, "kind": "KeycloakRealmImport",
		"metadata": map[string]any{"name": keycloakImportCR, "namespace": KeycloakNamespace, "labels": keycloakLabels()},
		"spec": map[string]any{
			"keycloakCRName": keycloakCRName,
			"placeholders":   placeholders,
			"realm": map[string]any{
				"realm": keycloakRealm, "enabled": true, "accessTokenLifespan": 3600,
				"editUsernameAllowed": false, "registrationAllowed": false,
				"components": map[string]any{
					"org.keycloak.userprofile.UserProfileProvider": []any{map[string]any{
						"providerId": "declarative-user-profile", "subComponents": map[string]any{},
						"config": map[string]any{"kc.user.profile.config": []any{keycloakUserProfile}},
					}},
				},
				"clients": []any{map[string]any{
					"clientId": KeycloakClientID, "enabled": true, "publicClient": false,
					"clientAuthenticatorType": "client-secret", "secret": "${CLIENT_SECRET}",
					"standardFlowEnabled": true, "directAccessGrantsEnabled": true,
					"redirectUris":        []any{"https://" + gatewayHost + "/oauth2/callback"},
					"defaultClientScopes": []any{"basic", "profile", "email"},
					"protocolMappers": []any{
						keycloakMapper("groups", "maas_groups", true),
						keycloakMapper("org_id", "maas_org_id", false),
						keycloakMapper("org_name", "maas_org_name", false),
						keycloakMapper("roles", "maas_roles", true),
						map[string]any{
							"name": "audience", "protocol": "openid-connect", "protocolMapper": "oidc-audience-mapper",
							"config": map[string]any{"included.client.audience": KeycloakClientID, "access.token.claim": "true", "id.token.claim": "false"},
						},
						map[string]any{
							"name": "token purpose", "protocol": "openid-connect", "protocolMapper": "oidc-hardcoded-claim-mapper",
							"config": map[string]any{"claim.name": keycloakTokenPurposeKey, "claim.value": keycloakTokenPurpose, "jsonType.label": "String", "access.token.claim": "true", "id.token.claim": "false", "userinfo.token.claim": "false"},
						},
					},
				}},
				"users": users,
			},
		},
	}
}

// keycloakIssuer is the realm's issuer on the host the operator set.
func keycloakIssuer(host string) string {
	return "https://" + host + "/realms/" + keycloakRealm
}

// keycloakOIDC is the tenant's spec.oidc (external-oidc.md "Configure
// OIDC"): the issuer, the client as clientId and audience, the purpose claim
// pair, and the client secret's copy in the tenant namespace for the
// consumer portal.
func keycloakOIDC(issuer string) map[string]any {
	return map[string]any{
		"issuerUrl": issuer, "clientId": KeycloakClientID, "audience": KeycloakClientID,
		"accessTokenPurposeClaim": keycloakTokenPurposeKey, "accessTokenPurpose": keycloakTokenPurpose,
		"clientSecretRef": map[string]any{"name": keycloakTenantSecret, "key": keycloakClientSecretKey},
	}
}

// keycloakTenantPatch sets spec.oidc and this tool's mark in one merge
// patch, at resourceVersion rv (409 when the tenant changed since it was
// read). clear: removes both instead.
func keycloakTenantPatch(issuer, rv string, clear bool) []byte {
	var oidc, mark any = keycloakOIDC(issuer), issuer
	if clear {
		oidc, mark = nil, nil
	}
	data, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": rv, "annotations": map[string]any{KeycloakIssuerAnnotation: mark}},
		"spec":     map[string]any{"oidc": oidc},
	})
	return data
}
