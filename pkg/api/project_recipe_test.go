package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// projectRecipeFake is the cluster of the project recipe tests: the run
// records in memory (as JSON, as the ConfigMap holds them), and the real
// steps of a run (their IDs, actions and order) whose Check finds nothing
// set up and whose Run records who ran it, may wait for the test, and
// records its part as created.
type projectRecipeFake struct {
	mu      sync.Mutex
	records map[string]string
	saved   []string
	ran     []string
	tokens  map[string]string
	block   map[string]chan struct{}
	started map[string]chan struct{}
	onRun   map[string]func()
	revoked atomic.Bool
}

// newProjectRecipeFake: users alice and bob are editors of team-a and
// team-b; "user:admin" is a cluster-admin. A revoke (f.revoked) leaves
// every user with read access only.
func newProjectRecipeFake(t *testing.T) *projectRecipeFake {
	t.Helper()
	newProjectGateEnv(t, roleEditor)
	f := &projectRecipeFake{records: map[string]string{}, tokens: map[string]string{}, block: map[string]chan struct{}{}, started: map[string]chan struct{}{}, onRun: map[string]func(){}}
	mutationLimiter.window = 0
	mutationPermission = func(_ context.Context, token string) (bool, error) { return token == "user:admin", nil }
	isUserProject = func(_ *cluster.Client, project string) (bool, error) {
		return project == "team-a" || project == "team-b", nil
	}
	reviewProjectActions = func(_ *cluster.Client, ids []string, project, _ string) (map[string]cluster.ActionReview, error) {
		out := map[string]cluster.ActionReview{}
		for _, id := range ids {
			rv := cluster.ActionReview{}
			a, _ := cluster.ProjectActionByID(id)
			for _, r := range a.Requests {
				if f.revoked.Load() && r.Verb != "get" && r.Verb != "list" {
					req := cluster.AccessRequest{Verb: r.Verb, Group: r.Group, Resource: r.Resource, Namespace: project, Name: r.Name}
					rv.Missing = append(rv.Missing, cluster.MissingPermission{Request: req, Text: cluster.MissingTextFor(req, r.Source, project), Source: r.Source})
				}
			}
			out[id] = rv
		}
		return out, nil
	}
	origSteps, origSave, origRead, origRunners := projectRecipeSteps, saveProjectRecipeRun, readProjectRecipeRun, projectRunners
	projectRunners = &projectRunnerTable{}
	t.Cleanup(func() {
		projectRecipeSteps, saveProjectRecipeRun, readProjectRecipeRun, projectRunners = origSteps, origSave, origRead, origRunners
	})
	saveProjectRecipeRun = func(_ *cluster.Client, run *types.RecipeRun, _ bool) error {
		data, err := json.Marshal(run)
		if err != nil {
			return err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.saved = append(f.saved, string(data))
		f.records[run.ProjectRecipe.ProjectUID] = string(data)
		return nil
	}
	readProjectRecipeRun = func(_ *cluster.Client, uid string) (*types.RecipeRun, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		raw := f.records[uid]
		if raw == "" {
			return nil, nil
		}
		var run types.RecipeRun
		return &run, json.Unmarshal([]byte(raw), &run)
	}
	projectRecipeSteps = func(spec types.ProjectRecipe) []cluster.RecipeStep {
		steps := cluster.ProjectRecipeSteps(spec)
		for i := range steps {
			id := steps[i].ID
			steps[i].Check = func(*cluster.Client, *cluster.RecipeState) (cluster.RecipeCheck, error) {
				return cluster.RecipeCheck{}, nil
			}
			steps[i].Run = func(c *cluster.Client, st *cluster.RecipeState, _ func(cluster.UpdateStepEvent)) (*types.OperationResponse, error) {
				f.mu.Lock()
				f.ran = append(f.ran, id)
				f.tokens[id] = c.BearerToken()
				hook, blk, started := f.onRun[id], f.block[id], f.started[id]
				delete(f.started, id)
				f.mu.Unlock()
				if hook != nil {
					hook()
				}
				if started != nil {
					close(started)
				}
				if blk != nil {
					<-blk
				}
				if !spec.Cleanup {
					st.AddCreated(types.RecipeCreatedPart{Part: id})
				}
				return &types.OperationResponse{Success: true, Message: id + " done"}, nil
			}
		}
		return steps
	}
	return f
}

// hold makes step id's Run wait for the returned release; started is
// closed once it runs.
func (f *projectRecipeFake) hold(id string) (started, release chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	started, release = make(chan struct{}), make(chan struct{})
	f.started[id], f.block[id] = started, release
	return started, release
}

func (f *projectRecipeFake) ranSteps() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ran)
}

