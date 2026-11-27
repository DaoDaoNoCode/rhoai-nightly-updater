package cluster

import (
	"strings"
	"testing"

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
)

// putMainPullFailure stores the model's pod with its runtime (container
// main) failing to pull the preset's image with msg.
func putMainPullFailure(mc *modelsCluster, reason, msg string) {
	mc.f.putJSON(testModelPodsPath, `{"metadata":{"labels":{"app.kubernetes.io/name":"qwen25-05b-instruct","app.kubernetes.io/component":"llminferenceservice-workload"}},
		"status":{"initContainerStatuses":[{"name":"storage-initializer","image":"`+testInitImage+`","state":{"terminated":{"reason":"Completed"}}}],
		"containerStatuses":[{"name":"main","image":"`+testPresetImage+`","state":{"waiting":{"reason":"`+reason+`","message":"`+msg+`"}}}]}}`)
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
