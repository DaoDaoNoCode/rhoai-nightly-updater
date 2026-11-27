package cluster

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The image of a model pod's container that a registry does not have is
// named with its role: the runtime's (container main, the image the model's
// image choice sets) or KServe's storage-initializer's (which downloads the
// model). Only a missing runtime image on the preset's image is offered the
// newest released Red Hat image, which replaces the runtime's image alone.

const (
	// testPresetMissing is the runtime's pull of the preset's image that
	// the registry answers "manifest unknown", from the source alone.
	testPresetMissing = "initializing source docker://" + testPresetImage + ": reading manifest sha256:978a7c7b in registry.redhat.io/rhaii/vllm-cpu-rhel9: manifest unknown"
	// testPresetMirrorTried is the same pull once the node has tried the
	// stage mirror too.
	testPresetMirrorTried = "initializing source docker://" + testPresetImage + ": (Mirrors also failed: [registry.stage.redhat.io/rhaii/vllm-cpu-rhel9@sha256:978a7c7b: reading manifest sha256:978a7c7b in registry.stage.redhat.io/rhaii/vllm-cpu-rhel9: manifest unknown]): " + testPresetImage + ": reading manifest sha256:978a7c7b in registry.redhat.io/rhaii/vllm-cpu-rhel9: manifest unknown"
	testStageIDMSPath     = "/apis/config.openshift.io/v1/imagedigestmirrorsets/rhaii-stage-mirror"
)

// putMainPullFailure stores the model's pod with its runtime (container
// main) failing to pull the preset's image with msg.
func putMainPullFailure(mc *modelsCluster, reason, msg string) {
	mc.f.putJSON(testModelPodsPath, `{"metadata":{"labels":{"app.kubernetes.io/name":"qwen25-05b-instruct","app.kubernetes.io/component":"llminferenceservice-workload"}},
		"status":{"initContainerStatuses":[{"name":"storage-initializer","image":"`+testInitImage+`","state":{"terminated":{"reason":"Completed"}}}],
		"containerStatuses":[{"name":"main","image":"`+testPresetImage+`","state":{"waiting":{"reason":"`+reason+`","message":"`+msg+`"}}}]}}`)
}

// putStageMirror stores the mirror of the preset's repository that RHOAI's
// docs name for a nightly (registry.redhat.io/rhaii to
// registry.stage.redhat.io/rhaii), created age ago.
func putStageMirror(mc *modelsCluster, age time.Duration) {
	mc.f.putJSON(testStageIDMSPath, `{"metadata":{"name":"rhaii-stage-mirror","creationTimestamp":"`+kube.Clock().Now().Add(-age).UTC().Format(time.RFC3339)+`"},
		"spec":{"imageDigestMirrors":[{"source":"registry.redhat.io/rhaii","mirrors":["registry.stage.redhat.io/rhaii"]}]}}`)
}

// modelStatusItem is the Models tab's state of the test model.
func modelStatusItem(t *testing.T, mc *modelsCluster) types.ModelState {
	t.Helper()
	st, err := GetResourcesStatus(mc.c)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Models.Items) != 1 {
		t.Fatalf("models: %+v", st.Models)
	}
	return st.Models.Items[0]
}

// The storage-initializer's image is missing (no mirror covers it) on a
// model of the preset's image: the setup names that container and its
// role, and does not advise the released runtime image, which would not
// change it; nor does the Models tab.
func TestModelsSetup_AMissingStorageInitializerImageIsNotThePresets(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	putInitPullFailure(mc, testSourceOnly)
	res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
	if res.Success || res.ErrorCode == "image_unavailable" {
		t.Fatalf("got %+v", res)
	}
	for _, want := range []string{
		"container storage-initializer (KServe's storage-initializer, which downloads the model) does not exist in the registry",
		"The model's image choice sets only the runtime's image (container main), not this one",
		"manifest unknown",
	} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("missing %q: %s", want, res.Message)
		}
	}
	if strings.Contains(res.Message, "newest released") || strings.Contains(res.Message, "preset") {
		t.Errorf("advises the released runtime image: %s", res.Message)
	}
	m := modelStatusItem(t, mc)
	if m.ImageKind != "preset" {
		t.Fatalf("the test needs the preset's image: %+v", m)
	}
	if m.PresetImageMissing || m.PresetImageUncertain {
		t.Errorf("the tab offers the released image: %+v", m)
	}
	if !strings.HasPrefix(m.Message, "The image of container storage-initializer (KServe's storage-initializer, which downloads the model) cannot be pulled: ErrImagePull: ") {
		t.Errorf("the tab's message: %q", m.Message)
	}
}

