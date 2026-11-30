package cluster

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/mlflow"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

const (
	llmisvcListPath = "/apis/serving.kserve.io/v1alpha2/llminferenceservices"
	kserveHangText  = "in use by LLMInferenceService recipe-dev/qwen25-05b-instruct, so its removal would hang; delete those models first"
)

// putLLMISvc stores LLMInferenceService recipe-dev/qwen25-05b-instruct, the
// live case's; deleting sets its deletionTimestamp.
func putLLMISvc(f *resourceFake, deleting bool) {
	const ns, name = "recipe-dev", "qwen25-05b-instruct"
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
		putLLMISvc(f, false)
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
	putLLMISvc(f, true)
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
	putLLMISvc(f, false)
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
	putLLMISvc(f, false)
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

// releaseDefaultWithKServeRemoved makes the installed CSV's release default
// leave kserve Removed, so a soft reset (without keep) or the
// version-matched repair sets it to Removed.
func releaseDefaultWithKServeRemoved(t *testing.T, f *resourceFake) {
	t.Helper()
	raw, err := os.ReadFile(dscALMFixture)
	if err != nil {
		t.Fatal(err)
	}
	var alm []map[string]any
	if err := json.Unmarshal(raw, &alm); err != nil {
		t.Fatal(err)
	}
	for _, o := range alm {
		if o["kind"] == "DataScienceCluster" {
			setPath(t, o, "spec.components.kserve.managementState", "Removed")
		}
	}
	body, _ := json.Marshal(alm)
	f.put(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", rhoai.SubNS, "rhods-operator.3.6.0"), map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{"alm-examples": string(body)}},
		"spec": map[string]any{"version": "3.6.0", "install": map[string]any{"spec": map[string]any{
			"deployments": []any{map[string]any{"name": "rhods-operator"}}}}},
		"status": map[string]any{"phase": "Succeeded"},
	})
}

// modelAtDryRun stores the model when the first PATCH of the DSC (the
// dry run) arrives: after the change's plan, before its write.
func modelAtDryRun(f *resourceFake) {
	added := false
	f.beforeServe = func(method, path string) {
		if method == http.MethodPatch && path == dscV3Path && !added {
			added = true
			putLLMISvc(f, false)
		}
	}
}

// assertNoRealDSCPatch: only dry runs reached the DSC.
func assertNoRealDSCPatch(t *testing.T, f *resourceFake) {
	t.Helper()
	if _, real := patchesTo(f); len(real) != 0 {
		t.Fatalf("patched the DSC: %+v", real)
	}
}

// HIGH: the hard reset checks again right before its delete. A model made
// while the Dashboard Dev session ended (it took about 85 s live), after
// the run's own re-plan, refuses the reset: nothing is deleted and the
// record is cleared.
func TestHardResetRechecksHoldersRightBeforeTheDelete(t *testing.T) {
	f, c := managerWorld(t, nil)
	t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) (string, error) {
		putLLMISvc(f, false)
		return "", nil
	}))
	res, _ := runHardReset(t, c, nil)
	if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, kserveHangText) || !strings.Contains(res.Message, "Nothing was changed.") {
		t.Fatalf("result = %+v", res)
	}
	for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
		if !d.dryRun() {
			t.Fatal("deleted the DSC")
		}
	}
	if rec, err := record.ReadDSCHardResetRecord(c); err != nil || rec != nil {
		t.Fatalf("record left: %+v, %v", rec, err)
	}
}

// Every refusal the run can decide before ending a Dashboard Dev session
// comes before it, so its "Nothing was changed" holds: a model made after
// the plan (here at the new spec's dry run) refuses the reset without
// reverting the dashboard.
func TestHardResetRefusesBeforeItEndsTheDashboardDevSession(t *testing.T) {
	f, c := managerWorld(t, nil)
	modelAtDryRun(f)
	reverted := false
	t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) (string, error) {
		reverted = true
		return "", nil
	}))
	res, _ := runHardReset(t, c, nil)
	if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, kserveHangText) || !strings.Contains(res.Message, "Nothing was changed.") {
		t.Fatalf("result = %+v", res)
	}
	if reverted {
		t.Fatal("the Dashboard Dev session was ended before the refusal")
	}
}

