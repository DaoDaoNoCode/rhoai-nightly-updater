package cluster

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
)

// Tests for the "Aggregated APIs" check (diagnostics_apiservices.go):
// APIServices whose backing Service the API server reports unavailable.

const apiServicesPath = "/apis/apiregistration.k8s.io/v1/apiservices"

// apiSvc is one APIService of a test: svc "" is served by the API server
// itself; status "" has no Available condition.
type apiSvc struct {
	name, svc, status, reason, message string
	uid                                string
	labels, annotations                map[string]string
	owners                             []map[string]any
}

func (a apiSvc) object() map[string]any {
	version, group, _ := strings.Cut(a.name, ".")
	meta := map[string]any{"name": a.name}
	if a.uid != "" {
		meta["uid"] = a.uid
	}
	if a.labels != nil {
		meta["labels"] = a.labels
	}
	if a.annotations != nil {
		meta["annotations"] = a.annotations
	}
	if a.owners != nil {
		meta["ownerReferences"] = a.owners
	}
	spec := map[string]any{"group": group, "version": version, "caBundle": "LS0tLS1CRUdJTi0tLS0t", "groupPriorityMinimum": 1000, "versionPriority": 15}
	if a.svc != "" {
		ns, name, _ := strings.Cut(a.svc, "/")
		spec["service"] = map[string]any{"namespace": ns, "name": name, "port": 443}
	}
	obj := map[string]any{"metadata": meta, "spec": spec}
	if a.status != "" {
		obj["status"] = map[string]any{"conditions": []any{map[string]any{
			"type": "Available", "status": a.status, "reason": a.reason, "message": a.message,
			"lastTransitionTime": "2026-11-30T09:00:00Z",
		}}}
	}
	return obj
}

func serveAPIServices(f *fakeAPI, as ...apiSvc) {
	items := []any{}
	for _, a := range as {
		items = append(items, a.object())
	}
	f.obj(apiServicesPath, map[string]any{"items": items})
}

func pinAPIServiceClock(t *testing.T) {
	t.Cleanup(diagnostics.SetWallClockForTest(func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) }))
}

