package cluster

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// setUpBeforeRetirement sets up a retired catalog model as a build from
// before its retirement did: its entry is offered for this setup only, so
// the model is the tool's (recorded) with exactly the entry's spec.
func setUpBeforeRetirement(t *testing.T, mc *modelsCluster, req types.ModelsRequest) {
	t.Helper()
	i := slices.IndexFunc(serving.ModelCatalog, func(m serving.CatalogModel) bool { return m.Name == req.Model })
	if i < 0 || !serving.ModelCatalog[i].Retired {
		t.Fatalf("%s is not a retired catalog model", req.Model)
	}
	serving.ModelCatalog[i].Retired = false
	defer func() { serving.ModelCatalog[i].Retired = true }()
	putModelDeploymentFor(mc, req.Model)
	if res, _ := runModels(t, mc.c, req); !res.Success {
		t.Fatalf("setup %s before its retirement: %+v", req.Model, res)
	}
}

// A model of a retired entry set up before its retirement is still the
// tool's: the status lists it, Check again calls it, publish and unpublish
// work, and teardown deletes it with its token objects. Setting it up
// again is refused (it is not offered any more).
func TestRetiredModel_StaysManageable(t *testing.T) {
	mc := newMaaSCluster(t)
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "setup", Database: tCNPG}); !res.Success {
		t.Fatalf("maas setup: %+v", res)
	}
	const name = "qwen3-1-7b"
	setUpBeforeRetirement(t, mc, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj", Model: name})
	st, err := GetResourcesStatus(mc.c)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(st.Models.Items, func(m types.ModelState) bool { return m.Name == name })
	if i < 0 || !st.Models.Items[i].ManagedByTool {
		t.Fatalf("status items %+v", st.Models.Items)
	}
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "check", Project: "proj", Model: name}); res.ErrorCode == "validation" {
		t.Fatalf("check: %+v", res)
	}
	// Set up again in place: the tool's own model of it, as its entry says.
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj", Model: name}); !res.Success {
		t.Fatalf("setup again: %+v", res)
	}
	// A project without a model of it gets none (a new setup).
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj", Model: "granite-embedding-125m-english"}); res.Success || !strings.Contains(res.Message, "was retired") {
		t.Fatalf("new setup of a retired model: %+v", res)
	}
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "proj", Model: name}); !res.Success {
		t.Fatalf("publish: %+v", res)
	}
	if !mc.f.has(tMaaSRefs + name) {
		t.Fatal("no MaaSModelRef for the retired model")
	}
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "unpublish", Project: "proj", Model: name}); !res.Success {
		t.Fatalf("unpublish: %+v", res)
	}
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "teardown", Project: "proj", Model: name}); !res.Success {
		t.Fatalf("teardown: %+v", res)
	}
	if mc.f.has(testModelsBase+name) || mc.f.has("/api/v1/namespaces/proj/serviceaccounts/"+name+"-sa") {
		t.Fatal("teardown left the retired model or its token")
	}
}

// The MaaS prune job still removes a publication of a retired model whose
// project is gone.
func TestRetiredModel_PruneRemovesItsPublication(t *testing.T) {
	mc := newMaaSCluster(t)
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "setup", Database: tCNPG}); !res.Success {
		t.Fatalf("maas setup: %+v", res)
	}
	const name = "qwen25-05b-instruct"
	setUpBeforeRetirement(t, mc, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj", Model: name})
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "proj", Model: name}); !res.Success {
		t.Fatalf("publish: %+v", res)
	}
	mc.f.mu.Lock()
	k, _ := parseFakePath(testModelsBase + name)
	ensureMap(mc.f.objects[k], "metadata")["uid"] = "someone-elses-uid"
	mc.f.mu.Unlock()
	res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "authorino-tls"})
	if !strings.Contains(strings.Join(res.Logs, "\n"), "is not the one this tool published") {
		t.Fatalf("logs: %v", res.Logs)
	}
	if mc.f.has(tMaaSRefs + name) {
		t.Fatal("the retired model's MaaSModelRef is left")
	}
}

// A user's project model action deletes a retired model, and takes its
// setup to the cluster (whether the project has the tool's model of it).
func TestValidateProjectModelRequest_RetiredModels(t *testing.T) {
	if got := serving.ValidateProjectModelRequest(types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "team-a", Model: "qwen25-05b-instruct"}); got != "" {
		t.Errorf("setup: %q", got)
	}
	if got := serving.ValidateProjectModelRequest(types.ProjectModelRequest{Action: serving.ProjectModelTeardown, Project: "team-a", Model: "qwen25-05b-instruct"}); got != "" {
		t.Errorf("teardown: %q", got)
	}
}

