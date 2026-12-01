package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// rc.1: a gateway model that answers without a token. Setup confirms it
// over a short window (a policy enforced a moment later is a pass), then
// takes the model it applied off the gateway (spec.router removed, bound to
// the model's UID and resourceVersion), says what one more call without a
// token saw, and keeps failing as not_callable.
func TestModelsSetup_TakesAnOpenModelOffTheGateway(t *testing.T) {
	routerOf := func(mc *modelsCluster) any {
		return ensureMap(mc.f.get(testModelPath), "spec")["router"]
	}
	modelPatches := func(mc *modelsCluster) int {
		n := 0
		for _, m := range mc.f.mutations() {
			if strings.HasPrefix(m, "PATCH") && strings.Contains(m, testModelPath) {
				n++
			}
		}
		return n
	}
	t.Run("open for a moment, then refused: a pass", func(t *testing.T) {
		mc := newModelsCluster(t)
		mc.calls.openProbes = 1
		res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
		if !res.Success || routerOf(mc) == nil || !strings.Contains(res.Message, "refused") {
			t.Fatalf("setup: %+v router %v", res, routerOf(mc))
		}
	})
	t.Run("still open after the window: taken off the gateway", func(t *testing.T) {
		mc := newModelsCluster(t)
		mc.calls.open = true
		res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
		if res.Success || res.ErrorCode != "not_callable" || !strings.Contains(res.Message, "Setup took it off the gateway") || !strings.Contains(res.Message, "again after") {
			t.Fatalf("setup: %+v", res)
		}
		if routerOf(mc) != nil {
			t.Fatalf("the model is still routed: %v", routerOf(mc))
		}
		if !strings.Contains(res.Message, "still answered at") {
			t.Errorf("the call after does not say what it saw: %s", res.Message)
		}
		st, _ := GetResourcesStatus(mc.c)
		if c := st.Models.Items[0].CallCheck; c == nil || c.Result == "unauthenticated" {
			t.Fatalf("status check: %+v", c)
		}
	})
	t.Run("refused after it was taken off", func(t *testing.T) {
		mc := newModelsCluster(t)
		mc.calls.open = true
		mc.f.beforeRequest = func(r *http.Request) {
			// Taking it off the gateway is the model's one merge patch.
			if r.Method == http.MethodPatch && r.URL.Path == testModelPath && r.Header.Get("Content-Type") == "application/merge-patch+json" {
				mc.calls.mu.Lock()
				mc.calls.open = false
				mc.calls.mu.Unlock()
			}
		}
		res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
		if res.Success || !strings.Contains(res.Message, "now refused (HTTP 401)") {
			t.Fatalf("setup: %+v", res)
		}
	})
	t.Run("replaced since this setup applied it: not written", func(t *testing.T) {
		mc := newModelsCluster(t)
		mc.calls.open = true
		before := -1
		mc.calls.onProbe = func(n int) {
			if n == 1 {
				before = modelPatches(mc)
				obj := mc.f.get(testModelPath)
				ensureMap(obj, "metadata")["uid"] = "replacement"
			}
		}
		res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
		if res.Success || res.ErrorCode != "not_callable" || !strings.Contains(res.Message, "replaced") {
			t.Fatalf("setup: %+v", res)
		}
		if n := modelPatches(mc); n != before || routerOf(mc) == nil {
			t.Fatalf("the replacement was written (%d patches, %d before)", n, before)
		}
	})
	t.Run("the patch fails", func(t *testing.T) {
		mc := newModelsCluster(t)
		mc.calls.open = true
		mc.calls.onProbe = func(n int) {
			if n == 1 {
				mc.f.mu.Lock()
				mc.f.fail["PATCH "+testModelPath] = 500
				mc.f.mu.Unlock()
			}
		}
		res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
		if res.Success || !strings.Contains(res.Message, "could not take it off the gateway") || !strings.Contains(res.Message, "still reachable without a token") {
			t.Fatalf("setup: %+v", res)
		}
		st, _ := GetResourcesStatus(mc.c)
		if c := st.Models.Items[0].CallCheck; c == nil || c.Result != "unauthenticated" {
			t.Fatalf("status check: %+v", c)
		}
	})
}
