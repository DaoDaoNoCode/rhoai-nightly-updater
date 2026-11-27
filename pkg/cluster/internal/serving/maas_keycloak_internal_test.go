package serving

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
	_, errs["readKeycloakGatewayAuth"] = readKeycloakGatewayAuth(sa, "https://x/realms/rnu-maas-test")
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
