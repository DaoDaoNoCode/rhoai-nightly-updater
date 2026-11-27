package cluster

import (
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/mlflow"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

const (
	llmisvcListPath = "/apis/serving.kserve.io/v1alpha2/llminferenceservices"
	kserveHangText  = "in use by LLMInferenceService recipe-dev/qwen25-05b-instruct, so its removal would hang; delete those models first"
)

// putLLMISvc stores an LLMInferenceService; deleting sets its
// deletionTimestamp.
func putLLMISvc(f *resourceFake, ns, name string, deleting bool) {
	meta := map[string]any{"name": name, "namespace": ns}
	if deleting {
		meta["deletionTimestamp"] = "2026-11-27T10:00:00Z"
		meta["finalizers"] = []any{"serving.kserve.io/llmisvc-finalizer"}
	}
	f.put(rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", ns, name), map[string]any{"metadata": meta})
}

func putISvc(f *resourceFake, ns, name string) {
	f.put(rhoai.NamespacedPath("serving.kserve.io/v1beta1", "inferenceservices", ns, name), map[string]any{"metadata": map[string]any{"name": name, "namespace": ns}})
}

// blockOf returns the reasons a plan blocks component for, nil when none.
func blockOf(plan *types.DSCPlan, component string) []string {
	for _, b := range plan.Blocked {
		if b.Component == component {
			return b.Reasons
		}
	}
	return nil
}

// The live case (RHOAI 3.7.0-ea.1, 2026-11-27): a hard reset that brings
// kserve back ran while an LLMInferenceService existed and hung on the
// Kserve module CR, whose operator keeps its finalizer while any
// LLMInferenceService references its well-known configs. The plan blocks
// kserve and names the model; an InferenceService, which that deletion
// does not wait for, only stops working meanwhile.
func TestHardResetBlocksKServeWhileLLMInferenceServicesExist(t *testing.T) {
	for _, keep := range []bool{true, false} {
		f, c := managerWorld(t, nil)
		putLLMISvc(f, "recipe-dev", "qwen25-05b-instruct", false)
		putISvc(f, "team", "predictive")
		plan := mustPlan(t, c, "hard-reset", "", "", keep)
		if got := blockOf(plan, "kserve"); !reflect.DeepEqual(got, []string{kserveHangText}) {
			t.Fatalf("keep=%v: kserve blocked for %q (all %+v)", keep, got, plan.Blocked)
		}
		want := types.DSCStopsWorking{Resource: "InferenceService team/predictive", Components: []string{"kserve"}}
		if !slices.ContainsFunc(plan.StopsWorking, func(s types.DSCStopsWorking) bool { return reflect.DeepEqual(s, want) }) {
			t.Fatalf("keep=%v: stops working = %+v", keep, plan.StopsWorking)
		}
		for _, s := range plan.StopsWorking {
			if strings.Contains(s.Resource, "LLMInferenceService") {
				t.Fatalf("keep=%v: a blocking model is listed as stops working: %+v", keep, s)
			}
		}
	}
}

// An LLMInferenceService being deleted still holds the module until it is
// gone (the config controller lists it with the others), so it blocks
// too, with what to do.
func TestHardResetBlocksKServeWhileAnLLMInferenceServiceIsBeingDeleted(t *testing.T) {
	f, c := managerWorld(t, nil)
	putLLMISvc(f, "recipe-dev", "qwen25-05b-instruct", true)
	plan := mustPlan(t, c, "hard-reset", "", "", true)
	want := []string{"in use by LLMInferenceService recipe-dev/qwen25-05b-instruct (being deleted; wait until it is gone), so its removal would hang; delete those models first"}
	if got := blockOf(plan, "kserve"); !reflect.DeepEqual(got, want) {
		t.Fatalf("kserve blocked for %q", got)
	}
	// What only needs a component still ignores objects being deleted.
	users, err := dsc.ComponentUsers(c, "kserve")
	if err != nil || len(users) != 0 {
		t.Fatalf("users = %v, %v", users, err)
	}
}

// A list of the LLMInferenceServices that fails blocks the reset (fail
// closed): the tool cannot tell whether the teardown would hang.
func TestHardResetBlocksKServeWhenItCannotListLLMInferenceServices(t *testing.T) {
	f, c := managerWorld(t, nil)
	f.fail = map[string]int{"GET " + llmisvcListPath: http.StatusInternalServerError}
	plan := mustPlan(t, c, "hard-reset", "", "", true)
	got := blockOf(plan, "kserve")
	if len(got) != 1 || !strings.HasPrefix(got[0], "could not check what still uses kserve: list LLMInferenceServices:") {
		t.Fatalf("kserve blocked for %q (all %+v)", got, plan.Blocked)
	}
}

// With no LLMInferenceService (or none left), kserve's teardown is not
// blocked by what uses it.
func TestHardResetDoesNotBlockKServeWithoutLLMInferenceServices(t *testing.T) {
	f, c := managerWorld(t, nil)
	putISvc(f, "team", "predictive")
	plan := mustPlan(t, c, "hard-reset", "", "", true)
	if got := blockOf(plan, "kserve"); got != nil {
		t.Fatalf("kserve blocked for %q", got)
	}
}

// The hard reset itself plans again before anything is deleted: an
// LLMInferenceService created after the review refuses it, and the DSC is
// not deleted.
func TestHardResetRunRefusesWhileAnLLMInferenceServiceExists(t *testing.T) {
	f, c := managerWorld(t, nil)
	plan := mustPlan(t, c, "hard-reset", "", "", false)
	if len(plan.Blocked) != 0 {
		t.Fatalf("blocked = %+v", plan.Blocked)
	}
	putLLMISvc(f, "recipe-dev", "qwen25-05b-instruct", false)
	res, _ := runHardReset(t, c, nil)
	if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, kserveHangText) {
		t.Fatalf("result = %+v", res)
	}
	for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
		if d.Query.Get("dryRun") == "" {
			t.Fatal("deleted the DSC")
		}
	}
}

