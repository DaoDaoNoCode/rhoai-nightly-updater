package api

import (
	"errors"
	"net/http"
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

// pendingWorkbenchRun is alice's run in team-a whose workbench step left
// its create pending (no created part, its create-id recorded).
func pendingWorkbenchRun(t *testing.T, f *projectRecipeFake) *types.RecipeRun {
	t.Helper()
	f.mu.Lock()
	f.pending["workbench"] = true
	f.result["workbench"] = &types.OperationResponse{Success: false, ErrorCode: "internal", Message: "The workbench could not be recorded."}
	f.mu.Unlock()
	startProjectRecipe(t, "workbench")
	f.wait(t)
	f.mu.Lock()
	f.result["workbench"] = nil
	f.mu.Unlock()
	return f.record(t)
}

// fakeResolve resolves the pending workbench as ResolvePendingParts does:
// the read-only pass counts it with its UID (provisional, adoptable); the
// adopt pass confirms it when adopts, and otherwise (its adoption failed,
// and the read that follows failed too) keeps a UID the spec holds already
// (as one the run recorded) and leaves the part unresolved when there is
// none.
func fakeResolve(t *testing.T, adopts *atomic.Bool) {
	t.Helper()
	orig := resolveProjectRecipePending
	t.Cleanup(func() { resolveProjectRecipePending = orig })
	resolveProjectRecipePending = func(_ *cluster.Client, _ *types.RecipeRun, spec *types.ProjectRecipe, adopt bool) (map[string]string, []string) {
		has := slices.ContainsFunc(spec.Parts, func(p types.RecipeCreatedPart) bool { return p.Part == "workbench" })
		set := func() {
			spec.Parts = append(slices.DeleteFunc(spec.Parts, func(p types.RecipeCreatedPart) bool { return p.Part == "workbench" }),
				types.RecipeCreatedPart{Part: "workbench", UID: "00000000-0000-0000-0000-0000000000aa"})
		}
		switch {
		case !adopt:
			set()
			return nil, []string{"workbench"}
		case adopts.Load():
			set()
			return nil, nil
		case has:
			return nil, nil
		}
		return map[string]string{"workbench": "whether the run made it cannot be checked now (HTTP 503); try again"}, nil
	}
}

// A part the read-only pass found (provisional) is cleaned up only once
// adopt confirmed it: when adoption fails and the read after it fails too,
// Clean up refuses and the setup run's record (its evidence) stays.
func TestProjectRecipeCleanupNeedsConfirmedAdoption(t *testing.T) {
	f := newProjectRecipeFake(t)
	setup := pendingWorkbenchRun(t, f)
	var adopts atomic.Bool
	fakeResolve(t, &adopts)
	ran := len(f.ranSteps())
	w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", `{"project":"team-a","runId":"`+setup.ID+`"}`)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "Cannot take on now some parts") {
		t.Fatalf("clean up: %d %s", w.Code, w.Body.String())
	}
	if run := f.record(t); run.ID != setup.ID || run.ProjectRecipe.Cleanup || len(f.ranSteps()) != ran {
		t.Fatalf("the setup run's record was replaced (%s cleanup %v) or a step ran (%v)", run.ID, run.ProjectRecipe.Cleanup, f.ranSteps())
	}
}

// A write that fails after adopt took parts on (the lock entry's Begun,
// the run's record) refuses without saying nothing was changed: what was
// taken on may be recorded as this tool's.
func TestProjectRecipeCleanupRefusalAfterAdoptionSaysWhatChanged(t *testing.T) {
	for _, failing := range []string{"lock entry", "run record"} {
		t.Run(failing, func(t *testing.T) {
			f := newProjectRecipeFake(t)
			setup := pendingWorkbenchRun(t, f)
			var adopts atomic.Bool
			adopts.Store(true)
			fakeResolve(t, &adopts)
			if failing == "lock entry" {
				orig := beginProjectRecipeAction
				t.Cleanup(func() { beginProjectRecipeAction = orig })
				beginProjectRecipeAction = func(string, string) error { return errors.New("etcdserver: request timed out") }
			} else {
				orig := saveProjectRecipeRun
				t.Cleanup(func() { saveProjectRecipeRun = orig })
				saveProjectRecipeRun = func(c *cluster.Client, run *types.RecipeRun, replace bool) error {
					if replace {
						return &cluster.K8sError{Status: 500}
					}
					return orig(c, run, replace)
				}
			}
			w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", `{"project":"team-a","runId":"`+setup.ID+`"}`)
			if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "Nothing was changed") || !strings.Contains(w.Body.String(), "may have taken on parts the last run made as its own; nothing was removed") {
				t.Fatalf("clean up: %d %s", w.Code, w.Body.String())
			}
		})
	}
}
