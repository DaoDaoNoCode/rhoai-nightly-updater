package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

const (
	tAuthorinoDeploy = "/apis/apps/v1/namespaces/kuadrant-system/deployments/authorino"
	tAuthorinoCR     = "/apis/operator.authorino.kuadrant.io/v1beta1/namespaces/kuadrant-system/authorinos/authorino"
	tMaaSGatewayAuth = "/apis/kuadrant.io/v1/namespaces/openshift-ingress/authpolicies/maas-gateway-auth"
)

// maasSetUpWithModel is a MaaS cluster set up, with a model in project proj
// that is not published yet.
func maasSetUpWithModel(t *testing.T) *modelsCluster {
	t.Helper()
	mc := newMaaSCluster(t)
	if res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "setup", Database: tCNPG}); !res.Success {
		t.Fatalf("setup: %+v", res)
	}
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"}); !res.Success {
		t.Fatalf("model: %+v", res)
	}
	return mc
}

// A1 (rc.1 audit, part 2): Authorino TLS is ready only once observed live
// (the certificate Secret mounted, the Deployment rolled out); configured
// but not rolled out, or not readable, keeps the platform not Ready and
// Publish refuses.
func TestMaaSAuthorinoTLS_ReadyOnlyWhenObservedLive(t *testing.T) {
	for _, tc := range []struct {
		name, deployment, state, words string
		fail                           string
	}{
		{"rollout not observed", strings.Replace(authorinoServingDeployment, `"generation":1`, `"generation":2`, 1), "waiting", "has not seen its latest change", ""},
		{"old replica left", strings.Replace(authorinoServingDeployment, `"replicas":1,"updatedReplicas":1`, `"replicas":2,"updatedReplicas":1`, 1), "waiting", "old replicas are pending termination", ""},
		{"no available replica", strings.Replace(authorinoServingDeployment, `"availableReplicas":1`, `"availableReplicas":0`, 1), "waiting", "updated replicas are available", ""},
		{"certificate not mounted", strings.Replace(authorinoServingDeployment, `"secretName":"authorino-server-cert"`, `"secretName":"other"`, 1), "waiting", "does not mount the certificate Secret authorino-server-cert", ""},
		{"Authorino unreadable", authorinoServingDeployment, "unknown", "Cannot read Authorino", tAuthorinoCR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := maasSetUpWithModel(t)
			mc.f.putJSON(tAuthorinoDeploy, tc.deployment)
			if tc.fail != "" {
				mc.f.fail[http.MethodGet+" "+tc.fail] = http.StatusServiceUnavailable
			}
			st, _ := GetMaaSStatus(mc.c)
			if p := maasPart(t, st, "authorino-tls"); p.State != tc.state || !strings.Contains(p.Message, tc.words) || st.Platform.Ready {
				t.Fatalf("part %+v, platform ready %v", p, st.Platform.Ready)
			}
			res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "proj", Model: "qwen35-0-8b"})
			if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, "Authorino TLS") {
				t.Fatalf("publish: %+v", res)
			}
		})
	}
	t.Run("live", func(t *testing.T) {
		mc := maasSetUpWithModel(t)
		st, _ := GetMaaSStatus(mc.c)
		if p := maasPart(t, st, "authorino-tls"); p.State != "ready" || !st.Platform.Ready {
			t.Fatalf("part %+v, platform %+v", p, st.Platform)
		}
	})
}

