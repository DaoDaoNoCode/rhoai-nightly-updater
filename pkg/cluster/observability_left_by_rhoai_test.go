package cluster

import (
	"net/http"
	"strings"
	"testing"
)

// RHOAI 3.7.0-ea.1 keeps Perses and the OpenTelemetryCollectors running for
// 18 to 34 minutes once the fields are removed, reporting them not
// configured (live on recipe-e2e6, 2026-12-02): Clean up does not wait for
// them, deletes the recorded objects no pod uses, keeps the record for the
// rest, and ends partly done with the commands that remove them now.

const obsPersesPod = "/api/v1/namespaces/" + obsNS + "/pods/data-science-perses-0"

// leftByRHOAI is a cluster after Set up and Set up again, with Perses, its
// recorded disk and the pod that uses it; RHOAI leaves the stack's objects.
func leftByRHOAI(t *testing.T) *obsCluster {
	t.Helper()
	oc := newObsCluster(t, true)
	obsSetUp(t, oc)
	latePerses(oc, obsNow(), 1, persesPVC, stsSelector("data-science-perses"))
	obsSetUpLogs(t, oc)
	if recordedPVC(t, oc, persesPVC) == "" {
		t.Fatal("the Perses disk was not recorded")
	}
	oc.f.put(obsPersesPod, map[string]any{"metadata": map[string]any{"ownerReferences": ownerRef("StatefulSet", "data-science-perses", "uid-sts-data-science-perses")},
		"spec": map[string]any{"volumes": []any{map[string]any{"name": "storage", "persistentVolumeClaim": map[string]any{"claimName": persesPVC}}}}})
	oc.leaveStack = true
	return oc
}

const promPVC0 = "prometheus-data-science-monitoringstack-db-prometheus-data-science-monitoringstack-0"

func TestObservability_CleanUpFinishesWithWhatRHOAILeaves(t *testing.T) {
	oc := leftByRHOAI(t)
	res, events := obsRun(t, oc.c, "teardown")
	if res.Success || res.ErrorCode != "partial_failure" {
		t.Fatalf("teardown = %+v", res)
	}
	for _, want := range []string{
		"Clean up removed what this tool's setup added, except what RHOAI still runs: Perses data-science-perses, OpenTelemetryCollectors data-science-collector and data-science-usage-logs, disk " + persesPVC + ", which pod data-science-perses-0 still uses, " +
			"and Secret data-science-collector-ca-cert, which cert-manager issues again while Certificate data-science-collector-ca exists.",
		"RHOAI reports these not configured and removes them later (on RHOAI 3.7 this took about 20 to 30 minutes). Clean up again after that deletes the rest; to finish now, remove them: ",
		"oc delete perses.perses.dev -n " + obsNS + " data-science-perses",
		"oc delete opentelemetrycollectors.opentelemetry.io -n " + obsNS + " data-science-collector data-science-usage-logs",
		"data-science-collector data-science-usage-logs; then Clean up again.",
	} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("message lacks %q:\n%s", want, res.Message)
		}
	}
	if got := lastStatus(events, "monitoring-gc"); got != "failed" {
		t.Errorf("gc step = %q", got)
	}
	for path, want := range map[string]bool{
		obsPVCs + "/" + persesPVC:                        true,
		obsPVCs + "/" + promPVC0:                         false,
		obsPVCs + "/" + ingesterPVC:                      false,
		obsSecrets + "/data-science-collector-ca-cert":   true,
		obsSecrets + "/rhoai-nightly-updater-usage-logs": false,
		"/apis/opentelemetry.io/v1beta1/namespaces/" + obsNS + "/opentelemetrycollectors/data-science-collector": true,
		obsPerses: true,
	} {
		if oc.f.has(path) != want {
			t.Errorf("%s exists = %v, want %v", path, !want, want)
		}
	}
	// RHOAI's objects are never deleted by this tool.
	for _, m := range oc.f.mutations() {
		if strings.HasPrefix(m, "DELETE") && (strings.Contains(m, "/perses/") || strings.Contains(m, "/opentelemetrycollectors/")) {
			t.Errorf("deleted %s", m)
		}
	}
	rec, ok := obsRecord(t, oc.f)
	if !ok || !rec.Restored || rec.Left.PVCs[persesPVC] == "" || rec.Left.Secrets["data-science-collector-ca-cert"] == "" {
		t.Fatalf("record = %+v %v", rec, ok)
	}
	st, err := GetObservabilityStatus(oc.sa)
	if err != nil || !st.ManagedByTool {
		t.Fatalf("status = %+v %v", st, err)
	}
	if plan := strings.Join(st.CleanupPlan, "\n"); !strings.Contains(plan, persesPVC) {
		t.Errorf("cleanup plan:\n%s", plan)
	}

	// RHOAI (or a cluster-admin) deletes them; the pod goes with Perses,
	// the Certificate with the collector.
	oc.del("/apis/cert-manager.io/v1/namespaces/" + obsNS + "/certificates/data-science-collector-ca")
	oc.del(obsPerses)
	oc.del(obsSTS + "data-science-perses")
	oc.del(obsPersesPod)
	oc.del("/apis/opentelemetry.io/v1beta1/namespaces/" + obsNS + "/opentelemetrycollectors/data-science-collector")
	oc.del("/apis/opentelemetry.io/v1beta1/namespaces/" + obsNS + "/opentelemetrycollectors/data-science-usage-logs")
	res, _ = obsRun(t, oc.c, "teardown")
	if !res.Success {
		t.Fatalf("teardown again: %+v", res)
	}
	if oc.f.has(obsPVCs+"/"+persesPVC) || oc.f.has(obsSecrets+"/data-science-collector-ca-cert") {
		t.Error("the Perses disk or the certificate's Secret is still there")
	}
	if _, ok := obsRecord(t, oc.f); ok {
		t.Error("the record is still there")
	}
}

