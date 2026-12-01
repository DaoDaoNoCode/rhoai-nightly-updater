package cluster

import (
	"errors"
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
	// Live on recipe-e2e5 (rc.1): every repeat answered 200, but the
	// last poll of the window ran after its deadline, got no answer, and
	// the model was left open as "neither refused nor answered".
	t.Run("the window's last poll after its deadline does not leave it open", func(t *testing.T) {
		mc := newModelsCluster(t)
		mc.calls.open = true
		res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
		if res.Success || !strings.Contains(res.Message, "Setup took it off the gateway") || routerOf(mc) != nil {
			t.Fatalf("setup: %+v router %v", res, routerOf(mc))
		}
		if strings.Contains(res.Message, "no answer") || !strings.Contains(res.Message, "answered 12 times, never refused; the last answer was HTTP 200") {
			t.Errorf("reports a no-answer that was its own expired deadline: %s", res.Message)
		}
	})
	t.Run("no answer after a confirmed answer: taken off (fail closed)", func(t *testing.T) {
		mc := newModelsCluster(t)
		mc.calls.open = true
		mc.calls.onProbe = func(n int) {
			if n == 2 {
				// From the first repeat on, nothing answers: the probe
				// count stays, the transport fails.
				mc.calls.probeErr = errors.New("connection reset by peer")
			}
		}
		res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
		if res.Success || !strings.Contains(res.Message, "Setup took it off the gateway") || routerOf(mc) != nil || !strings.Contains(res.Message, "no answer 12 times, never refused; the last answer was HTTP 200") {
			t.Fatalf("setup: %+v router %v", res, routerOf(mc))
		}
	})
	// Live on recipe-e2e5 (rc.1): the message named the gateway's internal
	// address, which no longer reaches a model taken off the gateway. Only
	// the model's own Service is its in-cluster address; until KServe
	// reports it, none is printed.
	t.Run("the in-cluster address is the model's own", func(t *testing.T) {
		const gwInternal = "https://openshift-ai-inference-openshift-ai-inference.openshift-ingress.svc.cluster.local/proj/qwen35-0-8b"
		const own = "https://qwen35-0-8b-kserve-workload-svc.proj.svc.cluster.local"
		for name, addresses := range map[string][]any{
			"KServe still lists the gateway's": {map[string]any{"url": gwInternal}},
			"KServe lists the model's Service": {map[string]any{"url": gwInternal}, map[string]any{"url": own}},
		} {
			t.Run(name, func(t *testing.T) {
				mc := newModelsCluster(t)
				mc.calls.open = true
				mc.f.putJSON("/api/v1/namespaces/proj/services/qwen35-0-8b-kserve-workload-svc", `{"spec":{"ports":[{"name":"https","port":8000}]}}`)
				prev := mc.f.onGet
				mc.f.onGet = func(k fakeKey, obj map[string]any) {
					prev(k, obj)
					if st, _ := obj["status"].(map[string]any); k.plural == "llminferenceservices" && st != nil {
						st["addresses"] = addresses
					}
				}
				res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
				if res.Success || !strings.Contains(res.Message, "Setup took it off the gateway") || strings.Contains(res.Message, "openshift-ingress.svc") {
					t.Fatalf("setup: %+v", res)
				}
				want := "its address appears on the Models tab once KServe updates the model"
				if len(addresses) == 2 {
					want = "reached only inside the cluster at " + own + ":8000"
				}
				if !strings.Contains(res.Message, want) {
					t.Fatalf("want %q in %s", want, res.Message)
				}
			})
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