// userSetUpBeforeRetirement deploys retired model name in proj with a
// project user's own action, as a build before its retirement did.
func userSetUpBeforeRetirement(t *testing.T, mc *modelsCluster, name string) {
	t.Helper()
	i := slices.IndexFunc(serving.ModelCatalog, func(m serving.CatalogModel) bool { return m.Name == name })
	if i < 0 || !serving.ModelCatalog[i].Retired {
		t.Fatalf("%s is not a retired catalog model", name)
	}
	serving.ModelCatalog[i].Retired = false
	defer func() { serving.ModelCatalog[i].Retired = true }()
	putModelDeploymentFor(mc, name)
	if res, _ := runProjectModelForTest(t, projectModelUser(mc), types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: name}); !res.Success {
		t.Fatalf("user setup of %s before its retirement: %+v", name, res)
	}
}

// A project editor sets up again, in place, the retired model this tool
// set up in their project (here as a build without the usage flag left
// it): the retired entry is applied exactly, flag included, with the
// user's own token. A project without it, or with someone else's model of
// that name, gets none.
func TestUserProjectModel_SetUpAgainInPlaceOfARetiredModel(t *testing.T) {
	mc := newModelsCluster(t)
	refuseFactsToTheUser(mc)
	const name = "qwen25-05b-instruct"
	userSetUpBeforeRetirement(t, mc, name)
	stripUsageFlag(mc, name)
	u := projectModelUser(mc)
	if res, _ := runProjectModelForTest(t, u, types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: name}); !res.Success {
		t.Fatalf("set up again: %+v", res)
	}
	main := mc.f.get(testModelsBase + name)["spec"].(map[string]any)["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	if got := envOf(main)["VLLM_ADDITIONAL_ARGS"]; got != "--max-model-len 4096 --enable-force-include-usage" {
		t.Fatalf("args after set up again: %q", got)
	}
	for _, w := range modelWritesOf(mc) {
		if !strings.Contains(w, "/namespaces/proj/llminferenceservices") {
			t.Errorf("set up again wrote %s", w)
		}
	}
	before := len(modelWritesOf(mc))
	// A new setup of a retired model: refused before anything is written.
	if res, _ := runProjectModelForTest(t, u, types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: "qwen3-1-7b"}); res.Success || !strings.Contains(res.Message, "was retired") || !strings.Contains(res.Message, "Nothing was changed") {
		t.Fatalf("new retired setup: %+v", res)
	}
	// Someone else's model of a retired name: left alone.
	mc.f.putJSON(testModelsBase+"granite-embedding-125m-english", `{"metadata":{"name":"granite-embedding-125m-english","namespace":"proj","uid":"theirs"}}`)
	if res, _ := runProjectModelForTest(t, u, types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: "granite-embedding-125m-english"}); res.Success || !strings.Contains(res.Message, "that this tool did not create") {
		t.Fatalf("foreign model: %+v", res)
	}
	if got := modelWritesOf(mc)[before:]; len(got) != 0 {
		t.Fatalf("refusals wrote %v", got)
	}
}

// stripUsageFlag makes model name in proj look as v4.0.1 and earlier set it
// up: VLLM_ADDITIONAL_ARGS without --enable-force-include-usage.
func stripUsageFlag(mc *modelsCluster, name string) {
	mc.f.mu.Lock()
	defer mc.f.mu.Unlock()
	k, _ := parseFakePath(testModelsBase + name)
	main := mc.f.objects[k]["spec"].(map[string]any)["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	for _, e := range main["env"].([]any) {
		if env := e.(map[string]any); env["name"] == "VLLM_ADDITIONAL_ARGS" {
			env["value"] = strings.TrimSuffix(env["value"].(string), " --enable-force-include-usage")
		}
	}
}

