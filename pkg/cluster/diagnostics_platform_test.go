package cluster

import (
	"encoding/json"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
)

const platformsPath = "/apis/config.opendatahub.io/v1alpha1/platforms"

func TestPlatformModules_AdminAckAndRunlevelTimeout(t *testing.T) {
	f, c := newFakeAPI(t)
	f.json("GET", platformsPath, http.StatusOK, `{"items":[{"metadata":{"name":"default"},"status":{"phase":"Not Ready","conditions":[
		{"type":"ProvisioningProgress","status":"False","reason":"AdminAckRequired","message":"gate kserve-v2 requires acknowledgement"}]}}]}`)
	f.json("GET", "/api/v1/namespaces/redhat-ods-operator/configmaps/odh-upgrade-acks", http.StatusOK, `{"data":{"kserve-v2":"false","old":"true"}}`)
	out := diagnostics.CheckPlatformModules(c)
	if out.Check.Status != "fail" || len(out.Problems) != 1 || out.Problems[0].ID != "platform-admin-ack-required" || out.Problems[0].AutoFixable {
		t.Fatalf("out = %+v", out)
	}
	ev := strings.Join(out.Problems[0].Evidence, "\n")
	if !strings.Contains(ev, `kserve-v2="false"`) || strings.Contains(ev, "old=") {
		t.Fatalf("evidence = %s", ev)
	}

	f2, c2 := newFakeAPI(t)
	f2.json("GET", platformsPath, http.StatusOK, `{"items":[{"metadata":{"name":"default"},"status":{"conditions":[
		{"type":"ProvisioningProgress","status":"False","reason":"RunlevelTimeoutExceeded","message":"ray not ready after 10m"}]}}]}`)
	out = diagnostics.CheckPlatformModules(c2)
	if out.Check.Status != "warn" || len(out.Problems) != 1 || out.Problems[0].ID != "platform-runlevel-timeout" {
		t.Fatalf("out = %+v", out)
	}

	f3, c3 := newFakeAPI(t)
	f3.status("GET", platformsPath, http.StatusForbidden, "Forbidden")
	out = diagnostics.CheckPlatformModules(c3)
	if out.Check.Status != "warn" || !strings.Contains(out.Check.Detail, "RBAC") {
		t.Fatalf("out = %+v", out)
	}
}

// A passing check must not read like a failure: the module result comes
// first, and a non-Ready Platform phase is labelled as the Platform's state.
func TestPlatformModules_PassDetailLeadsWithTheModuleResult(t *testing.T) {
	f, c := newFakeAPI(t)
	serveComponentGroup(f)
	f.json("GET", "/apis/components.platform.opendatahub.io/v1alpha1", http.StatusOK, `{"resources":[{"name":"rays","kind":"Ray"}]}`)
	f.json("GET", "/apis/components.platform.opendatahub.io/v1alpha1/rays", http.StatusOK, `{"items":[]}`)
	f.json("GET", platformsPath, http.StatusOK, `{"items":[{"metadata":{"name":"default"},"status":{"phase":"Not Ready"}}]}`)
	out := diagnostics.CheckPlatformModules(c)
	want := "No module is stuck in deletion; Platform default phase: Not Ready (the DataScienceCluster check shows why)"
	if out.Check.Status != "pass" || out.Check.Detail != want {
		t.Fatalf("status %q, detail %q; want pass, %q", out.Check.Status, out.Check.Detail, want)
	}

	f2, c2 := newFakeAPI(t)
	serveComponentGroup(f2)
	f2.json("GET", "/apis/components.platform.opendatahub.io/v1alpha1", http.StatusOK, `{"resources":[]}`)
	f2.json("GET", platformsPath, http.StatusOK, `{"items":[{"metadata":{"name":"default"},"status":{"phase":"Ready"}}]}`)
	out = diagnostics.CheckPlatformModules(c2)
	if want := "No module is stuck in deletion; Platform default phase: Ready"; out.Check.Detail != want {
		t.Fatalf("detail %q, want %q", out.Check.Detail, want)
	}
}