// The same in a project user's model action.
func TestProjectModel_AMissingStorageInitializerImageIsNotThePresets(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	putInitPullFailure(mc, testSourceOnly)
	res, _ := runProjectModelForTest(t, projectModelUser(mc), types.ProjectModelRequest{Action: "setup", Project: "proj", Model: "qwen25-05b-instruct"})
	if res.Success || res.ErrorCode == "image_unavailable" || !strings.Contains(res.Message, "container storage-initializer (KServe's storage-initializer") || strings.Contains(res.Message, "newest released") {
		t.Fatalf("got %+v", res)
	}
}

// The runtime's image is the preset's and missing: the setup names the
// runtime, and the released image is offered, in the admin setup and in a
// project user's action.
func TestModelsSetup_AMissingRuntimeImageOfThePresetOffersTheReleasedImage(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	putMainPullFailure(mc, "ErrImagePull", testPresetMissing)
	res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
	if res.Success || res.ErrorCode != "image_unavailable" || !strings.Contains(res.Message, "the runtime image that the cluster preset names (container main) is not in the registry") || !strings.Contains(res.Message, "the image of container main (the model's runtime) does not exist in the registry") {
		t.Fatalf("got %+v", res)
	}
	if strings.Contains(res.Message, "sets only the runtime's image") {
		t.Errorf("says the runtime's image is another container's: %s", res.Message)
	}
	if m := modelStatusItem(t, mc); !m.PresetImageMissing || m.PresetImageUncertain || !m.TerminalError || !strings.HasPrefix(m.Message, "The image of container main (the model's runtime) cannot be pulled: ") {
		t.Errorf("status: %+v", m)
	}

	pc := newModelsCluster(t)
	pc.readyAfter = 0
	putMainPullFailure(pc, "ErrImagePull", testPresetMissing)
	res, _ = runProjectModelForTest(t, projectModelUser(pc), types.ProjectModelRequest{Action: "setup", Project: "proj", Model: "qwen25-05b-instruct"})
	if res.Success || res.ErrorCode != "image_unavailable" || !strings.Contains(res.Message, "set it up again with the newest released Red Hat image") && !strings.Contains(res.Message, "Set it up again with the newest released Red Hat image") {
		t.Fatalf("project action: %+v", res)
	}
}

// A storage-initializer pull that a mirror refuses and the source answers
// "manifest unknown" fails after its window without the released runtime
// image's advice (that is for the runtime's pull only).
func TestModelsSetup_AStorageInitializerMaybeMissingIsNotThePresets(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	mixed := `(Mirrors also failed: [quay.io/rhoai/odh-kserve-storage-initializer-rhel9@sha256:a214f46c: reading manifest sha256:a214f46c in quay.io/rhoai/odh-kserve-storage-initializer-rhel9: unauthorized: access to the requested resource is not authorized]): ` + testInitImage + `: reading manifest sha256:a214f46c in registry.redhat.io/rhoai/odh-kserve-storage-initializer-rhel9: manifest unknown`
	putInitPullFailure(mc, mixed)
	res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"})
	if res.Success || res.ErrorCode != "not_ready" || !strings.Contains(res.Message, "the image of container storage-initializer (KServe's storage-initializer, which downloads the model) cannot be pulled") || !strings.Contains(res.Message, "for 2:00.") {
		t.Fatalf("got %+v", res)
	}
	if strings.Contains(res.Message, "newest released") {
		t.Errorf("advises the released runtime image: %s", res.Message)
	}
}

