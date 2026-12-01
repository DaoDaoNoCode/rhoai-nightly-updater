package cluster

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The preflight of a model setup moves this tool's field ownership of a
// model it created (an Update entry: a create is a POST) to server-side
// apply for real, so the dry run tests the object the real write sees
// (envkit.EnsureToolObject). A run that stops before its real write says
// so instead of "Nothing was changed".
const ownershipMovedWords = "; it only moved its own field-ownership record to server-side apply."

// toolUpdateEntries counts the tool's own Update entries of the model at
// path: what the field-ownership upgrade removes.
func toolUpdateEntries(mc *modelsCluster, path string) int { return toolUpdatesAt(mc.f, path) }

// toolUpdatesAt counts the tool's own Update entries of the object at path.
func toolUpdatesAt(f *resourceFake, path string) int {
	n := 0
	for _, e := range metaOf(f.get(path)).ManagedFields {
		if e.Manager == envkit.ToolFieldManager && e.Operation == "Update" && e.Subresource == "" {
			n++
		}
	}
	return n
}

// configurationOf is the model at path without its managedFields and
// resourceVersion: its spec, labels, annotations and generation.
func configurationOf(t *testing.T, mc *modelsCluster, path string) string {
	t.Helper()
	obj := mc.f.get(path)
	raw, _ := json.Marshal(obj)
	var cp map[string]any
	_ = json.Unmarshal(raw, &cp)
	meta := ensureMap(cp, "metadata")
	delete(meta, "managedFields")
	delete(meta, "resourceVersion")
	raw, _ = json.Marshal(cp)
	return string(raw)
}

// legacyModel checks the premise: the model at path still has the tool's
// Update entry from its create, and returns its configuration.
func legacyModel(t *testing.T, mc *modelsCluster, path string) string {
	t.Helper()
	if toolUpdateEntries(mc, path) == 0 {
		t.Fatalf("fixture: the model has no Update entry of the tool: %v", metaOf(mc.f.get(path)).ManagedFields)
	}
	return configurationOf(t, mc, path)
}

// After a run stopped before its real write over a model with the tool's
// legacy Update entry, only its managedFields changed, and the message
// says what was changed.
func checkOnlyOwnershipMoved(t *testing.T, mc *modelsCluster, path, before string, res *types.OperationResponse) {
	t.Helper()
	if res.Success || !strings.Contains(res.Message, ownershipMovedWords) || strings.Contains(res.Message, "Nothing was changed") {
		t.Fatalf("message %+v", res)
	}
	if got := toolUpdateEntries(mc, path); got != 0 {
		t.Errorf("the tool's Update entries left: %d", got)
	}
	if after := configurationOf(t, mc, path); after != before {
		t.Fatalf("the model's configuration changed:\n%s\nto\n%s", before, after)
	}
}

// A model the API server's dry run rejects: the run says the field
// ownership was moved, and only managedFields changed. Covers the project
// user's setup (EnsureToolObject) and a cluster-admin's retired model
// (applyRetiredModel).
func TestModelDryRunRejected_DisclosesTheOwnershipMove(t *testing.T) {
	t.Run("project model", func(t *testing.T) {
		mc := newModelsCluster(t)
		u := projectModelUser(mc)
		req := types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: "qwen35-0-8b"}
		if res, _ := runProjectModelForTest(t, u, req); !res.Success {
			t.Fatalf("first setup: %+v", res)
		}
		before := legacyModel(t, mc, testModelPath)
		mc.f.failDryRun["PATCH "+testModelPath] = http.StatusUnprocessableEntity
		res, _ := runProjectModelForTest(t, u, req)
		checkOnlyOwnershipMoved(t, mc, testModelPath, before, res)
		if !strings.Contains(res.Message, "The API server rejects LLMInferenceService proj/qwen35-0-8b") {
			t.Fatalf("message %q", res.Message)
		}
	})
	t.Run("retired model", func(t *testing.T) {
		mc := newModelsCluster(t)
		const name = "qwen25-05b-instruct"
		req := types.ModelsRequest{Action: "setup", Project: "proj", Model: name, Exposure: "internal"}
		setUpBeforeRetirement(t, mc, req)
		path := testModelsBase + name
		before := legacyModel(t, mc, path)
		mc.f.failDryRun["PATCH "+path] = http.StatusUnprocessableEntity
		res, _ := runModels(t, mc.c, req)
		checkOnlyOwnershipMoved(t, mc, path, before, res)
		if !strings.Contains(res.Message, "The API server rejects LLMInferenceService proj/"+name) {
			t.Fatalf("message %q", res.Message)
		}
	})
}