// Every reason the aggregator sets for Available=False is worded, an
// unknown one too, without its raw reason or message; local APIServices
// are not checked.
func TestAPIServices_UnavailableAreReportedInPlainWords(t *testing.T) {
	pinAPIServiceClock(t)
	f, c := newFakeAPI(t)
	serveAPIServices(f,
		apiSvc{name: "v1.apps"},
		apiSvc{name: "v1beta1.gone.example.io", svc: "ops/gone-api", status: "False", reason: "ServiceNotFound", message: `service/gone-api in "ops" is not present`},
		apiSvc{name: "v1beta1.empty.example.io", svc: "ops/empty-api", status: "False", reason: "MissingEndpoints", message: "endpoints have no addresses",
			annotations: map[string]string{"meta.helm.sh/release-name": "empty", "meta.helm.sh/release-namespace": "ops"}},
		apiSvc{name: "v1beta1.slow.example.io", svc: "ops/slow-api", status: "False", reason: "FailedDiscoveryCheck", message: "failing or missing response from https://10.128.0.7:6443/apis/slow.example.io/v1beta1",
			owners: []map[string]any{{"kind": "Deployment", "name": "slow-operator"}}},
		apiSvc{name: "v1beta1.odd.example.io", svc: "ops/odd-api", status: "False", reason: "SomeFutureReason", message: "secret detail 10.0.0.1"},
		apiSvc{name: "v1beta1.fine.example.io", svc: "ops/fine-api", status: "True", reason: "Passed"},
	)

	out := diagnostics.CheckAPIServices(c)
	assertWrites(t, f)
	p := problemByID(out, "apiservice-unavailable")
	if p == nil || p.Severity != "warning" || p.AutoFixable || p.AutoFixAction != "" {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if p.Title != "4 APIServices are unavailable" {
		t.Errorf("title = %q", p.Title)
	}
	want := []string{
		"APIService v1beta1.empty.example.io: its Service ops/empty-api has no ready endpoints (no pod serves it), since 2026-11-30T09:00:00Z (3h0m ago); Helm release ops/empty; the backing service is down: check its pods in ops",
		"APIService v1beta1.gone.example.io: its Service ops/gone-api no longer exists, since 2026-11-30T09:00:00Z (3h0m ago); no label or owner reference says who made it; " +
			"find out which operator or install created it before removing anything (" +
			`oc get apiservice v1beta1.gone.example.io -o jsonpath='{.metadata.uid}{"\n"}{.spec.service}{"\n"}{.metadata.ownerReferences}{"\n"}` +
			`{.metadata.labels.olm\.owner}{"\n"}{.metadata.labels.olm\.owner\.namespace}{"\n"}'` +
			" shows its uid, Service reference, owner references and olm.owner labels)",
		"APIService v1beta1.odd.example.io: the API server reports it unavailable through its Service ops/odd-api, since 2026-11-30T09:00:00Z (3h0m ago); no label or owner reference says who made it; the backing service is down: check its pods in ops",
		"APIService v1beta1.slow.example.io: the API server cannot reach it through its Service ops/slow-api, since 2026-11-30T09:00:00Z (3h0m ago); owned by Deployment slow-operator; the backing service is down: check its pods in ops",
	}
	if strings.Join(p.Evidence, "\n") != strings.Join(want, "\n") {
		t.Errorf("evidence:\n%s\nwant:\n%s", strings.Join(p.Evidence, "\n"), strings.Join(want, "\n"))
	}
	all := p.Title + p.Description + p.Fix + p.LearnMore + p.TechnicalCmd + strings.Join(p.Evidence, "") + out.Check.Detail
	for _, leaked := range []string{"10.128.0.7", "10.0.0.1", "SomeFutureReason", "is not present", "LS0t", "v1.apps"} {
		if strings.Contains(all, leaked) {
			t.Errorf("the report shows %q", leaked)
		}
	}
	// Without olm.owner and a gone CSV, removal is never suggested.
	if strings.Contains(strings.Join(p.Evidence, ""), "oc delete") {
		t.Errorf("a deletion is suggested: %q", p.Evidence)
	}
	for _, c := range []string{"oc get apiservice v1beta1.gone.example.io -o yaml", "oc get service gone-api -n ops", "oc get pods -n ops"} {
		if !strings.Contains(p.TechnicalCmd, c) {
			t.Errorf("commands lack %q:\n%s", c, p.TechnicalCmd)
		}
	}
	if strings.Count(p.TechnicalCmd, "oc get pods -n ops") != 1 {
		t.Errorf("commands repeat: %q", p.TechnicalCmd)
	}
	if len(p.AffectedObjects) != 4 || p.AffectedObjects[0] != "APIService v1beta1.empty.example.io" {
		t.Errorf("affected = %q", p.AffectedObjects)
	}
	wantDetail := "4 of 5 APIServices served by a Service are unavailable; 1 APIService served by the API server itself is not checked"
	if out.Check.Status != "fail" || out.Check.Detail != wantDetail {
		t.Errorf("check = %+v\nwant detail %q", out.Check, wantDetail)
	}
}

// A Service that no longer exists is not called down, also without
// olm.owner: with nothing on the APIService saying who made it, the line
// asks to find its creator first; with a label, Helm release or owner
// reference, it asks to check that. Neither suggests a removal.
func TestAPIServices_GoneServiceWithoutOLMOwner(t *testing.T) {
	pinAPIServiceClock(t)
	f, c := newFakeAPI(t)
	serveAPIServices(f,
		apiSvc{name: "v1.helmgone.example.io", svc: "ops/helmgone-api", status: "False", reason: "ServiceNotFound",
			annotations: map[string]string{"meta.helm.sh/release-name": "helmgone", "meta.helm.sh/release-namespace": "ops"}},
		apiSvc{name: "v1.ownedgone.example.io", svc: "ops/ownedgone-api", status: "False", reason: "ServiceNotFound",
			owners: []map[string]any{{"kind": "Deployment", "name": "gone-operator"}}},
		apiSvc{name: "V1.Bad_Name", svc: "ops/bad-api", status: "False", reason: "ServiceNotFound"},
	)

	out := diagnostics.CheckAPIServices(c)
	assertWrites(t, f)
	p := problemByID(out, "apiservice-unavailable")
	if p == nil || len(p.Evidence) != 3 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	want := []string{
		`APIService "V1.Bad_Name": its Service ops/bad-api no longer exists, since 2026-11-30T09:00:00Z (3h0m ago); no label or owner reference says who made it; ` +
			"find out which operator or install created it before removing anything; its name is not a valid Kubernetes name, so no command is shown for it",
		"APIService v1.helmgone.example.io: its Service ops/helmgone-api no longer exists, since 2026-11-30T09:00:00Z (3h0m ago); Helm release ops/helmgone; " +
			"that may still manage it, so check it before removing anything",
		"APIService v1.ownedgone.example.io: its Service ops/ownedgone-api no longer exists, since 2026-11-30T09:00:00Z (3h0m ago); owned by Deployment gone-operator; " +
			"that may still manage it, so check it before removing anything",
	}
	if strings.Join(p.Evidence, "\n") != strings.Join(want, "\n") {
		t.Errorf("evidence:\n%s\nwant:\n%s", strings.Join(p.Evidence, "\n"), strings.Join(want, "\n"))
	}
	if all := strings.Join(p.Evidence, ""); strings.Contains(all, "oc delete") || strings.Contains(all, "is down") {
		t.Errorf("evidence: %q", p.Evidence)
	}
}

// The "Service is gone" wording without olm.owner rests on the Service read
// again now: one that exists again reads as possibly recovering, one that
// cannot be read says so (without the API server's text), and neither asks
// to find the creator.
func TestAPIServices_GoneServiceWithoutOLMOwnerIsReadAgain(t *testing.T) {
	pinAPIServiceClock(t)
	f, c := newFakeAPI(t)
	serveAPIServices(f,
		apiSvc{name: "v1.back.example.io", svc: "ops/back-api", status: "False", reason: "ServiceNotFound"},
		apiSvc{name: "v1.blind.example.io", svc: "ops/blind-api", status: "False", reason: "ServiceNotFound"},
	)
	f.json("GET", svcPath("ops", "back-api"), http.StatusOK, `{"metadata":{"name":"back-api"}}`)
	f.json("GET", svcPath("ops", "blind-api"), http.StatusInternalServerError, `{"kind":"Status","status":"Failure","code":500,"message":"DISTINCT-SVC-BODY 10.9.9.9"}`)

	out := diagnostics.CheckAPIServices(c)
	assertWrites(t, f)
	p := problemByID(out, "apiservice-unavailable")
	if p == nil || len(p.Evidence) != 2 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if !strings.HasSuffix(p.Evidence[0], "; its Service exists again, so the API server has not checked it since and it may be recovering: run Diagnostics again in a minute") {
		t.Errorf("back: %q", p.Evidence[0])
	}
	if !strings.HasSuffix(p.Evidence[1], "; its Service could not be read just now, so this check cannot tell whether it is still gone: run Diagnostics again, and check its pods in ops") {
		t.Errorf("blind: %q", p.Evidence[1])
	}
	all := strings.Join(p.Evidence, "")
	if strings.Contains(all, "find out which operator") || strings.Contains(all, "DISTINCT-SVC-BODY") || strings.Contains(all, "oc delete") {
		t.Errorf("evidence: %q", p.Evidence)
	}
	for _, svc := range []string{"back-api", "blind-api"} {
		if n := len(f.requests("GET", svcPath("ops", svc))); n != 1 {
			t.Errorf("Service %s read %d times", svc, n)
		}
	}
}

// Removal is suggested only when the Service is gone and the CSV named in
// olm.owner is absent; a present or terminating CSV, or a reason other than
// ServiceNotFound, gets "check its pods". An operator in
// openshift-operators is not the platform.
func TestAPIServices_DeletionOnlyWhenServiceAndOwnerAreGone(t *testing.T) {
	pinAPIServiceClock(t)
	f, c := newFakeAPI(t)
	serveAPIServices(f,
		apiSvc{name: "v1.leftover.example.io", svc: "openshift-operators/leftover-api", status: "False", reason: "ServiceNotFound", labels: olmLabels("leftover.v1", "openshift-operators"), uid: "0b3c4d5e-1111-2222-3333-444455556666"},
		apiSvc{name: "v1.running.example.io", svc: "ops/running-api", status: "False", reason: "ServiceNotFound", labels: olmLabels("running.v2", "ops")},
		apiSvc{name: "v1.deleting.example.io", svc: "ops/deleting-api", status: "False", reason: "ServiceNotFound", labels: olmLabels("deleting.v1", "ops")},
		apiSvc{name: "v1.noendpoints.example.io", svc: "ops/noendpoints-api", status: "False", reason: "EndpointsNotFound", labels: olmLabels("gone.v1", "ops")},
		apiSvc{name: "v1.unreadable.example.io", svc: "ops/unreadable-api", status: "False", reason: "ServiceNotFound", labels: olmLabels("unreadable.v1", "ops")},
	)
	csvPath := func(ns, name string) string {
		return "/apis/operators.coreos.com/v1alpha1/namespaces/" + ns + "/clusterserviceversions/" + name
	}
	f.json("GET", csvPath("ops", "running.v2"), http.StatusOK, `{"metadata":{"name":"running.v2"},"status":{"phase":"Failed"}}`)
	f.json("GET", csvPath("ops", "deleting.v1"), http.StatusOK, `{"metadata":{"name":"deleting.v1","deletionTimestamp":"2026-11-30T11:00:00Z"},"status":{"phase":"Deleting"}}`)
	f.json("GET", csvPath("ops", "unreadable.v1"), http.StatusInternalServerError, `{"kind":"Status","status":"Failure","reason":"InternalError","code":500,"message":"etcd leader changed at 10.0.0.9"}`)

	out := diagnostics.CheckAPIServices(c)
	assertWrites(t, f)
	p := problemByID(out, "apiservice-unavailable")
	if p == nil || len(p.Evidence) != 5 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	ev := map[string]string{}
	for _, line := range p.Evidence {
		name, _, _ := strings.Cut(strings.TrimPrefix(line, "APIService "), ":")
		ev[name] = line
	}
	if got := ev["v1.leftover.example.io"]; !strings.HasSuffix(got, "; made by the CSV openshift-operators/leftover.v1 (olm.owner), which no longer exists; "+
		"its Service is still gone and nothing else owns it, so it is likely left over: if oc get csv -n openshift-operators shows no newer CSV of that operator, "+
		"check right before deleting that its uid (0b3c4d5e-1111-2222-3333-444455556666), Service reference, owner references and olm.owner labels are still the ones Observed shows "+
		`(oc get apiservice v1.leftover.example.io -o jsonpath='{.metadata.uid}{"\n"}{.spec.service}{"\n"}{.metadata.ownerReferences}{"\n"}`+
		`{.metadata.labels.olm\.owner}{"\n"}{.metadata.labels.olm\.owner\.namespace}{"\n"}'), `+
		"then delete it yourself with oc delete apiservice v1.leftover.example.io") {
		t.Errorf("leftover: %q", got)
	}
	// The Service was read again before the removal was suggested.
	if n := len(f.requests("GET", svcPath("openshift-operators", "leftover-api"))); n != 1 {
		t.Errorf("Service read %d times", n)
	}
	for name, owner := range map[string]string{
		"v1.running.example.io":     "made by the CSV ops/running.v2 (olm.owner), which is present (phase Failed)",
		"v1.deleting.example.io":    "made by the CSV ops/deleting.v1 (olm.owner), which is being deleted",
		"v1.noendpoints.example.io": "made by the CSV ops/gone.v1 (olm.owner), which no longer exists",
		"v1.unreadable.example.io":  "made by the CSV ops/unreadable.v1 (olm.owner), which could not be read",
	} {
		if got := ev[name]; !strings.HasSuffix(got, "; "+owner+"; the backing service is down: check its pods in ops") {
			t.Errorf("%s: %q", name, got)
		}
	}
	if strings.Contains(strings.Join(p.Evidence, ""), "10.0.0.9") {
		t.Errorf("a CSV read's error text is shown: %q", p.Evidence)
	}
	if !strings.Contains(p.TechnicalCmd, "oc get csv -n ops") || !strings.Contains(p.TechnicalCmd, "oc get csv -n openshift-operators") {
		t.Errorf("commands = %q", p.TechnicalCmd)
	}
}

// APIServices OpenShift manages are never offered for deletion, not even
// with their Service gone and no CSV.
func TestAPIServices_NeverSuggestsDeletingPlatformAPIs(t *testing.T) {
	pinAPIServiceClock(t)
	f, c := newFakeAPI(t)
	serveAPIServices(f,
		apiSvc{name: "v1.apps.openshift.io", svc: "openshift-apiserver/api", status: "False", reason: "ServiceNotFound"},
		apiSvc{name: "v1beta1.metrics.k8s.io", svc: "openshift-monitoring/metrics-server", status: "False", reason: "ServiceNotFound"},
		apiSvc{name: "v1.packages.operators.coreos.com", svc: "openshift-operator-lifecycle-manager/packageserver-service", status: "False", reason: "ServiceNotFound",
			labels: olmLabels("packageserver", "openshift-operator-lifecycle-manager")},
	)

	out := diagnostics.CheckAPIServices(c)
	p := problemByID(out, "apiservice-unavailable")
	if p == nil || len(p.Evidence) != 3 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if p.Title != "3 APIServices are unavailable: v1.apps.openshift.io, v1.packages.operators.coreos.com, v1beta1.metrics.k8s.io" {
		t.Errorf("title = %q", p.Title)
	}
	for _, line := range p.Evidence {
		if strings.Contains(line, "oc delete") || !strings.Contains(line, "; OpenShift manages it: do not delete it, check its cluster operator and the pods of openshift-") {
			t.Errorf("evidence: %q", line)
		}
	}
	if !strings.Contains(p.TechnicalCmd, "oc get clusteroperators") {
		t.Errorf("commands = %q", p.TechnicalCmd)
	}
	// The platform's CSV is not read: nothing would be done with it.
	if n := len(f.requests("GET", "/apis/operators.coreos.com/v1alpha1/namespaces/openshift-operator-lifecycle-manager/clusterserviceversions/packageserver")); n != 0 {
		t.Errorf("packageserver CSV read %d times", n)
	}
}

// Available Unknown, or no condition yet, is info, not a defect.
func TestAPIServices_UnknownIsInfo(t *testing.T) {
	pinAPIServiceClock(t)
	f, c := newFakeAPI(t)
	serveAPIServices(f,
		apiSvc{name: "v1.apps"},
		apiSvc{name: "v1.checking.example.io", svc: "ops/checking-api", status: "Unknown", reason: "ServiceAccessError", message: "cannot be checked due to: 10.1.2.3"},
		apiSvc{name: "v1.new.example.io", svc: "ops/new-api"},
		apiSvc{name: "v1.fine.example.io", svc: "ops/fine-api", status: "True", reason: "Passed"},
	)

	out := diagnostics.CheckAPIServices(c)
	if problemByID(out, "apiservice-unavailable") != nil {
		t.Fatalf("Unknown reported as unavailable: %+v", out.Problems)
	}
	p := problemByID(out, "apiservice-availability-unknown")
	if p == nil || p.Severity != "info" || len(p.Evidence) != 2 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	want := []string{
		"APIService v1.checking.example.io: the API server could not tell whether it is available through its Service ops/checking-api, since 2026-11-30T09:00:00Z (3h0m ago); no label or owner reference says who made it",
		"APIService v1.new.example.io: the API server has not reported whether it is available through its Service ops/new-api; no label or owner reference says who made it",
	}
	if strings.Join(p.Evidence, "\n") != strings.Join(want, "\n") {
		t.Errorf("evidence:\n%s\nwant:\n%s", strings.Join(p.Evidence, "\n"), strings.Join(want, "\n"))
	}
	if strings.Contains(strings.Join(p.Evidence, "")+p.Description, "10.1.2.3") {
		t.Errorf("the raw message is shown")
	}
	wantDetail := "Checked 3 APIServices served by a Service: none is reported unavailable; 2 are not confirmed available yet; 1 APIService served by the API server itself is not checked"
	if out.Check.Status != "pass" || out.Check.Detail != wantDetail {
		t.Errorf("check = %+v\nwant detail %q", out.Check, wantDetail)
	}
}

// A healthy cluster passes and says what it checked.
func TestAPIServices_AllAvailablePasses(t *testing.T) {
	f, c := newFakeAPI(t)
	serveAPIServices(f,
		apiSvc{name: "v1.apps"}, apiSvc{name: "v1.batch"},
		apiSvc{name: "v1.route.openshift.io", svc: "openshift-apiserver/api", status: "True", reason: "Passed"},
		apiSvc{name: "v1beta1.metrics.k8s.io", svc: "openshift-monitoring/metrics-server", status: "True", reason: "Passed"},
	)

	out := diagnostics.CheckAPIServices(c)
	want := "Checked 2 APIServices served by a Service: all are available; 2 APIServices served by the API server itself are not checked"
	if len(out.Problems) != 0 || out.Check.Status != "pass" || out.Check.Detail != want {
		t.Errorf("out = %+v\nwant detail %q", out, want)
	}
	if n := f.requestCount(); n != 1 {
		t.Errorf("%d requests, want the one list", n)
	}
}

// A list that fails is "cannot evaluate", never a pass: a 403 says the
// ClusterRole lacks the rule and to redeploy; any other failure says so
// without the API server's text.
func TestAPIServices_ListFailureCannotEvaluate(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		want string
	}{
		{"forbidden", http.StatusForbidden, "Cannot evaluate: the updater's ServiceAccount may not list APIServices. Its ClusterRole lacks that rule"},
		{"server error", http.StatusInternalServerError, "Cannot evaluate: listing the APIServices failed (HTTP 500)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFakeAPI(t)
			f.json("GET", apiServicesPath, tc.code, `{"kind":"Status","status":"Failure","reason":"X","code":`+itoa(tc.code)+`,"message":"raw text from 10.0.0.5"}`)

			out := diagnostics.CheckAPIServices(c)
			if len(out.Problems) != 0 || out.Check.Status != "warn" || !strings.HasPrefix(out.Check.Detail, tc.want) {
				t.Errorf("out = %+v", out)
			}
			if strings.Contains(out.Check.Detail, "10.0.0.5") {
				t.Errorf("the API server's text is shown: %q", out.Check.Detail)
			}
			if tc.code == http.StatusForbidden && !strings.Contains(out.Check.Detail, "redeploy the updater from the current template") {
				t.Errorf("detail = %q", out.Check.Detail)
			}
		})
	}
}

