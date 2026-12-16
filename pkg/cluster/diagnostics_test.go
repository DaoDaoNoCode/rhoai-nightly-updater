package cluster

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

func buildHealthyCatalogSource() string {
	cs := map[string]any{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "CatalogSource",
		"metadata":   map[string]any{"name": rhoai.CatalogName, "namespace": rhoai.CatalogNS},
		"spec":       map[string]any{"image": "quay.io/rhoai/rhoai-fbc-fragment:nightly-20260101"},
		"status": map[string]any{
			"connectionState": map[string]any{"lastObservedState": "READY"},
		},
	}
	b, _ := json.Marshal(cs)
	return string(b)
}

func buildHealthyCSVList() string {
	csvList := map[string]any{
		"items": []any{
			map[string]any{
				"metadata": map[string]any{"name": "rhods-operator.v3.5.0"},
				"spec":     map[string]any{"displayName": "Red Hat OpenShift AI", "version": "3.5.0"},
				"status":   map[string]any{"phase": "Succeeded"},
			},
		},
	}
	b, _ := json.Marshal(csvList)
	return string(b)
}

func buildHealthySubscription() string {
	sub := map[string]any{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "Subscription",
		"metadata":   map[string]any{"name": rhoai.InstallSubName, "namespace": rhoai.SubNS},
		"spec":       map[string]any{"source": rhoai.CatalogName, "channel": "fast"},
		"status":     map[string]any{"state": "AtLatestKnown"},
	}
	b, _ := json.Marshal(sub)
	return string(b)
}

func buildValidPullSecret() string {
	dockerConfig := map[string]any{
		"auths": map[string]any{
			"quay.io/rhoai": map[string]any{
				"auth": exampleAuth("test:test"),
			},
		},
	}
	dockerConfigJSON, _ := json.Marshal(dockerConfig)
	dockerConfigB64 := base64.StdEncoding.EncodeToString(dockerConfigJSON)

	secret := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"data": map[string]any{
			".dockerconfigjson": dockerConfigB64,
		},
	}
	b, _ := json.Marshal(secret)
	return string(b)
}