// The project user's cancel at the safe point before the write, after the
// dry run moved the field ownership: the message says so, and only
// managedFields changed.
func TestProjectModelCancelBeforeTheWrite_DisclosesTheOwnershipMove(t *testing.T) {
	mc := newModelsCluster(t)
	u := projectModelUser(mc)
	req := types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: "qwen35-0-8b"}
	if res, _ := runProjectModelForTest(t, u, req); !res.Success {
		t.Fatalf("first setup: %+v", res)
	}
	before := legacyModel(t, mc, testModelPath)
	u = u.WithContext(record.WithCancelCheck(u.Context(), func() *record.ActionCancelledError { return &record.ActionCancelledError{} }))
	res, _ := runProjectModelForTest(t, u, req)
	if res.ErrorCode != serving.CancelledCode {
		t.Fatalf("%+v", res)
	}
	checkOnlyOwnershipMoved(t, mc, testModelPath, before, res)
}

// A model whose field ownership was moved by an earlier run: the dry run
// writes nothing, so a rejected dry run and a cancel before the write say
// "Nothing was changed", and nothing of the model changed.
func TestModelAlreadyUpgraded_NothingWasChanged(t *testing.T) {
	mc := newModelsCluster(t)
	u := projectModelUser(mc)
	req := types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: "qwen35-0-8b"}
	for range 2 {
		if res, _ := runProjectModelForTest(t, u, req); !res.Success {
			t.Fatalf("setup: %+v", res)
		}
	}
	if got := toolUpdateEntries(mc, testModelPath); got != 0 {
		t.Fatalf("fixture: the second setup left %d Update entries", got)
	}
	snapshot := func() string {
		raw, _ := json.Marshal(mc.f.get(testModelPath))
		return string(raw)
	}
	before := snapshot()

	cancelled := u.WithContext(record.WithCancelCheck(u.Context(), func() *record.ActionCancelledError { return &record.ActionCancelledError{} }))
	res, _ := runProjectModelForTest(t, cancelled, req)
	if res.ErrorCode != serving.CancelledCode || !strings.Contains(res.Message, "Nothing was changed.") || strings.Contains(res.Message, ownershipMovedWords) {
		t.Fatalf("cancel: %+v", res)
	}

	mc.f.failDryRun["PATCH "+testModelPath] = http.StatusUnprocessableEntity
	res, _ = runProjectModelForTest(t, u, req)
	if res.Success || !strings.Contains(res.Message, "Nothing was changed.") || strings.Contains(res.Message, ownershipMovedWords) {
		t.Fatalf("dry run rejected: %+v", res)
	}
	if after := snapshot(); after != before {
		t.Fatalf("the model changed:\n%s\nto\n%s", before, after)
	}
}

// premiseLegacy checks that the object at path still has the tool's Update
// entry from its create (a POST), so the next preflight moves it.
func premiseLegacy(t *testing.T, f *resourceFake, path string) {
	t.Helper()
	if toolUpdatesAt(f, path) == 0 {
		t.Fatalf("fixture: %s has no Update entry of the tool: %v", path, metaOf(f.get(path)).ManagedFields)
	}
}

// discloses fails unless msg names every object in descs as moved, and no
// longer claims that nothing was changed.
func discloses(t *testing.T, msg string, descs ...string) {
	t.Helper()
	if strings.Contains(msg, "Nothing was changed") || !strings.Contains(msg, "it only moved its own field-ownership record") {
		t.Fatalf("message %q", msg)
	}
	for _, d := range descs {
		if !strings.Contains(msg, d) {
			t.Errorf("message does not name %s: %q", d, msg)
		}
	}
}

const testGatewayDesc = "Gateway openshift-ingress/openshift-ai-inference"

