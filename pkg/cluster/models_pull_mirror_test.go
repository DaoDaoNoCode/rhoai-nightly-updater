package cluster

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Live (recipe-e2e4, ROSA HCP, RHOAI 3.7.0-ea.1 nightly, 2026-11-26): a
// fresh cluster's ImageDigestMirrorSet (registry.redhat.io/rhoai to
// quay.io/rhoai) was two minutes old when the model's storage-initializer
// failed with "manifest unknown" from registry.redhat.io alone: the node
// did not use the mirror yet. The same pod ran a few minutes later.
const (
	testInitImage   = "registry.redhat.io/rhoai/odh-kserve-storage-initializer-rhel9@sha256:a214f46c"
	testSourceOnly  = "unable to pull image or OCI artifact: pull image err: initializing source docker://" + testInitImage + ": reading manifest sha256:a214f46c in registry.redhat.io/rhoai/odh-kserve-storage-initializer-rhel9: manifest unknown"
	testMirrorTried = "unable to pull image or OCI artifact: pull image err: initializing source docker://" + testInitImage + ": (Mirrors also failed: [quay.io/rhoai/odh-kserve-storage-initializer-rhel9@sha256:a214f46c: reading manifest sha256:a214f46c in quay.io/rhoai/odh-kserve-storage-initializer-rhel9: manifest unknown]): " + testInitImage + ": reading manifest sha256:a214f46c in registry.redhat.io/rhoai/odh-kserve-storage-initializer-rhel9: manifest unknown"
	testIDMSPath    = "/apis/config.openshift.io/v1/imagedigestmirrorsets/rhoai-quay-mirror"
	testICSPPath    = "/apis/operator.openshift.io/v1alpha1/imagecontentsourcepolicies/rhoai-icsp"
)

// putInitPullFailure stores the model's pod, started now, with its
// storage-initializer failing to pull testInitImage with msg.
func putInitPullFailure(mc *modelsCluster, msg string) {
	mc.f.putJSON(testModelPodsPath, `{"metadata":{"labels":{"app.kubernetes.io/name":"qwen25-05b-instruct","app.kubernetes.io/component":"llminferenceservice-workload"}},
		"status":{"startTime":"`+kube.Clock().Now().UTC().Format(time.RFC3339)+`","initContainerStatuses":[{"name":"storage-initializer","image":"`+testInitImage+`","state":{"waiting":{"reason":"ErrImagePull","message":"`+msg+`"}}}]}}`)
}

// putQuayMirror stores the image mirror of the live case, created age ago.
func putQuayMirror(mc *modelsCluster, age time.Duration) {
	mc.f.putJSON(testIDMSPath, `{"metadata":{"name":"rhoai-quay-mirror","creationTimestamp":"`+kube.Clock().Now().Add(-age).UTC().Format(time.RFC3339)+`"},
		"spec":{"imageDigestMirrors":[{"source":"registry.redhat.io/rhoai","mirrors":["quay.io/rhoai"]}]}}`)
}

// "manifest unknown" with no mirror covering the image's source: the
// registry does not have it, and waiting cannot help (as before).
func TestModelsSetup_ManifestUnknownWithoutAMirrorFailsAtOnce(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	// A mirror of another repository does not cover the image.
	mc.f.putJSON("/apis/config.openshift.io/v1/imagedigestmirrorsets/other", `{"metadata":{"name":"other","creationTimestamp":"`+kube.Clock().Now().Add(-time.Minute).UTC().Format(time.RFC3339)+`"},
		"spec":{"imageDigestMirrors":[{"source":"registry.redhat.io/rhaii","mirrors":["quay.io/rhaii"]}]}}`)
	putInitPullFailure(mc, testSourceOnly)
	start := kube.Clock().Now()
	res, events := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
	if res.Success || !strings.Contains(res.Message, "manifest unknown") || strings.Contains(res.Message, "has not tried") || strings.Contains(res.Message, "quay.io/rhaii") {
		t.Fatalf("got %+v", res)
	}
	if waited := kube.Clock().Since(start); waited >= time.Minute {
		t.Errorf("waited %s on a missing image", waited)
	}
	if strings.Contains(strings.Join(eventMessages(events, "model-ready"), "\n"), "Waiting up to") {
		t.Errorf("progress: %v", eventMessages(events, "model-ready"))
	}
}

// A mirror covers the source, but the node has already tried it (the pull
// names the mirror): every source lacks the image, so it fails at once.
func TestModelsSetup_ManifestUnknownFromTheMirrorTooFailsAtOnce(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	putQuayMirror(mc, 2*time.Minute)
	putInitPullFailure(mc, testMirrorTried)
	start := kube.Clock().Now()
	res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
	// The kubelet's message is never quoted: its kind, and that the mirrors failed too.
	if res.Success || !strings.Contains(res.Message, "(ErrImagePull: manifest unknown, mirrors also failed") || strings.Contains(res.Message, "has not tried") {
		t.Fatalf("got %+v", res)
	}
	if waited := kube.Clock().Since(start); waited >= time.Minute {
		t.Errorf("waited %s though the node tried the mirror", waited)
	}
}