func buildIDMSList() string {
	idms := map[string]any{
		"items": []any{
			map[string]any{
				"metadata": map[string]any{"name": "rhoai-mirror"},
				"spec": map[string]any{
					"imageDigestMirrors": []any{
						map[string]any{"source": rhoai.IDMSSource},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(idms)
	return string(b)
}

func buildInstallPlanList() string {
	list := map[string]any{
		"items": []any{
			map[string]any{
				"metadata": map[string]any{
					"name":              "install-abc",
					"creationTimestamp": "2026-01-01T00:00:00Z",
				},
				"spec":   map[string]any{"approved": true},
				"status": map[string]any{"phase": "Complete"},
			},
		},
	}
	b, _ := json.Marshal(list)
	return string(b)
}

func buildEmptyWebhookList() string {
	list := map[string]any{"items": []any{}}
	b, _ := json.Marshal(list)
	return string(b)
}

func buildEmptyList() string {
	list := map[string]any{"items": []any{}}
	b, _ := json.Marshal(list)
	return string(b)
}

func buildHealthyPodList() string {
	list := map[string]any{"items": []any{
		map[string]any{
			"metadata": map[string]any{"name": "rhods-operator-abc123", "namespace": rhoai.SubNS, "creationTimestamp": "2026-07-01T00:00:00Z"},
			"status": map[string]any{
				"phase": "Running",
				"containerStatuses": []any{
					map[string]any{"name": "manager", "ready": true, "restartCount": 0, "state": map[string]any{"running": map[string]any{}}},
				},
			},
			"spec": map[string]any{"nodeName": "node-1"},
		},
	}}
	b, _ := json.Marshal(list)
	return string(b)
}

func buildNodeList(count int) string {
	items := make([]any, count)
	for i := range count {
		items[i] = map[string]any{
			"metadata": map[string]any{
				"name": fmt.Sprintf("node-%d", i),
			},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":   "Ready",
						"status": "True",
					},
				},
				"allocatable": map[string]any{
					"cpu":    "4",
					"memory": "16Gi",
				},
			},
		}
	}
	list := map[string]any{"items": items}
	b, _ := json.Marshal(list)
	return string(b)
}

func diagnosticPaths() map[string]string {
	return map[string]string{
		"catalogSource": fmt.Sprintf("/apis/operators.coreos.com/v1alpha1/namespaces/%s/catalogsources/%s", rhoai.CatalogNS, rhoai.CatalogName),
		"csvList":       fmt.Sprintf("/apis/operators.coreos.com/v1alpha1/namespaces/%s/clusterserviceversions", rhoai.SubNS),
		"subscription":  fmt.Sprintf("/apis/operators.coreos.com/v1alpha1/namespaces/%s/subscriptions/%s", rhoai.SubNS, rhoai.InstallSubName),
		"pullSecret":    "/api/v1/namespaces/kube-system/secrets/additional-pull-secret",
		"idms":          "/apis/config.openshift.io/v1/imagedigestmirrorsets",
		"vwh":           "/apis/admissionregistration.k8s.io/v1/validatingwebhookconfigurations",
		"mwh":           "/apis/admissionregistration.k8s.io/v1/mutatingwebhookconfigurations",
		"installPlans":  fmt.Sprintf("/apis/operators.coreos.com/v1alpha1/namespaces/%s/installplans", rhoai.SubNS),
		"nodes":         "/api/v1/nodes",
		"opPods":        "/api/v1/namespaces/redhat-ods-operator/pods",
		"appPods":       "/api/v1/namespaces/redhat-ods-applications/pods",
	}
}

func buildAllHealthyResponses() map[string]mockResponse {
	paths := diagnosticPaths()
	return map[string]mockResponse{
		paths["catalogSource"]: {body: buildHealthyCatalogSource()},
		paths["csvList"]:       {body: buildHealthyCSVList()},
		paths["subscription"]:  {body: buildHealthySubscription()},
		paths["pullSecret"]:    {body: buildValidPullSecret()},
		paths["idms"]:          {body: buildIDMSList()},
		paths["vwh"]:           {body: buildEmptyWebhookList()},
		paths["mwh"]:           {body: buildEmptyWebhookList()},
		paths["installPlans"]:  {body: buildInstallPlanList()},
		paths["nodes"]:         {body: buildNodeList(3)},
		paths["opPods"]:        {body: buildHealthyPodList()},
		paths["appPods"]:       {body: buildEmptyList()},
		"/api/v1/namespaces":   {body: buildEmptyList()},
		"/apis":                {body: `{"kind":"APIGroupList","groups":[]}`},
		// The API server's own groups, and one served by a Service that is
		// available.
		"/apis/apiregistration.k8s.io/v1/apiservices": {body: `{"items":[{"metadata":{"name":"v1.apps"},"spec":{"group":"apps","version":"v1"}},` +
			`{"metadata":{"name":"v1beta1.metrics.k8s.io"},"spec":{"group":"metrics.k8s.io","version":"v1beta1","service":{"namespace":"openshift-monitoring","name":"metrics-server"}},` +
			`"status":{"conditions":[{"type":"Available","status":"True","reason":"Passed"}]}}]}`},
	}
}

// --- Test cases ---

func TestDiagnostics_AllHealthy(t *testing.T) {
	client, cleanup := newMockClient(buildAllHealthyResponses())
	defer cleanup()

	resp, err := RunDiagnostics(client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(resp.Problems) != 0 {
		t.Errorf("expected 0 problems, got %d:", len(resp.Problems))
		for _, p := range resp.Problems {
			t.Errorf("  - [%s] %s: %s", p.Severity, p.ID, p.Title)
		}
	}

	if len(resp.Checks) != len(diagnostics.Checks) {
		t.Errorf("expected %d checks, got %d", len(diagnostics.Checks), len(resp.Checks))
		for _, ch := range resp.Checks {
			t.Logf("  check: %s = %s (%s)", ch.Name, ch.Status, ch.Detail)
		}
	}

	for _, ch := range resp.Checks {
		if ch.Status != "pass" {
			t.Errorf("check %q should be 'pass', got %q (%s)", ch.Name, ch.Status, ch.Detail)
		}
	}
}

func TestDiagnostics_CatalogSourceFailing(t *testing.T) {
	responses := buildAllHealthyResponses()
	paths := diagnosticPaths()

	failingCS := map[string]any{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "CatalogSource",
		"metadata":   map[string]any{"name": rhoai.CatalogName, "namespace": rhoai.CatalogNS},
		"spec":       map[string]any{"image": "quay.io/rhoai/rhoai-fbc-fragment:bad"},
		"status": map[string]any{
			"connectionState": map[string]any{"lastObservedState": "TRANSIENT_FAILURE"},
		},
	}
	failingCSJSON, _ := json.Marshal(failingCS)
	responses[paths["catalogSource"]] = mockResponse{body: string(failingCSJSON)}

	client, cleanup := newMockClient(responses)
	defer cleanup()

	resp, err := RunDiagnostics(client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := false
	for _, p := range resp.Problems {
		if p.ID == "catalog-transient-failure" {
			found = true
			if p.Severity != "warning" {
				t.Errorf("expected severity 'warning', got %q", p.Severity)
			}
			if p.Title == "" {
				t.Error("expected non-empty title")
			}
			if p.Fix == "" {
				t.Error("expected non-empty fix guidance")
			}
			if p.LearnMore == "" {
				t.Error("expected non-empty learnMore")
			}
			break
		}
	}
	if !found {
		t.Error("expected to find problem with ID 'catalog-transient-failure'")
		for _, p := range resp.Problems {
			t.Logf("  found problem: %s", p.ID)
		}
	}

	for _, ch := range resp.Checks {
		if ch.Name == "Catalog health" {
			if ch.Status != "fail" {
				t.Errorf("expected catalog check status 'fail', got %q", ch.Status)
			}
			break
		}
	}
}

func TestDiagnostics_NoCSV(t *testing.T) {
	responses := buildAllHealthyResponses()
	paths := diagnosticPaths()

	emptyCSV := map[string]any{"items": []any{}}
	emptyCSVJSON, _ := json.Marshal(emptyCSV)
	responses[paths["csvList"]] = mockResponse{body: string(emptyCSVJSON)}

	client, cleanup := newMockClient(responses)
	defer cleanup()

	resp, err := RunDiagnostics(client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := false
	for _, p := range resp.Problems {
		if p.ID == "csv-not-found" {
			found = true
			if p.Severity != "critical" {
				t.Errorf("expected severity 'critical', got %q", p.Severity)
			}
			break
		}
	}
	if !found {
		t.Error("expected to find problem with ID 'csv-not-found'")
		for _, p := range resp.Problems {
			t.Logf("  found problem: %s", p.ID)
		}
	}

	for _, ch := range resp.Checks {
		if ch.Name == "Operator installed" {
			if ch.Status != "fail" {
				t.Errorf("expected operator check status 'fail', got %q", ch.Status)
			}
			break
		}
	}
}

// The Subscription's age in the csv-not-found description is measured on
// the clock that decided it has settled (wallNow), so a pinned clock gives
// both: 3h25m after its last update it is settled and says so, 5 minutes
// after it is still waiting.
func TestDiagnostics_NoCSVAgeUsesWallClock(t *testing.T) {
	changed := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		after  time.Duration
		status string
		age    string
	}{
		{"settled", 3*time.Hour + 25*time.Minute, "fail", "for 3h25m."},
		{"waiting", 5 * time.Minute, "warn", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := diagnostics.SetWallClockForTest(func() time.Time { return changed.Add(tc.after) })
			defer restore()
			responses := buildAllHealthyResponses()
			paths := diagnosticPaths()
			responses[paths["csvList"]] = mockResponse{body: `{"items":[]}`}
			sub, _ := json.Marshal(map[string]any{
				"metadata": map[string]any{"name": rhoai.InstallSubName, "namespace": rhoai.SubNS},
				"spec":     map[string]any{"source": rhoai.CatalogName, "channel": "fast"},
				"status":   map[string]any{"state": "UpgradePending", "lastUpdated": changed.Format(time.RFC3339)},
			})
			responses[paths["subscription"]] = mockResponse{body: string(sub)}
			client, cleanup := newMockClient(responses)
			defer cleanup()

			resp, err := RunDiagnostics(client)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, ch := range resp.Checks {
				if ch.Name == "Operator installed" && ch.Status != tc.status {
					t.Errorf("Operator installed: status %q, want %q (%s)", ch.Status, tc.status, ch.Detail)
				}
			}
			var desc string
			for _, p := range resp.Problems {
				if p.ID == "csv-not-found" {
					desc = p.Description
				}
			}
			switch {
			case tc.age == "" && desc != "":
				t.Errorf("csv-not-found reported while the Subscription is still settling: %s", desc)
			case tc.age != "" && !strings.HasSuffix(desc, tc.age):
				t.Errorf("csv-not-found description %q, want it to end %q", desc, tc.age)
			}
		})
	}
}

func TestDiagnostics_StaleWebhooks(t *testing.T) {
	responses := buildAllHealthyResponses()
	paths := diagnosticPaths()

	emptyCSV := map[string]any{"items": []any{}}
	emptyCSVJSON, _ := json.Marshal(emptyCSV)
	responses[paths["csvList"]] = mockResponse{body: string(emptyCSVJSON)}

	vwhList := map[string]any{
		"items": []any{
			map[string]any{
				"metadata": map[string]any{
					"name":   "opendatahub-operator-validating-webhook",
					"labels": map[string]any{"olm.owner": "rhods-operator"},
				},
				// The backing Service does not exist (the mock answers 404).
				"webhooks": []any{
					map[string]any{
						"clientConfig": map[string]any{
							"service": map[string]any{"name": "rhods-operator-service", "namespace": "redhat-ods-operator"},
						},
					},
				},
			},
		},
	}
	vwhJSON, _ := json.Marshal(vwhList)
	responses[paths["vwh"]] = mockResponse{body: string(vwhJSON)}

	client, cleanup := newMockClient(responses)
	defer cleanup()

	resp, err := RunDiagnostics(client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := false
	for _, p := range resp.Problems {
		if p.ID == "stale-webhooks" {
			found = true
			// failurePolicy defaults to Fail, so the webhook blocks requests.
			if p.Severity != "critical" {
				t.Errorf("expected severity 'critical', got %q", p.Severity)
			}
			if !p.AutoFixable {
				t.Error("expected autoFixable=true for stale webhooks")
			}
			if len(p.Evidence) == 0 {
				t.Error("expected evidence to list webhook names")
			}
			break
		}
	}
	if !found {
		t.Error("expected to find problem with ID 'stale-webhooks'")
		for _, p := range resp.Problems {
			t.Logf("  found problem: %s", p.ID)
		}
	}

	for _, ch := range resp.Checks {
		if ch.Name == "Stale webhooks" {
			if ch.Status != "fail" {
				t.Errorf("expected stale webhooks check status 'fail', got %q", ch.Status)
			}
			break
		}
	}
}

func TestDiagnostics_PullSecretMissing(t *testing.T) {
	responses := buildAllHealthyResponses()
	paths := diagnosticPaths()

	// Override: 404 for pull secret
	responses[paths["pullSecret"]] = mockResponse{
		body:       `{"kind":"Status","status":"Failure","message":"not found","reason":"NotFound","code":404}`,
		statusCode: 404,
	}

	client, cleanup := newMockClient(responses)
	defer cleanup()

	resp, err := RunDiagnostics(client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := false
	for _, p := range resp.Problems {
		if p.ID == "pull-secret-missing" {
			found = true
			if p.Severity != "critical" {
				t.Errorf("expected severity 'critical', got %q", p.Severity)
			}
			break
		}
	}
	if !found {
		t.Error("expected to find problem with ID 'pull-secret-missing'")
		for _, p := range resp.Problems {
			t.Logf("  found problem: %s", p.ID)
		}
	}

	for _, ch := range resp.Checks {
		if ch.Name == "Pull secret" {
			if ch.Status != "fail" {
				t.Errorf("expected pull secret check status 'fail', got %q", ch.Status)
			}
			break
		}
	}
}

func TestDiagnostics_InstallPlanFailed(t *testing.T) {
	responses := buildAllHealthyResponses()
	paths := diagnosticPaths()

	failedIP := map[string]any{
		"items": []any{
			map[string]any{
				"metadata": map[string]any{
					"name":              "install-xyz",
					"creationTimestamp": "2026-06-01T00:00:00Z",
				},
				"spec":   map[string]any{"approved": true},
				"status": map[string]any{"phase": "Failed"},
			},
		},
	}
	failedIPJSON, _ := json.Marshal(failedIP)
	responses[paths["installPlans"]] = mockResponse{body: string(failedIPJSON)}

	client, cleanup := newMockClient(responses)
	defer cleanup()

	resp, err := RunDiagnostics(client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := false
	for _, p := range resp.Problems {
		if p.ID == "installplan-failed" {
			found = true
			if p.Severity != "critical" {
				t.Errorf("expected severity 'critical', got %q", p.Severity)
			}
			if !p.AutoFixable {
				t.Error("expected autoFixable=true")
			}
			if p.AutoFixAction != "delete-stale-installplans" {
				t.Errorf("expected autoFixAction 'delete-stale-installplans', got %q", p.AutoFixAction)
			}
			break
		}
	}
	if !found {
		t.Error("expected to find problem with ID 'installplan-failed'")
		for _, p := range resp.Problems {
			t.Logf("  found problem: %s", p.ID)
		}
	}
}

func TestDiagnostics_ApplyFix_DeleteStaleWebhooks(t *testing.T) {
	paths := diagnosticPaths()

	vwhList := map[string]any{
		"items": []any{
			map[string]any{
				"metadata": map[string]any{
					"name":   "opendatahub-operator-validating-webhook",
					"labels": map[string]any{"olm.owner": "rhods-operator"},
				},
				"webhooks": []any{
					map[string]any{
						"clientConfig": map[string]any{
							"service": map[string]any{
								"name":      "opendatahub-operator-webhook-service",
								"namespace": "redhat-ods-operator",
							},
						},
					},
				},
			},
		},
	}
	vwhJSON, _ := json.Marshal(vwhList)

	mwhList := map[string]any{
		"items": []any{
			map[string]any{
				"metadata": map[string]any{
					"name":   "rhods-mutating-webhook",
					"labels": map[string]any{"olm.owner": "rhods-operator"},
				},
				"webhooks": []any{
					map[string]any{
						"clientConfig": map[string]any{
							"service": map[string]any{
								"name":      "rhods-webhook-service",
								"namespace": "redhat-ods-operator",
							},
						},
					},
				},
			},
		},
	}
	mwhJSON, _ := json.Marshal(mwhList)

	svc1Path := "/api/v1/namespaces/redhat-ods-operator/services/opendatahub-operator-webhook-service"
	svc2Path := "/api/v1/namespaces/redhat-ods-operator/services/rhods-webhook-service"
	activityCM := "/api/v1/namespaces/rhoai-nightly-updater/configmaps/rhoai-nightly-updater-activity"

	responses := map[string]mockResponse{
		paths["vwh"]: {body: string(vwhJSON)},
		paths["mwh"]: {body: string(mwhJSON)},
		svc1Path: {
			body:       `{"kind":"Status","status":"Failure","message":"not found","reason":"NotFound","code":404}`,
			statusCode: 404,
		},
		svc2Path: {
			body:       `{"kind":"Status","status":"Failure","message":"not found","reason":"NotFound","code":404}`,
			statusCode: 404,
		},
		activityCM: {
			body:       `{"kind":"Status","status":"Failure","message":"not found","reason":"NotFound","code":404}`,
			statusCode: 404,
		},
		// The owning CSV is gone, so OLM will not recreate the webhooks.
		"/apis/operators.coreos.com/v1alpha1/namespaces/redhat-ods-operator/clusterserviceversions/rhods-operator": {
			body:       `{"kind":"Status","status":"Failure","message":"not found","reason":"NotFound","code":404}`,
			statusCode: 404,
		},
		"DELETE /apis/admissionregistration.k8s.io/v1/validatingwebhookconfigurations/opendatahub-operator-validating-webhook": {
			body: `{"kind":"Status","status":"Success"}`,
		},
		"DELETE /apis/admissionregistration.k8s.io/v1/mutatingwebhookconfigurations/rhods-mutating-webhook": {
			body: `{"kind":"Status","status":"Success"}`,
		},
	}

	client, records, cleanup := newRecordingMockClient(responses)
	defer cleanup()

	result, err := ApplyFix(client, "delete-stale-webhooks")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Success {
		t.Errorf("expected success, got failure: %s", result.Message)
	}

	var deletedPaths []string
	for _, rec := range *records {
		if rec.Method == "DELETE" {
			deletedPaths = append(deletedPaths, rec.Path)
		}
	}
	sort.Strings(deletedPaths)
	wantDeleted := []string{
		"/apis/admissionregistration.k8s.io/v1/mutatingwebhookconfigurations/rhods-mutating-webhook",
		"/apis/admissionregistration.k8s.io/v1/validatingwebhookconfigurations/opendatahub-operator-validating-webhook",
	}
	if strings.Join(deletedPaths, ",") != strings.Join(wantDeleted, ",") {
		t.Errorf("deleted %v, want %v", deletedPaths, wantDeleted)
	}

	if !strings.Contains(result.Message, "Deleted 2") {
		t.Errorf("expected message to report 2 deletions, got: %s", result.Message)
	}
}

func TestDiagnostics_ApplyFix_InvalidProblemID(t *testing.T) {
	client, cleanup := newMockClient(map[string]mockResponse{})
	defer cleanup()

	result, err := ApplyFix(client, "nonexistent-problem-id")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Success {
		t.Error("expected Success=false for unknown problem ID")
	}
	if !strings.Contains(result.Message, "Unknown fix action") {
		t.Errorf("expected message to mention 'Unknown fix action', got: %s", result.Message)
	}
}
