package cluster

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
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

// rc.2 A5: a realm an earlier build imported (no user scheme recorded) is
// refused by Set up; the status gives the same reason, so "Finish setting
// up the test sign-in" is not offered as if it could go on.
func TestKeycloakStatus_LegacyRealmBlocksSetUp(t *testing.T) {
	const words = "The realm was imported by an earlier build of this tool, whose test users are named rnu-kc-<kind> (a name an OpenShift user can also have). Clean up, then set up again."
	k := newKCCluster(t)
	k.setUp(t)
	rec := k.record(t)
	rec.UserScheme = ""
	data, _ := json.Marshal(rec)
	if err := serving.WriteKeycloakRecordForTest(k.u, string(data)); err != nil {
		t.Fatal(err)
	}
	st, err := GetKeycloakStatus(k.u)
	if err != nil || st.SetupBlockedReason != words {
		t.Fatalf("status reason = %q %v", st.SetupBlockedReason, err)
	}
	if res, _ := k.run(t, "setup"); res.Success || res.ErrorCode != "conflict" || res.Message != words+" Nothing was changed." {
		t.Fatalf("set up = %+v, want the same refusal", res)
	}
}

// rc.2 K1: the tool's namespace being deleted (a Set up soon after a Clean
// up that deleted it) blocks Set up in the status, as in the run.
func TestKeycloakStatus_TerminatingNamespaceBlocksSetUp(t *testing.T) {
	const words = "Namespace rhoai-nightly-updater-keycloak is being deleted. Set up again once it is gone."
	k := newKCCluster(t)
	k.f.putJSON(kcNS, `{"metadata":{"labels":`+toolLabelJSON+`,"deletionTimestamp":"2026-12-01T10:00:00Z"},"status":{"phase":"Terminating"}}`)
	st, err := GetKeycloakStatus(k.u)
	if err != nil || st.SetupBlockedReason != words {
		t.Fatalf("status reason = %q %v", st.SetupBlockedReason, err)
	}
	if res, _ := k.run(t, "setup"); res.Success || res.ErrorCode != "terminating" || res.Message != words+" Nothing was changed." {
		t.Fatalf("set up = %+v, want the same refusal", res)
	}
}