func (f *projectRecipeFake) record(t *testing.T) *types.RecipeRun {
	t.Helper()
	const uid = "uid-team-a"
	run, err := readProjectRecipeRun(nil, uid)
	if err != nil || run == nil {
		t.Fatalf("no record of %s (%v)", uid, err)
	}
	return run
}

// projectRecipeCall sends a project recipe request as the user of token.
func projectRecipeCall(t *testing.T, h http.HandlerFunc, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h(w, postJSON(t, path, token, body))
	return w
}

// waitProjectRun waits until the run in team-a ended (its lock
// released).
func waitProjectRun(t *testing.T) {
	t.Helper()
	rr := projectRunners.lookup("uid-team-a")
	if rr == nil {
		t.Fatal("no run in team-a")
	}
	rr.mu.Lock()
	done := rr.done
	rr.mu.Unlock()
	<-done
}

// startProjectRecipe starts alice's run of steps in team-a.
func startProjectRecipe(t *testing.T, steps ...string) {
	t.Helper()
	const token, project = "user:alice", "team-a"
	body, _ := json.Marshal(types.ProjectRecipeRequest{Project: project, Steps: steps})
	if w := projectRecipeCall(t, HandleProjectRecipeRun, "/api/recipes/project/run", token, string(body)); w.Code != http.StatusAccepted {
		t.Fatalf("run in %s: %d %s", project, w.Code, w.Body.String())
	}
}

// A project recipe never runs a cluster step, whatever the client sends:
// the request is refused before the gate's checks, the lock and any step,
// and names what the step is.
func TestProjectRecipeRefusesClusterSteps(t *testing.T) {
	f := newProjectRecipeFake(t)
	for _, step := range []string{"rhoai", "dsc", "project", "prerequisites", "kueue", "kueue-prereq", "maas", "maas-publish", "s3", "pipeline-server", "mlflow", "model-registry", "models-prereq", "dashboard-dev", "inference-gateway"} {
		for _, token := range []string{"user:alice", "user:admin"} {
			w := projectRecipeCall(t, HandleProjectRecipeRun, "/api/recipes/project/run", token, `{"project":"team-a","steps":["workbench","`+step+`"]}`)
			body := decodeError(t, w)
			if w.Code != http.StatusBadRequest || body["errorCode"] != "validation" {
				t.Fatalf("%s by %s: %d %s", step, token, w.Code, w.Body.String())
			}
			problems, _ := json.Marshal(body["problems"])
			if !strings.Contains(string(problems), step) {
				t.Errorf("%s: the refusal does not name the step: %s", step, problems)
			}
			if step != "inference-gateway" && !strings.Contains(string(problems), "cluster step") {
				t.Errorf("%s: the refusal does not say it is a cluster step: %s", step, problems)
			}
		}
	}
	if ran := f.ranSteps(); len(ran) != 0 || len(f.saved) != 0 || locks.projectOp("uid-team-a") != "" {
		t.Fatalf("a refused recipe ran %v, saved %d records or holds a lock", ran, len(f.saved))
	}
}