// A Qwen2.5 model set up by v4.0.1 lacks the usage flag, so publish refuses
// it until it is set up again; Set up again (in place, the retired entry
// exactly) adds the flag, and then it publishes.
func TestRetiredModel_SetUpAgainInPlaceRepairsAnOldModel(t *testing.T) {
	mc := newMaaSCluster(t)
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "setup", Database: tCNPG}); !res.Success {
		t.Fatalf("maas setup: %+v", res)
	}
	const name = "qwen25-05b-instruct"
	setUpBeforeRetirement(t, mc, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj", Model: name})
	stripUsageFlag(mc, name)
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "proj", Model: name}); res.Success {
		t.Fatalf("publish without the usage flag: %+v", res)
	}
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj", Model: name}); !res.Success {
		t.Fatalf("set up again: %+v", res)
	}
	main := mc.f.get(testModelsBase + name)["spec"].(map[string]any)["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	if got := envOf(main)["VLLM_ADDITIONAL_ARGS"]; got != "--max-model-len 4096 --enable-force-include-usage" {
		t.Fatalf("args after set up again: %q", got)
	}
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "proj", Model: name}); !res.Success {
		t.Fatalf("publish after set up again: %+v", res)
	}
}

// After the upgrade a project holds Qwen2.5 (the old default) and Qwen3.5
// 0.8B (the new one): a delete, check or unpublish that names no model is
// refused, where it meant Qwen2.5 before, and nothing changes; so is a
// publish that names no model.
func TestUpgrade_RequestsWithoutAModelAreRefused(t *testing.T) {
	mc := newMaaSCluster(t)
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "setup", Database: tCNPG}); !res.Success {
		t.Fatalf("maas setup: %+v", res)
	}
	setUpBeforeRetirement(t, mc, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj", Model: "qwen25-05b-instruct"})
	putModelDeploymentFor(mc, "qwen35-0-8b")
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj"}); !res.Success {
		t.Fatalf("setup the new default: %+v", res)
	}
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "proj", Model: "qwen25-05b-instruct"}); !res.Success {
		t.Fatalf("publish qwen25: %+v", res)
	}
	for _, req := range []types.ModelsRequest{{Action: "teardown", Project: "proj"}, {Action: "check", Project: "proj"}} {
		if res, _ := runModels(t, mc.c, req); res.Success || res.Message != serving.ModelRequiredRefusal {
			t.Fatalf("%s without a model: %+v", req.Action, res)
		}
	}
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "unpublish", Project: "proj"}); res.Success || res.Message != serving.ModelRequiredRefusal {
		t.Fatalf("unpublish without a model: %+v", res)
	}
	// A publish without a model, which meant Qwen2.5 before, would publish
	// the new default to the audience given: refused, with the new
	// default's routing, the subscription and the access policy unchanged.
	snap := func() string {
		raw, _ := json.Marshal([]any{mc.f.get(testModelsBase + "qwen35-0-8b")["spec"], mc.f.get(tMaaSSub), mc.f.get(tMaaSAuth), mc.f.has(tMaaSRefs + "qwen35-0-8b")})
		return string(raw)
	}
	before := snap()
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "proj", Access: &types.MaaSAudience{Everyone: true}}); res.Success || res.Message != serving.ModelRequiredRefusal {
		t.Fatalf("publish without a model: %+v", res)
	}
	if after := snap(); after != before {
		t.Fatalf("a publish without a model changed\n%s\nto\n%s", before, after)
	}
	if got := serving.ValidateProjectModelRequest(types.ProjectModelRequest{Action: serving.ProjectModelTeardown, Project: "proj"}); got != serving.ModelRequiredRefusal {
		t.Fatalf("project model delete without a model: %q", got)
	}
	if !mc.f.has(testModelsBase+"qwen25-05b-instruct") || !mc.f.has(testModelsBase+"qwen35-0-8b") || !mc.f.has(tMaaSRefs+"qwen25-05b-instruct") {
		t.Fatal("a request without a model changed something")
	}
}

// onRetiredWrite runs change once, under the fake's lock, just before
// the first real (not dry-run) JSON Patch of the model at path: another
// actor changing the model between the setup's check and its write.
func onRetiredWrite(mc *modelsCluster, path string, change func(k fakeKey)) {
	done := false
	mc.f.beforeRequest = func(r *http.Request) {
		if done || r.Method != http.MethodPatch || r.URL.Path != path || r.Header.Get("Content-Type") != "application/json-patch+json" || r.URL.Query().Get("dryRun") != "" {
			return
		}
		done = true
		mc.f.mu.Lock()
		defer mc.f.mu.Unlock()
		k, _ := parseFakePath(path)
		change(k)
	}
}

