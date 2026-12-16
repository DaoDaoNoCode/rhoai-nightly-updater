package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// conversionWorld is the API of the live RHOAI 3.6 nightly of 2026-10-07:
// DataScienceCluster serves v3 (preferred) and v2, Platform v1alpha2
// (preferred) and v1alpha1, and the operator's conversion webhook knows
// neither v3 nor v1alpha2. dsc3 is the answer to the v3 list (status and
// body). HardwareProfiles serve two versions the app may not list (403);
// dashboard.opendatahub.io serves one version and is not probed.
func conversionWorld(t *testing.T, dsc3Status int, dsc3Body string) (*fakeAPI, *Client) {
	t.Helper()
	rhoai.APIVersionsCache.Purge()
	t.Cleanup(rhoai.APIVersionsCache.Purge)
	f, c := newFakeAPI(t)
	f.json("GET", "/apis", 200, `{"kind":"APIGroupList","apiVersion":"v1","groups":[
		{"name":"dashboard.opendatahub.io","versions":[{"groupVersion":"dashboard.opendatahub.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"dashboard.opendatahub.io/v1","version":"v1"}},
		{"name":"datasciencecluster.opendatahub.io","versions":[{"groupVersion":"datasciencecluster.opendatahub.io/v3","version":"v3"},{"groupVersion":"datasciencecluster.opendatahub.io/v2","version":"v2"}],"preferredVersion":{"groupVersion":"datasciencecluster.opendatahub.io/v3","version":"v3"}},
		{"name":"config.opendatahub.io","versions":[{"groupVersion":"config.opendatahub.io/v1alpha2","version":"v1alpha2"},{"groupVersion":"config.opendatahub.io/v1alpha1","version":"v1alpha1"}],"preferredVersion":{"groupVersion":"config.opendatahub.io/v1alpha2","version":"v1alpha2"}},
		{"name":"infrastructure.opendatahub.io","versions":[{"groupVersion":"infrastructure.opendatahub.io/v1","version":"v1"},{"groupVersion":"infrastructure.opendatahub.io/v1alpha1","version":"v1alpha1"}],"preferredVersion":{"groupVersion":"infrastructure.opendatahub.io/v1","version":"v1"}},
		{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}}]}`)
	resources := func(gv, name, kind string) string {
		return `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"` + gv + `","resources":[
			{"name":"` + name + `","singularName":"","namespaced":false,"kind":"` + kind + `","verbs":["delete","deletecollection","get","list","patch","create","update","watch"]},
			{"name":"` + name + `/status","singularName":"","namespaced":false,"kind":"` + kind + `","verbs":["get","patch","update"]}]}`
	}
	for _, v := range []string{"v3", "v2"} {
		f.json("GET", "/apis/datasciencecluster.opendatahub.io/"+v, 200, resources("datasciencecluster.opendatahub.io/"+v, "datascienceclusters", "DataScienceCluster"))
	}
	for _, v := range []string{"v1alpha2", "v1alpha1"} {
		f.json("GET", "/apis/config.opendatahub.io/"+v, 200, resources("config.opendatahub.io/"+v, "platforms", "Platform"))
	}
	for _, v := range []string{"v1", "v1alpha1"} {
		f.json("GET", "/apis/infrastructure.opendatahub.io/"+v, 200, resources("infrastructure.opendatahub.io/"+v, "hardwareprofiles", "HardwareProfile"))
		f.status("GET", "/apis/infrastructure.opendatahub.io/"+v+"/hardwareprofiles", 403, "Forbidden")
	}
	f.json("GET", "/apis/datasciencecluster.opendatahub.io/v3/datascienceclusters", dsc3Status, dsc3Body)
	f.json("GET", "/apis/datasciencecluster.opendatahub.io/v2/datascienceclusters", 200, `{"apiVersion":"datasciencecluster.opendatahub.io/v2","items":[{"metadata":{"name":"default-dsc"}}]}`)
	f.json("GET", "/apis/config.opendatahub.io/v1alpha2/platforms", 500, livePlatformConversion)
	f.json("GET", "/apis/config.opendatahub.io/v1alpha1/platforms", 200, `{"items":[{"metadata":{"name":"default"}}]}`)
	f.json("GET", rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, rhoai.InstallSubName), 200, `{"status":{"installedCSV":"rhods-operator.3.6.0"}}`)
	f.json("GET", rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", rhoai.SubNS, "rhods-operator.3.6.0"), 200,
		`{"metadata":{"name":"rhods-operator.3.6.0"},"spec":{"version":"3.6.0","install":{"spec":{"deployments":[{"name":"rhods-operator"}]}}},"status":{"phase":"Succeeded"}}`)
	return f, c
}

