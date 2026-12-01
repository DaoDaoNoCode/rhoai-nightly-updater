package cluster

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// rc.2 A3: a model published on the MaaS tab carries the reason Delete model
// refuses with, in the words of the teardown's refusal.
func TestModelItems_PublishedOnTheMaaSTabBlocksDelete(t *testing.T) {
	mc := publishedMaaSCluster(t)
	items := toolModelItems(t, mc)
	want := "qwen35-0-8b in proj is published to Models as a Service. Unpublish it on the MaaS tab first."
	if len(items) != 1 || items[0].TeardownBlockedReason != want {
		t.Fatalf("models status = %+v, want the reason %q", items, want)
	}
}

// A model set up through MaaS only is unpublished by its own teardown: no reason.
func TestModelItems_MaaSOnlyModelCanBeDeleted(t *testing.T) {
	mc := maasOnlyModel(t)
	items := toolModelItems(t, mc)
	if len(items) != 1 || !items[0].MaaSOnlySetup || items[0].TeardownBlockedReason != "" {
		t.Fatalf("models status = %+v", items)
	}
}

// maasSetUpCluster is a cluster where this tool set up MaaS (CloudNativePG).
func maasSetUpCluster(t *testing.T) *modelsCluster {
	t.Helper()
	mc := newMaaSCluster(t)
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "setup", Database: tCNPG}); !res.Success {
		t.Fatalf("setup: %+v", res)
	}
	return mc
}

func maasTeardownReason(t *testing.T, mc *modelsCluster) string {
	t.Helper()
	st, err := GetMaaSStatus(mc.c)
	if err != nil {
		t.Fatal(err)
	}
	return st.Platform.TeardownBlockedReason
}

// rc.2 A6: while others use the MaaS platform, the status gives the reason
// Clean up MaaS refuses with, so it is not offered.
func TestMaaSStatus_CleanUpBlockedWhileOthersUseMaaS(t *testing.T) {
	mc := maasSetUpCluster(t)
	if got := maasTeardownReason(t, mc); got != "" {
		t.Fatalf("before: %q", got)
	}
	mc.f.putJSON("/apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/maassubscriptions/team-sub", `{"spec":{}}`)
	want := "Others use this MaaS platform: MaaSSubscription models-as-a-service/team-sub. Removing it would break them. They unpublish and remove theirs first."
	if got := maasTeardownReason(t, mc); got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "teardown"}); res.Success || res.ErrorCode != "in_use" || res.Message != want+" Nothing was deleted." {
		t.Fatalf("teardown = %+v, want the same refusal", res)
	}
	// A list that fails is no reason: the teardown lists them again.
	mc.f.fail["GET /apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/maassubscriptions"] = http.StatusInternalServerError
	if got := maasTeardownReason(t, mc); got != "" {
		t.Fatalf("unreadable: %q", got)
	}
}

// rc.2 A6: modelsAsAService set by someone else after setup blocks Clean up
// MaaS in the status, in the teardown's words.
func TestMaaSStatus_CleanUpBlockedWhileTheDSCValueIsSomeoneElses(t *testing.T) {
	mc := maasSetUpCluster(t)
	mc.f.mu.Lock()
	k, _ := parseFakePath(tMaaSDSC)
	meta := ensureMap(mc.f.objects[k], "metadata")
	meta["managedFields"] = []any{map[string]any{"manager": "kubectl-edit", "operation": "Update",
		"fieldsV1": map[string]any{"f:spec": map[string]any{"f:components": map[string]any{"f:aigateway": map[string]any{"f:modelsAsAService": map[string]any{"f:managementState": map[string]any{}}}}}}}}
	mc.f.mu.Unlock()
	got := maasTeardownReason(t, mc)
	if !strings.HasPrefix(got, "aigateway.modelsAsAService in DataScienceCluster default-dsc was set after this tool's setup") {
		t.Fatalf("reason = %q", got)
	}
	res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "teardown"})
	if res.Success || res.Message != got+" Nothing was deleted." {
		raw, _ := json.Marshal(res)
		t.Fatalf("teardown = %s, want the same refusal", raw)
	}
}

