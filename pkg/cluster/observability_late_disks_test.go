package cluster

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Disks the stack makes after Set up's run ended (live on RHOAI 3.7.0-ea.1:
// the first run stopped waiting at 8 minutes, and storage-data-science-perses-0
// appeared 18 minutes after the mark): Set up again records them only when
// a StatefulSet, read by name, makes them and its owners lead to RHOAI's
// Monitoring CR; the status (ServiceAccount) offers that Set up.
const (
	obsSTS      = "/apis/apps/v1/namespaces/" + obsNS + "/statefulsets/"
	obsPerses   = "/apis/perses.dev/v1alpha1/namespaces/" + obsNS + "/perses/data-science-perses"
	obsLoki     = "/apis/loki.grafana.com/v1/namespaces/" + obsNS + "/lokistacks/data-science-usage-logs-lokistack"
	persesPVC   = "storage-data-science-perses-0"
	promPVC1    = "prometheus-data-science-monitoringstack-db-prometheus-data-science-monitoringstack-1"
	ingesterPVC = "storage-data-science-usage-logs-lokistack-ingester-0"
)

func obsNow() string { return time.Now().UTC().Format(time.RFC3339) }

func ownerRef(kind, name, uid string) []any {
	return []any{map[string]any{"kind": kind, "name": name, "uid": uid}}
}

// stsSelector is a StatefulSet's spec.selector.matchLabels, as the operators
// set them (the PVCs it makes carry them).
func stsSelector(name string) map[string]any {
	return map[string]any{"app.kubernetes.io/instance": name, "app.kubernetes.io/managed-by": "operator", "app.kubernetes.io/part-of": "stack"}
}

// putLateSTS puts StatefulSet name, made at made, with its owners.
func putLateSTS(oc *obsCluster, name string, replicas int, vcts []string, owners []any, made string) {
	var templates []any
	for _, v := range vcts {
		templates = append(templates, map[string]any{"metadata": map[string]any{"name": v}})
	}
	oc.f.put(obsSTS+name, map[string]any{
		"metadata": map[string]any{"uid": "uid-sts-" + name, "creationTimestamp": made, "ownerReferences": owners},
		"spec":     map[string]any{"replicas": replicas, "selector": map[string]any{"matchLabels": stsSelector(name)}, "volumeClaimTemplates": templates},
	})
}

// putLatePVC puts a disk made now, with labels.
func putLatePVC(oc *obsCluster, name, uid string, labels map[string]any) {
	oc.f.put(obsPVCs+"/"+name, map[string]any{
		"metadata": map[string]any{"uid": uid, "creationTimestamp": obsNow(), "labels": labels},
		"spec":     map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": "1Gi"}}, "storageClassName": "gp3-csi"},
	})
}

// latePerses is Perses with its StatefulSet and disk, made after the first
// Set up ended; crMade is when the Perses CR and the StatefulSet were made.
func latePerses(oc *obsCluster, crMade string, replicas int, pvc string, labels map[string]any) {
	oc.f.put(obsPerses, map[string]any{"metadata": map[string]any{"uid": "uid-perses", "creationTimestamp": crMade, "ownerReferences": ownerRef("Monitoring", "default-monitoring", "uid-monitoring")}})
	putLateSTS(oc, "data-science-perses", replicas, []string{"storage"}, ownerRef("Perses", "data-science-perses", "uid-perses"), crMade)
	putLatePVC(oc, pvc, "uid-late-"+pvc, labels)
}

// goneWithMetrics deletes Perses and its StatefulSet once the fields are
// removed, as RHOAI's operator and the garbage collector do.
func goneWithMetrics(oc *obsCluster) {
	prev := oc.f.beforeServe
	oc.f.beforeServe = func(method, path string) {
		prev(method, path)
		if !oc.metrics {
			oc.del(obsPerses)
			oc.del(obsSTS + "data-science-perses")
		}
	}
}

