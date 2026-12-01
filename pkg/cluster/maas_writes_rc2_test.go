package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// failRealApply makes the fake answer status to the real server-side apply
// of the object at path: not its dry run, nor the field-ownership upgrade
// (a JSON patch) before it.
func failRealApply(mc *modelsCluster, path string, status int) {
	mc.f.intercept = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if r.Method != http.MethodPatch || r.URL.Path != path || r.URL.Query().Get("dryRun") != "" || strings.HasPrefix(r.Header.Get("Content-Type"), "application/json-patch+json") {
			return false
		}
		mc.f.status(w, status, "injected failure")
		return true
	}
}

// rc.2: Change who can use them writes the subscription, then its write of
// the access policy fails. The message says what each object was left
// with, and running it again brings the access policy to the same
// audience instead of stopping at "already" because the subscription has
// it.
func TestMaaSChangeAccess_RerunFinishesTheAccessPolicy(t *testing.T) {
	const (
		subNow  = "MaaSSubscription rhoai-nightly-updater-subscription is for user alice now"
		unknown = "Whether MaaSAuthPolicy rhoai-nightly-updater-access was changed is unknown"
		kept    = "MaaSAuthPolicy rhoai-nightly-updater-access was not changed"
		alice   = `{"users":["alice"]}`
	)
	for _, status := range []int{http.StatusInternalServerError, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			mc := publishedCluster(t)
			subjects := func() string { return asJSON(ensureMap(mc.f.get(tMaaSAuth), "spec")["subjects"]) }
			before := subjects()
			if before == alice {
				t.Fatalf("fixture: the access policy is for alice already")
			}
			failRealApply(mc, tMaaSAuth, status)
			req := types.MaaSRequest{Action: "change-access", Access: &types.MaaSAudience{Users: []string{"alice"}}}
			res, _ := runMaaSOp(t, mc.c, req)
			want, not := unknown, kept
			if status == http.StatusUnprocessableEntity {
				want, not = kept, unknown
			}
			if res.Success || !strings.Contains(res.Message, subNow) || !strings.Contains(res.Message, want) || strings.Contains(res.Message, not) ||
				!strings.Contains(res.Message, "Run it again to finish") || strings.Contains(res.Message, "Nothing was changed") {
				t.Errorf("message = %q", res.Message)
			}
			if spec, _ := subSpec(t, mc); asJSON(spec["owner"]) != alice {
				t.Fatalf("premise: the subscription's owner is %s", asJSON(spec["owner"]))
			}
			if got := subjects(); got != before {
				t.Fatalf("premise: the access policy changed to %s", got)
			}

			mc.f.intercept = nil
			res, _ = runMaaSOp(t, mc.c, req)
			if !res.Success || strings.Contains(res.Message, "already") {
				t.Fatalf("rerun = %+v", res)
			}
			if got := subjects(); got != alice {
				t.Fatalf("after the rerun the access policy's subjects are %s", got)
			}
			if res, _ = runMaaSOp(t, mc.c, req); !res.Success || !strings.Contains(res.Message, "already") {
				t.Fatalf("third run = %+v", res)
			}
		})
	}
}