func TestConversionCheck_ReportsOneProblemPerKind(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"v3 list 500 (with limit)", 500, liveDSCv3Conversion500},
		{"v3 list 429 storage reinitializing", 429, liveDSCv3Conversion429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := conversionWorld(t, tc.status, tc.body)
			// As live: Retry-After 30. The probe takes the answer at once
			// (NoRetryWhen), so v3 is read once and no time passes.
			const v3 = "/apis/datasciencecluster.opendatahub.io/v3/datascienceclusters"
			f.headers = map[string]http.Header{"GET " + v3: {"Retry-After": {"30"}}}
			start := kube.Clock().Now()
			out := diagnostics.CheckConversionFailures(c)
			if n, waited := len(f.requests("GET", v3)), kube.Clock().Since(start); n != 1 || waited != 0 {
				t.Fatalf("v3 read %d times, waited %s", n, waited)
			}
			assertWrites(t, f)
			if out.Check.Status != "fail" || len(out.Problems) != 2 {
				t.Fatalf("check %+v problems %d", out.Check, len(out.Problems))
			}
			resp := &DiagnosticsResponse{Problems: out.Problems}
			dsc := findProblem(resp, "conversion-failed-datascienceclusters.datasciencecluster.opendatahub.io")
			if dsc == nil {
				t.Fatalf("problems %+v", out.Problems)
			}
			if dsc.Severity != "critical" ||
				dsc.Title != "The operator cannot convert DataScienceCluster to v3" {
				t.Fatalf("dsc problem %+v", dsc)
			}
			evidence := strings.Join(dsc.Evidence, "\n")
			for _, want := range []string{
				`GET /apis/datasciencecluster.opendatahub.io/v3/datascienceclusters?limit=1: HTTP ` + itoa(tc.status) + `: `,
				`is registered for version "datasciencecluster.opendatahub.io/v3"`,
				"GET /apis/datasciencecluster.opendatahub.io/v2/datascienceclusters?limit=1: OK",
				"Installed operator: rhods-operator.3.6.0, Deployment redhat-ods-operator/rhods-operator",
			} {
				if !strings.Contains(evidence, want) {
					t.Errorf("evidence misses %q:\n%s", want, evidence)
				}
			}
			for _, want := range []string{"Reading them as v2 works", "the version the API server prefers", "checked on its first object, a sample", "an inference", "older than the CRDs its bundle installed"} {
				if !strings.Contains(dsc.Description, want) {
					t.Errorf("description misses %q: %s", want, dsc.Description)
				}
			}
			wantCmd := "oc get --raw '/apis/datasciencecluster.opendatahub.io/v3/datascienceclusters?limit=1' --request-timeout=20s\n" +
				"oc logs -n redhat-ods-operator deploy/rhods-operator | grep conversion-webhook"
			if dsc.TechnicalCmd != wantCmd || !strings.Contains(dsc.Fix, "newer nightly") {
				t.Fatalf("cmd %q fix %q", dsc.TechnicalCmd, dsc.Fix)
			}
			if p := findProblem(resp, "conversion-failed-platforms.config.opendatahub.io"); p == nil || p.Title != "The operator cannot convert Platform to v1alpha2" || !strings.Contains(strings.Join(p.Evidence, "\n"), "v1alpha1/platforms?limit=1: OK") {
				t.Fatalf("platform problem %+v", p)
			}
			if !strings.Contains(out.Check.Detail, "Platform v1alpha2, DataScienceCluster v3") || !strings.Contains(out.Check.Detail, "2 reads not checked") {
				t.Fatalf("detail %q", out.Check.Detail)
			}
			// Discovery and ?limit=1 lists only; single-version groups are not probed.
			for _, r := range f.reqs {
				if strings.HasSuffix(r.Path, "s") && strings.Count(r.Path, "/") == 4 && r.Query != "limit=1" && !strings.Contains(r.Path, "operators.coreos.com") {
					t.Errorf("list without limit=1: %s?%s", r.Path, r.Query)
				}
				if strings.HasPrefix(r.Path, "/apis/dashboard.opendatahub.io") || strings.HasPrefix(r.Path, "/apis/apps") {
					t.Errorf("probed a single-version or non-RHOAI group: %s", r.Path)
				}
			}
		})
	}
}

