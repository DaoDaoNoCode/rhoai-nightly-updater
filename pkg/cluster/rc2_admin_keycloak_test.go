package cluster

import (
	"net/http"
	"strings"
	"testing"
)

const kcNoAccessPolicyWords = "MaaS adds a sign-in to its gateway only once it has an access policy: publish a model through MaaS first (Models as a Service tab), then Set up again."

// rc.2 A4: with no MaaS access policy, the status gives the reason Set up
// refuses with; a failed count is no reason (Set up reads them again).
func TestKeycloakStatus_NoAccessPolicyBlocksSetUp(t *testing.T) {
	k := newKCCluster(t)
	k.f.deleteObject(kcAccess)
	st, err := GetKeycloakStatus(k.u)
	if err != nil || st.SetupBlockedReason != kcNoAccessPolicyWords {
		t.Fatalf("status = %+v %v", st, err)
	}
	if res, _ := k.setupWrites(t); res.Success || !strings.Contains(res.Message, kcNoAccessPolicyWords) {
		t.Fatalf("set up = %+v, want the same refusal", res)
	}
	k.f.fail["GET /apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/maasauthpolicies"] = http.StatusForbidden
	if st, err := GetKeycloakStatus(k.u); err != nil || st.SetupBlockedReason != "" {
		t.Fatalf("unreadable: %+v %v", st, err)
	}
	k.assertOnlyTheUsersToken(t)
}
