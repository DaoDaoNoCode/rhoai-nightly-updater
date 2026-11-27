package cluster

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/workbench"
)

// signedPullError is a registry's answer as a kubelet quotes it, with a
// redirect's presigned query; signedBackOff is the kubelet's back-off
// since Kubernetes 1.32, which ends with that previous pull error.
func signedPullError(image string) string {
	return "initializing source docker://" + image + ": reading blob: Get \"" + signedBlobURL + "\": unauthorized: authentication required"
}

func signedBackOff(image string) string {
	return "Back-off pulling image \"" + image + "\": " + signedPullError(image)
}

func assertNoSignedURL(t *testing.T, what string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		for _, part := range signedURLParts {
			if strings.Contains(text, part) {
				t.Fatalf("%s holds %q: %s", what, part, text)
			}
		}
	}
}

func stepTexts(steps []UpdateStepEvent) []string {
	var out []string
	for _, s := range steps {
		out = append(out, s.Message, s.Detail)
	}
	return out
}

// SeaweedFS's setup words a pod that cannot pull by its reason, the
// back-off and its image, and the kind of error: never the registry's
// answer, in the result or its logs.
func TestPullFailure_SignedURLNeverSurfacesInTheS3Setup(t *testing.T) {
	image := storage.SeaweedFSDefaultImage
	for _, tc := range []struct{ reason, message, want string }{
		{"ImagePullBackOff", signedBackOff(image), "SeaweedFS was deployed but its pod cannot start (ImagePullBackOff: Back-off pulling image \"" + image + "\": unauthorized; the full answer: oc describe pod seaweedfs-1 -n " + storage.S3Namespace + ")."},
		// ErrImagePull is not terminal: the setup waits, then says so.
		{"ErrImagePull", signedPullError(image), "(ErrImagePull: unauthorized (image " + image + "); the full answer: oc describe pod seaweedfs-1 -n " + storage.S3Namespace + ")"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			fastS3Timings(t)
			storage.SetS3ReadyTimeoutForTest(5 * time.Second)
			f, c := newResourceFake(t)
			notReadyAfterApply(f)
			f.putJSON("/api/v1/namespaces/"+storage.S3Namespace+"/pods/seaweedfs-1", `{"metadata":{"name":"seaweedfs-1","namespace":"`+storage.S3Namespace+`","labels":{"app":"seaweedfs"}},"spec":{"containers":[{"name":"seaweedfs","image":"`+image+`"}]},
				"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"True"}],
				"containerStatuses":[{"name":"seaweedfs","image":"`+image+`","state":{"waiting":{"reason":"`+tc.reason+`","message":`+jsonString(tc.message)+`}}}]}}`)
			resp, _ := SetupS3Storage(c)
			assertNoSignedURL(t, "the setup", append([]string{resp.Message}, resp.Logs...)...)
			if resp.Success || !strings.Contains(resp.Message, tc.want) {
				t.Fatalf("setup = %+v", resp)
			}
		})
	}
}

// The copy Job's pod that cannot pull rclone: the same words, in the
// result and the steps.
func TestPullFailure_SignedURLNeverSurfacesInTheCopyJob(t *testing.T) {
	fastMigrateTimings(t)
	f, c := newResourceFake(t)
	putMigrationCase(f)
	sim := &migrateSim{result: copyOK, objectStore: "True", jobRunning: true}
	simulateMigrate(f, sim)
	image := storage.RcloneImage()
	simulate := f.beforeServe
	f.beforeServe = func(method, path string) {
		simulate(method, path)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.objects[fakeKey{gv: "batch/v1", ns: storage.S3Namespace, plural: "jobs", name: storage.MigrateJobName}] == nil {
			return
		}
		pod := fakeKey{gv: "v1", ns: storage.S3Namespace, plural: "pods", name: "seaweedfs-migrate-x7k2p"}
		f.objects[pod] = map[string]any{
			"metadata": map[string]any{"name": pod.name, "namespace": storage.S3Namespace, "labels": map[string]any{"job-name": storage.MigrateJobName}},
			"spec":     map[string]any{"containers": []any{map[string]any{"name": storage.MigrateContainer, "image": image}}},
			"status": map[string]any{"phase": "Pending", "containerStatuses": []any{map[string]any{
				"name": storage.MigrateContainer, "image": image, "state": map[string]any{"waiting": map[string]any{"reason": "ImagePullBackOff", "message": signedBackOff(image)}},
			}}},
		}
	}
	ok, msg, _, steps := runMigrate(t, c, MigrateOptions{})
	assertNoSignedURL(t, "the copy", append([]string{msg}, stepTexts(steps)...)...)
	if ok || !strings.Contains(msg, "The copy Job's pod cannot start (ImagePullBackOff: Back-off pulling image \""+image+"\": unauthorized; the full answer: oc describe pod seaweedfs-migrate-x7k2p -n "+storage.S3Namespace+").") {
		t.Fatalf("migrate: %v %s", ok, msg)
	}
}

