package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
)

// Tests for the "Webhook Services" check (diagnostics_webhook_services.go):
// admission webhooks outside RHOAI whose Service is gone.

func serveConfigs(f *fakeAPI, configs ...whFixture) {
	var v, m []any
	for _, w := range configs {
		if w.kind == "m" {
			m = append(m, w.object())
		} else {
			v = append(v, w.object())
		}
	}
	f.obj(vwcPath, map[string]any{"items": v})
	f.obj(mwcPath, map[string]any{"items": m})
}

func olmLabels(csv, ns string) map[string]string {
	return map[string]string{"olm.owner": csv, "olm.owner.namespace": ns, "olm.owner.kind": "ClusterServiceVersion"}
}

func problemByID(out diagnostics.CheckOutput, id string) *Problem {
	for i := range out.Problems {
		if out.Problems[i].ID == id {
			return &out.Problems[i]
		}
	}
	return nil
}

// The RHCL 1.5 case: the old operators' CSVs are gone, and their webhook
// configurations still call the Services those CSVs had.
func TestWebhookServices_GoneServiceWithFailIsCritical(t *testing.T) {
	f, c := newFakeAPI(t)
	serveConfigs(f,
		whFixture{name: "authorino.kuadrant.io", labels: olmLabels("authorino-operator.v1.4.3", "openshift-operators"), services: []string{"openshift-operators/authorino-webhooks"}},
		whFixture{name: "limitador.kuadrant.io", kind: "m", labels: olmLabels("limitador-operator.v1.4.3", "openshift-operators"), services: []string{"openshift-operators/limitador-webhook-service"}},
		whFixture{name: "healthy.example.io", services: []string{"cert-manager/cert-manager-webhook"}},
	)
	f.json("GET", svcPath("cert-manager", "cert-manager-webhook"), http.StatusOK, `{"metadata":{"name":"cert-manager-webhook"}}`)
	f.json("GET", "/apis/operators.coreos.com/v1alpha1/namespaces/openshift-operators/clusterserviceversions/limitador-operator.v1.4.3", http.StatusOK,
		`{"metadata":{"name":"limitador-operator.v1.4.3"},"status":{"phase":"Failed"}}`)

	out := diagnostics.CheckWebhookServices(c)
	assertWrites(t, f)
	p := problemByID(out, "webhook-service-gone")
	if p == nil || p.Severity != "critical" || p.AutoFixable || p.AutoFixAction != "" {
		t.Fatalf("problem = %+v", out.Problems)
	}
	if p.Title != "2 admission webhooks call a Service that does not exist" {
		t.Errorf("title = %q", p.Title)
	}
	ev := strings.Join(p.Evidence, "\n")
	for _, want := range []string{
		"ValidatingWebhookConfiguration authorino.kuadrant.io, webhook hook0: Service openshift-operators/authorino-webhooks not found; " +
			"the CSV named in olm.owner, openshift-operators/authorino-operator.v1.4.3, is absent; if no newer CSV of that operator exists in openshift-operators, the configuration is a leftover",
		"MutatingWebhookConfiguration limitador.kuadrant.io, webhook hook0: Service openshift-operators/limitador-webhook-service not found; " +
			"the CSV named in olm.owner, openshift-operators/limitador-operator.v1.4.3, is present (phase Failed)",
	} {
		if !strings.Contains(ev, want) {
			t.Errorf("evidence lacks %q:\n%s", want, ev)
		}
	}
	if strings.Contains(ev, "healthy.example.io") {
		t.Errorf("a webhook whose Service exists is reported:\n%s", ev)
	}
	for _, want := range []string{
		"oc get validatingwebhookconfiguration authorino.kuadrant.io -o yaml",
		"oc get service authorino-webhooks -n openshift-operators",
		"oc get mutatingwebhookconfiguration limitador.kuadrant.io -o yaml",
		"oc get csv -n openshift-operators",
	} {
		if !strings.Contains(p.TechnicalCmd, want) {
			t.Errorf("command lacks %q:\n%s", want, p.TechnicalCmd)
		}
	}
	if strings.Join(p.AffectedObjects, ",") != "ValidatingWebhookConfiguration authorino.kuadrant.io,MutatingWebhookConfiguration limitador.kuadrant.io" {
		t.Errorf("affected = %q", p.AffectedObjects)
	}
	if !strings.Contains(p.Fix, "oc delete validatingwebhookconfiguration <name>") || !strings.Contains(p.Fix, "oc get csv -n <namespace>") || strings.Contains(p.Fix, "`") {
		t.Errorf("fix = %q", p.Fix)
	}
	if out.Check.Status != "fail" || !strings.HasPrefix(out.Check.Detail, "2 webhooks with failurePolicy Fail call a Service that does not exist") {
		t.Errorf("check = %+v", out.Check)
	}
}