// When the session was ended and the check right before the delete then
// refuses, the message says what was changed.
func TestHardResetRefusalAfterTheRevertSaysTheSessionEnded(t *testing.T) {
	f, c := managerWorld(t, nil)
	t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) (string, error) {
		putLLMISvc(f, false)
		return "The Dashboard Dev session ended in the specs: test.", nil
	}))
	res, _ := runHardReset(t, c, nil)
	if res.Success || !strings.Contains(res.Message, kserveHangText) || !strings.HasSuffix(res.Message, " Only the Dashboard Dev session was ended; the DataScienceCluster was not changed.") {
		t.Fatalf("result = %+v", res)
	}
}

// A module CR that appears while the Dashboard Dev session ends (the
// revert can take minutes; the DSC spec does not change) is seen: the
// module operators are read again after the revert, and a new refusal says
// that only the session was ended.
func TestHardResetReadsTheModuleOperatorsAgainAfterTheRevert(t *testing.T) {
	f, c := teardownWorld(t)
	t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) (string, error) {
		serveModules(f)
		return "The Dashboard Dev session ended in the specs: test.", nil
	}))
	res, _ := runHardReset(t, c, nil)
	if res.Success || !strings.Contains(res.Message, "Kueue default-kueue: the tool cannot identify its module operator") ||
		!strings.HasSuffix(res.Message, " Only the Dashboard Dev session was ended; the DataScienceCluster was not changed.") {
		t.Fatalf("result = %+v", res)
	}
	for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
		if !d.dryRun() {
			t.Fatal("deleted the DSC")
		}
	}
}

// The delete is bound to the DSC as reviewed: a spec change since the
// plan refuses it (conflict), nothing is deleted.
func TestHardResetRefusesASpecChangedSinceTheReview(t *testing.T) {
	f, c := managerWorld(t, nil)
	t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) (string, error) {
		obj := f.get(dscV3Path)
		setPath(t, obj, "spec.components.kueue.defaultLocalQueueName", "changed-since")
		f.put(dscV3Path, obj)
		return "", nil
	}))
	res, _ := runHardReset(t, c, nil)
	if res.Success || res.ErrorCode != "conflict" || !strings.Contains(res.Message, "changed since you reviewed") {
		t.Fatalf("result = %+v", res)
	}
	for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
		if !d.dryRun() {
			t.Fatal("deleted the DSC")
		}
	}
}

// LOW: the original reviewed token, sent after a model was made: the run
// plans again and refuses; no delete.
func TestHardResetWithTheReviewedTokenRefusesAModelMadeSince(t *testing.T) {
	f, c := managerWorld(t, nil)
	plan := mustPlan(t, c, "hard-reset", "", "", true)
	putLLMISvc(f, false)
	res, err := HardResetDSC(c, types.DSCPlanRequest{Name: plan.Name, UID: plan.UID, Token: plan.Token, Confirm: plan.Name, KeepEnabled: new(true)}, func(UpdateStepEvent) {})
	if err != nil || res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, kserveHangText) {
		t.Fatalf("result = %+v, %v", res, err)
	}
	for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
		if !d.dryRun() {
			t.Fatal("deleted the DSC")
		}
	}
}