// What RHOAI does not report as left is waited for, as before.
func TestObservability_CleanUpStillWaitsForTheStack(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(oc *obsCluster)
	}{
		{"Perses being deleted", "Perses data-science-perses", func(oc *obsCluster) {
			p := oc.f.get(obsPerses)
			ensureMap(p, "metadata")["deletionTimestamp"] = obsNow()
			oc.f.put(obsPerses, p)
		}},
		{"Perses not reported not configured", "Perses data-science-perses", func(oc *obsCluster) {
			oc.conds = map[string]map[string]any{"PersesAvailable": {"type": "PersesAvailable", "status": "False", "reason": "Reconciling", "message": "deleting"}}
		}},
		{"the Monitoring CR unreadable", "Stopped waiting", func(oc *obsCluster) {
			oc.f.fail["GET /apis/services.platform.opendatahub.io/v1alpha1/monitorings"] = http.StatusInternalServerError
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oc := leftByRHOAI(t)
			tc.change(oc)
			res, _ := obsRun(t, oc.c, "teardown")
			if res.Success || !strings.Contains(res.Message, tc.want) || strings.Contains(res.Message, "except what RHOAI still runs") {
				t.Fatalf("teardown = %+v", res)
			}
			for _, name := range []string{persesPVC, promPVC0, ingesterPVC} {
				if !oc.f.has(obsPVCs + "/" + name) {
					t.Errorf("%s was deleted", name)
				}
			}
			if rec, ok := obsRecord(t, oc.f); !ok || !rec.Restored {
				t.Errorf("record = %+v %v", rec, ok)
			}
		})
	}
}

// A part the DSCInitialization asks for again is waited for.
func TestObservability_CleanUpWaitsForAPartTheDSCIAsksFor(t *testing.T) {
	oc := leftByRHOAI(t)
	if res, _ := obsRun(t, oc.c, "teardown"); res.ErrorCode != "partial_failure" {
		t.Fatalf("teardown = %+v", res)
	}
	d := oc.f.get(obsDSCI)
	ensureMap(ensureMap(ensureMap(d, "spec"), "monitoring"), "metrics")["storage"] = map[string]any{"size": "5Gi", "retention": "90d"}
	oc.f.put(obsDSCI, d)
	res, _ := obsRun(t, oc.c, "teardown")
	if res.Success || !strings.Contains(res.Message, "not gone after") || !strings.Contains(res.Message, "Perses data-science-perses") {
		t.Fatalf("teardown again = %+v", res)
	}
	if !oc.f.has(obsPVCs + "/" + persesPVC) {
		t.Error("the Perses disk was deleted")
	}
}
