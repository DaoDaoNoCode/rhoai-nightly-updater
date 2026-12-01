package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/features"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/observability"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The tests of rc.1's claims audit: a result says only what was observed.

const sessionEnded = " Only the Dashboard Dev session was ended; the DataScienceCluster was not changed."

// endSessionThen is a Dashboard Dev revert that ends a session and then
// runs then (an injected failure of a later write).
func endSessionThen(t *testing.T, then func()) {
	t.Helper()
	t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) (string, error) {
		then()
		return "The Dashboard Dev session ended in the specs: test.", nil
	}))
}

// Saving the reset record fails after the Dashboard Dev session ended: the
// result says the session ended, not that nothing was changed.
func TestHardResetRecordFailureAfterTheRevertSaysTheSessionEnded(t *testing.T) {
	f, c := managerWorld(t, nil)
	endSessionThen(t, func() { f.fail["PATCH "+operationRecordPath()] = http.StatusInternalServerError })
	res, _ := runHardReset(t, c, nil)
	if res.Success || !strings.Contains(res.Message, "Cannot record the DataScienceCluster this reset creates") ||
		!strings.HasSuffix(res.Message, sessionEnded) || strings.Contains(res.Message, "Nothing was changed") {
		t.Fatalf("result = %+v", res)
	}
}

// The DataScienceCluster delete fails or conflicts after the Dashboard Dev
// session ended: the result says the session ended.
func TestHardResetDeleteFailureAfterTheRevertSaysTheSessionEnded(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusConflict} {
		f, c := managerWorld(t, nil)
		endSessionThen(t, func() { f.fail["DELETE "+dscV3Path] = code })
		res, _ := runHardReset(t, c, nil)
		if res.Success || !strings.Contains(res.Message, sessionEnded) || strings.Contains(strings.ToLower(res.Message), "nothing was changed") {
			t.Fatalf("%d: result = %+v", code, res)
		}
	}
}

// storageStep is the last message of the usage-logs storage step.
func storageStep(events []UpdateStepEvent) string {
	msg := ""
	for _, e := range events {
		if e.Step == observability.StepStorage {
			msg = e.Message
		}
	}
	return msg
}

// A usage-logs Secret someone made again in place of this tool's is kept,
// and the storage step says so instead of calling it deleted.
func TestObservability_CleanUpSaysAForeignSecretWasKept(t *testing.T) {
	oc := newObsCluster(t, true)
	if res, _ := obsRun(t, oc.c, "setup"); !res.Success {
		t.Fatalf("setup: %+v", res)
	}
	secret := obsSecrets + "/" + storage.UsageLogsSecret
	oc.f.putJSON(secret, `{"metadata":{"name":"`+storage.UsageLogsSecret+`","uid":"someone-elses"}}`)
	res, events := obsRun(t, oc.c, "teardown")
	if !res.Success || !oc.f.has(secret) {
		t.Fatalf("teardown: %+v", res)
	}
	step := storageStep(events)
	if strings.Contains(step, "Secret "+storage.UsageLogsSecret+",") || strings.Contains(step, "Secret "+obsNS+"/"+storage.UsageLogsSecret+" deleted") ||
		!strings.Contains(step, "kept") || !strings.Contains(step, "no longer exist") {
		t.Fatalf("storage step = %q", step)
	}
}

// When the S3 storage cannot be read, cleanup does not claim the bucket and
// user are gone: it stops, keeps its record, and a retry deletes them.
func TestObservability_CleanUpKeepsItsRecordWhenTheS3StorageCannotBeRead(t *testing.T) {
	oc := newObsCluster(t, true)
	if res, _ := obsRun(t, oc.c, "setup"); !res.Success {
		t.Fatalf("setup: %+v", res)
	}
	rec, _ := obsRecord(t, oc.f)
	deploy := rhoai.NamespacedPath("apps/v1", "deployments", storage.S3Namespace, storage.S3Deployment)
	oc.f.fail["GET "+deploy] = http.StatusInternalServerError
	res, events := obsRun(t, oc.c, "teardown")
	if res.Success || strings.Contains(storageStep(events), "bucket "+rec.Bucket+" are deleted") || !strings.Contains(res.Message, rec.Bucket) {
		t.Fatalf("teardown with S3 unreadable: %+v / %q", res, storageStep(events))
	}
	if _, ok := obsRecord(t, oc.f); !ok {
		t.Fatal("the record was dropped although the bucket and user were not checked")
	}
	if !oc.f.sw.buckets[rec.Bucket] {
		t.Fatal("the bucket is gone")
	}
	delete(oc.f.fail, "GET "+deploy)
	res, _ = obsRun(t, oc.c, "teardown")
	if !res.Success {
		t.Fatalf("retry: %+v", res)
	}
	if _, ok := obsRecord(t, oc.f); ok || oc.f.sw.buckets[rec.Bucket] {
		t.Fatalf("after the retry: record left or bucket %s left", rec.Bucket)
	}
}