// An answer without any APIService is not "nothing is down": every API
// server registers its built-in groups.
func TestAPIServices_EmptyListCannotEvaluate(t *testing.T) {
	f, c := newFakeAPI(t)
	f.obj(apiServicesPath, map[string]any{"items": []any{}})

	out := diagnostics.CheckAPIServices(c)
	if len(out.Problems) != 0 || out.Check.Status != "warn" || !strings.HasPrefix(out.Check.Detail, "Cannot evaluate: the API server listed no APIService") {
		t.Errorf("out = %+v", out)
	}
}

// Down APIServices of one operator share their CSV: it is read once.
func TestAPIServices_ReadsEachCSVOnce(t *testing.T) {
	f, c := newFakeAPI(t)
	labels := olmLabels("op.v1", "ops")
	serveAPIServices(f,
		apiSvc{name: "v1.a.example.io", svc: "ops/api", status: "False", reason: "ServiceNotFound", labels: labels},
		apiSvc{name: "v1beta1.a.example.io", svc: "ops/api", status: "False", reason: "ServiceNotFound", labels: labels},
	)
	csvPath := "/apis/operators.coreos.com/v1alpha1/namespaces/ops/clusterserviceversions/op.v1"

	out := diagnostics.CheckAPIServices(c)
	if p := problemByID(out, "apiservice-unavailable"); p == nil || len(p.Evidence) != 2 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if n := len(f.requests("GET", csvPath)); n != 1 {
		t.Errorf("CSV read %d times", n)
	}
	// Both are removal candidates on the same Service: it is read once.
	if n := len(f.requests("GET", svcPath("ops", "api"))); n != 1 {
		t.Errorf("Service read %d times", n)
	}
}