// A run whose steps include one the user may not run is refused before it
// starts, naming each such step: never run with the step left out.
func TestProjectRecipeRefusedStepRefusesTheRun(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.revoked.Store(true)
	w := projectRecipeCall(t, HandleProjectRecipeRun, "/api/recipes/project/run", "user:alice", `{"project":"team-a","steps":["workbench","playground"]}`)
	if w.Code != http.StatusForbidden || decodeError(t, w)["errorCode"] != missingPermissionsCode {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Workbench") || !strings.Contains(w.Body.String(), "Playground") {
		t.Errorf("every refused step is named: %s", w.Body.String())
	}
	if len(f.ranSteps()) != 0 || len(f.saved) != 0 || locks.projectOp("uid-team-a") != "" {
		t.Fatal("a refused run ran a step, was recorded or kept the lock")
	}
	// A cluster-admin's MLflow samples take the cluster lock on their own
	// (they can change the cluster's MLflow server): refused in a project
	// recipe, which holds only the project's lock.
	w = projectRecipeCall(t, HandleProjectRecipeRun, "/api/recipes/project/run", "user:admin", `{"project":"team-a","steps":["workbench","mlflow-samples"]}`)
	if w.Code != http.StatusForbidden || decodeError(t, w)["errorCode"] != notForClusterAdminsCode || !strings.Contains(w.Body.String(), "MLflow samples") {
		t.Fatalf("admin's MLflow samples: %d %s", w.Code, w.Body.String())
	}
	// A cluster-admin does not set up project S3 storage: refused too.
	w = projectRecipeCall(t, HandleProjectRecipeRun, "/api/recipes/project/run", "user:admin", `{"project":"team-a","steps":["project-s3","workbench"]}`)
	if w.Code != http.StatusForbidden || decodeError(t, w)["errorCode"] != notForClusterAdminsCode {
		t.Fatalf("admin's project S3: %d %s", w.Code, w.Body.String())
	}
}

// Each step passes the project action's gate again with the user's token:
// a role revoked while a step runs refuses the next one, and the run stops
// cleanly before it (pending, Resume runs it), with the lock released.
func TestStepGateRerunsPreflight(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.onRun["workbench"] = func() { f.revoked.Store(true) }
	startProjectRecipe(t, "workbench", "model", "playground")
	waitProjectRun(t)
	if ran := f.ranSteps(); !slices.Equal(ran, []string{"workbench"}) {
		t.Fatalf("ran %v; only the step before the revoke may run", ran)
	}
	run := f.record(t)
	if run.State != types.RecipeRunStopped || run.ErrorCode != missingPermissionsCode {
		t.Fatalf("run ended %s (%s): %s", run.State, run.ErrorCode, run.StopReason)
	}
	if !strings.Contains(run.StopReason, "Stopped before Model") {
		t.Errorf("stop reason: %s", run.StopReason)
	}
	want := []string{types.RecipeStepSuccess, types.RecipeStepPending, types.RecipeStepPending}
	for i, s := range run.Steps {
		if s.Status != want[i] {
			t.Errorf("step %s is %s, want %s", s.ID, s.Status, want[i])
		}
	}
	if locks.projectOp("uid-team-a") != "" {
		t.Fatal("the project's lock is still held")
	}
	// The record never holds a token.
	for _, raw := range f.saved {
		if strings.Contains(raw, "user:alice") {
			t.Fatalf("a record holds the token: %s", raw)
		}
	}
}

