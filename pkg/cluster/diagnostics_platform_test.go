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

// A module CR that says in its status why its deletion does not finish
// (live 2026-11-27, RHOAI 3.7.0-ea.1: Kserve default-kserve, Degraded=True
// DeletionBlocked, its configs referenced by an LLMInferenceService) gets
// that message as evidence and a fix that says to remove what it names,
// instead of only "read its logs". The rule is generic: a condition whose
// reason names a deletion, else a False Ready condition with a message.
func TestPlatformModules_StuckModuleShowsWhyItsDeletionIsBlocked(t *testing.T) {
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	blocked := "deletion blocked: rel-kserve-config-llm-template (referenced by recipe-dev/qwen35-0-8b); rel-kserve-config-llm-scheduler (referenced by recipe-dev/qwen35-0-8b)"
	for _, tc := range []struct {
		name, conditions, want, reason string
	}{
		{"deletion reason", `[{"type":"Ready","status":"True","reason":"Ready","message":"all good"},{"type":"Degraded","status":"True","reason":"DeletionBlocked","message":"` + blocked + `"}]`,
			"Its status says why: Degraded=True (DeletionBlocked): " + blocked, "Degraded condition (DeletionBlocked) says what it waits for"},
		// A stale block (status False) gives way to the one that holds now.
		{"active over stale", `[{"type":"Available","status":"False","reason":"DeletionBlocked","message":"old"},{"type":"Degraded","status":"True","reason":"DeletionBlocked","message":"` + blocked + `"}]`,
			"Its status says why: Degraded=True (DeletionBlocked): " + blocked, "Degraded condition (DeletionBlocked) says what it waits for"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFakeAPI(t)
			serveLive36Kinds(f)
			serveLive36ModuleOperators(f)
			serveRunningKserveModuleOperator(f)
			f.json("GET", "/apis/components.platform.opendatahub.io/v1alpha1/kserves", http.StatusOK,
				`{"items":[{"metadata":{"name":"default-kserve","deletionTimestamp":"`+old+`","finalizers":["kserve-module.opendatahub.io/finalizer"]},"status":{"conditions":`+tc.conditions+`}}]}`)
			out := diagnostics.CheckPlatformModules(c)
			var p *Problem
			for i := range out.Problems {
				if out.Problems[i].ID == "module-stuck-deleting-kserve" {
					p = &out.Problems[i]
				}
			}
			if p == nil {
				t.Fatalf("problems = %+v", out.Problems)
			}
			if !strings.Contains(strings.Join(p.Evidence, "\n"), tc.want) {
				t.Fatalf("evidence = %q", p.Evidence)
			}
			if !strings.Contains(p.Fix, tc.reason) || !strings.Contains(p.Fix, "remove what it names") || strings.Contains(p.Fix, "read its logs") {
				t.Fatalf("fix = %q", p.Fix)
			}
			assertWrites(t, f)
		})
	}
	// A False Ready condition is evidence only: it may not be about the
	// deletion, so the logs stay the guidance; a stale block (status False)
	// is not shown as one.
	for _, conditions := range []string{
		`[{"type":"Ready","status":"False","reason":"InstancesPresent","message":"cannot delete Kserve while 1 instance(s) still exist"}]`,
		`[{"type":"Degraded","status":"False","reason":"DeletionBlocked","message":"old"},{"type":"Ready","status":"False","reason":"InstancesPresent","message":"cannot delete Kserve while 1 instance(s) still exist"}]`,
	} {
		f, c := newFakeAPI(t)
		serveLive36Kinds(f)
		serveLive36ModuleOperators(f)
		serveRunningKserveModuleOperator(f)
		f.json("GET", "/apis/components.platform.opendatahub.io/v1alpha1/kserves", http.StatusOK,
			`{"items":[{"metadata":{"name":"default-kserve","deletionTimestamp":"`+old+`","finalizers":["kserve-module.opendatahub.io/finalizer"]},"status":{"conditions":`+conditions+`}}]}`)
		out := diagnostics.CheckPlatformModules(c)
		var p *Problem
		for i := range out.Problems {
			if out.Problems[i].ID == "module-stuck-deleting-kserve" {
				p = &out.Problems[i]
			}
		}
		ev := ""
		if p != nil {
			ev = strings.Join(p.Evidence, "\n")
		}
		if p == nil || !strings.Contains(ev, "Its Ready condition: Ready=False (InstancesPresent): cannot delete Kserve") || strings.Contains(ev, "Its status says why") ||
			!strings.Contains(p.Fix, "read its logs") || strings.Contains(p.Fix, "remove what it names") {
			t.Fatalf("%s: problem = %+v", conditions, p)
		}
	}
	// A True Ready condition, or none, says nothing about the deletion.
	f, c := newFakeAPI(t)
	serveLive36Kinds(f)
	serveLive36ModuleOperators(f)
	serveRunningKserveModuleOperator(f)
	f.json("GET", "/apis/components.platform.opendatahub.io/v1alpha1/kserves", http.StatusOK,
		`{"items":[{"metadata":{"name":"default-kserve","deletionTimestamp":"`+old+`","finalizers":["kserve-module.opendatahub.io/finalizer"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"Ready","message":"all good"}]}}]}`)
	out := diagnostics.CheckPlatformModules(c)
	found := false
	for _, p := range out.Problems {
		if p.ID != "module-stuck-deleting-kserve" {
			continue
		}
		found = true
		if strings.Contains(strings.Join(p.Evidence, " "), "Its status says why") || !strings.Contains(p.Fix, "read its logs") {
			t.Fatalf("problem = %+v", p)
		}
	}
	if !found {
		t.Fatalf("problems = %+v", out.Problems)
	}
}