// Setting kserve to Removed says the same for the models, and asks to
// remove the InferenceServices as before.
func TestKServeToggleNamesTheModelsThatWouldHangItsRemoval(t *testing.T) {
	f, c := managerWorld(t, nil)
	putLLMISvc(f, "recipe-dev", "qwen25-05b-instruct", false)
	putISvc(f, "team", "predictive")
	plan := mustPlan(t, c, "toggle", "kserve", "Removed", false)
	got := blockOf(plan, "kserve")
	if !slices.Contains(got, kserveHangText) || !slices.Contains(got, "in use by InferenceService team/predictive; remove them first") {
		t.Fatalf("kserve blocked for %q", got)
	}
}

// An MLflow CR being deleted holds the MLflowOperator CR until it is gone
// (mlflow-operator lists every MLflow), so it blocks the teardown too.
func TestHardResetBlocksMLflowOperatorWhileMLflowIsBeingDeleted(t *testing.T) {
	f, c := managerWorld(t, nil)
	f.put(rhoai.ClusterPath(mlflow.APIGroup, "mlflows", mlflow.CRName), map[string]any{"metadata": map[string]any{
		"name": mlflow.CRName, "deletionTimestamp": "2026-11-27T10:00:00Z", "finalizers": []any{"mlflow.opendatahub.io/finalizer"}}})
	plan := mustPlan(t, c, "hard-reset", "", "", true)
	want := []string{"in use by MLflow " + mlflow.CRName + " (being deleted; wait until it is gone), so its removal would hang; delete MLflow first (Environment page)"}
	if got := blockOf(plan, "mlflowoperator"); !reflect.DeepEqual(got, want) {
		t.Fatalf("mlflowoperator blocked for %q", got)
	}
}
