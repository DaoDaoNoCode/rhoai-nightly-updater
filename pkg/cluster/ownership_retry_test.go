package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

const s3NPDesc = "NetworkPolicy seaweedfs/seaweedfs-ingress"

// olderS3Storage is a SeaweedFS an older version of the tool set up, whose
// objects still carry the tool's Update entries (putOlderToolObjects).
func olderS3Storage(t *testing.T) (*resourceFake, *Client) {
	t.Helper()
	t.Setenv("SEAWEEDFS_IMAGE", "")
	fastS3Timings(t)
	f, c := newResourceFake(t)
	readyAfterApply(f)
	if resp, _ := SetupS3Storage(c); !resp.Success {
		t.Fatalf("setup = %+v", resp)
	}
	putOlderToolObjects(t, f)
	premiseLegacy(t, f, s3NPPath)
	return f, c
}

// onceBefore runs do once, before the API server handles the first
// request match accepts.
func onceBefore(f *resourceFake, match func(r *http.Request) bool, do func()) *bool {
	done := false
	f.beforeRequest = func(r *http.Request) {
		if done || !match(r) {
			return
		}
		done = true
		do()
	}
	return &done
}

func isOwnershipUpgrade(r *http.Request, path string) bool {
	return r.Method == http.MethodPatch && r.URL.Path == path && r.URL.Query().Get("dryRun") == "" &&
		strings.HasPrefix(r.Header.Get("Content-Type"), "application/json-patch+json")
}

// Another writer (another run of the tool, in another pod) moves the
// NetworkPolicy's field ownership between this run's read and its own
// upgrade, whose PATCH then fails with 409: the retry finds nothing left
// to move. The message must not say this run moved that record; the
// object's metadata before the read and after the retry differ exactly as
// if it had.
func TestEnsureToolObject_AMoveAnotherWriterMadeIsNotThisRuns(t *testing.T) {
	f, c := olderS3Storage(t)
	fired := onceBefore(f, func(r *http.Request) bool { return isOwnershipUpgrade(r, s3NPPath) }, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		k, _ := parseFakePath(s3NPPath)
		meta := ensureMap(f.objects[k], "metadata")
		var kept []any
		for _, e := range meta["managedFields"].([]any) {
			if em := e.(map[string]any); em["manager"] == envkit.ToolFieldManager && em["operation"] == "Update" && em["subresource"] == nil {
				continue
			}
			kept = append(kept, e)
		}
		meta["managedFields"] = kept
		f.bumpRV(meta)
	})
	f.failDryRun["PATCH "+s3DeployPath] = http.StatusUnprocessableEntity

	resp, _ := SetupS3Storage(c)
	if !*fired {
		t.Fatal("the upgrade of the NetworkPolicy was never sent")
	}
	if resp.Success || !strings.Contains(resp.Message, "The API server rejects Deployment") {
		t.Fatalf("setup = %s (%s)", resp.Message, resp.ErrorCode)
	}
	discloses(t, resp.Message, "records of PersistentVolumeClaim seaweedfs/seaweedfs-data, Secret seaweedfs/seaweedfs-s3-credentials and Deployment seaweedfs/seaweedfs to server-side apply.")
	if strings.Contains(resp.Message, s3NPDesc) {
		t.Errorf("the message claims another writer's move: %q", resp.Message)
	}
}

// This run's upgrade of the NetworkPolicy persists, then its dry-run apply
// fails with 409 and the re-read finds the object gone (deleted
// meanwhile), so the run goes on to a create the API server rejects. The
// move was made and is disclosed, although the object as last seen is no
// longer the one moved.
func TestEnsureToolObject_AMoveStaysNotedWhenTheObjectIsGoneAfterwards(t *testing.T) {
	f, c := olderS3Storage(t)
	fired := onceBefore(f, func(r *http.Request) bool {
		return r.Method == http.MethodPatch && r.URL.Path == s3NPPath && r.URL.Query().Get("dryRun") != ""
	}, func() { f.deleteObject(s3NPPath) })
	f.failDryRun["PATCH "+s3NPPath] = http.StatusConflict
	f.failDryRun["POST /apis/networking.k8s.io/v1/namespaces/seaweedfs/networkpolicies"] = http.StatusUnprocessableEntity

	resp, _ := SetupS3Storage(c)
	if !*fired {
		t.Fatal("the dry-run apply of the NetworkPolicy was never sent")
	}
	if resp.Success || !strings.Contains(resp.Message, "The API server rejects") || !strings.Contains(resp.Message, "NetworkPolicy") {
		t.Fatalf("setup = %s (%s)", resp.Message, resp.ErrorCode)
	}
	discloses(t, resp.Message, "records of PersistentVolumeClaim seaweedfs/seaweedfs-data, Secret seaweedfs/seaweedfs-s3-credentials and "+s3NPDesc+" to server-side apply.")
}

// MaaS Set up again: the dry runs move the field ownership of the
// database objects, then the API server rejects the dry-run create of the
// GatewayClass (deleted since the first setup). The message names the
// moved records instead of saying that nothing was changed.
func TestMaaSSetup_GatewayClassRefusalDisclosesTheDatabaseMoves(t *testing.T) {
	mc := newMaaSCluster(t)
	req := types.MaaSRequest{Action: "setup", Database: tCNPG}
	if res, _ := runMaaSOp(t, mc.c, req); !res.Success {
		t.Fatalf("first setup: %+v", res)
	}
	premiseLegacy(t, mc.f, tMaaSDB)
	premiseLegacy(t, mc.f, tMaaSDBConfig)
	mc.f.deleteObject(tMaaSClass)
	mc.f.failDryRun["POST /apis/gateway.networking.k8s.io/v1/gatewayclasses"] = http.StatusUnprocessableEntity

	res, _ := runMaaSOp(t, mc.c, req)
	if res.Success || !strings.Contains(res.Message, "GatewayClass openshift-default") {
		t.Fatalf("%+v", res)
	}
	discloses(t, res.Message, "records of", "Cluster redhat-ai-gateway-infra/maas-db", "Secret redhat-ai-gateway-infra/maas-db-config")
	if mc.f.has(tMaaSClass) {
		t.Error("the GatewayClass was created although its dry run was rejected")
	}
}