const oneDSC = `{"items":[{"metadata":{"name":"default-dsc"}}]}`

func TestConversionCheck_CountsOnlyVersionsThatReturnedAnObject(t *testing.T) {
	// Mixed: DataScienceCluster returns its object at both versions
	// (verified), Platform has none (an empty list converts nothing), and
	// HardwareProfiles may not be listed (403).
	f, c := conversionWorld(t, 200, oneDSC)
	f.json("GET", "/apis/config.opendatahub.io/v1alpha2/platforms", 200, `{"items":[]}`)
	f.json("GET", "/apis/config.opendatahub.io/v1alpha1/platforms", 200, `{"items":[]}`)
	out := diagnostics.CheckConversionFailures(c)
	want := "Every served version of 1 resource in 3 multi-version RHOAI API groups converts its first object (a sample); " +
		"1 resource without objects, nothing to convert; 2 reads not checked (this app may not list them)"
	if out.Check.Status != "pass" || len(out.Problems) != 0 || out.Check.Detail != want {
		t.Fatalf("%+v %+v", out.Check, out.Problems)
	}
}

func TestConversionCheck_NothingVerifiedWarns(t *testing.T) {
	t.Run("every list empty", func(t *testing.T) {
		f, c := conversionWorld(t, 200, `{"items":[]}`)
		f.json("GET", "/apis/datasciencecluster.opendatahub.io/v2/datascienceclusters", 200, `{"items":[]}`)
		f.json("GET", "/apis/config.opendatahub.io/v1alpha2/platforms", 200, `{"items":[]}`)
		f.json("GET", "/apis/config.opendatahub.io/v1alpha1/platforms", 200, `{"items":[]}`)
		out := diagnostics.CheckConversionFailures(c)
		if out.Check.Status != "warn" || len(out.Problems) != 0 || !strings.HasPrefix(out.Check.Detail, "Could not verify any conversion") ||
			!strings.Contains(out.Check.Detail, "2 resources without objects") {
			t.Fatalf("%+v", out.Check)
		}
	})
	t.Run("every list forbidden", func(t *testing.T) {
		f, c := conversionWorld(t, 403, `{"kind":"Status","status":"Failure","reason":"Forbidden","code":403}`)
		f.status("GET", "/apis/datasciencecluster.opendatahub.io/v2/datascienceclusters", 403, "Forbidden")
		f.status("GET", "/apis/config.opendatahub.io/v1alpha2/platforms", 403, "Forbidden")
		f.status("GET", "/apis/config.opendatahub.io/v1alpha1/platforms", 403, "Forbidden")
		out := diagnostics.CheckConversionFailures(c)
		if out.Check.Status != "warn" || len(out.Problems) != 0 || !strings.HasPrefix(out.Check.Detail, "Could not verify any conversion") ||
			!strings.Contains(out.Check.Detail, "6 reads not checked") || strings.Contains(out.Check.Detail, "converts") {
			t.Fatalf("%+v", out.Check)
		}
	})
}

func TestConversionCheck_OtherErrorsWarn(t *testing.T) {
	_, c := conversionWorld(t, 503, `{"kind":"Status","status":"Failure","message":"etcd unavailable","code":503}`)
	out := diagnostics.CheckConversionFailures(c)
	if out.Check.Status != "fail" || len(out.Problems) != 1 || !strings.Contains(out.Check.Detail, "could not verify") {
		t.Fatalf("%+v %d", out.Check, len(out.Problems))
	}

	f, c := newFakeAPI(t)
	f.status("GET", "/apis", http.StatusServiceUnavailable, "ServiceUnavailable")
	if out := diagnostics.CheckConversionFailures(c); out.Check.Status != "warn" || len(out.Problems) != 0 {
		t.Fatalf("%+v", out)
	}
}

// The whole report on the live state: the new check reports the failure,
// and the DataScienceCluster check still reads the DSC (at v2).
func TestConversionCheck_InFullReport(t *testing.T) {
	_, c := conversionWorld(t, 429, liveDSCv3Conversion429)
	resp, err := diagnostics.DiagnoseCluster(c)
	if err != nil {
		t.Fatal(err)
	}
	if findProblem(resp, "conversion-failed-datascienceclusters.datasciencecluster.opendatahub.io") == nil {
		t.Fatalf("problems %+v", resp.Problems)
	}
	if ch := findCheck(resp, "DataScienceCluster"); ch == nil || strings.Contains(ch.Detail, "could not verify") {
		t.Fatalf("DSC check %+v", ch)
	}
}