// A workbench whose image cannot be pulled: Failed, with the reason, the
// image and the kind of error.
func TestPullFailure_SignedURLNeverSurfacesInTheWorkbenchState(t *testing.T) {
	image := "image-registry.openshift-image-registry.svc:5000/redhat-ods-applications/jupyter@" + observedDigest
	for _, tc := range []struct{ reason, message, want string }{
		{"ImagePullBackOff", signedBackOff(image), "ImagePullBackOff: Back-off pulling image \"" + image + "\": unauthorized; the full answer: oc describe pod wb-0 -n proj"},
		{"ErrImagePull", signedPullError(image), "ErrImagePull: unauthorized (image " + image + "); the full answer: oc describe pod wb-0 -n proj"},
	} {
		var p workbench.Pod
		body := `{"metadata":{"name":"wb-0","namespace":"proj"},"status":{"containerStatuses":[{"name":"nightly-workbench","image":"` + image + `","state":{"waiting":{"reason":"` + tc.reason + `","message":` + jsonString(tc.message) + `}}}]}}`
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		state, reason, message := workbench.State(workbench.Notebook{}, []workbench.Pod{p})
		assertNoSignedURL(t, "the workbench state", message)
		if state != workbench.StateFailed || reason != tc.reason || message != tc.want {
			t.Fatalf("%s: state=%s reason=%s message=%q", tc.reason, state, reason, message)
		}
	}
}

// A pod stuck creating whose newest Warning event is a pull's Failed
// event: Diagnostics gives its kind, never the registry's answer.
func TestPullFailure_SignedURLNeverSurfacesInAStuckPodsEvent(t *testing.T) {
	f, c := newFakeAPI(t)
	pod := makePod(rhoai.SubNS, "rhods-operator", "75bd6cd964", "abcde", time.Hour, phase("Pending"), waiting("manager", "ContainerCreating", "", 0))
	pod["metadata"].(map[string]any)["creationTimestamp"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	f.obj("/api/v1/namespaces/"+rhoai.SubNS+"/pods", map[string]any{"items": []any{pod}})
	event := map[string]any{"items": []any{map[string]any{"type": "Warning", "reason": "Failed", "lastTimestamp": "2026-11-27T10:00:00Z",
		"message": "Failed to pull image \"quay.io/rhoai/odh-rhel9@" + observedDigest + "\": " + signedPullError("quay.io/rhoai/odh-rhel9@"+observedDigest)}}}
	f.handle("GET", "/api/v1/namespaces/"+rhoai.SubNS+"/events", func(*http.Request, []byte) (int, string) {
		raw, _ := json.Marshal(event)
		return http.StatusOK, string(raw)
	})
	out := diagnostics.CheckOperatorPods(c)
	raw, _ := json.Marshal(out)
	assertNoSignedURL(t, "the problem", string(raw))
	if len(out.Problems) != 1 || !strings.Contains(string(raw), "Failed: unauthorized") {
		t.Fatalf("out %s", raw)
	}
}
