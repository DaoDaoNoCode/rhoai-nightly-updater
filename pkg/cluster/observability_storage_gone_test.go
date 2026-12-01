package cluster

import (
	"strings"
	"testing"
)

// Clean up keeps the observability record while the usage-logs user and
// bucket may still exist. SeaweedFS keeps its filer metadata (IAM
// identities, buckets) on its data PVC seaweedfs-data, so with namespace
// seaweedfs there but no SeaweedFS Deployment, the PVC decides: while it is
// there, or cannot be read, Repair brings the user and bucket back, so
// Clean up stops (retryable) and keeps the record that names them. Without
// the PVC they are gone with it, and the record goes.
func TestObservability_CleanUpKeepsTheRecordWhileTheStorageMaySurvive(t *testing.T) {
	setUpThenLoseTheDeployment := func(t *testing.T) *obsCluster {
		t.Helper()
		oc := newObsCluster(t, true)
		if res, _ := obsRun(t, oc.c, "setup"); !res.Success {
			t.Fatalf("setup: %+v", res)
		}
		oc.f.putJSON(s3PVCPath, `{"metadata":{"labels":`+toolLabelJSON+`},"spec":{"resources":{"requests":{"storage":"20Gi"}}}}`)
		oc.del(s3DeployPath)
		return oc
	}
	t.Run("the data PVC remains", func(t *testing.T) {
		oc := setUpThenLoseTheDeployment(t)
		res, _ := obsRun(t, oc.c, "teardown")
		if res.Success || res.ErrorCode != "not_ready" || !strings.Contains(res.Message, "seaweedfs-data") {
			t.Fatalf("teardown: %+v", res)
		}
		rec, ok := obsRecord(t, oc.f)
		if !ok || rec.User == "" || rec.Bucket == "" {
			t.Fatalf("the record is gone: %+v %v", rec, ok)
		}
		// Once the PVC is gone, Clean up again finishes and drops it.
		oc.del(s3PVCPath)
		if res, _ := obsRun(t, oc.c, "teardown"); !res.Success || !strings.Contains(res.Message, "are gone with it") {
			t.Fatalf("teardown again: %+v", res)
		}
		if _, ok := obsRecord(t, oc.f); ok {
			t.Error("the record is still there")
		}
	})
	t.Run("the PVCs cannot be read", func(t *testing.T) {
		oc := setUpThenLoseTheDeployment(t)
		oc.f.fail["GET /api/v1/namespaces/seaweedfs/persistentvolumeclaims"] = 403
		res, _ := obsRun(t, oc.c, "teardown")
		if res.Success || res.ErrorCode != "forbidden" {
			t.Fatalf("teardown: %+v", res)
		}
		if _, ok := obsRecord(t, oc.f); !ok {
			t.Fatal("the record is gone")
		}
	})
	t.Run("no data PVC", func(t *testing.T) {
		oc := setUpThenLoseTheDeployment(t)
		oc.del(s3PVCPath)
		res, _ := obsRun(t, oc.c, "teardown")
		if !res.Success || !strings.Contains(res.Message, "are gone with it") {
			t.Fatalf("teardown: %+v", res)
		}
		if _, ok := obsRecord(t, oc.f); ok {
			t.Error("the record is still there")
		}
	})
}