// The check is part of both profiles' Diagnostics.
func TestAPIServices_InBothProfiles(t *testing.T) {
	full, gitops := false, false
	for _, chk := range diagnostics.Checks {
		full = full || chk.Name == diagnostics.APIServicesCheckName
	}
	for _, chk := range diagnostics.GitOpsChecks {
		gitops = gitops || chk.Name == diagnostics.APIServicesCheckName
	}
	if !full || !gitops {
		t.Errorf("in the full profile: %v, in the gitops profile: %v", full, gitops)
	}
}

// Removal needs evidence read now: a condition that still says
// ServiceNotFound while the Service exists again, a Service that cannot be
// read now, and an owner reference all keep the advice investigative.
func TestAPIServices_RemovalNeedsFreshEvidence(t *testing.T) {
	pinAPIServiceClock(t)
	f, c := newFakeAPI(t)
	serveAPIServices(f,
		apiSvc{name: "v1.back.example.io", svc: "ops/back-api", status: "False", reason: "ServiceNotFound", labels: olmLabels("back.v1", "ops")},
		apiSvc{name: "v1.unread.example.io", svc: "ops/unread-api", status: "False", reason: "ServiceNotFound", labels: olmLabels("unread.v1", "ops")},
		apiSvc{name: "v1.owned.example.io", svc: "ops/owned-api", status: "False", reason: "ServiceNotFound", labels: olmLabels("owned.v1", "ops"),
			owners: []map[string]any{{"kind": "Deployment", "name": "owned-operator"}}},
	)
	f.json("GET", svcPath("ops", "back-api"), http.StatusOK, `{"metadata":{"name":"back-api"}}`)
	f.status("GET", svcPath("ops", "unread-api"), http.StatusInternalServerError, "InternalError")

	out := diagnostics.CheckAPIServices(c)
	assertWrites(t, f)
	p := problemByID(out, "apiservice-unavailable")
	if p == nil || len(p.Evidence) != 3 {
		t.Fatalf("problems = %+v", out.Problems)
	}
	if strings.Contains(strings.Join(p.Evidence, ""), "oc delete") {
		t.Errorf("a removal is suggested: %q", p.Evidence)
	}
	for i, want := range []string{
		"which no longer exists; its Service exists again, so the API server has not checked it since: run Diagnostics again in a minute (no removal is suggested)",
		"which no longer exists; owned by Deployment owned-operator: that owner may still manage it, so check it before removing anything",
		"which no longer exists; its Service could not be read just now, so no removal is suggested: check its pods in ops",
	} {
		if !strings.HasSuffix(p.Evidence[i], want) {
			t.Errorf("evidence %d = %q\nwant suffix %q", i, p.Evidence[i], want)
		}
	}
	// An owner reference settles it without reading the Service again.
	if n := len(f.requests("GET", svcPath("ops", "owned-api"))); n != 0 {
		t.Errorf("owned Service read %d times", n)
	}
}