func obsSetUpLogs(t *testing.T, oc *obsCluster) *types.OperationResponse {
	t.Helper()
	res, _ := obsRun(t, oc.c, "setup")
	if !res.Success {
		t.Fatalf("setup: %+v", res)
	}
	return res
}

func recordedPVC(t *testing.T, oc *obsCluster, name string) string {
	t.Helper()
	rec, ok := obsRecord(t, oc.f)
	if !ok || rec.Left == nil {
		return ""
	}
	return rec.Left.PVCs[name]
}

func TestObservability_LatePersesDiskIsRecordedBySetUpAgainAndCleanedUp(t *testing.T) {
	oc := newObsCluster(t, true)
	obsSetUp(t, oc)
	goneWithMetrics(oc)
	latePerses(oc, obsNow(), 1, persesPVC, stsSelector("data-science-perses"))

	res := obsSetUpLogs(t, oc)
	if got := recordedPVC(t, oc, persesPVC); got != "uid-late-"+persesPVC {
		t.Fatalf("recorded UID = %q; logs:\n%s", got, strings.Join(res.Logs, "\n"))
	}
	if !strings.Contains(strings.Join(res.Logs, "\n"), "Recorded for Clean up: PersistentVolumeClaim "+obsNS+"/"+persesPVC) {
		t.Errorf("logs:\n%s", strings.Join(res.Logs, "\n"))
	}
	// Every read of the proof is the signed-in user's.
	for _, path := range []string{obsSTS + "data-science-perses", obsPerses} {
		calls := oc.f.callsTo(http.MethodGet, path)
		if len(calls) == 0 {
			t.Errorf("%s was not read", path)
		}
		for _, call := range calls {
			if call.Token != fakeUserToken {
				t.Errorf("%s read with %q", path, call.Token)
			}
		}
	}
	// Set up again then changes nothing.
	before := len(oc.f.mutations())
	if obsSetUpLogs(t, oc); len(oc.f.mutations()) != before {
		t.Fatalf("setup again wrote %v", oc.f.mutations()[before:])
	}
	st, err := GetObservabilityStatus(oc.sa)
	if err != nil {
		t.Fatal(err)
	}
	if plan := strings.Join(st.SetupPlan, "\n"); strings.Contains(plan, "Check and record") {
		t.Errorf("the recorded disk is offered again:\n%s", plan)
	}
	for _, v := range st.Volumes {
		if v.Name == persesPVC && !v.SetUpByTool {
			t.Errorf("volume %+v", v)
		}
	}
	res, _ = obsRun(t, oc.c, "teardown")
	if !res.Success {
		t.Fatalf("teardown: %+v", res)
	}
	if oc.f.has(obsPVCs + "/" + persesPVC) {
		t.Errorf("%s was not deleted: %s", persesPVC, res.Message)
	}
}