// The Models tab follows the setup's mirror rule: the preset's runtime
// image answered "manifest unknown" from the source alone while a mirror
// of the cluster covers it, so the mirror may not have reached the node
// yet. That is a pull in progress, not a missing image; once the node has
// tried the mirror, or with no readable mirror rules, it is missing.
func TestModelsStatus_ManifestUnknownWithAnUntriedMirrorIsPulling(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	putMainPullFailure(mc, "ImagePullBackOff", testPresetMissing)
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"}); res.Success {
		t.Fatalf("got %+v", res)
	}
	if m := modelStatusItem(t, mc); !m.PresetImageMissing {
		t.Fatalf("no mirror: %+v", m)
	}

	putStageMirror(mc, 3*time.Minute)
	m := modelStatusItem(t, mc)
	if m.PresetImageMissing || m.PresetImageUncertain || m.TerminalError || m.WaitingReason != "" {
		t.Fatalf("taken as missing or failed: %+v", m)
	}
	for _, want := range []string{
		"Pulling the image of container main (the model's runtime): the registry answered that it does not exist, and a cluster mirror covers it that may not have reached the node yet.",
		"ImageDigestMirrorSet rhaii-stage-mirror, created 3 minutes ago, mirrors registry.redhat.io/rhaii to registry.stage.redhat.io/rhaii, and the node has not tried that mirror yet",
		"Check that the mirror configuration has reached the nodes and that the mirror has the image.",
	} {
		if !strings.Contains(m.Message, want) {
			t.Errorf("missing %q: %s", want, m.Message)
		}
	}
	// The UI takes a pod reason in the message as terminal.
	for _, reason := range []string{"ImagePullBackOff", "ErrImagePull"} {
		if strings.Contains(m.Message, reason) {
			t.Errorf("the message names %s: %s", reason, m.Message)
		}
	}

	// The node tried the mirror: every source lacks it.
	putMainPullFailure(mc, "ImagePullBackOff", testPresetMirrorTried)
	if m := modelStatusItem(t, mc); !m.PresetImageMissing || !m.TerminalError || strings.Contains(m.Message, "has not tried") {
		t.Errorf("mirror tried: %+v", m)
	}

	// The mirror rules cannot be read whole: no mirror is taken as known.
	putMainPullFailure(mc, "ImagePullBackOff", testPresetMissing)
	mc.f.fail["GET /apis/operator.openshift.io/v1alpha1/imagecontentsourcepolicies"] = http.StatusInternalServerError
	if m := modelStatusItem(t, mc); !m.PresetImageMissing || !m.TerminalError {
		t.Errorf("unreadable mirrors: %+v", m)
	}
}

// The same rule for the storage-initializer: covered by a mirror the node
// has not tried, its pull is in progress too.
func TestModelsStatus_AStorageInitializerPullWithAnUntriedMirrorIsPulling(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	putInitPullFailure(mc, testSourceOnly)
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"}); res.Success {
		t.Fatalf("got %+v", res)
	}
	putQuayMirror(mc, time.Hour)
	m := modelStatusItem(t, mc)
	if m.PresetImageMissing || m.TerminalError || !strings.HasPrefix(m.Message, "Pulling the image of container storage-initializer (KServe's storage-initializer, which downloads the model): ") || !strings.Contains(m.Message, "ImageDigestMirrorSet rhoai-quay-mirror mirrors registry.redhat.io/rhoai to quay.io/rhoai") {
		t.Errorf("status: %+v", m)
	}
}

// A project user's status reads the mirror objects with the facts client
// (the user may not list them) and gets the reason, not the object.
func TestProjectStatus_ManifestUnknownWithAnUntriedMirrorIsPulling(t *testing.T) {
	mc := newModelsCluster(t)
	mc.readyAfter = 0
	putMainPullFailure(mc, "ImagePullBackOff", testPresetMissing)
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"}); res.Success {
		t.Fatalf("got %+v", res)
	}
	putStageMirror(mc, 3*time.Minute)
	mc.f.putProject("proj")
	for _, p := range []string{
		"/apis/config.openshift.io/v1/imagedigestmirrorsets",
		"/apis/config.openshift.io/v1/imagetagmirrorsets",
		"/apis/operator.openshift.io/v1alpha1/imagecontentsourcepolicies",
	} {
		mc.f.failAs[fakeUserToken+" GET "+p] = http.StatusForbidden
	}
	st, err := GetProjectStatus(mc.c, projectModelUser(mc), "proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Models) != 1 {
		t.Fatalf("models: %+v %q", st.Models, st.ModelsProblem)
	}
	m := st.Models[0]
	if m.PresetImageMissing || m.TerminalError || !strings.Contains(m.Message, "A cluster image mirror, set up a few minutes ago, covers this image, and the node has not tried it yet") {
		t.Fatalf("status: %+v", m)
	}
	if strings.Contains(m.Message, "rhaii-stage-mirror") || strings.Contains(m.Message, "registry.stage.redhat.io") {
		t.Errorf("a project user is told the mirror object: %q", m.Message)
	}
}