// The in-place setup of a retired model is one update of the model it
// checked, never a create: a model deleted between the check and the
// write stays absent (no POST, no create by the write itself), and the run
// says so plainly.
func TestUserProjectModel_RetiredSetUpAgainNeverCreates(t *testing.T) {
	mc := newModelsCluster(t)
	refuseFactsToTheUser(mc)
	const name = "qwen25-05b-instruct"
	userSetUpBeforeRetirement(t, mc, name)
	path := testModelsBase + name
	mc.f.mu.Lock()
	before := len(mc.f.calls)
	mc.f.mu.Unlock()
	onRetiredWrite(mc, path, func(k fakeKey) { delete(mc.f.objects, k) })
	res, _ := runProjectModelForTest(t, projectModelUser(mc), types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: name})
	if res.Success || !strings.Contains(res.Message, "is gone: it was deleted while it was being set up again") || !strings.Contains(res.Message, "nothing was created") {
		t.Fatalf("set up again over a model gone: %+v", res)
	}
	mc.f.mu.Lock()
	calls := mc.f.calls[before:]
	mc.f.mu.Unlock()
	for _, call := range calls {
		if call.Method == http.MethodPost && strings.HasSuffix(call.Path, "/llminferenceservices") {
			t.Fatalf("the retired model was created anew: %s %s", call.Method, call.Path)
		}
		if call.Path == path && call.Method == http.MethodPatch && call.ContentType != "application/json-patch+json" {
			t.Fatalf("a write that can create was sent: %s %s", call.ContentType, call.Path)
		}
	}
	if mc.f.has(path) {
		t.Fatal("the retired model is there again")
	}
}

// A model changed by someone else while it is set up again (here a
// cluster-admin turns token authentication on, same UID) is not written
// over with the stale plan: its token authentication stays on, nothing is
// retried, and the run says to review it and try again.
func TestUserProjectModel_RetiredSetUpAgainStopsWhenTheModelChanged(t *testing.T) {
	mc := newModelsCluster(t)
	refuseFactsToTheUser(mc)
	const name = "qwen3-1-7b"
	userSetUpBeforeRetirement(t, mc, name)
	path := testModelsBase + name
	onRetiredWrite(mc, path, func(k fakeKey) {
		meta := ensureMap(mc.f.objects[k], "metadata")
		ensureMap(meta, "annotations")[serving.EnableAuthAnnot] = "true"
		mc.f.bumpRV(meta)
	})
	res, _ := runProjectModelForTest(t, projectModelUser(mc), types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: name})
	if res.Success || !strings.Contains(res.Message, "changed while it was being set up again, so it was not written over. Review it and try again. Nothing was changed.") {
		t.Fatalf("%+v", res)
	}
	ann := mc.f.get(path)["metadata"].(map[string]any)["annotations"].(map[string]any)
	if ann[serving.EnableAuthAnnot] != "true" {
		t.Fatalf("token authentication was turned off: %v", ann)
	}
}

// A retired model with token authentication is a cluster-admin's to set
// up again: the refusal never suggests deleting it (it could not be
// deployed again here).
func TestUserProjectModel_RetiredWithTokenAuthPointsToAClusterAdmin(t *testing.T) {
	mc := newModelsCluster(t)
	const name = "qwen3-1-7b"
	setUpBeforeRetirement(t, mc, types.ModelsRequest{Action: "setup", Project: "proj", Model: name, Exposure: "internal"})
	res, _ := runProjectModelForTest(t, projectModelUser(mc), types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "proj", Model: name})
	if res.Success || !strings.Contains(res.Message, "they set it up again on the Models tab") || strings.Contains(res.Message, "Delete it") {
		t.Fatalf("%+v", res)
	}
}

// The project status says how each model is reached, so the user view can
// tell a retired model it may set up again (inside the cluster) from a
// cluster-admin's.
func TestGetProjectStatus_SaysHowEachModelIsReached(t *testing.T) {
	mc := newModelsCluster(t)
	refuseFactsToTheUser(mc)
	userSetUpBeforeRetirement(t, mc, "qwen25-05b-instruct")
	setUpBeforeRetirement(t, mc, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj", Model: "qwen3-1-7b"})
	mc.f.putProject("proj")
	st, err := GetProjectStatus(mc.c, projectModelUser(mc), "proj")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range st.Models {
		got[m.Name] = m.Exposure
	}
	if got["qwen25-05b-instruct"] != "internal" || got["qwen3-1-7b"] != "default-gateway" {
		t.Fatalf("exposures %v", got)
	}
}