// Each disk Set up again must not record, with the reason in its logs.
func TestObservability_LateDisksSetUpCannotProveStayKept(t *testing.T) {
	persesSel := stsSelector("data-science-perses")
	for _, tc := range []struct {
		name, pvc, why string
		change         func(oc *obsCluster)
	}{
		{"a scaled pre-existing stack", "storage-data-science-perses-1", "was made before", func(oc *obsCluster) {
			latePerses(oc, "2026-01-01T00:00:00Z", 2, "storage-data-science-perses-1", persesSel)
		}},
		{"an ordinal not below replicas", "storage-data-science-perses-1", "replicas", func(oc *obsCluster) {
			latePerses(oc, obsNow(), 1, "storage-data-science-perses-1", persesSel)
		}},
		{"labels without the selector", persesPVC, "selector", func(oc *obsCluster) {
			latePerses(oc, obsNow(), 1, persesPVC, map[string]any{"app.kubernetes.io/instance": "data-science-perses"})
		}},
		{"an owner read forbidden", persesPVC, "cannot read Perses data-science-perses", func(oc *obsCluster) {
			latePerses(oc, obsNow(), 1, persesPVC, persesSel)
			oc.f.fail["GET "+obsPerses] = http.StatusForbidden
		}},
		{"an owner read failing", persesPVC, "cannot read Perses data-science-perses", func(oc *obsCluster) {
			latePerses(oc, obsNow(), 1, persesPVC, persesSel)
			oc.f.fail["GET "+obsPerses] = http.StatusInternalServerError
		}},
		{"a StatefulSet read forbidden", persesPVC, "cannot read StatefulSet data-science-perses", func(oc *obsCluster) {
			latePerses(oc, obsNow(), 1, persesPVC, persesSel)
			oc.f.fail["GET "+obsSTS+"data-science-perses"] = http.StatusForbidden
		}},
		{"an owner with another UID", persesPVC, "UID", func(oc *obsCluster) {
			latePerses(oc, obsNow(), 1, persesPVC, persesSel)
			oc.f.put(obsPerses, map[string]any{"metadata": map[string]any{"uid": "uid-other-perses", "creationTimestamp": obsNow(), "ownerReferences": ownerRef("Monitoring", "default-monitoring", "uid-monitoring")}})
		}},
		{"an owner not RHOAI's Monitoring CR", persesPVC, "Monitoring", func(oc *obsCluster) {
			latePerses(oc, obsNow(), 1, persesPVC, persesSel)
			oc.f.put(obsPerses, map[string]any{"metadata": map[string]any{"uid": "uid-perses", "creationTimestamp": obsNow(), "ownerReferences": ownerRef("Monitoring", "other", "uid-other")}})
		}},
		{"a Prometheus-owned disk", promPVC1, "Prometheus data-science-monitoringstack", func(oc *obsCluster) {
			putLateSTS(oc, "prometheus-data-science-monitoringstack", 2, []string{"prometheus-data-science-monitoringstack-db"},
				ownerRef("Prometheus", "data-science-monitoringstack", "uid-prom"), obsNow())
			putLatePVC(oc, promPVC1, "uid-prom-1", stsSelector("prometheus-data-science-monitoringstack"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oc := newObsCluster(t, true)
			obsSetUp(t, oc)
			tc.change(oc)
			res := obsSetUpLogs(t, oc)
			if got := recordedPVC(t, oc, tc.pvc); got != "" {
				t.Fatalf("%s recorded (%s)", tc.pvc, got)
			}
			logs := strings.Join(res.Logs, "\n")
			if !strings.Contains(logs, "Not recorded, so Clean up keeps it: PersistentVolumeClaim "+obsNS+"/"+tc.pvc) || !strings.Contains(logs, tc.why) {
				t.Fatalf("logs lack the reason %q:\n%s", tc.why, logs)
			}
		})
	}
}

// A disk made again under a recorded name (a new UID) is recorded again.
func TestObservability_LateDiskWithANewUIDIsRecordedAgain(t *testing.T) {
	oc := newObsCluster(t, true)
	obsSetUp(t, oc)
	first := recordedPVC(t, oc, ingesterPVC)
	if first == "" {
		t.Fatal("the ingester disk was not recorded")
	}
	oc.f.put(obsLoki, map[string]any{"metadata": map[string]any{"uid": "uid-loki", "creationTimestamp": obsNow(), "ownerReferences": ownerRef("Monitoring", "default-monitoring", "uid-monitoring")}})
	putLateSTS(oc, "data-science-usage-logs-lokistack-ingester", 1, []string{"storage", "wal"}, ownerRef("LokiStack", "data-science-usage-logs-lokistack", "uid-loki"), obsNow())
	putLatePVC(oc, ingesterPVC, "uid-ingester-again", stsSelector("data-science-usage-logs-lokistack-ingester"))
	res := obsSetUpLogs(t, oc)
	if got := recordedPVC(t, oc, ingesterPVC); got != "uid-ingester-again" {
		t.Fatalf("recorded UID = %q (was %q); logs:\n%s", got, first, strings.Join(res.Logs, "\n"))
	}
}

// A record Clean up restored, or whose fields changed since, records nothing.
func TestObservability_LateDisksNotRecordedOnARestoredOrChangedRecord(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, oc *obsCluster)
	}{
		{"restored", func(t *testing.T, oc *obsCluster) {
			rec, _ := obsRecord(t, oc.f)
			rec.Restored = true
			d := oc.f.get(obsDSCI)
			ensureMap(ensureMap(d, "metadata"), "annotations")["rhoai-nightly-updater/monitoring"] = mustJSON(rec)
			oc.f.put(obsDSCI, d)
		}},
		{"changed", func(t *testing.T, oc *obsCluster) {
			d := oc.f.get(obsDSCI)
			ensureMap(ensureMap(ensureMap(ensureMap(d, "spec"), "monitoring"), "usageLogs"), "storage")["storageClassName"] = "fast"
			oc.f.put(obsDSCI, d)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oc := newObsCluster(t, true)
			obsSetUp(t, oc)
			tc.change(t, oc)
			latePerses(oc, obsNow(), 1, persesPVC, stsSelector("data-science-perses"))
			st, err := GetObservabilityStatus(oc.sa)
			if err != nil {
				t.Fatal(err)
			}
			if plan := strings.Join(st.SetupPlan, "\n"); strings.Contains(plan, "Check and record") {
				t.Errorf("plan offers to record:\n%s", plan)
			}
			before := len(oc.f.mutations())
			res, _ := obsRun(t, oc.c, "setup")
			if got := recordedPVC(t, oc, persesPVC); got != "" {
				t.Fatalf("recorded %s: %+v", got, res)
			}
			for _, m := range oc.f.mutations()[before:] {
				if strings.Contains(m, "dscinitializations") {
					t.Errorf("the DSCInitialization was written: %s", m)
				}
			}
			if len(oc.f.callsTo(http.MethodGet, obsSTS+"data-science-perses")) != 0 {
				t.Error("the StatefulSet was read")
			}
		})
	}
}