// Whoever may write an APIService chooses its Service reference (the API
// server checks it for presence only): a name that is not a valid
// Kubernetes name never reaches a copyable command.
func TestAPIServices_MalformedReferencesGetNoCommand(t *testing.T) {
	pinAPIServiceClock(t)
	f, c := newFakeAPI(t)
	evil := []string{"bad name", "x;rm -rf /", "$(curl evil)", `a"b`, "c'd", "`id`"}
	serveAPIServices(f,
		apiSvc{name: "v1.spaced.example.io", svc: "ops/" + evil[0], status: "False", reason: "ServiceNotFound", labels: olmLabels("gone.v1", "ops")},
		apiSvc{name: "v1.semi.example.io", svc: evil[1] + "/api", status: "False", reason: "MissingEndpoints"},
		apiSvc{name: "v1.subst.example.io", svc: "ops/" + evil[2], status: "Unknown", reason: "ServiceAccessError"},
		apiSvc{name: `v1.quote"d.example.io`, svc: "ops/" + evil[3], status: "False", reason: "FailedDiscoveryCheck", labels: olmLabels(evil[4], evil[5])},
	)

	out := diagnostics.CheckAPIServices(c)
	assertWrites(t, f)
	down, unknown := problemByID(out, "apiservice-unavailable"), problemByID(out, "apiservice-availability-unknown")
	if down == nil || unknown == nil {
		t.Fatalf("problems = %+v", out.Problems)
	}
	cmds := down.TechnicalCmd + "\n" + unknown.TechnicalCmd
	for _, bad := range append(evil, "quote") {
		if strings.Contains(cmds, bad) {
			t.Errorf("a command carries %q:\n%s", bad, cmds)
		}
	}
	for _, line := range append(append([]string{}, down.Evidence...), unknown.Evidence...) {
		if !strings.Contains(line, "so no command is shown for it") {
			t.Errorf("evidence does not say the reference is malformed: %q", line)
		}
		if strings.Contains(line, "oc delete") {
			t.Errorf("a removal is suggested: %q", line)
		}
	}
	// Valid parts still get their commands.
	if !strings.Contains(cmds, "oc get apiservice v1.spaced.example.io -o yaml") || strings.Contains(cmds, "oc get service") {
		t.Errorf("commands:\n%s", cmds)
	}
	// A malformed Service reference is not read again; a malformed CSV
	// reference is not read.
	if n := f.requestCount(); n != 2 {
		t.Errorf("%d requests, want the list and the one valid CSV read", n)
	}
}