// Stop and Resume are for the starter and cluster-admins. Another user of
// the project gets the same answer as for no run; a cluster-admin's Resume
// runs with the cluster-admin's own token.
func TestProjectRecipeStopResumeByStarterAdminOther(t *testing.T) {
	f := newProjectRecipeFake(t)
	started, release := f.hold("workbench")
	startProjectRecipe(t, "workbench", "playground")
	<-started
	stop := `{"project":"team-a"}`
	if w := projectRecipeCall(t, HandleProjectRecipeStop, "/api/recipes/project/stop", "user:bob", stop); w.Code != http.StatusConflict || decodeError(t, w)["errorCode"] != "not_running" {
		t.Fatalf("bob's stop: %d %s", w.Code, w.Body.String())
	}
	// bob sees the run without alice's name, and may not control it.
	st := projectRecipeStatus(nil, "team-a", "uid-team-a", "bob", false)
	if !st.Running || st.CanControl || st.Run.User != "" {
		t.Fatalf("bob's view: running %v, control %v, user %q", st.Running, st.CanControl, st.Run.User)
	}
	if w := projectRecipeCall(t, HandleProjectRecipeStop, "/api/recipes/project/stop", "user:alice", stop); w.Code != http.StatusOK {
		t.Fatalf("alice's stop: %d %s", w.Code, w.Body.String())
	}
	close(release)
	waitProjectRun(t)
	run := f.record(t)
	if run.State != types.RecipeRunStopped || run.Steps[1].Status != types.RecipeStepPending {
		t.Fatalf("after stop: %s, %v", run.State, run.Steps)
	}
	resume := `{"project":"team-a","runId":"` + run.ID + `"}`
	if w := projectRecipeCall(t, HandleProjectRecipeResume, "/api/recipes/project/resume", "user:bob", resume); w.Code != http.StatusForbidden || decodeError(t, w)["errorCode"] != cluster.ErrorCodeForbiddenForUser {
		t.Fatalf("bob's resume: %d %s", w.Code, w.Body.String())
	}
	if w := projectRecipeCall(t, HandleProjectRecipeResume, "/api/recipes/project/resume", "user:admin", resume); w.Code != http.StatusAccepted {
		t.Fatalf("admin's resume: %d %s", w.Code, w.Body.String())
	}
	waitProjectRun(t)
	run = f.record(t)
	if run.State != types.RecipeRunSucceeded || run.ResumedAt == "" {
		t.Fatalf("resumed run: %s %s", run.State, run.StopReason)
	}
	f.mu.Lock()
	token := f.tokens["playground"]
	f.mu.Unlock()
	if token != "user:admin" {
		t.Fatalf("the admin's resume ran with %q, not the admin's token", token)
	}
	for _, raw := range f.saved {
		if strings.Contains(raw, "user:admin") || strings.Contains(raw, "user:alice") {
			t.Fatalf("a record holds a token: %s", raw)
		}
	}
}

// The locks: a project recipe is refused while a cluster operation runs,
// while another action runs in the project, and while its user runs
// another project action anywhere.
func TestProjectRecipeLockConflicts(t *testing.T) {
	f := newProjectRecipeFake(t)
	if !acquireClusterMutationLock() {
		t.Fatal("lock unexpectedly held")
	}
	w := projectRecipeCall(t, HandleProjectRecipeRun, "/api/recipes/project/run", "user:alice", `{"project":"team-a","steps":["workbench"]}`)
	releaseClusterMutationLock()
	if w.Code != http.StatusConflict || decodeError(t, w)["errorCode"] != "cluster_busy" {
		t.Fatalf("under the cluster lock: %d %s", w.Code, w.Body.String())
	}
	started, release := f.hold("workbench")
	startProjectRecipe(t, "workbench")
	<-started
	for _, c := range []struct{ token, project string }{{"user:bob", "team-a"}, {"user:alice", "team-b"}} {
		w := projectRecipeCall(t, HandleProjectRecipeRun, "/api/recipes/project/run", c.token, `{"project":"`+c.project+`","steps":["playground"]}`)
		if w.Code != http.StatusConflict || decodeError(t, w)["errorCode"] != "cluster_busy" {
			t.Errorf("%s in %s while alice's run runs: %d %s", c.token, c.project, w.Code, w.Body.String())
		}
	}
	// A cluster operation is refused while the project's run holds its lock.
	if acquireClusterMutationLock() {
		releaseClusterMutationLock()
		t.Error("the cluster lock was taken while a project recipe runs")
	}
	close(release)
	waitProjectRun(t)
	if ran := f.ranSteps(); !slices.Equal(ran, []string{"workbench"}) {
		t.Fatalf("ran %v", ran)
	}
}