// The status (ServiceAccount, no new reads) offers Set up for a late disk and
// says Clean up keeps it until then; the disk row stays Kept.
func TestObservability_StatusOffersSetUpForLateDisks(t *testing.T) {
	oc := newObsCluster(t, true)
	obsSetUp(t, oc)
	latePerses(oc, obsNow(), 1, persesPVC, stsSelector("data-science-perses"))
	putLatePVC(oc, promPVC1, "uid-prom-1", stsSelector("prometheus-data-science-monitoringstack"))
	calls := len(oc.f.calls)
	st, err := GetObservabilityStatus(oc.sa)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range oc.f.calls[calls:] {
		if strings.Contains(call.Path, "/statefulsets") || strings.Contains(call.Path, "/perses/") {
			t.Errorf("the status read %s", call.Path)
		}
	}
	plan := strings.Join(st.SetupPlan, "\n")
	if !strings.Contains(plan, "Check and record 1 disk the stack made after the last Set up ended ("+persesPVC+"), so Clean up deletes it") || strings.Contains(plan, promPVC1) {
		t.Errorf("setup plan:\n%s", plan)
	}
	kept := strings.Join(st.CleanupKept, "\n")
	if !strings.Contains(kept, persesPVC+": made after Set up's run ended and not recorded; Set up again first to have Clean up delete them") {
		t.Errorf("cleanup kept:\n%s", kept)
	}
	if !strings.Contains(kept, "oc delete pvc -n "+obsNS+" "+promPVC1) {
		t.Errorf("cleanup kept lacks the command for the Prometheus disk:\n%s", kept)
	}
	if strings.Contains(strings.Join(st.CleanupPlan, "\n"), persesPVC) {
		t.Errorf("cleanup plan deletes the late disk: %v", st.CleanupPlan)
	}
	for _, v := range st.Volumes {
		if (v.Name == persesPVC || v.Name == promPVC1) && v.SetUpByTool {
			t.Errorf("volume %+v is not Kept", v)
		}
	}
}