// Setting kserve to Removed with the reviewed token: a model made since
// the plan is caught at the run's re-plan, and one made after its dry run
// right before the write. No real PATCH either way.
func TestKServeToggleRechecksHoldersBeforeTheWrite(t *testing.T) {
	req := types.DSCToggleRequest{Name: "default-dsc", Path: "kserve", From: "Managed", To: "Removed"}
	for _, when := range []string{"before the run", "at the dry run"} {
		f, c := managerWorld(t, nil)
		plan := mustPlan(t, c, "toggle", "kserve", "Removed", false)
		if len(plan.Blocked) != 0 {
			t.Fatalf("%s: blocked = %+v", when, plan.Blocked)
		}
		if when == "before the run" {
			putLLMISvc(f, false)
		} else {
			modelAtDryRun(f)
		}
		r := req
		r.UID, r.Token = plan.UID, plan.Token
		res, _ := SetDSCManagementState(c, r)
		if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, kserveHangText) {
			t.Fatalf("%s: result = %+v", when, res)
		}
		assertNoRealDSCPatch(t, f)
	}
}

// The Diagnostics fix "disable-component:kserve" is the toggle: the same
// check right before the write.
func TestDisableComponentRechecksHoldersBeforeTheWrite(t *testing.T) {
	f, c := managerWorld(t, nil)
	modelAtDryRun(f)
	res, err := dsc.DisableComponent(c, "kserve")
	if err != nil || res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, kserveHangText) {
		t.Fatalf("result = %+v, %v", res, err)
	}
	assertNoRealDSCPatch(t, f)
}

// A soft reset that sets kserve to Removed (the release default leaves it
// Removed, keep off) with the reviewed token: a model made at its dry run
// stops it before the write.
func TestSoftResetRechecksHoldersBeforeTheWrite(t *testing.T) {
	f, c := managerWorld(t, nil)
	releaseDefaultWithKServeRemoved(t, f)
	plan := mustPlan(t, c, "soft-reset", "", "", false)
	if blockOf(plan, "kserve") != nil || !slices.ContainsFunc(plan.Changes, func(ch types.DSCChange) bool { return ch.Path == "kserve" && ch.To == "Removed" }) {
		t.Fatalf("plan: blocked %+v, changes %v", plan.Blocked, changeList(plan))
	}
	modelAtDryRun(f)
	res, _ := SoftResetDSC(c, types.DSCPlanRequest{Name: "default-dsc", UID: plan.UID, Token: plan.Token, KeepEnabled: new(false)})
	if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, kserveHangText) {
		t.Fatalf("reset = %+v", res)
	}
	assertNoRealDSCPatch(t, f)
}

// A soft reset that keeps kserve (Keep the components you turned on) does
// not remove it, so a model does not stop it.
func TestSoftResetThatKeepsKServeRunsWhileModelsExist(t *testing.T) {
	// Something for the reset to change: a value that differs from the
	// CRD default.
	f, c := managerWorld(t, func(obj map[string]any) {
		setPath(t, obj, "spec.components.kueue.defaultLocalQueueName", "team")
	})
	releaseDefaultWithKServeRemoved(t, f)
	putLLMISvc(f, false)
	plan := mustPlan(t, c, "soft-reset", "", "", true)
	if len(plan.Blocked) != 0 || !slices.Contains(plan.Kept, "kserve") {
		t.Fatalf("plan: blocked %+v, kept %v", plan.Blocked, plan.Kept)
	}
	res, _ := SoftResetDSC(c, types.DSCPlanRequest{Name: "default-dsc", UID: plan.UID, Token: plan.Token, KeepEnabled: new(true)})
	if !res.Success {
		t.Fatalf("reset = %+v", res)
	}
	if got, _ := components.LookupState(comps(f.get(dscV3Path)), []string{"kserve"}); got != "Managed" {
		t.Fatalf("kserve = %s", got)
	}
}

// HIGH: the version-matched repair (reset-defaults) that would set kserve
// to Removed refuses while a model exists, before any PATCH.
func TestRepairRefusesRemovingKServeWhileModelsExist(t *testing.T) {
	f, c := managerWorld(t, nil)
	releaseDefaultWithKServeRemoved(t, f)
	compat := checkDSCCompatibility(c, f.get(dscV3Path))
	if !slices.Contains(compat.ResetRemovals, "kserve") {
		t.Fatalf("removals = %v", compat.ResetRemovals)
	}
	putLLMISvc(f, false)
	res, err := RepairDSC(c, "default-dsc", "reset-defaults", "3.6.0", "datasciencecluster.opendatahub.io/v3", nil, compat.ResetRemovals)
	if err != nil || res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, kserveHangText) {
		t.Fatalf("repair = %+v, %v", res, err)
	}
	assertNoDSCPatch(t, f)
}