// serveRunningKserveModuleOperator serves the kserve module operator's
// Deployment ready.
func serveRunningKserveModuleOperator(f *fakeAPI) {
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-applications/deployments/kserve-module-controller-manager", http.StatusOK,
		`{"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1,"availableReplicas":1}}`)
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

// On RHOAI 3.7 each module's PlatformModule applies its operator and stamps
// platform.opendatahub.io/instance.name with its own name (live,
// 3.7.0-ea.1: dashboard-operator instance.name=dashboard,
// aihub-controller-manager instance.name=aihub, type "OpenShift AI
// Self-Managed", version 3.7.0-ea.1), not "default". The fixes of an
// opted-out or detached Deployment name that PlatformModule, not the
// Platform, and make no claim about the Platform's resync; a
// PlatformModule-owned Deployment is compared for version drift.
func TestManagedConfig_PlatformModuleCluster(t *testing.T) {
	session := jsonQuote(dashdev.SessionAnnotation + "-last-action")
	f, c := newFakeAPI(t)
	serveDSCI(f, "redhat-ods-applications")
	servePlatformModulesAPI(f, true)
	f.json("GET", dscV2List, http.StatusOK, `{"items":[{"metadata":{"name":"default-dsc"}}]}`)
	f.json("GET", dscV2List+"/default-dsc", http.StatusOK, `{"status":{"release":{"name":"OpenShift AI Self-Managed","version":"3.7.0"}}}`)
	pmOwner := func(module string) string {
		return `"ownerReferences":[{"apiVersion":"config.opendatahub.io/v1alpha2","kind":"PlatformModule","name":"` + module + `","uid":"pm-` + module + `","controller":true}]`
	}
	stamp := func(module string) string {
		return `"platform.opendatahub.io/version":"3.7.0-ea.1","platform.opendatahub.io/type":"OpenShift AI Self-Managed","platform.opendatahub.io/instance.name":"` + module + `"`
	}
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-applications/deployments", http.StatusOK, `{"items":[
		{"metadata":{"name":"trainer-operator-controller-manager","annotations":{"opendatahub.io/managed":"false",`+stamp("trainer")+`}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}},
		{"metadata":{"name":"dashboard-operator","uid":"op-uid","annotations":{`+session+`:"{}",`+stamp("dashboard")+`}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}},
		{"metadata":{"name":"aihub-controller-manager",`+pmOwner("aihub")+`,"annotations":{`+stamp("aihub")+`}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}},
		{"metadata":{"name":"ray-module-operator-controller-manager",`+pmOwner("ray")+`,"annotations":{`+stamp("trainer")+`}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}}]}`)
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-operator/deployments", http.StatusOK, `{"items":[]}`)

	resp := diagnostics.CheckManagedConfig(c)
	ids := map[string]Problem{}
	for _, p := range resp.Problems {
		ids[p.ID] = p
	}
	noPlatformClaims := func(p Problem) {
		t.Helper()
		all := p.Title + " " + p.Description + " " + p.Fix + " " + p.TechnicalCmd
		for _, bad := range []string{"platforms.config.opendatahub.io", "10 hours", "the Platform dropped"} {
			if strings.Contains(all, bad) {
				t.Fatalf("%s says %q: %+v", p.ID, bad, p)
			}
		}
	}
	un, ok := ids["deployment-unmanaged-trainer-operator-controller-manager"]
	if !ok || !strings.Contains(un.Fix, "PlatformModule trainer") ||
		!strings.Contains(un.TechnicalCmd, "oc annotate deployment trainer-operator-controller-manager -n redhat-ods-applications opendatahub.io/managed-") ||
		!strings.Contains(un.TechnicalCmd, "oc annotate platformmodules.config.opendatahub.io trainer rhoai-nightly-updater/reconcile-requested=\"$(date") ||
		!strings.Contains(un.TechnicalCmd, "oc annotate platformmodules.config.opendatahub.io trainer rhoai-nightly-updater/reconcile-requested-") {
		t.Fatalf("unmanaged = %+v (problems %v)", un, resp.Problems)
	}
	noPlatformClaims(un)
	det, ok := ids["deployment-detached-dashboard-operator"]
	if !ok || !strings.Contains(det.Title, "PlatformModule") || !strings.Contains(det.Fix, "PlatformModule dashboard") ||
		!strings.Contains(det.Fix, "Revert to default on the Dashboard Dev page does this") || strings.Contains(det.Fix, "does not change PlatformModules") ||
		!strings.Contains(det.TechnicalCmd, "oc annotate platformmodules.config.opendatahub.io dashboard rhoai-nightly-updater/reconcile-requested=") ||
		!strings.Contains(det.TechnicalCmd, "oc annotate platformmodules.config.opendatahub.io dashboard rhoai-nightly-updater/reconcile-requested-") {
		t.Fatalf("detached = %+v (problems %v)", det, resp.Problems)
	}
	noPlatformClaims(det)
	if _, ok := ids["deployment-version-drift-aihub-controller-manager"]; !ok {
		t.Fatalf("a PlatformModule-owned Deployment is not compared: %v", resp.Problems)
	}
	// instance.name names another PlatformModule than its controller: not
	// the platform's stamp to compare.
	if _, ok := ids["deployment-version-drift-ray-module-operator-controller-manager"]; ok {
		t.Fatalf("drift reported for a stamp of another instance: %v", resp.Problems)
	}
}

// When discovery cannot tell which owner applies Deployments (503), the
// fixes name both, each with its RHOAI versions, and claim neither.
func TestManagedConfig_PlatformModuleDiscoveryFails(t *testing.T) {
	f, c := newFakeAPI(t)
	serveDSCI(f, "redhat-ods-applications")
	f.status("GET", "/apis/config.opendatahub.io", 503, "ServiceUnavailable")
	f.json("GET", dscV2List, http.StatusOK, `{"items":[{"metadata":{"name":"default-dsc"}}]}`)
	f.json("GET", dscV2List+"/default-dsc", http.StatusOK, `{"status":{"release":{"name":"OpenShift AI Self-Managed","version":"3.7.0"}}}`)
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-applications/deployments", http.StatusOK, `{"items":[
		{"metadata":{"name":"trainer-operator-controller-manager","annotations":{"opendatahub.io/managed":"false","platform.opendatahub.io/version":"3.7.0-ea.1","platform.opendatahub.io/instance.name":"trainer"}},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1}}]}`)
	f.json("GET", "/apis/apps/v1/namespaces/redhat-ods-operator/deployments", http.StatusOK, `{"items":[]}`)
	resp := diagnostics.CheckManagedConfig(c)
	var un *Problem
	for i := range resp.Problems {
		if resp.Problems[i].ID == "deployment-unmanaged-trainer-operator-controller-manager" {
			un = &resp.Problems[i]
		}
	}
	if un == nil || !strings.Contains(un.Fix, "PlatformModule trainer") || !strings.Contains(un.Fix, "the Platform") ||
		!strings.Contains(un.TechnicalCmd, "oc annotate platformmodules.config.opendatahub.io trainer") || !strings.Contains(un.TechnicalCmd, "oc annotate platforms.config.opendatahub.io") ||
		strings.Contains(un.Fix, "10 hours") {
		t.Fatalf("unmanaged = %+v (problems %v)", un, resp.Problems)
	}
	if !strings.Contains(resp.Check.Detail, "could not tell") {
		t.Fatalf("check = %+v", resp.Check)
	}
}