// rc.2 P1: a chat model without --enable-force-include-usage (set up by an
// earlier version) is refused by Publish's spec check; its row says so
// before Publish is offered.
func TestMaaSStatus_PublishBlockedWithoutTheUsageFlag(t *testing.T) {
	mc := modelReadyForMaaS(t)
	editModel(mc, func(spec, _ map[string]any) {
		for _, e := range templateContainer(spec, "containers", "main")["env"].([]any) {
			if ev := e.(map[string]any); ev["name"] == "VLLM_ADDITIONAL_ARGS" {
				ev["value"] = "--max-model-len 4096"
			}
		}
	})
	markModelReady(mc)
	st, err := GetMaaSStatus(mc.c)
	if err != nil {
		t.Fatal(err)
	}
	want := "Its vLLM runs without --enable-force-include-usage (set up by an earlier version), so Publish refuses it: set it up again on the Models tab first (the model restarts)."
	found := false
	for _, i := range st.Items {
		if i.Name == "qwen35-0-8b" {
			found = true
			if i.Published || i.SetupBlockedReason != want {
				t.Fatalf("row = %+v", i)
			}
		}
	}
	if !found {
		t.Fatalf("no row: %+v", st.Items)
	}
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "proj", Model: "qwen35-0-8b"}); res.Success || res.ErrorCode != "conflict" || !strings.Contains(res.Message, "spec.template.containers[main].env") {
		t.Fatalf("publish = %+v, want the spec refusal", res)
	}
}

// markModelReady gives the test model a Ready condition (the fake's model
// has none of its own).
func markModelReady(mc *modelsCluster) {
	mc.f.mu.Lock()
	defer mc.f.mu.Unlock()
	k, _ := parseFakePath(testModelPath)
	mc.f.objects[k]["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
}

// maasRow is the MaaS row of qwen35-0-8b in proj.
func maasRow(t *testing.T, mc *modelsCluster) types.MaaSModel {
	t.Helper()
	st, err := GetMaaSStatus(mc.c)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range st.Items {
		if i.Namespace == "proj" && i.Name == "qwen35-0-8b" {
			return i
		}
	}
	t.Fatalf("no row: %+v", st.Items)
	return types.MaaSModel{}
}

// rc.2 P2: on Connectivity Link 1.4.x (not 1.4.0) with others'
// subscriptions, Publish refuses every model; the rows say so first.
func TestMaaSStatus_PublishBlockedOnOldRHCLWithOtherSubscriptions(t *testing.T) {
	mc := maasClusterWithModel(t)
	newFakeOLMSim(mc.f).installed("rhcl-operator", "kuadrant-system", "kuadrant-operator", "stable", "1.4.3")
	markModelReady(mc)
	if got := maasRow(t, mc).SetupBlockedReason; got != "" {
		t.Fatalf("alone: %q", got)
	}
	mc.f.putJSON("/apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/maassubscriptions/premium", `{"spec":{"priority":10}}`)
	want := "MaaS already has other subscriptions (premium), and with this tool's a signed-in user would have two or more. On Connectivity Link 1.4.3 such a caller can hang (the MaaS docs ask for 1.5 or later), so this tool does not publish until it is upgraded: Upgrade Connectivity Link on the MaaS tab does it."
	if got := maasRow(t, mc).SetupBlockedReason; got != want {
		t.Fatalf("reason = %q\nwant %q", got, want)
	}
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "proj", Model: "qwen35-0-8b"}); res.Success || res.Message != want+" Nothing was changed." {
		t.Fatalf("publish = %+v, want the same refusal", res)
	}
	mc.f.fail["GET /apis/maas.opendatahub.io/v1alpha1/namespaces/models-as-a-service/maassubscriptions"] = http.StatusInternalServerError
	if got := maasRow(t, mc).SetupBlockedReason; got != "" {
		t.Fatalf("a failed list gave a reason: %q", got)
	}
}