// "manifest unknown" from the source alone while a mirror covers it: the
// mirror may not have reached the node yet, so the pull gets the grace
// window, two minutes for a mirror set made long ago and eight for a young
// one, then fails with the last pull error and the mirror.
func TestModelsSetup_ManifestUnknownWithAMirrorWaits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		age   time.Duration
		grace string
		note  string
	}{
		{"old mirror", 3 * time.Hour, "2:00", "ImageDigestMirrorSet rhoai-quay-mirror mirrors registry.redhat.io/rhoai to quay.io/rhoai, and the node has not tried that mirror yet"},
		{"young mirror", 2 * time.Minute, "8:00", "ImageDigestMirrorSet rhoai-quay-mirror, created 2 minutes ago, mirrors registry.redhat.io/rhoai to quay.io/rhoai, and the node has not tried that mirror yet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := newModelsCluster(t)
			mc.readyAfter = 0
			putQuayMirror(mc, tc.age)
			putInitPullFailure(mc, testSourceOnly)
			res, events := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
			if res.Success || !strings.Contains(res.Message, "for "+tc.grace+".") || !strings.Contains(res.Message, tc.note) {
				t.Fatalf("got %+v", res)
			}
			if !strings.Contains(res.Message, "manifest unknown") || !strings.Contains(res.Message, "Check that the mirror configuration has reached the nodes") {
				t.Errorf("the last pull error or the advice is missing: %s", res.Message)
			}
			if !strings.Contains(strings.Join(eventMessages(events, "model-ready"), "\n"), "Waiting up to "+tc.grace) {
				t.Errorf("progress: %v", eventMessages(events, "model-ready"))
			}
		})
	}
}

// An ImageContentSourcePolicy covers the source too (the nodes merge it
// with the ImageDigestMirrorSets).
func TestModelsSetup_ManifestUnknownWithAnICSPWaits(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	mc.f.putJSON(testICSPPath, `{"metadata":{"name":"rhoai-icsp","creationTimestamp":"`+kube.Clock().Now().Add(-time.Hour).UTC().Format(time.RFC3339)+`"},
		"spec":{"repositoryDigestMirrors":[{"source":"registry.redhat.io","mirrors":["mirror.example.com/redhat"]}]}}`)
	putInitPullFailure(mc, testSourceOnly)
	res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
	if res.Success || !strings.Contains(res.Message, "for 2:00.") || !strings.Contains(res.Message, "ImageContentSourcePolicy rhoai-icsp mirrors registry.redhat.io to mirror.example.com/redhat") {
		t.Fatalf("got %+v", res)
	}
}

// The pull succeeds inside a young mirror's window, after the two minutes
// an old mirror gets: the model is ready.
func TestModelsSetup_ManifestUnknownThatRecoversOnceTheMirrorArrives(t *testing.T) {
	mc := newModelsCluster(t)
	putQuayMirror(mc, time.Minute)
	putInitPullFailure(mc, testSourceOnly)
	// About three and a half minutes of five-second polls.
	mc.readyAfter = 42
	start := kube.Clock().Now()
	res, events := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
	if !res.Success {
		t.Fatalf("got %+v", res)
	}
	if waited := kube.Clock().Since(start); waited < 3*time.Minute {
		t.Errorf("ready after %s: the test proves nothing past the short window", waited)
	}
	if !strings.Contains(strings.Join(eventMessages(events, "model-ready"), "\n"), "Waiting up to 8:00") {
		t.Errorf("progress: %v", eventMessages(events, "model-ready"))
	}
}

// A project user's setup reads the mirror sets with the facts client (the
// user may not list them) and is told the reason, not the object.
func TestProjectModel_ManifestUnknownWithAYoungMirrorWaits(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	refuseFactsToTheUser(mc)
	for _, p := range []string{
		"/apis/config.openshift.io/v1/imagedigestmirrorsets",
		"/apis/config.openshift.io/v1/imagetagmirrorsets",
		"/apis/operator.openshift.io/v1alpha1/imagecontentsourcepolicies",
	} {
		mc.f.failAs[fakeUserToken+" GET "+p] = http.StatusForbidden
	}
	putQuayMirror(mc, 2*time.Minute)
	putInitPullFailure(mc, testSourceOnly)
	res, events := runProjectModelForTest(t, projectModelUser(mc), types.ProjectModelRequest{Action: "setup", Project: "proj", Model: "qwen25-05b-instruct"})
	if res.Success || !strings.Contains(res.Message, "for 8:00.") || !strings.Contains(res.Message, "A cluster image mirror, set up a few minutes ago, covers this image, and the node has not tried it yet") {
		t.Fatalf("got %+v", res)
	}
	shown := []string{res.Message}
	for _, e := range events {
		shown = append(shown, e.Message)
	}
	for _, m := range shown {
		if strings.Contains(m, "rhoai-quay-mirror") {
			t.Fatalf("a project user is told the mirror object: %q", m)
		}
	}
}

