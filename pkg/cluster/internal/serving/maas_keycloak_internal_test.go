package serving

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/authz"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
)

// Every read of the test sign-in refuses a client that does not act with
// the signed-in user's token, before any request (the client points
// nowhere: a request would fail with another error).
func TestKeycloakReadsRefuseTheServiceAccount(t *testing.T) {
	sa := kube.NewClientWithContext(context.Background(), "sa-token")
	errs := map[string]error{}
	_, errs["keycloakServedVersion"] = keycloakServedVersion(sa)
	_, _, errs["readKeycloakNamespace"] = readKeycloakNamespace(sa)
	_, _, errs["readKeycloakSubscription"] = readKeycloakSubscription(sa)
	_, _, errs["readKeycloakCSVPhase"] = readKeycloakCSVPhase(sa, "x")
	_, _, _, errs["readKeycloakSecret"] = readKeycloakSecret(sa, keycloakRealmSecret)
	_, _, errs["readKeycloakTenantSecret"] = readKeycloakTenantSecret(sa, "models-as-a-service")
	_, _, errs["readKeycloakDB"] = readKeycloakDB(sa)
	_, _, errs["readKeycloakDBService"] = readKeycloakDBService(sa)
	_, _, errs["readKeycloakCR"] = readKeycloakCR(sa, "v2beta1")
	_, _, errs["readKeycloakRealmImport"] = readKeycloakRealmImport(sa, "v2beta1")
	_, _, errs["readKeycloakTenant"] = readKeycloakTenant(sa)
	_, errs["readLegacyTenantOIDC"] = readLegacyTenantOIDC(sa)
	_, errs["readKeycloakGatewayAuth"] = readKeycloakGatewayAuth(sa, []string{"https://x/realms/rnu-maas-test"})
	_, errs["readKeycloakRoute"] = readKeycloakRoute(sa, "x")
	_, errs["GetKeycloakStatus"] = GetKeycloakStatus(sa)
	for name, err := range errs {
		if !errors.Is(err, authz.ErrNotUserClient) {
			t.Errorf("%s with the ServiceAccount's client: %v", name, err)
		}
	}
}

// Only a certificate the system does not trust is a trust warning: a 404
// (a realm that does not exist yet) or another status is said as it is.
func TestKeycloakTrustWarningOnlyForCertificates(t *testing.T) {
	status := http.StatusNotFound
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	prev := keycloakPublicTrustClient
	defer func() { keycloakPublicTrustClient = prev }()
	issuer := srv.URL + "/realms/" + keycloakRealm

	keycloakPublicTrustClient = srv.Client() // trusts the server's certificate
	if w := keycloakTrustWarning(context.Background(), issuer); strings.Contains(w, "not trusted") || strings.Contains(w, KeycloakTrustTicket) || !strings.Contains(w, "HTTP 404") {
		t.Fatalf("404: %q", w)
	}
	status = http.StatusOK
	if w := keycloakTrustWarning(context.Background(), issuer); w != "" {
		t.Fatalf("200: %q", w)
	}
	keycloakPublicTrustClient = &http.Client{} // the system's roots: the test server's CA is not among them
	if w := keycloakTrustWarning(context.Background(), issuer); !strings.Contains(w, "not trusted") || !strings.Contains(w, KeycloakTrustTicket) {
		t.Fatalf("certificate: %q", w)
	}
}

// openShiftUserNameValid is OpenShift's User name check
// (apiserver-library-go pkg/apivalidation/uservalidation.go ValidateUserName,
// which oauth-apiserver release-4.22 applies to User names): a path segment
// name, and a ":" only after "b64:".
func openShiftUserNameValid(name string) bool {
	if name == "" || name == "." || name == ".." || name == "~" || strings.ContainsAny(name, "/%") {
		return false
	}
	return !strings.Contains(name, ":") || strings.HasPrefix(name, "b64:")
}

// MaaS owns a key by user name only, so no test user's name may be one an
// OpenShift User can have (nor a TokenReview name such as
// system:serviceaccount:...); the realm's user profile then must not refuse
// the ":", and each email stays a plain address.
func TestKeycloakUserNamesCannotBeOpenShiftUsers(t *testing.T) {
	if openShiftUserNameValid("rnu-kc:x") || !openShiftUserNameValid("rnu-kc-x") || !openShiftUserNameValid("b64:x") {
		t.Fatal("the check is not OpenShift's")
	}
	for _, u := range keycloakUsers {
		if openShiftUserNameValid(u.Username) || strings.HasPrefix(u.Username, "system:") || strings.HasPrefix(u.Username, "kube:") {
			t.Errorf("%s can be an OpenShift user's name", u.Username)
		}
		if e := keycloakEmail(u); strings.Contains(e, ":") || !strings.HasSuffix(e, "@example.com") {
			t.Errorf("email %s", e)
		}
		if ValidateKeycloakUser(u.Username) != "" {
			t.Errorf("%s refused", u.Username)
		}
	}
	if strings.Contains(keycloakUserProfile, "username-prohibited-characters") || !strings.Contains(keycloakUserProfile, `"pattern":{"pattern":"^rnu-kc:[a-z-]+$"`) {
		t.Fatal("the user profile does not allow exactly rnu-kc:<kind>")
	}
	for _, u := range keycloakUsers {
		if !regexp.MustCompile(`^rnu-kc:[a-z-]+$`).MatchString(u.Username) {
			t.Errorf("%s does not match the profile's pattern", u.Username)
		}
	}
	realm := keycloakRealmImportObject("v2beta1", "h", "o")["spec"].(map[string]any)["realm"].(map[string]any)
	if realm["editUsernameAllowed"] != false || realm["registrationAllowed"] != false {
		t.Fatalf("realm: %v %v", realm["editUsernameAllowed"], realm["registrationAllowed"])
	}
	imp := keycloakRealmImportObject("v2beta1", "maas.example.com", "7c1e5f0a-2b3d-4e6f-8a9b-0c1d2e3f4a5b")
	users := imp["spec"].(map[string]any)["realm"].(map[string]any)["users"].([]any)
	for i, raw := range users {
		u := raw.(map[string]any)
		if u["username"] != keycloakUsers[i].Username || u["email"] != keycloakEmail(keycloakUsers[i]) {
			t.Errorf("realm user %v", u)
		}
	}
}
