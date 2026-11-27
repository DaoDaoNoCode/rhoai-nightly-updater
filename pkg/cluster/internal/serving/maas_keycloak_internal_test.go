package serving

import (
	"context"
	"errors"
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
