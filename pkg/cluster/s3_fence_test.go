package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
)

// S1 (rc.1 audit, part 2): the SeaweedFS fence is the most serious repair
// reason. Image drift or the old admin-password layout must not hide a
// missing or changed seaweedfs-ingress; they become warnings.
func TestS3Status_FenceOutranksOtherRepairReasons(t *testing.T) {
	t.Run("image drift and a missing policy", func(t *testing.T) {
		f, c := newResourceFake(t)
		putReadyManagedS3(f)
		f.deleteObject(s3NPPath)
		t.Setenv("SEAWEEDFS_IMAGE", "mirror.example.com/seaweedfs:4.54")
		st := storage.S3Status(c)
		if !strings.Contains(st.RepairNeeded, "NetworkPolicy seaweedfs-ingress is missing") || !strings.Contains(st.Warning, "not the image this version deploys") {
			t.Errorf("RepairNeeded = %q, Warning = %q", st.RepairNeeded, st.Warning)
		}
	})
	t.Run("the old admin password and a changed policy", func(t *testing.T) {
		f, c := newResourceFake(t)
		putReadyManagedS3(f)
		f.putJSON(s3DeployPath, `{"metadata":{"labels":`+toolLabelJSON+`,"generation":1},
			"spec":{"template":{"spec":{"containers":[{"name":"seaweedfs","image":"`+storage.SeaweedFSDefaultImage+`","args":`+securedArgsJSON+`,
				"env":[{"name":"WEED_ADMIN_PASSWORD","valueFrom":{"secretKeyRef":{"name":"seaweedfs-credentials","key":"`+storage.S3SecretKeyField+`"}}}]}]}}},
			"status":{"observedGeneration":1,"replicas":1,"readyReplicas":1,"updatedReplicas":1}}`)
		np := f.get(s3NPPath)
		rules := np["spec"].(map[string]any)["ingress"].([]any)
		rules[0].(map[string]any)["ports"] = []any{map[string]any{"protocol": "TCP", "port": 18888}}
		f.put(s3NPPath, np)
		st := storage.S3Status(c)
		if !strings.Contains(st.RepairNeeded, "NetworkPolicy seaweedfs-ingress was changed") || !strings.Contains(st.Warning, "admin UI's password is the S3 secret key") {
			t.Errorf("RepairNeeded = %q, Warning = %q", st.RepairNeeded, st.Warning)
		}
	})
	t.Run("scaled to zero and a missing policy", func(t *testing.T) {
		f, c := newResourceFake(t)
		putReadyManagedS3(f)
		f.deleteObject(s3NPPath)
		f.putJSON(s3DeployPath, `{"metadata":{"labels":`+toolLabelJSON+`,"generation":1},"spec":{"replicas":0,"template":{"spec":{"containers":[{"name":"seaweedfs","image":"`+storage.SeaweedFSDefaultImage+`"}]}}},"status":{"observedGeneration":1}}`)
		st := storage.S3Status(c)
		if !strings.Contains(st.RepairNeeded, "is missing") || !strings.Contains(st.Warning, "scaled to 0") || !strings.Contains(st.Message, "scaled to 0") || !st.TerminalError {
			t.Errorf("status = %+v", st)
		}
	})
}

// S1: a policy that cannot be read is not a clean status (fail closed).
func TestS3Status_UnreadableFenceIsNotVerified(t *testing.T) {
	f, c := newResourceFake(t)
	putReadyManagedS3(f)
	f.fail = map[string]int{http.MethodGet + " " + s3NPPath: http.StatusServiceUnavailable}
	st := storage.S3Status(c)
	if !strings.Contains(st.RepairNeeded, "NetworkPolicy seaweedfs-ingress cannot be read") || !strings.Contains(st.RepairNeeded, "is not verified") {
		t.Errorf("RepairNeeded = %q", st.RepairNeeded)
	}
}