func TestPlatformModules_StuckDashboardWithPausedOperator(t *testing.T) {
	f, c := newFakeAPI(t)
	serveComponentGroup(f)
	f.json("GET", "/apis/components.platform.opendatahub.io/v1alpha1", http.StatusOK,
		`{"resources":[{"name":"dashboards","kind":"Dashboard"},{"name":"rays","kind":"Ray"}]}`)
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	recent := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	f.json("GET", "/apis/components.platform.opendatahub.io/v1alpha1/dashboards", http.StatusOK,
		`{"items":[{"metadata":{"name":"default-dashboard","deletionTimestamp":"`+old+`","finalizers":["components.platform.opendatahub.io/cleanup"]}}]}`)
	f.json("GET", "/apis/components.platform.opendatahub.io/v1alpha1/rays", http.StatusOK,
		`{"items":[{"metadata":{"name":"default-ray","deletionTimestamp":"`+recent+`","finalizers":["x"]}}]}`)
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-applications/deployments/dashboard-operator", http.StatusOK, `{"spec":{"replicas":0},"status":{"readyReplicas":0}}`)
	serveLive36ModuleOperators(f)

	out := diagnostics.CheckPlatformModules(c)
	if len(out.Problems) != 1 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	p := out.Problems[0]
	if p.ID != "module-stuck-deleting-dashboard" || p.AutoFixable || !strings.Contains(p.Fix, "Revert") || !strings.Contains(strings.Join(p.Evidence, " "), "no ready pod") {
		t.Fatalf("problem = %+v", p)
	}
	assertWrites(t, f)
}