// A later Set up that proves nothing new does not write the record, not
// even an empty list when the first run recorded none.
func TestObservability_LateSetUpWithNothingNewWritesNothing(t *testing.T) {
	oc := newObsCluster(t, true)
	obsSetUp(t, oc)
	// What the stack made counts as there before, so nothing is new.
	rec, _ := obsRecord(t, oc.f)
	rec.Before.PVCs = append(rec.Before.PVCs, "prometheus-data-science-monitoringstack-db-prometheus-data-science-monitoringstack-0", ingesterPVC)
	rec.Before.Secrets = append(rec.Before.Secrets, "data-science-collector-ca-cert")
	rec.Left = nil
	d := oc.f.get(obsDSCI)
	ensureMap(ensureMap(d, "metadata"), "annotations")["rhoai-nightly-updater/monitoring"] = mustJSON(rec)
	oc.f.put(obsDSCI, d)
	before := len(oc.f.mutations())
	obsSetUp(t, oc)
	for _, m := range oc.f.mutations()[before:] {
		if strings.Contains(m, "dscinitializations") {
			t.Errorf("the DSCInitialization was written: %s", m)
		}
	}
	if rec, _ := obsRecord(t, oc.f); rec.Left != nil {
		t.Errorf("left = %+v", rec.Left)
	}
}

// A disk Set up again checked and could not prove is recorded as such (name,
// UID, why): the status then shows it Kept with the command, and offers no
// Set up for it, until a disk of that name with another UID appears.
func TestObservability_LateDiskSetUpRefusedIsNotOfferedAgain(t *testing.T) {
	oc := newObsCluster(t, true)
	obsSetUp(t, oc)
	control := "storage-data-science-perses-7"
	latePerses(oc, obsNow(), 1, control, stsSelector("data-science-perses"))
	obsSetUpLogs(t, oc)
	rec, _ := obsRecord(t, oc.f)
	if u := rec.Left.Unproven[control]; u.UID != "uid-late-"+control || !strings.Contains(u.Reason, "replicas") {
		t.Fatalf("unproven = %+v", rec.Left.Unproven)
	}
	if rec.Left.PVCs[control] != "" {
		t.Fatalf("%s recorded", control)
	}
	st, err := GetObservabilityStatus(oc.sa)
	if err != nil {
		t.Fatal(err)
	}
	if plan := strings.Join(st.SetupPlan, "\n"); strings.Contains(plan, control) {
		t.Errorf("setup plan offers the refused disk:\n%s", plan)
	}
	kept := strings.Join(st.CleanupKept, "\n")
	if strings.Contains(kept, "Set up again first") || !strings.Contains(kept, "oc delete pvc -n "+obsNS+" "+control) || !strings.Contains(kept, "replicas") {
		t.Errorf("cleanup kept:\n%s", kept)
	}
	// Set up again with nothing new writes nothing.
	before := len(oc.f.mutations())
	if obsSetUpLogs(t, oc); len(oc.f.mutations()) != before {
		t.Fatalf("setup again wrote %v", oc.f.mutations()[before:])
	}
	// The same name with a new UID is a new candidate.
	putLatePVC(oc, control, "uid-control-again", stsSelector("data-science-perses"))
	st, _ = GetObservabilityStatus(oc.sa)
	if plan := strings.Join(st.SetupPlan, "\n"); !strings.Contains(plan, "Check and record 1 disk the stack made after the last Set up ended ("+control+")") {
		t.Errorf("setup plan:\n%s", plan)
	}
	obsSetUpLogs(t, oc)
	if rec, _ := obsRecord(t, oc.f); rec.Left.Unproven[control].UID != "uid-control-again" {
		t.Errorf("unproven = %+v", rec.Left.Unproven)
	}
}
