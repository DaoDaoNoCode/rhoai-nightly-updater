package cluster

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/workbench"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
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
		// The CRI's reasons the kubelet passes on (image_manager.go
		// evalCRIPullErr), with the runtime's detail in the message.
		{"RegistryUnavailable", "image pull failed for " + image + " because the registry is unavailable: " + signedPullError(image), "(RegistryUnavailable: unauthorized (image " + image + "); the full answer: oc describe pod seaweedfs-1 -n " + storage.S3Namespace + ")"},
		{"SignatureValidationFailed", "image pull failed for " + image + " because the signature validation failed: Get \"" + signedBlobURL + "\"", "(SignatureValidationFailed: signature validation failed (image " + image + "); the full answer: oc describe pod seaweedfs-1 -n " + storage.S3Namespace + ")"},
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
	// The Job and its pod are deleted: no command that would show the pod.
	if ok || !strings.Contains(msg, "The copy Job's pod cannot start (ImagePullBackOff: Back-off pulling image \""+image+"\": unauthorized).") || strings.Contains(msg, "oc describe pod") {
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

// The Dashboard Dev page's image rows and a deploy's response and logs:
// a pull's reason, its kind and the describe command, for every pull
// reason the kubelet sets.
func TestPullFailure_SignedURLNeverSurfacesInDashboardDev(t *testing.T) {
	image := "quay.io/opendatahub/odh-mod-arch-notebooks:odh-pr-9@" + observedDigest
	for _, tc := range []struct{ reason, message, want string }{
		{"ImagePullBackOff", signedBackOff(image), "Back-off pulling image \"" + image + "\": unauthorized"},
		{"ErrImagePull", signedPullError(image), "unauthorized"},
		{"RegistryUnavailable", "image pull failed for " + image + " because the registry is unavailable: " + signedPullError(image), "unauthorized"},
		{"SignatureValidationFailed", "image pull failed for " + image + " because the signature validation failed: Get \"" + signedBlobURL + "\"", "signature validation failed"},
		{"ImageInspectError", "Failed to inspect image \"" + image + "\": " + signedPullError(image), "unauthorized"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f, c := newDashboardDevFixture(t)
			mockDashboardTags(t, allFixtureTags("odh-pr-9")...)
			mustDeploy(t, c, "pr", 9, "")
			d := f.workloads["notebooks-ui"]
			d.Spec.Selector.MatchLabels = map[string]string{"app": "notebooks"}
			d.Status.ReadyReplicas = 0
			f.workloads["notebooks-ui"] = d
			f.pods = []map[string]any{dashboardTestPod("notebooks-new", image, false, map[string]any{"state": map[string]any{"waiting": map[string]string{"reason": tc.reason, "message": tc.message}}})}
			var state types.DashboardState
			populateDashboardDevState(c, &state)
			raw, _ := json.Marshal(state)
			assertNoSignedURL(t, "the state", string(raw))
			if got := devImage(t, state, "notebooks-ui").WaitingMessage; got != tc.want+"; the full answer: oc describe pod notebooks-new -n "+fixtureAppsNS {
				t.Fatalf("waiting message %q", got)
			}
			// A redeploy that does not become ready: its response and logs.
			result, err := dashdev.DeployBuild(c, "pr", 9, "")
			if err != nil || result.Success {
				t.Fatalf("redeploy %+v %v", result, err)
			}
			assertNoSignedURL(t, "the deploy", append([]string{result.Message}, result.Logs...)...)
		})
	}
}

