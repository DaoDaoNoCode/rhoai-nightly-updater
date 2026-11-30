package cluster

import (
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
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj", Model: name}); res.Success || !strings.Contains(res.Message, "was retired") {
		t.Fatalf("setup again: %+v", res)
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

// A user's project model action deploys only the models offered; it
// still deletes a retired one.
func TestValidateProjectModelRequest_RetiredModels(t *testing.T) {
	if got := serving.ValidateProjectModelRequest(types.ProjectModelRequest{Action: serving.ProjectModelSetup, Project: "team-a", Model: "qwen25-05b-instruct"}); !strings.Contains(got, "was retired") {
		t.Errorf("setup: %q", got)
	}
	if got := serving.ValidateProjectModelRequest(types.ProjectModelRequest{Action: serving.ProjectModelTeardown, Project: "team-a", Model: "qwen25-05b-instruct"}); got != "" {
		t.Errorf("teardown: %q", got)
	}
}