func TestManagedConfig_ReportsUnmanagedAndLeftovers(t *testing.T) {
	f, c := newFakeAPI(t)
	serveDSCI(f, "redhat-ods-applications")
	f.json("GET", dscV2List, http.StatusOK, `{"items":[{"metadata":{"name":"default-dsc"}}]}`)
	f.json("GET", dscV2List+"/default-dsc", http.StatusOK, `{"status":{"release":{"name":"OpenShift AI Self-Managed","version":"3.6.0"}}}`)
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-applications/deployments", http.StatusOK, `{"items":[
		{"metadata":{"name":"mlflow-operator-controller-manager","annotations":{"opendatahub.io/managed":"false","platform.opendatahub.io/version":"3.6.0-ea.1"}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}},
		{"metadata":{"name":"odh-model-controller","annotations":{"platform.opendatahub.io/version":"3.6.0"}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}},
		{"metadata":{"name":"kuberay-operator","annotations":{"platform.opendatahub.io/version":"3.6.0-ea.1","platform.opendatahub.io/instance.name":"default-ray"}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}},
		{"metadata":{"name":"kserve-old","annotations":{"platform.opendatahub.io/version":"3.5.1","platform.opendatahub.io/type":"OpenShift AI Self-Managed","platform.opendatahub.io/instance.name":"default"}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}},
		{"metadata":{"name":"mcp-lifecycle-operator-controller-manager","ownerReferences":[{"apiVersion":"components.platform.opendatahub.io/v1alpha1","kind":"MCPLifecycleOperator","name":"default","controller":true}],
		 "annotations":{"platform.opendatahub.io/version":"0.0.1","platform.opendatahub.io/type":"OpenDataHub","platform.opendatahub.io/instance.name":"default"}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}},
		{"metadata":{"name":"odh-observability","generation":2,"annotations":{"`+components.AssistRolloutAnnotation+`":"{\"maxUnavailable\":\"25%\"}"}},
		 "spec":{"replicas":1,"strategy":{"rollingUpdate":{"maxUnavailable":1}}},"status":{"observedGeneration":2,"replicas":1,"updatedReplicas":1,"readyReplicas":1}}]}`)
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-operator/deployments", http.StatusOK, `{"items":[]}`)

	resp := diagnostics.CheckManagedConfig(c)
	ids := map[string]Problem{}
	for _, p := range resp.Problems {
		ids[p.ID] = p
	}
	un, ok := ids["deployment-unmanaged-mlflow-operator-controller-manager"]
	if !ok || un.AutoFixable || !strings.Contains(strings.Join(un.Evidence, " "), "3.6.0-ea.1") {
		t.Fatalf("problems = %+v", resp.Problems)
	}
	if _, ok := ids["deployment-version-drift-kserve-old"]; !ok {
		t.Fatalf("missing drift: %+v", resp.Problems)
	}
	if _, ok := ids["deployment-version-drift-kuberay-operator"]; ok {
		t.Fatal("module-operator version reported as platform drift")
	}
	// Live 2026-11-19: the MCP module operator's framework stamps its own
	// type and version; they are not the platform's.
	if _, ok := ids["deployment-version-drift-mcp-lifecycle-operator-controller-manager"]; ok {
		t.Fatal("a module's own platform type reported as platform drift")
	}
	if _, ok := ids["deployment-version-drift-odh-model-controller"]; ok {
		t.Fatal("current version reported as drift")
	}
	if _, ok := ids["deployment-version-drift-mlflow-operator-controller-manager"]; ok {
		t.Fatal("unmanaged deployment reported twice")
	}
	r := ids["rollout-strategy-patched-odh-observability"]
	if !r.AutoFixable || r.AutoFixAction != "restore-rollout-strategy:redhat-ods-applications/odh-observability" {
		t.Fatalf("restore problem = %+v", r)
	}
	if resp.Check.Status != "fail" {
		t.Fatalf("check = %+v", resp.Check)
	}
}

// Dashboard Dev's own opt-out (a live session) is not flagged; the same
// opt-out without a session is, and so is a Deployment Dashboard Dev left
// detached (no owner, its annotations, no session).
func TestManagedConfig_DashboardDevSessionIsNotFlagged(t *testing.T) {
	session := `{"operatorUID":"op-uid","owner":{"apiVersion":"config.opendatahub.io/v1alpha2","kind":"Platform","name":"default","uid":"p1"},"mode":"pr","pr":1}`
	for _, tc := range []struct {
		name, annotations, wantID string
	}{
		{"live-session", `{"opendatahub.io/managed":"false",` + jsonQuote(dashdev.SessionAnnotation) + `:` + jsonQuote(session) + `}`, ""},
		{"opt-out-without-session", `{"opendatahub.io/managed":"false"}`, "deployment-unmanaged-dashboard-operator"},
		{"detached-without-session", `{` + jsonQuote(dashdev.SessionAnnotation+"-last-action") + `:"{}"}`, "deployment-detached-dashboard-operator"},
		{"old-pause-session", `{"opendatahub.io/managed":"false",` + jsonQuote(dashdev.SessionAnnotation) + `:` + jsonQuote(`{"operatorUID":"op-uid","replicas":1}`) + `}`, "deployment-unmanaged-dashboard-operator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFakeAPI(t)
			serveDSCI(f, "redhat-ods-applications")
			f.json("GET", dscV2List, http.StatusOK, `{"items":[{"metadata":{"name":"default-dsc"}}]}`)
			f.json("GET", dscV2List+"/default-dsc", http.StatusOK, `{"status":{"release":{"name":"OpenShift AI Self-Managed","version":"3.6.0"}}}`)
			f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-applications/deployments", http.StatusOK, `{"items":[
				{"metadata":{"name":"dashboard-operator","uid":"op-uid","annotations":`+tc.annotations+`},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}}]}`)
			f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-operator/deployments", http.StatusOK, `{"items":[]}`)
			resp := diagnostics.CheckManagedConfig(c)
			var ids []string
			for _, p := range resp.Problems {
				ids = append(ids, p.ID)
			}
			if tc.wantID == "" {
				if len(ids) != 0 || resp.Check.Status != "pass" || !strings.Contains(resp.Check.Detail, "Dashboard Dev session") {
					t.Fatalf("problems=%v check=%+v", ids, resp.Check)
				}
				return
			}
			if len(ids) != 1 || ids[0] != tc.wantID {
				t.Fatalf("problems=%v, want %s", ids, tc.wantID)
			}
		})
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// Without a release name the stamped platform type cannot be checked, so
// no version is compared.
func TestManagedConfig_NoDriftWithoutReleaseName(t *testing.T) {
	f, c := newFakeAPI(t)
	f.json("GET", dscV2List, http.StatusOK, `{"items":[{"metadata":{"name":"default-dsc"}}]}`)
	f.json("GET", dscV2List+"/default-dsc", http.StatusOK, `{"status":{"release":{"version":"3.6.0"}}}`)
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-applications/deployments", http.StatusOK, `{"items":[
		{"metadata":{"name":"kserve-old","annotations":{"platform.opendatahub.io/version":"3.5.1","platform.opendatahub.io/type":"OpenShift AI Self-Managed","platform.opendatahub.io/instance.name":"default"}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}}]}`)
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-operator/deployments", http.StatusOK, `{"items":[]}`)

	if resp := diagnostics.CheckManagedConfig(c); len(resp.Problems) != 0 || resp.Check.Status != "pass" {
		t.Fatalf("problems = %+v, check = %+v", resp.Problems, resp.Check)
	}
}

func TestChannelHeadBehind(t *testing.T) {
	f, c := newFakeAPI(t)
	f.json("GET", "/apis/packages.operators.coreos.com/v1/namespaces/openshift-marketplace/packagemanifests", http.StatusOK,
		`{"items":[{"metadata":{"name":"rhods-operator"},"status":{"packageName":"rhods-operator","catalogSource":"redhat-operators","catalogSourceNamespace":"openshift-marketplace","channels":[{"name":"stable-3.x","currentCSV":"rhods-operator.3.5.1"},{"name":"fast","currentCSV":"rhods-operator.3.7.0"}]}}]}`)
	sub := diagnostics.SubscriptionState{Exists: true, Source: "redhat-operators", Channel: "stable-3.x", InstalledCSV: "rhods-operator.3.6.0"}
	if p := diagnostics.ChannelHeadBehind(c, sub); p == nil || p.ID != "subscription-channel-behind" {
		t.Fatalf("problem = %+v", p)
	}
	sub.Channel = "fast"
	if p := diagnostics.ChannelHeadBehind(c, sub); p != nil {
		t.Fatalf("newer head reported: %+v", p)
	}
}
