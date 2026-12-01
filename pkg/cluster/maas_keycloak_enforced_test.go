package cluster

import (
	"strings"
	"testing"
)

// K1 (rc.1 audit, part 2): Set up says the gateway takes the realm only
// once Kuadrant enforces the AuthPolicy that names it, for its current
// generation; an AuthPolicy that merely names the issuer is not enough.
func TestKeycloakSetup_WaitsForTheGatewayToEnforceTheRealm(t *testing.T) {
	k := newKCCluster(t)
	k.authNotEnforced = true
	res, events := k.run(t, "setup")
	if res.Success || lastStatus(events, "keycloak-tenant") != "failed" || !strings.Contains(res.Message, "did not report it enforced") {
		t.Fatalf("setup: %+v", res)
	}
	k.authNotEnforced = false
	res, events = k.run(t, "setup")
	if !res.Success {
		t.Fatalf("setup again: %+v", res)
	}
	for _, e := range events {
		if e.Step == "keycloak-tenant" && e.Status == "success" && (!strings.Contains(e.Message, "Kuadrant enforces it") || strings.Contains(e.Message, "accepts the realm's tokens")) {
			t.Errorf("tenant step: %s", e.Message)
		}
	}
}

// K1: a connected tenant's part is ready only while the gateway takes the
// realm at its current generation, not from spec.oidc alone.
func TestKeycloakStatus_ConnectedTenantNeedsTheGatewayToEnforceTheRealm(t *testing.T) {
	k := newKCCluster(t)
	k.setUp(t)
	k.authStale = true
	st, err := GetKeycloakStatus(k.u)
	if err != nil || !st.Connected {
		t.Fatalf("status: %+v %v", st, err)
	}
	tenant := st.Parts[len(st.Parts)-1]
	if tenant.ID != "tenant" || tenant.State != "waiting" || !strings.Contains(tenant.Message, "Kuadrant does not report it enforced") {
		t.Fatalf("tenant part %+v", tenant)
	}
	k.authStale = false
	if st, _ = GetKeycloakStatus(k.u); st.Parts[len(st.Parts)-1].State != "ready" {
		t.Fatalf("tenant part %+v", st.Parts[len(st.Parts)-1])
	}
}
