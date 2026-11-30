package api

import (
	"errors"
	"slices"
	"strings"
	"sync"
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

// The run's last write runs while the run holds the project's lock: a
// Resume or Clean up that takes the lock next reads the finished attempt,
// never the one before it (whose replacement would refuse this write).
func TestProjectRecipeLastWriteHoldsTheLock(t *testing.T) {
	f := newProjectRecipeFake(t)
	var held, seen atomic.Bool
	origSave := saveProjectRecipeRun
	saveProjectRecipeRun = func(c *cluster.Client, run *types.RecipeRun, replace bool) error {
		if !replace && run.State != types.RecipeRunRunning {
			seen.Store(true)
			held.Store(locks.projectOp("uid-team-a") != "")
		}
		return origSave(c, run, replace)
	}
	startProjectRecipe(t, "workbench")
	f.wait(t)
	if !seen.Load() || !held.Load() {
		t.Fatalf("the last write ran (%v) without the project's lock", seen.Load())
	}
	if run := f.record(t); run.State != types.RecipeRunSucceeded || locks.projectOp("uid-team-a") != "" {
		t.Fatalf("record %s, lock %q", run.State, locks.projectOp("uid-team-a"))
	}
}

// A last write that fails does not keep the lock: it is given back, the
// operation's outcome and the activity say the record keeps an earlier
// state (no API server text), and that record (running, with the
// create-ids written before the step) is what the next Resume goes by.
func TestRecipeRun_LastWriteFailureFreesTheLockAndSaysSo(t *testing.T) {
	captureLog(t)
	f, rec := installRecipeFake(t)
	s1 := f.addStep("one")
	close(s1.release)
	var details []string
	recordRecipeActivity = func(_ *cluster.Client, _, detail string, _ bool) { details = append(details, detail) }
	origSave := saveRecipeRun
	saveRecipeRun = func(cl *cluster.Client, run *types.RecipeRun, replace bool) error {
		if !replace && run.State != types.RecipeRunRunning {
			return &cluster.K8sError{Status: 500, K8sMessage: "etcdserver: leader changed"}
		}
		return origSave(cl, run, replace)
	}
	_, done := startRun(t)
	waitDone(t, done)
	assertReleased(t, rec)
	const note = "The run's record could not be written (HTTP 500): it keeps an earlier state of this run, which Resume and Clean up go by."
	rec.mu.Lock()
	last := rec.last
	rec.mu.Unlock()
	if last == nil || !strings.HasSuffix(last.Message, note) || strings.Contains(last.Message, "etcdserver") {
		t.Errorf("the operation's outcome %+v", last)
	}
	if len(details) != 2 || !strings.HasSuffix(details[1], note) {
		t.Errorf("activity %q", details)
	}
	if run := f.saved(); run.State != types.RecipeRunRunning || stepStatuses(run) != "one=running" {
		t.Errorf("the record keeps %s %s", run.State, stepStatuses(run))
	}
}

// The lease, renewed until the lock is given back, outlasts the last write
// by far: the run never writes its record without holding the lock.
func TestRecipeRun_LeaseOutlastsTheLastWrite(t *testing.T) {
	if recipeRecordTimeout >= leaseLossAfter() || recipeRecordTimeout >= leaseHeartbeatInterval {
		t.Fatalf("record write %v, lease lost after %v, heartbeat every %v", recipeRecordTimeout, leaseLossAfter(), leaseHeartbeatInterval)
	}
}

// The last write is tried once more before the lock is given back: a
// failure that does not last leaves the record as the run ended.
func TestRecipeRun_LastWriteIsTriedAgain(t *testing.T) {
	captureLog(t)
	f, rec := installRecipeFake(t)
	close(f.addStep("one").release)
	var finals atomic.Int32
	origSave := saveRecipeRun
	saveRecipeRun = func(cl *cluster.Client, run *types.RecipeRun, replace bool) error {
		if !replace && run.State != types.RecipeRunRunning && finals.Add(1) == 1 {
			return &cluster.K8sError{Status: 409}
		}
		return origSave(cl, run, replace)
	}
	_, done := startRun(t)
	waitDone(t, done)
	assertReleased(t, rec)
	if run := f.saved(); finals.Load() != 2 || run.State != types.RecipeRunSucceeded {
		t.Fatalf("%d final writes; record %s", finals.Load(), run.State)
	}
}

// A last write refused because the record holds another run now (a newer
// run started) is not tried again, and the outcome says so: no "earlier
// state" of this run is there for Resume or Clean up.
func TestRecipeRun_LastWriteOverAnotherRunSaysSo(t *testing.T) {
	captureLog(t)
	f, rec := installRecipeFake(t)
	close(f.addStep("one").release)
	var finals atomic.Int32
	origSave := saveRecipeRun
	saveRecipeRun = func(cl *cluster.Client, run *types.RecipeRun, replace bool) error {
		if !replace && run.State != types.RecipeRunRunning {
			finals.Add(1)
			return cluster.ErrRecipeRunReplaced
		}
		return origSave(cl, run, replace)
	}
	_, done := startRun(t)
	waitDone(t, done)
	assertReleased(t, rec)
	rec.mu.Lock()
	last := rec.last
	rec.mu.Unlock()
	if finals.Load() != 1 || last == nil || !strings.Contains(last.Message, "The run's record holds another run now") || strings.Contains(last.Message, "earlier state") {
		t.Fatalf("%d final writes; outcome %+v", finals.Load(), last)
	}
}

// A start write refused because the record holds another run: the run
// stops without promising a Resume (its record is gone).
func TestRecipeRun_StartWriteOverAnotherRunPromisesNoResume(t *testing.T) {
	captureLog(t)
	f, rec := installRecipeFake(t)
	head, a := f.addStep("head"), f.addStep("a")
	close(head.release)
	close(a.release)
	var stopReason, code string
	origSave := saveRecipeRun
	saveRecipeRun = func(cl *cluster.Client, run *types.RecipeRun, replace bool) error {
		switch {
		case stepStatuses(run) == "head=success a=running":
			return cluster.ErrRecipeRunReplaced
		case !replace && run.State != types.RecipeRunRunning:
			stopReason, code = run.StopReason, run.ErrorCode
		}
		return origSave(cl, run, replace)
	}
	_, done := startRun(t)
	waitDone(t, done)
	assertReleased(t, rec)
	if a.ran || code != "record_replaced" || stopReason != "Stopped before Step a: the run's record could not be written (it holds another run now), so no step started." {
		t.Fatalf("step a ran %v; %s: %q", a.ran, code, stopReason)
	}
}

// A last write that fails twice: the outcome names the parts whose being
// the run's only that write held (the playground: no create-id of it is in
// the record), not those Clean up tells by their create-id (the
// workbench).
func TestProjectRecipeLastWriteFailureNamesWhatCleanupMisses(t *testing.T) {
	f := newProjectRecipeFake(t)
	var details []string
	var mu sync.Mutex
	origActivity := recordRecipeActivity
	t.Cleanup(func() { recordRecipeActivity = origActivity })
	recordRecipeActivity = func(_ *cluster.Client, _, detail string, _ bool) {
		mu.Lock()
		details = append(details, detail)
		mu.Unlock()
	}
	origSave := saveProjectRecipeRun
	saveProjectRecipeRun = func(c *cluster.Client, run *types.RecipeRun, replace bool) error {
		if !replace && run.State != types.RecipeRunRunning {
			return errors.New("connection reset by peer")
		}
		return origSave(c, run, replace)
	}
	startProjectRecipe(t, "workbench", "playground")
	f.wait(t)
	mu.Lock()
	defer mu.Unlock()
	last := details[len(details)-1]
	if !strings.Contains(last, "it keeps an earlier state of this run") || !strings.Contains(last, "does not show that the run set up Playground: Clean up leaves it") || strings.Contains(last, "Workbench") {
		t.Fatalf("activity %q", last)
	}
	if run := f.record(t); run.State != types.RecipeRunRunning || locks.projectOp("uid-team-a") != "" {
		t.Fatalf("record %s; lock %q", run.State, locks.projectOp("uid-team-a"))
	}
}