// Set up again of the inference gateway, whose Gateway the API server's
// dry run rejects: the dry runs before it moved the tool's field ownership
// of the gateway's objects, and the message names them.
func TestGatewayDryRunRejected_DisclosesTheOwnershipMoves(t *testing.T) {
	mc := newModelsCluster(t)
	req := types.ModelsRequest{Action: "setup", Gateway: true}
	if res, _ := runModels(t, mc.c, req); !res.Success {
		t.Fatalf("first setup: %+v", res)
	}
	premiseLegacy(t, mc.f, testGatewayPath)
	mc.f.failDryRun["PATCH "+testGatewayPath] = http.StatusUnprocessableEntity
	res, _ := runModels(t, mc.c, req)
	if res.Success || !strings.Contains(res.Message, "The API server rejects "+testGatewayDesc) {
		t.Fatalf("%+v", res)
	}
	discloses(t, res.Message, testGatewayDesc)
	if got := toolUpdatesAt(mc.f, testGatewayPath); got != 0 {
		t.Errorf("the Gateway's Update entries left: %d", got)
	}
}

// A cluster-admin's setup of the gateway and a model, whose model dry run
// is rejected after the gateway's dry runs moved its records: the message
// names the gateway's objects and the model, not the model alone.
func TestGatewayAndModelPreflight_DisclosesEveryMove(t *testing.T) {
	mc := newModelsCluster(t)
	req := types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj", Model: "qwen35-0-8b"}
	if res, _ := runModels(t, mc.c, req); !res.Success {
		t.Fatalf("first setup: %+v", res)
	}
	premiseLegacy(t, mc.f, testGatewayPath)
	premiseLegacy(t, mc.f, testModelPath)
	mc.f.failDryRun["PATCH "+testModelPath] = http.StatusUnprocessableEntity
	res, _ := runModels(t, mc.c, req)
	if res.Success || !strings.Contains(res.Message, "The API server rejects LLMInferenceService proj/qwen35-0-8b") {
		t.Fatalf("%+v", res)
	}
	discloses(t, res.Message, "records of", testGatewayDesc, "LLMInferenceService proj/qwen35-0-8b")
}

// MaaS: Change who can use the published models, whose MaaSAuthPolicy dry
// run is rejected after the MaaSSubscription's dry run moved its record.
func TestMaaSChangeAccessDryRunRejected_DisclosesTheOwnershipMove(t *testing.T) {
	mc := maasClusterWithModel(t)
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "proj", Model: "qwen35-0-8b", Limit: &types.MaaSLimit{Preset: "unlimited"}}); !res.Success {
		t.Fatalf("publish: %+v", res)
	}
	premiseLegacy(t, mc.f, tMaaSSub)
	before, _ := json.Marshal(mc.f.get(tMaaSSub)["spec"])
	mc.f.failDryRun["PATCH "+tMaaSAuth] = http.StatusUnprocessableEntity
	res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "change-access", Access: &types.MaaSAudience{Groups: []string{"ml"}}})
	if res.Success || !strings.Contains(res.Message, "The API server rejects MaaSAuthPolicy") {
		t.Fatalf("%+v", res)
	}
	discloses(t, res.Message, "MaaSSubscription "+serving.MaaSSubscriptionName)
	if after, _ := json.Marshal(mc.f.get(tMaaSSub)["spec"]); string(after) != string(before) {
		t.Fatalf("the subscription changed:\n%s\nto\n%s", before, after)
	}
}

// Usage logs: Set up again, whose Secret dry run is rejected after its
// field ownership was moved.
func TestObservabilityDryRunRejected_DisclosesTheOwnershipMove(t *testing.T) {
	oc := newObsCluster(t, true)
	if res, _ := obsRun(t, oc.c, "setup"); !res.Success {
		t.Fatalf("setup: %+v", res)
	}
	path := obsSecrets + "/" + storage.UsageLogsSecret
	premiseLegacy(t, oc.f, path)
	oc.f.failDryRun["PATCH "+path] = http.StatusUnprocessableEntity
	res, _ := obsRun(t, oc.c, "setup")
	if res.Success || !strings.Contains(res.Message, "The API server rejects Secret") {
		t.Fatalf("%+v", res)
	}
	discloses(t, res.Message, "Secret "+obsNS+"/"+storage.UsageLogsSecret)
}
