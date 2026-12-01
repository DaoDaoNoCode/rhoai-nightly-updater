package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// tenantCaptureUser is the fake tenant's captureUser, and whether it is set.
func tenantCaptureUser(f *resourceFake) (any, bool) {
	v, ok := ensureMap(ensureMap(ensureMap(f.get(obsTenant), "spec"), "telemetry"), "logs")["captureUser"]
	return v, ok
}

// C1 (rc.1 audit, part 2): the Observability tab's Clean up removes the
// usage logs, and with them the user IDs setting this tool turned on: a
// later usage-logs setup must not record user IDs without a new opt-in.
func TestObservability_CleanUpPutsTheUserIDsSettingBack(t *testing.T) {
	oc := newObsCluster(t, true)
	oc.f.putJSON(obsTenant, `{"metadata":{"name":"default-tenant","resourceVersion":"3"},"spec":{}}`)
	if res, _ := obsRun(t, oc.c, "setup"); !res.Success {
		t.Fatalf("setup: %+v", res)
	}
	if res := obsMaaSRun(t, oc.c, types.MaaSRequest{Action: "capture-user-on"}); !res.Success {
		t.Fatalf("on: %+v", res)
	}
	res, _ := obsRun(t, oc.c, "teardown")
	if !res.Success || !strings.Contains(res.Message, "MaaS no longer records user IDs") {
		t.Fatalf("teardown: %+v", res)
	}
	if v, ok := tenantCaptureUser(oc.f); ok {
		t.Errorf("captureUser = %v after Clean up", v)
	}
	if _, ok := ensureMap(ensureMap(oc.f.get(obsTenant), "metadata"), "annotations")["rhoai-nightly-updater/capture-user-previous"]; ok {
		t.Error("this tool's record of captureUser is still there")
	}
}

// C1: a value someone else set stays; Clean up changes nothing on the
// tenant.
func TestObservability_CleanUpLeavesAUserIDsSettingItDidNotMake(t *testing.T) {
	oc := newObsCluster(t, true)
	oc.f.putJSON(obsTenant, `{"metadata":{"name":"default-tenant","resourceVersion":"3"},"spec":{"telemetry":{"logs":{"captureUser":true}}}}`)
	if res, _ := obsRun(t, oc.c, "setup"); !res.Success {
		t.Fatalf("setup: %+v", res)
	}
	if res, _ := obsRun(t, oc.c, "teardown"); !res.Success {
		t.Fatalf("teardown: %+v", res)
	}
	if v, _ := tenantCaptureUser(oc.f); v != true {
		t.Errorf("captureUser = %v", v)
	}
	if n := len(oc.f.callsTo(http.MethodPatch, obsTenant)); n != 0 {
		t.Errorf("%d tenant patches", n)
	}
}

// C1: a tenant that cannot be read stops Clean up before its record goes
// (fail closed), so Clean up again puts the setting back.
func TestObservability_CleanUpStopsWhenTheTenantCannotBeRead(t *testing.T) {
	oc := newObsCluster(t, true)
	oc.f.putJSON(obsTenant, `{"metadata":{"name":"default-tenant","resourceVersion":"3"},"spec":{}}`)
	if res, _ := obsRun(t, oc.c, "setup"); !res.Success {
		t.Fatalf("setup: %+v", res)
	}
	if res := obsMaaSRun(t, oc.c, types.MaaSRequest{Action: "capture-user-on"}); !res.Success {
		t.Fatalf("on: %+v", res)
	}
	oc.f.fail[http.MethodGet+" "+obsTenant] = http.StatusServiceUnavailable
	res, _ := obsRun(t, oc.c, "teardown")
	if res.Success || !strings.Contains(res.Message, "Cannot read MaasTenantConfig default-tenant") || !strings.Contains(res.Message, "Clean up again") {
		t.Fatalf("teardown: %+v", res)
	}
	if _, ok := obsRecord(t, oc.f); !ok {
		t.Fatal("the record went before the user IDs setting was put back")
	}
	delete(oc.f.fail, http.MethodGet+" "+obsTenant)
	if res, _ := obsRun(t, oc.c, "teardown"); !res.Success {
		t.Fatalf("teardown again: %+v", res)
	}
	if v, ok := tenantCaptureUser(oc.f); ok {
		t.Errorf("captureUser = %v after Clean up again", v)
	}
}

// C2: a tenant that cannot be read leaves the user IDs setting unknown,
// and the status says so instead of leaving the line out.
func TestMaaSStatus_UnreadableTenantLeavesUserIDsUnknown(t *testing.T) {
	oc := newObsCluster(t, true)
	oc.f.putJSON(obsTenant, `{"metadata":{"name":"default-tenant","resourceVersion":"3"},"spec":{"telemetry":{"logs":{"captureUser":true}}}}`)
	oc.f.fail[http.MethodGet+" "+obsTenant] = http.StatusServiceUnavailable
	st, err := GetMaaSStatus(oc.sa)
	if err != nil || st.UsageLogs == nil || st.UsageLogs.TenantFound || !strings.Contains(st.UsageLogs.CaptureUserError, "Cannot read MaasTenantConfig") {
		t.Fatalf("usage logs = %+v %v", st.UsageLogs, err)
	}
}