// MEDIUM: the hard reset chooses the holder checks from the module CRs the
// DSC owns too: kserve set to Removed in the spec while its Kserve CR is
// still deleting is waited for by the teardown, so a model blocks it.
func TestHardResetChecksHoldersOfModuleCRsTheDSCStillOwns(t *testing.T) {
	f, c := managerWorld(t, func(obj map[string]any) {
		setPath(t, obj, "spec.components.kserve.managementState", "Removed")
	})
	f.groups["/apis/"+rhoai.ComponentAPIGroup] = `{"kind":"APIGroup","name":"components.platform.opendatahub.io","preferredVersion":{"groupVersion":"components.platform.opendatahub.io/v1alpha1","version":"v1alpha1"}}`
	f.groups["/apis/components.platform.opendatahub.io/v1alpha1"] = `{"resources":[{"name":"kserves","kind":"Kserve","verbs":["list","get","patch"]}]}`
	f.put("/apis/components.platform.opendatahub.io/v1alpha1/kserves/default-kserve", map[string]any{"metadata": map[string]any{
		"name": "default-kserve", "deletionTimestamp": "2026-11-27T10:00:00Z", "finalizers": []any{"kserve-module.opendatahub.io/finalizer"},
		"ownerReferences": []any{map[string]any{"apiVersion": "datasciencecluster.opendatahub.io/v2", "kind": "DataScienceCluster", "name": "default-dsc", "uid": liveDSCUID}}}})
	putLLMISvc(f, false)
	plan := mustPlan(t, c, "hard-reset", "", "", true)
	if got := blockOf(plan, "kserve"); !slices.Contains(got, kserveHangText) {
		t.Fatalf("kserve blocked for %q (all %+v)", got, plan.Blocked)
	}
}

// MEDIUM: reads that could pass "unknown" as "no model" block: a list
// answer without items, and a 404 on the collection while discovery serves
// it. A 404 that discovery confirms (no LLMInferenceService API) is no
// model.
func TestKServeHolderReadsFailClosed(t *testing.T) {
	t.Run("no items", func(t *testing.T) {
		f, c := managerWorld(t, nil)
		f.intercept = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodGet && r.URL.Path == llmisvcListPath {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"kind":"LLMInferenceServiceList"}`))
				return true
			}
			return false
		}
		plan := mustPlan(t, c, "hard-reset", "", "", true)
		if got := blockOf(plan, "kserve"); len(got) != 1 || !strings.Contains(got[0], "the answer has no items") {
			t.Fatalf("kserve blocked for %q", got)
		}
	})
	t.Run("404 while discovery serves it", func(t *testing.T) {
		f, c := managerWorld(t, nil)
		f.fail = map[string]int{"GET " + llmisvcListPath: http.StatusNotFound}
		f.groups["/apis/serving.kserve.io/v1alpha2"] = `{"resources":[{"name":"llminferenceservices","kind":"LLMInferenceService"}]}`
		plan := mustPlan(t, c, "hard-reset", "", "", true)
		if got := blockOf(plan, "kserve"); len(got) != 1 || !strings.Contains(got[0], "answered 404 although discovery serves it") {
			t.Fatalf("kserve blocked for %q", got)
		}
	})
	t.Run("404 that discovery confirms", func(t *testing.T) {
		f, c := managerWorld(t, nil)
		f.fail = map[string]int{"GET " + llmisvcListPath: http.StatusNotFound}
		plan := mustPlan(t, c, "hard-reset", "", "", true)
		if got := blockOf(plan, "kserve"); got != nil {
			t.Fatalf("kserve blocked for %q", got)
		}
	})
}