// A FailedCreatePodSandBox event of a sandbox image the runtime could not
// pull quotes the registry's answer: Diagnostics and a model's progress
// give its kind and the describe command.
func TestPullFailure_SignedURLNeverSurfacesInASandboxEvent(t *testing.T) {
	pause := "quay.io/openshift-release-dev/ocp-v4.0-art-dev@" + observedDigest
	message := "Failed to create pod sandbox: rpc error: code = Unknown desc = error creating pod sandbox with name \"k8s_x\": initializing source docker://" + pause + ": reading manifest: Get \"" + signedBlobURL + "\": unauthorized"
	t.Run("Diagnostics", func(t *testing.T) {
		f, c := newFakeAPI(t)
		pod := makePod(rhoai.SubNS, "rhods-operator", "75bd6cd964", "abcde", time.Hour, phase("Pending"), waiting("manager", "ContainerCreating", "", 0))
		pod["metadata"].(map[string]any)["creationTimestamp"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		f.obj("/api/v1/namespaces/"+rhoai.SubNS+"/pods", map[string]any{"items": []any{pod}})
		event := map[string]any{"items": []any{map[string]any{"type": "Warning", "reason": "FailedCreatePodSandBox", "lastTimestamp": "2026-11-27T10:00:00Z", "message": message}}}
		f.handle("GET", "/api/v1/namespaces/"+rhoai.SubNS+"/events", func(*http.Request, []byte) (int, string) {
			raw, _ := json.Marshal(event)
			return http.StatusOK, string(raw)
		})
		out := diagnostics.CheckOperatorPods(c)
		raw, _ := json.Marshal(out)
		assertNoSignedURL(t, "the problem", string(raw))
		if !strings.Contains(string(raw), "FailedCreatePodSandBox: the pod sandbox image cannot be pulled (unauthorized); the full answer: oc describe pod rhods-operator-75bd6cd964-abcde -n "+rhoai.SubNS) {
			t.Fatalf("out %s", raw)
		}
	})
	t.Run("model progress", func(t *testing.T) {
		event := &serving.ModelEvent{Reason: "FailedCreatePodSandBox", Message: message}
		event.InvolvedObject.Kind, event.InvolvedObject.Name, event.InvolvedObject.Namespace = "Pod", "qwen-kserve-abc", "proj"
		got := serving.DescribeModelPods(nil, event)
		assertNoSignedURL(t, "the model's progress", got.Message, got.Problem, got.PullFailure)
		if got.Message != "Waiting for KServe to create the model's pod (FailedCreatePodSandBox: the pod sandbox image cannot be pulled (unauthorized); the full answer: oc describe pod qwen-kserve-abc -n proj)" {
			t.Fatalf("message %q", got.Message)
		}
	})
	t.Run("a sandbox event that is not a pull", func(t *testing.T) {
		const other = "Failed to create pod sandbox: rpc error: code = Unknown desc = failed to setup network for sandbox: plugin type=\"multus\" failed"
		if got := rhoai.EventDetail("FailedCreatePodSandBox", other, "p", "ns"); got != other {
			t.Fatalf("detail %q", got)
		}
	})
}

// A long image reference cuts the detail, never the describe command.
func TestPullFailureNoteKeepsTheCommand(t *testing.T) {
	image := "mirror.example.com/" + strings.Repeat("a", 400) + "@" + observedDigest
	got := envkit.PodIssue{Reason: "ErrImagePull", Message: signedPullError(image), Image: image, Pod: "nightly-s3-abc", Namespace: "proj"}.Words()
	assertNoSignedURL(t, "the words", got)
	if !strings.HasPrefix(got, "ErrImagePull: unauthorized (image mirror.example.com/") || !strings.HasSuffix(got, "; the full answer: oc describe pod nightly-s3-abc -n proj") {
		t.Fatalf("words %q", got)
	}
}

// A reference the kubelet rejects (InvalidImageName) can hold anything, a
// registry URL with a user and password among them, and the kubelet's
// message quotes it (pkg/kubelet/images/image_manager.go: "Failed to apply
// default image tag %q: %v"), as ErrImageNeverPull's quotes the image
// ("Container image %q is not present with pull policy of Never"). Neither
// the message nor the rejected reference is shown: a fixed text and the
// command that shows the pod.
func TestPullFailure_ARejectedImageReferenceNeverSurfaces(t *testing.T) {
	password := "pw-" + syntheticKeyID
	rejected := "https" + ":" + "//deployer:" + password + "@registry.example.com/team/app:1"
	invalid := "Failed to apply default image tag \"" + rejected + "\": couldn't parse image name \"" + rejected + "\": invalid reference format"
	noCredential := func(t *testing.T, what string, texts ...string) {
		t.Helper()
		for _, text := range texts {
			if strings.Contains(text, password) || strings.Contains(text, "deployer") {
				t.Fatalf("%s quotes the rejected reference: %s", what, text)
			}
		}
	}
	t.Run("the words", func(t *testing.T) {
		never := "Container image \"" + rejected + "\" is not present with pull policy of Never"
		for _, tc := range []struct{ reason, message, want string }{
			{"InvalidImageName", invalid, "the image reference is not valid"},
			{"ErrImageNeverPull", never, "the image is not on the node and its pull policy is Never"},
		} {
			got := rhoai.PullDetail(tc.reason, tc.message)
			noCredential(t, tc.reason, got)
			if got != tc.want {
				t.Errorf("%s: %q, want %q", tc.reason, got, tc.want)
			}
		}
	})
	t.Run("a workload's pod", func(t *testing.T) {
		got := envkit.PodIssue{Reason: "InvalidImageName", Message: invalid, Image: rejected, Pod: "nightly-s3-abc", Namespace: "proj"}.Words()
		noCredential(t, "the words", got)
		if got != "InvalidImageName: the image reference is not valid; the full answer: oc describe pod nightly-s3-abc -n proj" {
			t.Fatalf("words %q", got)
		}
	})
	t.Run("a workbench", func(t *testing.T) {
		var p workbench.Pod
		body := `{"metadata":{"name":"wb-0","namespace":"proj"},"status":{"containerStatuses":[{"name":"nightly-workbench","image":` + jsonString(rejected) + `,"state":{"waiting":{"reason":"InvalidImageName","message":` + jsonString(invalid) + `}}}]}}`
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		state, _, message := workbench.State(workbench.Notebook{}, []workbench.Pod{p})
		noCredential(t, "the workbench state", message)
		if state != workbench.StateFailed || message != "InvalidImageName: the image reference is not valid; the full answer: oc describe pod wb-0 -n proj" {
			t.Fatalf("state=%s message=%q", state, message)
		}
	})
	t.Run("a model", func(t *testing.T) {
		var p serving.ModelPod
		body := `{"metadata":{"name":"qwen-predictor-abc","namespace":"proj"},"status":{"containerStatuses":[{"name":"kserve-container","image":` + jsonString(rejected) + `,"state":{"waiting":{"reason":"InvalidImageName","message":` + jsonString(invalid) + `}}}]}}`
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		got := serving.DescribeModelPod(p, "")
		noCredential(t, "the model's progress", got.Message, got.Problem, got.PullFailure)
		if got.Problem != "container kserve-container cannot be created (InvalidImageName: the image reference is not valid; the full answer: oc describe pod qwen-predictor-abc -n proj)." {
			t.Fatalf("problem %q", got.Problem)
		}
	})
	// The kubelet's event of the same failure (reason InspectFailed,
	// pkg/kubelet/images/image_manager.go) quotes it too.
	t.Run("an InspectFailed event", func(t *testing.T) {
		if got := rhoai.EventDetail("InspectFailed", invalid, "p", "ns"); got != "the image reference is not valid; the full answer: oc describe pod p -n ns" {
			t.Fatalf("detail %q", got)
		}
		inspect := "Failed to inspect image \"" + rejected + "\": rpc error"
		if got := rhoai.EventDetail("InspectFailed", inspect, "p", "ns"); got != "the image cannot be inspected; the full answer: oc describe pod p -n ns" {
			t.Fatalf("detail %q", got)
		}
		event := &serving.ModelEvent{Reason: "InspectFailed", Message: invalid}
		event.InvolvedObject.Kind, event.InvolvedObject.Name, event.InvolvedObject.Namespace = "Pod", "qwen-kserve-abc", "proj"
		got := serving.DescribeModelPods(nil, event)
		noCredential(t, "the model's progress", got.Message, got.Problem, got.PullFailure)
		f, c := newFakeAPI(t)
		pod := makePod(rhoai.SubNS, "rhods-operator", "75bd6cd964", "abcde", time.Hour, phase("Pending"), waiting("manager", "ContainerCreating", "", 0))
		pod["metadata"].(map[string]any)["creationTimestamp"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		f.obj("/api/v1/namespaces/"+rhoai.SubNS+"/pods", map[string]any{"items": []any{pod}})
		events := map[string]any{"items": []any{map[string]any{"type": "Warning", "reason": "InspectFailed", "lastTimestamp": "2026-11-27T10:00:00Z", "message": invalid}}}
		f.handle("GET", "/api/v1/namespaces/"+rhoai.SubNS+"/events", func(*http.Request, []byte) (int, string) {
			raw, _ := json.Marshal(events)
			return http.StatusOK, string(raw)
		})
		out := diagnostics.CheckOperatorPods(c)
		raw, _ := json.Marshal(out)
		noCredential(t, "Diagnostics", string(raw))
		if !strings.Contains(string(raw), "InspectFailed: the image reference is not valid") {
			t.Fatalf("out %s", raw)
		}
	})
	t.Run("Diagnostics", func(t *testing.T) {
		f, c := newFakeAPI(t)
		withImage := func(p map[string]any) {
			status(p)["containerStatuses"].([]any)[0].(map[string]any)["image"] = rejected
		}
		pod := makePod(rhoai.SubNS, "rhods-operator", "75bd6cd964", "abcde", time.Hour, phase("Pending"), waiting("manager", "InvalidImageName", invalid, 0), withImage)
		f.obj("/api/v1/namespaces/"+rhoai.SubNS+"/pods", map[string]any{"items": []any{pod}})
		out := diagnostics.CheckOperatorPods(c)
		raw, _ := json.Marshal(out)
		noCredential(t, "the problem", string(raw))
		if !strings.Contains(string(raw), "InvalidImageName") || !strings.Contains(string(raw), "the image reference is not valid") {
			t.Fatalf("out %s", raw)
		}
	})
}
