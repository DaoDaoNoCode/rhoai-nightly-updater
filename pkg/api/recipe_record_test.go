package api

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The run's record writes: what gates a step's start, and the run's last
// write before its lock is given back.

// A step starts only once the record holds it running: when that write
// fails, no step of the batch starts, each is pending again, and the run
// stops with why (Resume continues with them), the lock given back.
func TestRecipeRun_StartWriteFailureStartsNoStep(t *testing.T) {
	captureLog(t)
	f, rec := installRecipeFake(t)
	head, a := f.addStep("head"), f.addStep("a")
	close(head.release)
	close(a.release)
	var failed atomic.Bool
	origSave := saveRecipeRun
	saveRecipeRun = func(cl *cluster.Client, run *types.RecipeRun, replace bool) error {
		if stepStatuses(run) == "head=success a=running" && failed.CompareAndSwap(false, true) {
			return &cluster.K8sError{Status: 500, K8sMessage: "etcdserver: request timed out"}
		}
		return origSave(cl, run, replace)
	}
	_, done := startRun(t)
	waitDone(t, done)
	run := f.saved()
	want := "Stopped before Step a: the run's record could not be written (HTTP 500), so no step started. Resume continues with Step a."
	if !failed.Load() || run.State != types.RecipeRunStopped || run.ErrorCode != "record_unavailable" || stepStatuses(run) != "head=success a=pending" || run.StopReason != want {
		t.Errorf("record %s: %+v", stepStatuses(run), run)
	}
	if a.ran || len(a.clients) != 0 {
		t.Error("step a ran although its start was not recorded")
	}
	if strings.Contains(run.StopReason, "etcdserver") {
		t.Errorf("the reason quotes the API server: %q", run.StopReason)
	}
	assertReleased(t, rec)
}

// A project step plans its create-id before it starts; the write that
// records it gates the step: when it fails the step's action never runs (it
// could make an object no record ties to the run), the run stops resumable
// with its lock given back, and Resume runs the step.
func TestProjectRecipeStartWriteFailureRunsNoAction(t *testing.T) {
	f := newProjectRecipeFake(t)
	var failed atomic.Bool
	origSave := saveProjectRecipeRun
	saveProjectRecipeRun = func(c *cluster.Client, run *types.RecipeRun, replace bool) error {
		if !replace && len(run.PendingParts) > 0 && failed.CompareAndSwap(false, true) {
			return &cluster.K8sError{Status: 503}
		}
		return origSave(c, run, replace)
	}
	startProjectRecipe(t, "workbench")
	f.wait(t)
	run := f.record(t)
	if !failed.Load() || len(f.ranSteps()) != 0 {
		t.Fatalf("the step ran (%v) although its start was not recorded", f.ranSteps())
	}
	if run.State != types.RecipeRunStopped || run.ErrorCode != "record_unavailable" || stepStatuses(run) != "workbench=pending" ||
		!strings.Contains(run.StopReason, "the run's record could not be written (HTTP 503), so no step started") || locks.projectOp("uid-team-a") != "" {
		t.Fatalf("record %s %s: %q", run.State, stepStatuses(run), run.StopReason)
	}
	if w := projectRecipeCall(t, HandleProjectRecipeResume, "/api/recipes/project/resume", "user:alice", `{"project":"team-a","runId":"`+run.ID+`"}`); w.Code != 202 {
		t.Fatalf("resume: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	if again := f.record(t); again.State != types.RecipeRunSucceeded || !slices.Equal(f.ranSteps(), []string{"workbench"}) || len(again.PendingParts) != 1 {
		t.Fatalf("resume: %s, ran %v, pending %v", again.State, f.ranSteps(), again.PendingParts)
	}
}