// With the S3 storage's namespace gone, cleanup says so instead of
// claiming it deleted the bucket and user.
func TestObservability_CleanUpWithoutTheS3StorageSaysWhatItSaw(t *testing.T) {
	oc := newObsCluster(t, true)
	if res, _ := obsRun(t, oc.c, "setup"); !res.Success {
		t.Fatalf("setup: %+v", res)
	}
	rec, _ := obsRecord(t, oc.f)
	oc.del("/api/v1/namespaces/" + storage.S3Namespace)
	res, events := obsRun(t, oc.c, "teardown")
	if !res.Success {
		t.Fatalf("teardown: %+v", res)
	}
	if step := storageStep(events); strings.Contains(step, "are deleted") || !strings.Contains(step, "Namespace "+storage.S3Namespace+" does not exist") {
		t.Fatalf("storage step = %q (bucket %s)", step, rec.Bucket)
	}
}

// goneThenRefused: a publication that is gone (its model made again) whose
// MaaSModelRef the start of an operation deletes, and then a refusal.
func goneThenRefused(t *testing.T) *modelsCluster {
	t.Helper()
	mc := publishedCluster(t)
	mc.f.mu.Lock()
	k, _ := parseFakePath(testModelPath)
	ensureMap(mc.f.objects[k], "metadata")["uid"] = "someone-elses-uid"
	mc.f.mu.Unlock()
	return mc
}

func assertPrunedRefusal(t *testing.T, mc *modelsCluster, res *types.OperationResponse) {
	t.Helper()
	if mc.f.has(tMaaSRef) {
		t.Fatal("the gone publication's MaaSModelRef was not deleted")
	}
	if res.Success || strings.Contains(strings.ToLower(res.Message), "nothing was changed") || !strings.Contains(res.Message, "MaaSModelRef proj/qwen35-0-8b deleted") {
		t.Fatalf("result = %+v", res)
	}
}

// Models: pruning deleted a MaaSModelRef before Allow refused.
func TestModels_RefusalAfterPruningSaysWhatPruningChanged(t *testing.T) {
	mc := goneThenRefused(t)
	res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "allow", Project: "nope"})
	assertPrunedRefusal(t, mc, res)
}

// MaaS: pruning deleted a MaaSModelRef before publish refused.
func TestMaaS_RefusalAfterPruningSaysWhatPruningChanged(t *testing.T) {
	mc := goneThenRefused(t)
	res, _ := runMaaSOp(t, mc.c, types.MaaSRequest{Action: "publish", Project: "nope", Model: "qwen35-0-8b"})
	assertPrunedRefusal(t, mc, res)
}

// someoneSetsAt changes key to state in the stored DataScienceCluster (a
// new resourceVersion), once, at the first request when matches says so.
func someoneSetsAt(pc *prereqCluster, key, state string, matches func(r *http.Request) bool) {
	done := false
	pc.f.beforeRequest = func(r *http.Request) {
		if done || !matches(r) {
			return
		}
		done = true
		pc.f.mu.Lock()
		defer pc.f.mu.Unlock()
		k, _ := parseFakePath(tDSC)
		obj := pc.f.objects[k]
		ensureMap(ensureMap(ensureMap(obj, "spec"), "components"), key)["managementState"] = state
		pc.f.bumpRV(ensureMap(obj, "metadata"))
	}
}

func dscPatch(dryRun bool) func(r *http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == http.MethodPatch && r.URL.Path == tDSC && (r.URL.Query().Get("dryRun") != "") == dryRun
	}
}

// A component someone changed after Set up's check is recorded with the
// value it had right before this tool's patch, so Clean up puts that back.
func TestPrerequisites_RecordsTheComponentAsReadRightBeforeThePatch(t *testing.T) {
	for _, set := range []bool{false, true} {
		pc := newPrereqCluster(t)
		someoneSetsAt(pc, "aipipelines", "Unmanaged", dscPatch(true))
		var res *types.OperationResponse
		if set {
			res, _ = runPrereqSet(t, pc.c, []features.SetItem{{Feature: "pipelines"}})
		} else {
			res, _ = runPrereqs(t, pc.c, "pipelines")
		}
		if !res.Success || componentState(pc.f, "aipipelines") != "Managed" {
			t.Fatalf("set %v: %+v", set, res)
		}
		rec, err := features.ReadPrereqRecord(pc.c)
		if err != nil || rec.Components["aipipelines"].Previous != "Unmanaged" {
			t.Fatalf("set %v: record = %+v, %v", set, rec, err)
		}
	}
}

// The patch is bound to the read it was decided on: a change in between
// is a conflict, read again, and the record takes the value then.
func TestPrerequisites_ComponentPatchRetriesOnAConflict(t *testing.T) {
	pc := newPrereqCluster(t)
	someoneSetsAt(pc, "aipipelines", "Unmanaged", dscPatch(false))
	res, _ := runPrereqs(t, pc.c, "pipelines")
	if !res.Success || componentState(pc.f, "aipipelines") != "Managed" {
		t.Fatalf("setup: %+v", res)
	}
	var real []fakeCall
	for _, call := range pc.f.callsTo(http.MethodPatch, tDSC) {
		if call.Query.Get("dryRun") == "" {
			real = append(real, call)
		}
	}
	if len(real) != 2 {
		t.Fatalf("real patches = %d, want 2 (a conflict, then the retry)", len(real))
	}
	for _, call := range real {
		if !strings.Contains(call.Body, `"resourceVersion"`) {
			t.Errorf("patch without a resourceVersion: %s", call.Body)
		}
	}
	if rec, _ := features.ReadPrereqRecord(pc.c); rec.Components["aipipelines"].Previous != "Unmanaged" {
		t.Fatalf("record = %+v", rec)
	}
}