// Clean up removes only what the run recorded as created, each with its
// part's removal action, in the reverse order; Clean up by another user of
// the project is refused.
func TestProjectRecipeCleanup(t *testing.T) {
	f := newProjectRecipeFake(t)
	startProjectRecipe(t, "workbench", "playground")
	waitProjectRun(t)
	setup := f.record(t)
	st := projectRecipeStatus(nil, "team-a", "uid-team-a", "alice", false)
	if !slices.Equal(st.Cleanup, []string{"workbench", "playground"}) || !st.CanControl {
		t.Fatalf("cleanup offered %v (control %v)", st.Cleanup, st.CanControl)
	}
	body := `{"project":"team-a","runId":"` + setup.ID + `"}`
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:bob", body); w.Code != http.StatusForbidden {
		t.Fatalf("bob's clean up: %d %s", w.Code, w.Body.String())
	}
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", body); w.Code != http.StatusAccepted {
		t.Fatalf("alice's clean up: %d %s", w.Code, w.Body.String())
	}
	waitProjectRun(t)
	run := f.record(t)
	if run.State != types.RecipeRunSucceeded || run.ProjectRecipe == nil || !run.ProjectRecipe.Cleanup || run.ProjectRecipe.CleanupOf != setup.ID {
		t.Fatalf("clean up run: %s %+v", run.State, run.ProjectRecipe)
	}
	var ids []string
	for _, s := range run.Steps {
		ids = append(ids, s.ID)
	}
	if !slices.Equal(ids, []string{"playground", "workbench"}) || !strings.HasPrefix(run.Steps[0].Title, "Remove") {
		t.Fatalf("clean up steps %v (%s)", ids, run.Steps[0].Title)
	}
	if ran := f.ranSteps(); !slices.Equal(ran, []string{"workbench", "playground", "playground", "workbench"}) {
		t.Fatalf("ran %v", ran)
	}
	if st := projectRecipeStatus(nil, "team-a", "uid-team-a", "alice", false); len(st.Cleanup) != 0 {
		t.Fatalf("a clean up that succeeded offers %v", st.Cleanup)
	}
	w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", `{"project":"team-a","runId":"`+run.ID+`"}`)
	if w.Code != http.StatusConflict || decodeError(t, w)["errorCode"] != "nothing_to_clean" {
		t.Fatalf("second clean up: %d %s", w.Code, w.Body.String())
	}
}

// A cancel of the run's operation (POST /api/operation/cancel) by its
// starter stops the run before its next step.
func TestProjectRecipeCancel(t *testing.T) {
	f := newProjectRecipeFake(t)
	started, release := f.hold("workbench")
	startProjectRecipe(t, "workbench", "playground")
	<-started
	opID := locks.projectOp("uid-team-a")
	if _, made := inflight.requestCancel(opID, "bob", false); made {
		t.Fatal("bob cancelled alice's run")
	}
	if _, made := inflight.requestCancel(opID, "alice", false); !made {
		t.Fatal("alice could not cancel her run")
	}
	close(release)
	waitProjectRun(t)
	run := f.record(t)
	if run.State != types.RecipeRunStopped || run.ErrorCode != "cancelled" || run.Steps[1].Status != types.RecipeStepPending {
		t.Fatalf("cancelled run: %s %s %v", run.State, run.ErrorCode, run.Steps)
	}
	if ran := f.ranSteps(); !slices.Equal(ran, []string{"workbench"}) {
		t.Fatalf("ran %v", ran)
	}
}