// A webhook with failurePolicy Ignore blocks nothing: info, and the check
// passes.
func TestWebhookServices_IgnorePolicyIsInfo(t *testing.T) {
	f, c := newFakeAPI(t)
	serveConfigs(f, whFixture{name: "optional.example.io", ignore: true, services: []string{"example/gone"}})

	out := diagnostics.CheckWebhookServices(c)
	assertWrites(t, f)
	if problemByID(out, "webhook-service-gone") != nil {
		t.Fatalf("an Ignore webhook is reported as blocking: %+v", out.Problems)
	}
	p := problemByID(out, "webhook-service-gone-ignored")
	if p == nil || p.Severity != "info" || p.AutoFixable {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if p.Title != "1 admission webhook with failurePolicy Ignore calls a Service that does not exist" {
		t.Errorf("title = %q", p.Title)
	}
	if !strings.Contains(strings.Join(p.Evidence, "\n"), "ValidatingWebhookConfiguration optional.example.io, webhook hook0: Service example/gone not found") {
		t.Errorf("evidence = %q", p.Evidence)
	}
	if out.Check.Status != "pass" || !strings.Contains(out.Check.Detail, "1 webhook with failurePolicy Ignore calls a Service that does not exist") {
		t.Errorf("check = %+v", out.Check)
	}
}

// One configuration may hold webhooks of both policies: each is judged on
// its own failurePolicy.
func TestWebhookServices_MixedPoliciesSplit(t *testing.T) {
	f, c := newFakeAPI(t)
	f.obj(vwcPath, map[string]any{"items": []any{map[string]any{
		"metadata": map[string]any{"name": "mixed.example.io"},
		"webhooks": []any{
			map[string]any{"name": "strict.example.io", "failurePolicy": "Fail", "clientConfig": map[string]any{"service": map[string]any{"namespace": "example", "name": "gone"}}},
			map[string]any{"name": "lenient.example.io", "failurePolicy": "Ignore", "clientConfig": map[string]any{"service": map[string]any{"namespace": "example", "name": "gone"}}},
		},
	}}})
	f.obj(mwcPath, map[string]any{"items": []any{}})

	out := diagnostics.CheckWebhookServices(c)
	crit, info := problemByID(out, "webhook-service-gone"), problemByID(out, "webhook-service-gone-ignored")
	if crit == nil || info == nil {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if len(crit.Evidence) != 1 || !strings.Contains(crit.Evidence[0], "webhook strict.example.io") {
		t.Errorf("critical evidence = %q", crit.Evidence)
	}
	if len(info.Evidence) != 1 || !strings.Contains(info.Evidence[0], "webhook lenient.example.io") {
		t.Errorf("info evidence = %q", info.Evidence)
	}
	// The shared Service is read once.
	if n := len(f.requests("GET", svcPath("example", "gone"))); n != 1 {
		t.Errorf("Service read %d times", n)
	}
}

// RHOAI's configurations are left to "Stale webhooks" (no second report),
// webhooks called by URL cannot be checked, and a cluster where every
// Service exists passes.
func TestWebhookServices_SkipsRHOAIAndURLHooks(t *testing.T) {
	f, c := newFakeAPI(t)
	serveConfigs(f,
		whFixture{name: "dscinitialization-v2-validator.opendatahub.io-x", labels: olmOwned("rhods-operator.3.6.0"), services: []string{"redhat-ods-operator/gone-operator-service"}},
		whFixture{name: "inferenceservice.serving.kserve.io", labels: map[string]string{"platform.opendatahub.io/part-of": "kserve"}, services: []string{"redhat-ods-applications/gone"}},
		whFixture{name: "external.example.io", urls: []string{"https://webhook.example.invalid/validate"}},
		whFixture{name: "healthy.example.io", services: []string{"cert-manager/cert-manager-webhook"}},
	)
	f.json("GET", svcPath("cert-manager", "cert-manager-webhook"), http.StatusOK, `{}`)

	out := diagnostics.CheckWebhookServices(c)
	if len(out.Problems) != 0 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if n := len(f.requests("GET", svcPath("redhat-ods-operator", "gone-operator-service"))) + len(f.requests("GET", svcPath("redhat-ods-applications", "gone"))); n != 0 {
		t.Errorf("RHOAI webhook Services read %d times", n)
	}
	want := "Checked 1 Service called by 1 webhook in 2 webhook configurations outside RHOAI: it exists; 1 webhook calls a URL, which cannot be checked; RHOAI's own webhooks are checked by Stale webhooks"
	if out.Check.Status != "pass" || out.Check.Detail != want {
		t.Errorf("check = %+v\nwant detail %q", out.Check, want)
	}
}

// A Service that cannot be read is not reported as gone, and the check
// says what it could not verify.
func TestWebhookServices_UnreadableServiceIsNotGone(t *testing.T) {
	f, c := newFakeAPI(t)
	serveConfigs(f, whFixture{name: "guarded.example.io", services: []string{"example/forbidden"}})
	f.status("GET", svcPath("example", "forbidden"), http.StatusForbidden, "Forbidden")

	out := diagnostics.CheckWebhookServices(c)
	if len(out.Problems) != 0 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if out.Check.Status != "warn" || !strings.HasPrefix(out.Check.Detail, "No Service could be read; could not verify: Service example/forbidden:") {
		t.Errorf("check = %+v", out.Check)
	}
}

// A configuration list that fails makes the check warn; the other list is
// still checked.
func TestWebhookServices_ListFailureWarns(t *testing.T) {
	f, c := newFakeAPI(t)
	f.status("GET", vwcPath, http.StatusInternalServerError, "InternalError")
	f.obj(mwcPath, map[string]any{"items": []any{whFixture{name: "m.example.io", services: []string{"example/gone"}}.object()}})

	out := diagnostics.CheckWebhookServices(c)
	if problemByID(out, "webhook-service-gone") == nil {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if out.Check.Status != "fail" || !strings.Contains(out.Check.Detail, "could not verify: list validatingwebhookconfigurations") {
		t.Errorf("check = %+v", out.Check)
	}
}

// A CSV that is terminating, or cannot be read, is said so; a
// configuration without olm.owner gets no CSV text.
func TestWebhookServices_OwnerStates(t *testing.T) {
	f, c := newFakeAPI(t)
	serveConfigs(f,
		whFixture{name: "deleting.example.io", labels: olmLabels("deleting.v1", "ops"), services: []string{"ops/gone-a"}},
		whFixture{name: "unreadable.example.io", labels: olmLabels("unreadable.v1", "ops"), services: []string{"ops/gone-b"}},
		whFixture{name: "unowned.example.io", services: []string{"ops/gone-c"}},
	)
	f.json("GET", "/apis/operators.coreos.com/v1alpha1/namespaces/ops/clusterserviceversions/deleting.v1", http.StatusOK,
		`{"metadata":{"deletionTimestamp":"2026-11-27T00:00:00Z"},"status":{"phase":"Succeeded"}}`)
	f.status("GET", "/apis/operators.coreos.com/v1alpha1/namespaces/ops/clusterserviceversions/unreadable.v1", http.StatusForbidden, "Forbidden")

	out := diagnostics.CheckWebhookServices(c)
	p := problemByID(out, "webhook-service-gone")
	if p == nil || len(p.Evidence) != 3 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if !strings.HasSuffix(p.Evidence[0], "; the CSV named in olm.owner, ops/deleting.v1, is terminating (deletionTimestamp set)") {
		t.Errorf("deleting CSV: %q", p.Evidence[0])
	}
	if !strings.Contains(p.Evidence[1], "; the CSV named in olm.owner, ops/unreadable.v1, could not be read:") {
		t.Errorf("unreadable CSV: %q", p.Evidence[1])
	}
	if p.Evidence[2] != "ValidatingWebhookConfiguration unowned.example.io, webhook hook0: Service ops/gone-c not found" {
		t.Errorf("unowned: %q", p.Evidence[2])
	}
}

// The check is part of both profiles' Diagnostics.
func TestWebhookServices_InBothProfiles(t *testing.T) {
	full, gitops := false, false
	for _, chk := range diagnostics.Checks {
		full = full || chk.Name == diagnostics.WebhookServicesCheckName
	}
	for _, chk := range diagnostics.GitOpsChecks {
		gitops = gitops || chk.Name == diagnostics.WebhookServicesCheckName
	}
	if !full || !gitops {
		t.Errorf("in the full profile: %v, in the gitops profile: %v", full, gitops)
	}
}

// While an RHOAI install is in flight, Stale webhooks evaluates nothing, so
// this check covers RHOAI's configurations and says why.
func TestWebhookServices_ChecksRHOAIWhileItInstalls(t *testing.T) {
	f, c := newFakeAPI(t)
	serveConfigs(f,
		whFixture{name: "dscinitialization-v2-validator.opendatahub.io-x", labels: olmOwned("rhods-operator.3.7.0"), services: []string{"redhat-ods-operator/gone-operator-service"}},
		whFixture{name: "healthy.example.io", services: []string{"cert-manager/cert-manager-webhook"}},
	)
	f.json("GET", svcPath("cert-manager", "cert-manager-webhook"), http.StatusOK, `{}`)
	f.obj(csvBase, map[string]any{"items": []any{map[string]any{
		"metadata": map[string]any{"name": "rhods-operator.3.7.0"}, "status": map[string]any{"phase": "Installing"},
	}}})
	f.json("GET", csvBase+"/rhods-operator.3.7.0", http.StatusOK, `{"metadata":{"name":"rhods-operator.3.7.0"},"status":{"phase":"Installing"}}`)

	if stale := diagnostics.CheckStaleWebhooks(c); len(stale.Problems) != 0 {
		t.Fatalf("Stale webhooks evaluated during the install: %+v", stale.Problems)
	}
	out := diagnostics.CheckWebhookServices(c)
	assertWrites(t, f)
	p := problemByID(out, "webhook-service-gone")
	if p == nil || len(p.Evidence) != 1 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	want := "ValidatingWebhookConfiguration dscinitialization-v2-validator.opendatahub.io-x, webhook hook0: Service redhat-ods-operator/gone-operator-service not found; " +
		"the CSV named in olm.owner, redhat-ods-operator/rhods-operator.3.7.0, is present (phase Installing); " +
		"an RHOAI install is in progress (rhods-operator.3.7.0 is Installing), which may bring the Service back"
	if p.Evidence[0] != want {
		t.Errorf("evidence = %q\nwant       %q", p.Evidence[0], want)
	}
	if !strings.Contains(out.Check.Detail, "RHOAI's 1 webhook configuration is checked here because Stale webhooks skips them while an RHOAI install is in progress (rhods-operator.3.7.0 is Installing)") ||
		!strings.HasPrefix(out.Check.Detail, "1 webhook with failurePolicy Fail calls a Service that does not exist") {
		t.Errorf("detail = %q", out.Check.Detail)
	}
}

// Only URL webhooks: nothing could be checked, and the pass says so.
func TestWebhookServices_OnlyURLHooksSaysNothingChecked(t *testing.T) {
	f, c := newFakeAPI(t)
	serveConfigs(f, whFixture{name: "external.example.io", urls: []string{"https://webhook.example.invalid/validate"}})

	out := diagnostics.CheckWebhookServices(c)
	want := "No Service to check: no webhook in 1 webhook configuration outside RHOAI calls a Service; 1 webhook calls a URL, which cannot be checked"
	if len(out.Problems) != 0 || out.Check.Status != "pass" || out.Check.Detail != want {
		t.Errorf("out = %+v\nwant detail %q", out, want)
	}
}

// The pass names how many Services, webhooks and configurations it checked.
func TestWebhookServices_PassIsScopedToWhatWasChecked(t *testing.T) {
	f, c := newFakeAPI(t)
	serveConfigs(f,
		whFixture{name: "a.example.io", services: []string{"ns/a", "ns/b"}},
		whFixture{name: "b.example.io", kind: "m", services: []string{"ns/a"}},
	)
	f.json("GET", svcPath("ns", "a"), http.StatusOK, `{}`)
	f.json("GET", svcPath("ns", "b"), http.StatusOK, `{}`)

	out := diagnostics.CheckWebhookServices(c)
	want := "Checked 2 Services called by 3 webhooks in 2 webhook configurations outside RHOAI: all exist"
	if len(out.Problems) != 0 || out.Check.Status != "pass" || out.Check.Detail != want {
		t.Errorf("out = %+v\nwant detail %q", out, want)
	}
}

// Configurations of one operator share their CSV: it is read once.
func TestWebhookServices_ReadsEachCSVOnce(t *testing.T) {
	f, c := newFakeAPI(t)
	labels := olmLabels("op.v1", "ops")
	serveConfigs(f,
		whFixture{name: "one.example.io", labels: labels, services: []string{"ops/gone-a"}},
		whFixture{name: "two.example.io", kind: "m", labels: labels, services: []string{"ops/gone-b"}},
	)
	csvPath := "/apis/operators.coreos.com/v1alpha1/namespaces/ops/clusterserviceversions/op.v1"

	out := diagnostics.CheckWebhookServices(c)
	p := problemByID(out, "webhook-service-gone")
	if p == nil || len(p.Evidence) != 2 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if n := len(f.requests("GET", csvPath)); n != 1 {
		t.Errorf("CSV read %d times", n)
	}
	if strings.Count(p.TechnicalCmd, "oc get csv -n ops") != 1 {
		t.Errorf("command = %q", p.TechnicalCmd)
	}
}
