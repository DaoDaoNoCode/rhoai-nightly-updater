package api

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
)

// newModelsDSCServer is a fake API server with one DataScienceCluster:
// KServe Managed and KServe's dependency check (KserveLLMInferenceServiceDependencies)
// as cond says, the project's namespace (a data science project), and
// nothing else (404).
func newModelsDSCServer(t *testing.T, cond map[string]any) {
	t.Helper()
	dsc := map[string]any{
		"metadata": map[string]any{"name": "default-dsc"},
		"spec":     map[string]any{"components": map[string]any{"kserve": map[string]any{"managementState": "Managed"}}},
		"status":   map[string]any{"conditions": []any{cond}},
	}
	list, err := json.Marshal(map[string]any{"items": []any{dsc}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/") && strings.Count(r.URL.Path, "/") == 4:
			fmt.Fprintf(w, `{"metadata":{"name":%q,"uid":"uid-team-a","labels":{"opendatahub.io/dashboard":"true"}},"status":{"phase":"Active"}}`, strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/"))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/apis/datasciencecluster.opendatahub.io/") && strings.HasSuffix(r.URL.Path, "/datascienceclusters"):
			_, _ = w.Write(list)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"kind":"Status","status":"Failure","reason":"NotFound","code":404}`)
		}
	}))
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	t.Setenv("KUBERNETES_SERVICE_HOST", host)
	t.Setenv("KUBERNETES_SERVICE_PORT", port)
	t.Cleanup(cluster.SetTransportForTest(srv.Client().Transport.(*http.Transport)))
}

// modelSetupOutcome is how a project model setup answered: refused by the
// gate (its JSON error) or by its run's "check" step (the stream), with
// the words before " Nothing was changed." and the errorCode.
func modelSetupOutcome(t *testing.T, w *httptest.ResponseRecorder) (refusal, code string) {
	t.Helper()
	if w.Code != http.StatusOK {
		body := decodeError(t, w)
		msg, _ := body["error"].(string)
		code, _ := body["errorCode"].(string)
		return strings.TrimSuffix(msg, " Nothing was changed."), code
	}
	for _, s := range sseSteps(t, w.Body.String()) {
		if s.Step == "check" && s.Status == "failed" {
			return strings.TrimSuffix(s.Message, " Nothing was changed."), s.ErrorCode
		}
	}
	t.Fatalf("no refusal: %s", w.Body.String())
	return "", ""
}

// The capabilities' "Deploy a model" (models.setup) and a project model
// setup decide alike on KServe's dependency check, with the same words and
// code: refused while KServe has not checked yet, or while it names what
// Set up what Models needs installs for a model reached inside the cluster
// (cert-manager); allowed when it names only what such a model does not
// use (Connectivity Link) or what this tool does not install, or is True.
// An allowed setup gets past that check (it stops later, at KServe's CPU
// preset, which this fake does not have).
func TestModelSetupCapabilityAgreesWithModelSetup(t *testing.T) {
	cases := []struct {
		name    string
		cond    map[string]any
		allowed bool
	}{
		{"awaiting readiness", map[string]any{"status": "False", "reason": "AwaitingReadiness", "message": "Submodule is enabled (Managed) but the module operator has not reported its status yet"}, false},
		{"cert-manager named", map[string]any{"status": "False", "message": "cert-manager operator not installed"}, false},
		{"connectivity link named", map[string]any{"status": "False", "message": "Red Hat Connectivity Link not installed"}, true},
		{"unknown operator named", map[string]any{"status": "False", "message": "Some Operator not installed"}, true},
		{"true", map[string]any{"status": "True"}, true},
	}
	for _, role := range []string{roleEditor, roleClusterAdmin} {
		for i, tc := range cases {
			t.Run(role+"/"+tc.name, func(t *testing.T) {
				newProjectGateEnv(t, role)
				projectFeatureBlock, runProjectModel = cluster.ProjectFeatureBlock, cluster.RunProjectModel
				tc.cond["type"] = "KserveLLMInferenceServiceDependencies"
				newModelsDSCServer(t, tc.cond)
				w, caps := getCapabilities(t, "team-a")
				cp, ok := caps.Actions["models.setup"]
				if w.Code != http.StatusOK || !ok {
					t.Fatalf("capabilities: %d %s", w.Code, w.Body.String())
				}
				w = serveAs(t, fmt.Sprintf("u%d", i), "/api/resources/models/project/stream", `{"action":"setup","project":"team-a","model":"qwen35-0-8b"}`)
				refusal, code := modelSetupOutcome(t, w)
				if cp.Allowed != tc.allowed {
					t.Fatalf("capability allowed %v, want %v: %+v (the setup: %q %s)", cp.Allowed, tc.allowed, cp, refusal, code)
				}
				if !tc.allowed {
					if w.Code != http.StatusConflict || refusal != cp.Reason || code != cp.Code || code != "prerequisites" || len(cp.BlockedBy) != 1 || cp.BlockedBy[0] != "prerequisites" {
						t.Fatalf("capability %+v; the setup (%d): %q %s", cp, w.Code, refusal, code)
					}
					for _, word := range []string{"default-dsc", "KserveLLMInferenceServiceDependencies", "cert-manager", tc.cond["message"].(string)} {
						if strings.Contains(cp.Reason, word) {
							t.Errorf("the reason names %q: %q", word, cp.Reason)
						}
					}
					return
				}
				if cp.Reason != "" || !strings.HasPrefix(refusal, "Cannot read KServe's CPU preset") && !strings.HasPrefix(refusal, "Cannot tell which namespace RHOAI's applications") {
					t.Fatalf("capability %+v; the setup did not get past the dependency check: %q %s", cp, refusal, code)
				}
			})
		}
	}
}