// A mirror decision belongs to the image it was made for: the
// storage-initializer's pull waits on its mirror and recovers, then the
// runtime image, which no mirror covers, answers "manifest unknown": that
// fails at once.
func TestModelsSetup_AMirrorWaitDoesNotCarryOverToAnotherImage(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	putQuayMirror(mc, time.Minute)
	putInitPullFailure(mc, testSourceOnly)
	var switchedAt time.Time
	onModelRead(mc, func(n int) {
		if n == 20 {
			switchedAt = kube.Clock().Now()
			mc.f.putJSON(testModelPodsPath, `{"metadata":{"labels":{"app.kubernetes.io/name":"qwen25-05b-instruct","app.kubernetes.io/component":"llminferenceservice-workload"}},
				"status":{"initContainerStatuses":[{"name":"storage-initializer","image":"`+testInitImage+`","state":{"terminated":{"reason":"Completed"}}}],
				"containerStatuses":[{"name":"main","image":"`+testPresetImage+`","state":{"waiting":{"reason":"ErrImagePull","message":"initializing source docker://`+testPresetImage+`: reading manifest sha256:978a7c7b in registry.redhat.io/rhaii/vllm-cpu-rhel9: manifest unknown"}}}]}}`)
		}
	})
	res, events := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
	if switchedAt.IsZero() {
		t.Fatalf("the runtime image never failed: %+v", res)
	}
	if res.Success || res.ErrorCode != "image_unavailable" || strings.Contains(res.Message, "has not tried") {
		t.Fatalf("got %+v", res)
	}
	if waited := kube.Clock().Since(switchedAt); waited >= time.Minute {
		t.Errorf("the runtime image's missing manifest was waited on for %s", waited)
	}
	if !strings.Contains(strings.Join(eventMessages(events, "model-ready"), "\n"), "Waiting up to 8:00") {
		t.Errorf("the storage-initializer's pull was not waited on: %v", eventMessages(events, "model-ready"))
	}
}

// A pull waited on for its mirror does not hide another current pod's
// crash loop.
func TestModelsSetup_AMirrorWaitDoesNotHideAnotherPodsCrash(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	putQuayMirror(mc, time.Minute)
	putInitPullFailure(mc, testSourceOnly)
	mc.f.putJSON("/api/v1/namespaces/proj/pods/qwen25-05b-instruct-kserve-b", `{"metadata":{"labels":{"app.kubernetes.io/name":"qwen25-05b-instruct","app.kubernetes.io/component":"llminferenceservice-workload"}},
		"status":{"containerStatuses":[{"name":"main","state":{"waiting":{"reason":"CrashLoopBackOff"}}}]}}`)
	start := kube.Clock().Now()
	res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
	if res.Success || !strings.Contains(res.Message, "keeps crashing") {
		t.Fatalf("got %+v", res)
	}
	if waited := kube.Clock().Since(start); waited >= time.Minute {
		t.Errorf("waited %s on a crash loop", waited)
	}
}

// The mirror rules are read whole or not at all: when the ImageDigestMirrorSets
// can be listed but the ImageContentSourcePolicies cannot, no mirror is
// taken as known, and the missing manifest fails at once with the pull's
// diagnostic.
func TestModelsSetup_AnUnreadableMirrorKindIsNoMirrorWait(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			mc := newModelsCluster(t)
			mc.readyAfter = 0
			putQuayMirror(mc, time.Minute)
			mc.f.fail["GET /apis/operator.openshift.io/v1alpha1/imagecontentsourcepolicies"] = status
			putInitPullFailure(mc, testSourceOnly)
			start := kube.Clock().Now()
			res, events := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
			if res.Success || !strings.Contains(res.Message, "manifest unknown") || strings.Contains(res.Message, "has not tried") {
				t.Fatalf("got %+v", res)
			}
			if waited := kube.Clock().Since(start); waited >= time.Minute {
				t.Errorf("waited %s", waited)
			}
			if strings.Contains(strings.Join(eventMessages(events, "model-ready"), "\n"), "Waiting up to") {
				t.Errorf("progress: %v", eventMessages(events, "model-ready"))
			}
		})
	}
}