// A2: "enforced" needs every managed AuthPolicy Enforced for its current
// generation.
func TestMaaSGatewayAuth_EnforcedAtTheCurrentGenerationForEveryPolicy(t *testing.T) {
	managed := `"labels":{"app.kubernetes.io/managed-by":"maas-controller"}`
	target := `"spec":{"targetRef":{"kind":"Gateway","name":"maas-default-gateway"}}`
	for _, tc := range []struct {
		name, first, second, want string
	}{
		{"current", `{"metadata":{"generation":3,` + managed + `},` + target + `,"status":{"observedGeneration":3,"conditions":[{"type":"Enforced","status":"True"}]}}`, "", "enforced"},
		{"an earlier generation's Enforced", `{"metadata":{"generation":3,` + managed + `},` + target + `,"status":{"observedGeneration":2,"conditions":[{"type":"Enforced","status":"True"}]}}`, "", "not-enforced"},
		{"a second policy not enforced", `{"metadata":{"generation":1,` + managed + `},` + target + `,"status":{"observedGeneration":1,"conditions":[{"type":"Enforced","status":"True"}]}}`,
			`{"metadata":{"generation":1,` + managed + `},` + target + `,"status":{"observedGeneration":1,"conditions":[{"type":"Enforced","status":"False"}]}}`, "not-enforced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := maasSetUpWithModel(t)
			mc.f.putJSON(tMaaSGatewayAuth, tc.first)
			if tc.second != "" {
				mc.f.putJSON("/apis/kuadrant.io/v1/namespaces/openshift-ingress/authpolicies/maas-gateway-auth-z", tc.second)
			}
			if got := serving.MaaSGatewayAuth(mc.c); got != tc.want {
				t.Fatalf("MaaSGatewayAuth = %q, want %q", got, tc.want)
			}
			st, _ := GetMaaSStatus(mc.c)
			if p := maasPart(t, st, "tenant"); (p.State == "ready") != (tc.want == "enforced") {
				t.Errorf("tenant part %+v", p)
			}
		})
	}
}

// A3: the Kuadrant CR read is the one Kuadrant uses: the oldest that is
// not being deleted, not the first in the list's order.
func TestReadKuadrant_TheOldestNotBeingDeleted(t *testing.T) {
	mc := newMaaSCluster(t)
	mc.f.putJSON(tKuadrantCR, `{"metadata":{"name":"kuadrant","namespace":"kuadrant-system","creationTimestamp":"2026-01-02T00:00:00Z"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}`)
	// Both sort before kuadrant-system by namespace.
	mc.f.putJSON("/apis/kuadrant.io/v1beta1/namespaces/aaa-deleting/kuadrants/kuadrant", `{"metadata":{"name":"kuadrant","namespace":"aaa-deleting","creationTimestamp":"2026-01-01T00:00:00Z","deletionTimestamp":"2026-11-30T00:00:00Z","finalizers":["x"]},"status":{"conditions":[{"type":"Ready","status":"True"}]}}`)
	mc.f.putJSON("/apis/kuadrant.io/v1beta1/namespaces/aaa-newer/kuadrants/kuadrant", `{"metadata":{"name":"kuadrant","namespace":"aaa-newer","creationTimestamp":"2026-06-01T00:00:00Z"},"status":{"conditions":[{"type":"Ready","status":"False"}]}}`)
	k, err := serving.ReadKuadrant(mc.c)
	if err != nil || !k.Found || k.Namespace != "kuadrant-system" || !k.Ready {
		t.Fatalf("got %+v %v", k, err)
	}
	// Only CRs being deleted: Kuadrant uses none; not missing, not Ready.
	mc.f.deleteObject(tKuadrantCR)
	mc.f.deleteObject("/apis/kuadrant.io/v1beta1/namespaces/aaa-newer/kuadrants/kuadrant")
	k, err = serving.ReadKuadrant(mc.c)
	if err != nil || !k.Found || k.Ready || !strings.Contains(k.Message, "being deleted") {
		t.Fatalf("only deleting: %+v %v", k, err)
	}
}

// Connectivity Link without a CSV counts only with an available
// controller replica (as models_exposure's authReadiness judges it).
func TestMaaSStatus_KuadrantWithoutACSVNeedsAnAvailableController(t *testing.T) {
	mc := newMaaSCluster(t)
	mc.f.putJSON("/apis/apps/v1/namespaces/openshift-operators/deployments/kuadrant-operator-controller-manager", `{"status":{"availableReplicas":0}}`)
	st, _ := GetMaaSStatus(mc.c)
	if p := maasPart(t, st, "rhcl"); p.State != "waiting" || !strings.Contains(p.Message, "no available replica") || st.Platform.Ready {
		t.Fatalf("rhcl part %+v", p)
	}
	mc.f.putJSON("/apis/apps/v1/namespaces/openshift-operators/deployments/kuadrant-operator-controller-manager", `{"status":{"availableReplicas":1}}`)
	if st, _ = GetMaaSStatus(mc.c); maasPart(t, st, "rhcl").State != "ready" {
		t.Fatalf("rhcl part %+v", maasPart(t, st, "rhcl"))
	}
}
