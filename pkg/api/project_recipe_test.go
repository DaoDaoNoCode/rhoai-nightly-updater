package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// projectRecipeFake is the cluster of the project recipe tests: the run
// records in memory (as JSON, as the ConfigMap holds them), and the real
// steps of a run (their IDs, actions and order) whose Check finds nothing
// set up (or what done says) and whose Run records who ran it with which
// client, may wait for the test, and records its part (with a UID) as
// created. Every step's client must be project-scoped.
type projectRecipeFake struct {
	t       *testing.T
	mu      sync.Mutex
	records map[string]string
	saved   []string
	ran     []string
	tokens  map[string]string
	// projectUser: the step's client was a project user's.
	projectUser map[string]bool
	clients     map[string]*cluster.Client
	block       map[string]chan struct{}
	started     map[string]chan struct{}
	onRun       map[string]func()
	done        map[string]bool
	checkErr    map[string]error
	result      map[string]*types.OperationResponse
	// holdSave, when set, makes the first transition write (not a
	// replace) close saving and wait for holdSave.
	holdSave, saving chan struct{}
	ended            chan string
	revoked          atomic.Bool
	// playground are the models the playground can use (its status).
	playground []types.PlaygroundModel
	// pending: the step's Run leaves its part's create pending (no created
	// part; the create-id the runner planned stays the evidence).
	pending map[string]bool
	// leaves: what a Clean up step that removes leaves unchanged, by step.
	leaves map[string]string
	// needsPart: a Clean up step's Check finds its part only when the
	// Clean up carries a UID for it (as removalCheck does).
	needsPart bool
	// cleanupCheck: what a Clean up step's Check answers, by step, in place
	// of the fake's own answer.
	cleanupCheck map[string]cluster.RecipeCheck
}

// newProjectRecipeFake: users alice and bob are editors of team-a and
// team-b; "user:admin" is a cluster-admin. A revoke (f.revoked) leaves
// every user with read access only.
func newProjectRecipeFake(t *testing.T) *projectRecipeFake {
	t.Helper()
	newProjectGateEnv(t, roleEditor)
	f := &projectRecipeFake{t: t, records: map[string]string{}, tokens: map[string]string{}, projectUser: map[string]bool{}, clients: map[string]*cluster.Client{},
		block: map[string]chan struct{}{}, started: map[string]chan struct{}{}, onRun: map[string]func(){}, done: map[string]bool{},
		checkErr: map[string]error{}, result: map[string]*types.OperationResponse{}, ended: make(chan string, 16), pending: map[string]bool{}, leaves: map[string]string{}}
	mutationLimiter.window = 0
	mutationPermission = func(_ context.Context, token string) (bool, error) { return token == "user:admin", nil }
	isUserProject = func(_ *cluster.Client, project string) (bool, error) {
		return project == "team-a" || project == "team-b", nil
	}
	reviewProjectActions = func(_ *cluster.Client, ids []string, project, _ string, _ []string) (map[string]cluster.ActionReview, error) {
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
	origSteps, origSave, origRead, origRunners, origEnded := projectRecipeSteps, saveProjectRecipeRun, readProjectRecipeRun, projectRunners, projectRecipeEnded
	origPlayground, origResolve := projectPlaygroundModels, resolveProjectRecipePending
	t.Cleanup(func() { projectPlaygroundModels, resolveProjectRecipePending = origPlayground, origResolve })
	// No part is left pending unless a test says so.
	resolveProjectRecipePending = func(*cluster.Client, *types.RecipeRun, *types.ProjectRecipe, bool) (map[string]string, []string) {
		return nil, nil
	}
	f.playground = []types.PlaygroundModel{{Name: "gw-model", Source: "namespace", Ready: true, Chat: true}}
	projectPlaygroundModels = func(_, u *cluster.Client, _ string) ([]types.PlaygroundModel, error) {
		if u.BearerToken() == "" {
			t.Error("the playground's models were not read with the user's client")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Clone(f.playground), nil
	}
	projectRunners = &projectRunnerTable{}
	projectRecipeEnded = func(uid string) { f.ended <- uid }
	t.Cleanup(func() {
		projectRecipeSteps, saveProjectRecipeRun, readProjectRecipeRun, projectRunners, projectRecipeEnded = origSteps, origSave, origRead, origRunners, origEnded
	})
	saveProjectRecipeRun = func(_ *cluster.Client, run *types.RecipeRun, replace bool) error {
		data, err := json.Marshal(run)
		if err != nil {
			return err
		}
		f.mu.Lock()
		hold, saving := f.holdSave, f.saving
		if !replace && hold != nil {
			f.holdSave = nil
		}
		f.mu.Unlock()
		if !replace && hold != nil {
			close(saving)
			<-hold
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
				f.mu.Lock()
				defer f.mu.Unlock()
				if chk, ok := f.cleanupCheck[id]; ok && spec.Cleanup {
					return chk, nil
				}
				if f.needsPart && spec.Cleanup && !slices.ContainsFunc(spec.Parts, func(p types.RecipeCreatedPart) bool { return p.Part == id && p.UID != "" }) {
					return cluster.RecipeCheck{Done: true, Reason: "it is not the one the run created."}, nil
				}
				if spec.Cleanup && !f.done[id] {
					// A removal's Check says nothing while it removes the part
					// (only what it leaves unchanged, for MLflow samples).
					return cluster.RecipeCheck{Reason: f.leaves[id]}, f.checkErr[id]
				}
				return cluster.RecipeCheck{Done: f.done[id], Reason: id + " is there"}, f.checkErr[id]
			}
			steps[i].Run = func(c *cluster.Client, st *cluster.RecipeState, _ func(cluster.UpdateStepEvent)) (*types.OperationResponse, error) {
				if !c.ProjectScoped() {
					f.t.Errorf("step %s ran with a client that may write outside the project", id)
				}
				f.mu.Lock()
				f.ran = append(f.ran, id)
				f.tokens[id], f.projectUser[id], f.clients[id] = c.BearerToken(), c.ProjectUser(), c
				hook, blk, started, res, pending := f.onRun[id], f.block[id], f.started[id], f.result[id], f.pending[id]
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
				switch {
				case pending:
				case !spec.Cleanup:
					st.AddCreated(types.RecipeCreatedPart{Part: id, UID: fmt.Sprintf("00000000-0000-0000-0000-%012d", len(id))})
				}
				if res != nil {
					return res, nil
				}
				return &types.OperationResponse{Success: true, Message: id + " done"}, nil
			}
		}
		return steps
	}
	return f
}

// hold makes the workbench step's Run wait for the returned release;
// started is closed once it runs.
func (f *projectRecipeFake) hold() (started, release chan struct{}) {
	const id = "workbench"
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

// wait waits until the run in team-a ended and its runner retired.
func (f *projectRecipeFake) wait(t *testing.T) {
	t.Helper()
	if uid := <-f.ended; uid != "uid-team-a" {
		t.Fatalf("a run ended in %s", uid)
	}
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

// statusAs is GET /api/recipes/project/run?project=team-a as token.
func statusAs(t *testing.T, token string) (int, types.ProjectRecipeStatus, string) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/recipes/project/run?project=team-a", nil)
	r.Header.Set("X-Forwarded-Access-Token", token)
	w := httptest.NewRecorder()
	HandleProjectRecipeStatus(w, r)
	var st types.ProjectRecipeStatus
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, st, w.Body.String()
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
	f.wait(t)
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
	started, release := f.hold()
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
	f.wait(t)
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
	f.wait(t)
	run = f.record(t)
	if run.State != types.RecipeRunSucceeded || run.ResumedAt == "" {
		t.Fatalf("resumed run: %s %s", run.State, run.StopReason)
	}
	// The run's outcome is what it did, not a claim about the project now.
	if want := "Every part you chose was set up in team-a."; run.StopReason != want {
		t.Errorf("stop reason %q, want %q", run.StopReason, want)
	}
	// The starter keeps the run; the admin's Resume is recorded apart,
	// and never shown to another member.
	if run.User != "alice" || run.RunBy != "admin" {
		t.Fatalf("owner %q, run by %q", run.User, run.RunBy)
	}
	if code, st, raw := statusAs(t, "user:bob"); code != http.StatusOK || st.CanControl || strings.Contains(raw, "admin") || strings.Contains(raw, "alice") ||
		strings.Contains(raw, run.ResumedAt) || strings.Contains(raw, run.StartedAt) || strings.Contains(raw, "resumedAt") {
		t.Fatalf("bob's view: %d %s", code, raw)
	}
	if code, st, _ := statusAs(t, "user:alice"); code != http.StatusOK || !st.CanControl || st.Run.RunBy != "admin" {
		t.Fatalf("alice's view: %d %+v", code, st.Run)
	}
	// A run that succeeded is not resumed.
	w := projectRecipeCall(t, HandleProjectRecipeResume, "/api/recipes/project/resume", "user:alice", resume)
	if w.Code != http.StatusConflict || decodeError(t, w)["errorCode"] != "already_done" {
		t.Fatalf("resume of a run that succeeded: %d %s", w.Code, w.Body.String())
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
	started, release := f.hold()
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
	f.wait(t)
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
	f.wait(t)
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
	f.wait(t)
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

// MLflow not deployed (rc.2): the Clean up's sample data step is skipped
// with its own note, never "Nothing to remove", which the activity log says
// too, and Clean up goes on to remove the other parts; it ends cleaned up.
func TestProjectRecipeCleanupSkipsSamplesWithoutMLflow(t *testing.T) {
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
	startProjectRecipe(t, "workbench", "mlflow-samples")
	f.wait(t)
	setup := f.record(t)
	const note = "MLflow is not deployed on this cluster, so this run's sample data cannot be reached and was not checked. Data MLflow kept on its own volume was deleted with it. Nothing was removed here."
	f.mu.Lock()
	f.cleanupCheck = map[string]cluster.RecipeCheck{"mlflow-samples": {Done: true, Reason: "cannot be reached while MLflow is not deployed; skipped", Note: note}}
	f.mu.Unlock()
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", `{"project":"team-a","runId":"`+setup.ID+`"}`); w.Code != http.StatusAccepted {
		t.Fatalf("clean up: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	run := f.record(t)
	if run.State != types.RecipeRunSucceeded || len(run.Steps) != 2 || run.Steps[0].ID != "mlflow-samples" {
		t.Fatalf("clean up run: %s %+v", run.State, run.Steps)
	}
	if s := run.Steps[0]; s.Status != types.RecipeStepSkipped || s.Message != note {
		t.Errorf("sample data step: %+v", s)
	}
	// The outcome says what this clean-up removed and what it skipped,
	// never "Removed what this recipe set up" over a skipped part.
	if want := "Removed Workbench in team-a; skipped MLflow sample data, which this clean-up did not remove (its step says why)."; run.StopReason != want {
		t.Errorf("stop reason %q, want %q", run.StopReason, want)
	}
	if ran := f.ranSteps(); !slices.Equal(ran, []string{"workbench", "mlflow-samples", "workbench"}) {
		t.Errorf("ran %v", ran)
	}
	if st := projectRecipeStatus(nil, "team-a", "uid-team-a", "alice", false); len(st.Cleanup) != 0 {
		t.Errorf("a clean up that ended offers %v", st.Cleanup)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.ContainsFunc(details, func(d string) bool { return strings.Contains(d, note) }) {
		t.Errorf("activity %q has no line for the skipped sample data", details)
	}
}

// cleanupPreviewOf answers alice's Clean up preview of run in team-a.
func cleanupPreviewOf(t *testing.T, runID string) types.ProjectRecipeCleanupPreview {
	t.Helper()
	w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", `{"project":"team-a","runId":"`+runID+`","preview":true}`)
	var p types.ProjectRecipeCleanupPreview
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p) != nil {
		t.Fatalf("preview: %d %s", w.Code, w.Body.String())
	}
	return p
}

// A Clean up confirmed with what its preview removes (confirmRemove, rc.2
// review): MLflow comes back between the preview, where every part was
// skipped, and the Clean up, so the sample data step would now remove the
// run's samples the user was told stay. The Clean up is refused with 409
// before anything is written or removed; the same for a mixed Clean up
// whose skipped part became removable.
func TestProjectRecipeCleanupRefusesARemovalNotReviewed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		steps   []string
		confirm string
	}{
		{"skips only", []string{"mlflow-samples"}, `[]`},
		{"mixed", []string{"workbench", "mlflow-samples"}, `["workbench"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProjectRecipeFake(t)
			startProjectRecipe(t, tc.steps...)
			f.wait(t)
			setup := f.record(t)
			f.mu.Lock()
			f.cleanupCheck = map[string]cluster.RecipeCheck{"mlflow-samples": {Done: true, Reason: "cannot be reached while MLflow is not deployed; skipped", Note: "skipped"}}
			f.mu.Unlock()
			if p := cleanupPreviewOf(t, setup.ID); slices.Contains(p.Remove, "mlflow-samples") || p.Unchanged["mlflow-samples"] == "" {
				t.Fatalf("preview %+v", p)
			}
			// MLflow is back: the sample data step would remove the samples.
			f.mu.Lock()
			f.cleanupCheck = nil
			saves, ran := len(f.saved), len(f.ran)
			f.mu.Unlock()
			body := `{"project":"team-a","runId":"` + setup.ID + `","confirmRemove":` + tc.confirm + `}`
			w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", body)
			if w.Code != http.StatusConflict || decodeError(t, w)["error"] != "What Clean up would remove in team-a changed since you reviewed it. Open Clean up again to review it. Nothing was changed." {
				t.Fatalf("clean up: %d %s", w.Code, w.Body.String())
			}
			f.mu.Lock()
			wrote, removed := len(f.saved)-saves, len(f.ran)-ran
			f.mu.Unlock()
			if wrote != 0 || removed != 0 || locks.projectOp("uid-team-a") != "" {
				t.Fatalf("a refused Clean up wrote %d records and ran %d steps", wrote, removed)
			}
			// Reviewed again, with the sample data to remove: it runs.
			p := cleanupPreviewOf(t, setup.ID)
			confirm, _ := json.Marshal(p.Remove)
			body = `{"project":"team-a","runId":"` + setup.ID + `","confirmRemove":` + string(confirm) + `}`
			if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", body); w.Code != http.StatusAccepted {
				t.Fatalf("clean up reviewed again: %d %s", w.Code, w.Body.String())
			}
			f.wait(t)
			if run := f.record(t); run.State != types.RecipeRunSucceeded {
				t.Fatalf("clean up: %s %+v", run.State, run.Steps)
			}
		})
	}
}

// A part outside the confirmed removals that becomes removable while the
// Clean up runs (after the start's check): its step stops before it
// removes anything, and the Clean up ends failed, offered again.
func TestProjectRecipeCleanupStepStopsAtARemovalNotReviewed(t *testing.T) {
	f := newProjectRecipeFake(t)
	startProjectRecipe(t, "project-s3", "project-pipeline-server")
	f.wait(t)
	setup := f.record(t)
	f.mu.Lock()
	f.done["project-s3"] = true // gone: the preview leaves it unchanged
	f.onRun["project-pipeline-server"] = func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.done["project-s3"] = false
	}
	f.mu.Unlock()
	if p := cleanupPreviewOf(t, setup.ID); !slices.Equal(p.Remove, []string{"project-pipeline-server"}) {
		t.Fatalf("preview %+v", p)
	}
	f.mu.Lock()
	ran := len(f.ran)
	f.mu.Unlock()
	body := `{"project":"team-a","runId":"` + setup.ID + `","confirmRemove":["project-pipeline-server"]}`
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", body); w.Code != http.StatusAccepted {
		t.Fatalf("clean up: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	run := f.record(t)
	if run.State != types.RecipeRunFailed || len(run.Steps) != 2 || run.Steps[0].Status != types.RecipeStepSuccess {
		t.Fatalf("clean up run: %s %+v", run.State, run.Steps)
	}
	if s := run.Steps[1]; s.ID != "project-s3" || s.Status != types.RecipeStepFailed || s.ErrorCode != "conflict" ||
		s.Message != "This part became removable after you reviewed Clean up, so this run stopped before removing it. Open Clean up again to review it." {
		t.Fatalf("storage step: %+v", s)
	}
	if got := f.ranSteps()[ran:]; !slices.Equal(got, []string{"project-pipeline-server"}) {
		t.Fatalf("ran %v", got)
	}
}

// A Clean up without confirmRemove (an API caller of an earlier version)
// removes what its steps find, as before.
func TestProjectRecipeCleanupWithoutConfirmRemoveRemovesWhatItFinds(t *testing.T) {
	f := newProjectRecipeFake(t)
	startProjectRecipe(t, "mlflow-samples")
	f.wait(t)
	setup := f.record(t)
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", `{"project":"team-a","runId":"`+setup.ID+`"}`); w.Code != http.StatusAccepted {
		t.Fatalf("clean up: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	if run := f.record(t); run.State != types.RecipeRunSucceeded || run.Steps[0].Status != types.RecipeStepSuccess {
		t.Fatalf("clean up run: %s %+v", run.State, run.Steps)
	}
}

// A cancel of the run's operation (POST /api/operation/cancel) by its
// starter stops the run before its next step.
func TestProjectRecipeCancel(t *testing.T) {
	f := newProjectRecipeFake(t)
	started, release := f.hold()
	startProjectRecipe(t, "workbench", "playground")
	<-started
	opID := locks.projectOp("uid-team-a")
	if _, made := inflight.requestCancel(opID, "bob", false); made {
		t.Fatal("bob cancelled alice's run")
	}
	if _, made := inflight.requestCancel(opID, "alice", false); !made {
		t.Fatal("alice could not cancel her run")
	}
	// The status says so at once, while the step still runs.
	if _, st, raw := statusAs(t, "user:alice"); !st.Running || !st.CancelRequested {
		t.Fatalf("status while the cancel waits for the step: %s", raw)
	}
	close(release)
	f.wait(t)
	run := f.record(t)
	if run.State != types.RecipeRunStopped || run.ErrorCode != "cancelled" || run.Steps[1].Status != types.RecipeStepPending {
		t.Fatalf("cancelled run: %s %s %v", run.State, run.ErrorCode, run.Steps)
	}
	if ran := f.ranSteps(); !slices.Equal(ran, []string{"workbench"}) {
		t.Fatalf("ran %v", ran)
	}
}

// A cancel that stops a step at one of its action's safe points (the
// action answers errorCode cancelled) ends the run cancelled, not failed:
// the step says it was cancelled during it and that the recipe's Clean up
// removes what it made, never the part's own Delete; the steps after it
// did not run.
func TestProjectRecipeCancelDuringStep(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.result["workbench"] = &types.OperationResponse{Success: false, ErrorCode: "cancelled",
		Message: "Cancelled by the user who started it before this step. Its storage stays, and Delete storage removes it."}
	started, release := f.hold()
	startProjectRecipe(t, "workbench", "playground")
	<-started
	if _, made := inflight.requestCancel(locks.projectOp("uid-team-a"), "alice", false); !made {
		t.Fatal("alice could not cancel her run")
	}
	close(release)
	f.wait(t)
	run := f.record(t)
	if run.State != types.RecipeRunStopped || run.ErrorCode != "cancelled" {
		t.Fatalf("run cancelled during a step ended %s (%s): %s", run.State, run.ErrorCode, run.StopReason)
	}
	if want := "Cancelled during Workbench, as asked. What the run set up by then stays: Clean up removes it, or Resume continues with Workbench."; run.StopReason != want {
		t.Errorf("stop reason %q, want %q", run.StopReason, want)
	}
	// The action's own note stays; Clean up is named because the step made its part.
	step := run.Steps[0]
	if step.Status != types.RecipeStepFailed || step.ErrorCode != "cancelled" ||
		step.Message != "Cancelled by the user who started it during this step. Its storage stays, and Delete storage removes it. The recipe's Clean up removes what this step set up, as the part's Delete does." {
		t.Errorf("cancelled step: %+v", step)
	}
	if run.Steps[1].Status != types.RecipeStepPending {
		t.Errorf("the step after the cancel: %+v", run.Steps[1])
	}
	if st := projectRecipeStatus(nil, "team-a", "uid-team-a", "alice", false); !slices.Equal(st.Cleanup, []string{"workbench"}) {
		t.Errorf("Clean up offers %v, want the workbench the step made", st.Cleanup)
	}
}

// A workbench setup cancelled after its storage was made and before the
// workbench: the step keeps the action's note (the storage stays for the
// next setup, Delete storage removes it) and does not say the recipe's
// Clean up removes it (Clean up keeps volumes, and the step made no
// workbench).
func TestProjectRecipeCancelKeepsTheActionsNote(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.pending["workbench"] = true // the step records no part as made
	f.result["workbench"] = &types.OperationResponse{Success: false, ErrorCode: "cancelled",
		Message: "Cancelled by the user who started it before this step. No workbench was created; its storage nightly-workbench-storage stays, and the next setup uses it (Delete storage removes it)."}
	started, release := f.hold()
	startProjectRecipe(t, "workbench")
	<-started
	if _, made := inflight.requestCancel(locks.projectOp("uid-team-a"), "alice", false); !made {
		t.Fatal("alice could not cancel her run")
	}
	close(release)
	f.wait(t)
	step := f.record(t).Steps[0]
	want := "Cancelled by the user who started it during this step. No workbench was created; its storage nightly-workbench-storage stays, and the next setup uses it (Delete storage removes it)."
	if step.Message != want || strings.Contains(step.Message, "Clean up") {
		t.Errorf("step message %q, want %q", step.Message, want)
	}
}

// An action that answers errorCode cancelled when no cancel was asked for
// (a wait that ended with no API status, which the model and playground
// actions code "cancelled") failed: the run ends Failed with the action's
// own message.
func TestProjectRecipeCancelledCodeWithoutACancelFails(t *testing.T) {
	f := newProjectRecipeFake(t)
	msg := "Stopped waiting for the model (decode error). Delete removes it."
	f.result["workbench"] = &types.OperationResponse{Success: false, ErrorCode: "cancelled", Message: msg}
	startProjectRecipe(t, "workbench", "playground")
	f.wait(t)
	run := f.record(t)
	if run.State != types.RecipeRunFailed || run.Steps[0].Message != msg || !strings.Contains(run.StopReason, msg) {
		t.Fatalf("run %s (%s), step %q", run.State, run.StopReason, run.Steps[0].Message)
	}
}

// A step its cancel stopped never replaces a reason the loop already has
// to start no other step that is not a Stop or a cancel (the run's time
// limit here): the run ends with that reason, and the cancelled step does
// not count as a failure.
func TestCancelledStepKeepsAnEarlierTimeoutHalt(t *testing.T) {
	steps := []cluster.RecipeStep{{ID: "workbench", Title: "Workbench"}, {ID: "playground", Title: "Playground"}}
	rr := &recipeRunner{run: &types.RecipeRun{Steps: []types.RecipeRunStep{{ID: "workbench", Status: types.RecipeStepRunning}, {ID: "playground", Status: types.RecipeStepPending}}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	x := &recipeExec{runCtx: ctx, project: &projectScope{}, rr: rr, steps: steps}
	l := newRecipeLoop(steps)
	l.started[0], l.running = true, 1
	l.halt = &recipeHalt{kind: haltTimeout}
	x.takeEnd(l, stepResult{i: 0, status: types.RecipeStepFailed, code: "cancelled", msg: "Cancelled by the user who started it during this step.", cancelled: true})
	if l.halt.kind != haltTimeout || l.halt.during != nil || l.failed || !l.cancelled[0] {
		t.Fatalf("halt %+v, failed %v, cancelled %v", l.halt, l.failed, l.cancelled)
	}
	if end := x.ended(l); end.state != types.RecipeRunFailed || end.code != "timeout" {
		t.Fatalf("ended %+v", end)
	}
}

// Another member sees the run's steps, states and error codes only: no
// names, messages, stop reason, pod or operation. A step's failed check
// is recorded with its status or category, never the API server's words
// (a 403 that names a user).
func TestProjectRecipeMemberSeesNoMessages(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.checkErr["playground"] = errors.New(`playground is forbidden: User "carol-secret" cannot get resource "ogxservers"`)
	f.result["workbench"] = &types.OperationResponse{Success: true, Message: `set up for "dave-secret"`}
	startProjectRecipe(t, "workbench", "playground")
	f.wait(t)
	run := f.record(t)
	if run.State != types.RecipeRunFailed || strings.Contains(run.Steps[1].Message, "carol-secret") || !strings.Contains(run.Steps[1].Message, "Cannot check Playground") {
		t.Fatalf("the check's failure is recorded as %q (%s)", run.Steps[1].Message, run.State)
	}
	code, st, raw := statusAs(t, "user:bob")
	if code != http.StatusOK || st.Run == nil || len(st.Run.Steps) != 2 || st.Run.Steps[1].Status != types.RecipeStepFailed {
		t.Fatalf("bob's view: %d %s", code, raw)
	}
	if run.StartedAt == "" || run.FinishedAt == "" {
		t.Fatalf("the run records no times: %+v", run)
	}
	for _, leak := range []string{"alice", "dave-secret", "carol-secret", "Cannot check", run.OperationID, run.BootID, "stopReason", "createdParts", "cleanup",
		run.StartedAt, run.FinishedAt, "finishedAt", "resumedAt", "runBy"} {
		if strings.Contains(raw, leak) {
			t.Errorf("bob's view shows %q: %s", leak, raw)
		}
	}
	if _, st, raw := statusAs(t, "user:alice"); !st.CanControl || !strings.Contains(raw, "dave-secret") || st.Run.StopReason == "" {
		t.Fatalf("alice's view lacks her run's messages: %s", raw)
	}
}

// A new run never replaces another member's run that stopped or created
// parts not cleaned up: refused, and the status says so; its owner and a
// cluster-admin may.
func TestProjectRecipeNewRunOverAnotherMembersRun(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.result["playground"] = &types.OperationResponse{Success: false, Message: "failed", ErrorCode: "prerequisites"}
	startProjectRecipe(t, "workbench", "playground")
	f.wait(t)
	body := `{"project":"team-a","steps":["model"]}`
	w := projectRecipeCall(t, HandleProjectRecipeRun, "/api/recipes/project/run", "user:bob", body)
	if w.Code != http.StatusConflict || decodeError(t, w)["errorCode"] != "other_members_run" || strings.Contains(w.Body.String(), "alice") {
		t.Fatalf("bob's run: %d %s", w.Code, w.Body.String())
	}
	if _, st, _ := statusAs(t, "user:bob"); !st.BlockedByOtherRun {
		t.Fatal("bob's status does not say he is blocked")
	}
	if _, st, _ := statusAs(t, "user:alice"); st.BlockedByOtherRun {
		t.Fatal("alice is blocked by her own run")
	}
	if w := projectRecipeCall(t, HandleProjectRecipeRun, "/api/recipes/project/run", "user:admin", body); w.Code != http.StatusAccepted {
		t.Fatalf("admin's run: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	if f.record(t).User != "admin" {
		t.Fatal("the admin's run was not recorded")
	}
}

// A cancel accepted while the step's transition is written: the step is
// never run.
func TestProjectRecipeCancelDuringTransitionWrite(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.holdSave, f.saving = make(chan struct{}), make(chan struct{})
	hold := f.holdSave
	startProjectRecipe(t, "workbench", "playground")
	<-f.saving
	if _, made := inflight.requestCancel(locks.projectOp("uid-team-a"), "alice", false); !made {
		t.Fatal("the cancel was not accepted")
	}
	close(hold)
	f.wait(t)
	if ran := f.ranSteps(); len(ran) != 0 {
		t.Fatalf("ran %v after the cancel", ran)
	}
	if run := f.record(t); run.State != types.RecipeRunStopped || run.ErrorCode != "cancelled" || run.Steps[0].Status != types.RecipeStepPending {
		t.Fatalf("run %s %s %v", run.State, run.ErrorCode, run.Steps)
	}
}

// Changes between steps: the sign-in revoked, the user removed from the
// project, the project made again (another UID) stop the run before the
// next step; a user who became a cluster-admin goes on, still only in the
// project.
func TestProjectRecipeMidRunChanges(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		change     func()
	}{
		{"sign-in revoked", "session_expired", func() {
			readSessionToken = func(context.Context, string) (*cluster.SessionToken, error) {
				return nil, fmt.Errorf("x: %w", cluster.ErrSessionTokenGone)
			}
		}},
		{"removed from the project", cluster.ErrorCodeForbiddenForUser, func() {
			isUserProject = func(*cluster.Client, string) (bool, error) { return false, nil }
		}},
		{"project made again", "conflict", func() {
			readProjectUID = func(*cluster.Client, string) (string, error) { return "uid-team-a-2", nil }
		}},
		{"became a cluster-admin", "", func() {
			mutationPermission = func(context.Context, string) (bool, error) { return true, nil }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProjectRecipeFake(t)
			// The sign-in is checked (no local developer bypass).
			setDev(t, DevConfig{Mode: true, Token: "test-cluster-token", User: "test-user", Role: DevRoleUser})
			fakeSession(t, fullToken(sessionNow.Add(-time.Hour)), nil)
			f.onRun["workbench"] = tc.change
			startProjectRecipe(t, "workbench", "playground")
			f.wait(t)
			run := f.record(t)
			if tc.code == "" {
				f.mu.Lock()
				user := f.projectUser["playground"]
				f.mu.Unlock()
				if run.State != types.RecipeRunSucceeded || user {
					t.Fatalf("run %s; the next step as a project user: %v", run.State, user)
				}
				return
			}
			if run.State != types.RecipeRunStopped || run.ErrorCode != tc.code || !slices.Equal(f.ranSteps(), []string{"workbench"}) {
				t.Fatalf("run %s %s %s, ran %v", run.State, run.ErrorCode, run.StopReason, f.ranSteps())
			}
			if !f.projectUserOf("workbench") {
				t.Fatal("alice's step did not run as a project user")
			}
		})
	}
}

func (f *projectRecipeFake) projectUserOf(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.projectUser[id]
}

// A cluster-admin's Resume of a run with project S3 storage (a part a
// cluster-admin does not set up): skipped when it is set up, and the run
// stops before it otherwise.
func TestProjectRecipeAdminResumeSkips(t *testing.T) {
	for _, set := range []bool{true, false} {
		t.Run(fmt.Sprintf("set up %v", set), func(t *testing.T) {
			f := newProjectRecipeFake(t)
			f.result["workbench"] = &types.OperationResponse{Success: false, Message: "failed", ErrorCode: "prerequisites"}
			startProjectRecipe(t, "project-s3", "workbench")
			f.wait(t)
			run := f.record(t)
			f.mu.Lock()
			f.done["project-s3"], f.result["workbench"] = set, nil
			f.mu.Unlock()
			w := projectRecipeCall(t, HandleProjectRecipeResume, "/api/recipes/project/resume", "user:admin", `{"project":"team-a","runId":"`+run.ID+`"}`)
			if w.Code != http.StatusAccepted {
				t.Fatalf("admin's resume: %d %s", w.Code, w.Body.String())
			}
			f.wait(t)
			run = f.record(t)
			if set {
				if run.State != types.RecipeRunSucceeded || run.Steps[0].Status != types.RecipeStepSkipped || f.tokens["workbench"] != "user:admin" || f.projectUserOf("workbench") {
					t.Fatalf("resume: %s %v", run.State, run.Steps)
				}
				return
			}
			if run.State != types.RecipeRunStopped || run.ErrorCode != notForClusterAdminsCode {
				t.Fatalf("resume over a missing S3 storage: %s %s", run.State, run.ErrorCode)
			}
		})
	}
}

// A stale run ID, a record whose recipe is not valid any more, a status
// request of someone who is not a member of the project.
func TestProjectRecipeStaleTamperedAndNonMember(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.result["workbench"] = &types.OperationResponse{Success: false, Message: "failed", ErrorCode: "prerequisites"}
	startProjectRecipe(t, "workbench")
	f.wait(t)
	run := f.record(t)
	w := projectRecipeCall(t, HandleProjectRecipeResume, "/api/recipes/project/resume", "user:alice", `{"project":"team-a","runId":"ffffffffffffffff"}`)
	if w.Code != http.StatusConflict || decodeError(t, w)["errorCode"] != "conflict" {
		t.Fatalf("stale run ID: %d %s", w.Code, w.Body.String())
	}
	run.ProjectRecipe.Steps = []string{"rhoai"}
	data, _ := json.Marshal(run)
	f.mu.Lock()
	f.records["uid-team-a"] = string(data)
	f.mu.Unlock()
	w = projectRecipeCall(t, HandleProjectRecipeResume, "/api/recipes/project/resume", "user:alice", `{"project":"team-a","runId":"`+run.ID+`"}`)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "cluster step") {
		t.Fatalf("resume of a tampered record: %d %s", w.Code, w.Body.String())
	}
	isUserProject = func(*cluster.Client, string) (bool, error) { return false, nil }
	if code, _, raw := statusAs(t, "user:mallory"); code != http.StatusForbidden || strings.Contains(raw, "alice") {
		t.Fatalf("a non-member's status: %d %s", code, raw)
	}
	if len(f.ranSteps()) != 1 {
		t.Fatalf("ran %v", f.ranSteps())
	}
}

// Stop takes no lock, reads and writes no record and makes no cluster
// call (lockFreeMutationRoutes).
func TestProjectRecipeStopTakesNoLock(t *testing.T) {
	f := newProjectRecipeFake(t)
	started, release := f.hold()
	startProjectRecipe(t, "workbench")
	<-started
	locked, reads := 0, 0
	acquireOperationLock = func(*cluster.Client, string, string, func(*cluster.OperationRecord) error) error {
		locked++
		return nil
	}
	read := readProjectRecipeRun
	readProjectRecipeRun = func(c *cluster.Client, uid string) (*types.RecipeRun, error) { reads++; return read(c, uid) }
	f.mu.Lock()
	saves := len(f.saved)
	f.mu.Unlock()
	if w := projectRecipeCall(t, HandleProjectRecipeStop, "/api/recipes/project/stop", "user:alice", `{"project":"team-a"}`); w.Code != http.StatusOK {
		t.Fatalf("stop: %d %s", w.Code, w.Body.String())
	}
	f.mu.Lock()
	wrote := len(f.saved) - saves
	f.mu.Unlock()
	if locked != 0 || reads != 0 || wrote != 0 {
		t.Fatalf("stop took %d locks, read %d records, wrote %d", locked, reads, wrote)
	}
	close(release)
	f.wait(t)
}

// Which credential reaches which request: the user's token the reviews,
// the project checks and the steps; the ServiceAccount's the facts, the
// records and the steps' bookkeeping.
func TestProjectRecipeCredentials(t *testing.T) {
	f := newProjectRecipeFake(t)
	const user, sa = "user:alice", "test-cluster-token"
	var mu sync.Mutex
	seen := map[string]string{}
	note := func(what, token string) {
		mu.Lock()
		defer mu.Unlock()
		if prev, ok := seen[what]; ok && prev != token {
			seen[what] = "mixed"
			return
		}
		seen[what] = token
	}
	review := reviewProjectActions
	reviewProjectActions = func(u *cluster.Client, ids []string, project, apps string, targets []string) (map[string]cluster.ActionReview, error) {
		note("review", u.BearerToken())
		return review(u, ids, project, apps, targets)
	}
	isUserProject = func(u *cluster.Client, project string) (bool, error) {
		note("projects", u.BearerToken())
		return project == "team-a", nil
	}
	readProjectUID = func(u *cluster.Client, project string) (string, error) {
		note("uid", u.BearerToken())
		return "uid-" + project, nil
	}
	// A facts client carries no token it could pass on (BearerToken ""):
	// it is told apart by whose client it copies (the ServiceAccount's
	// does not act as a user).
	projectFeatureBlock = func(u *cluster.Client, _ string) (string, string) {
		note("facts", map[bool]string{true: user, false: sa}[u.Facts().ActsAsUser()])
		return "", ""
	}
	save := saveProjectRecipeRun
	saveProjectRecipeRun = func(c *cluster.Client, run *types.RecipeRun, replace bool) error {
		note("record", c.BearerToken())
		return save(c, run, replace)
	}
	startProjectRecipe(t, "workbench", "playground")
	f.wait(t)
	want := map[string]string{"review": user, "projects": user, "uid": user, "facts": sa, "record": sa}
	for k, v := range want {
		if seen[k] != v {
			t.Errorf("%s used %q, want %q", k, seen[k], v)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range []string{"workbench", "playground"} {
		c := f.clients[id]
		if c == nil {
			t.Fatalf("step %s did not run", id)
		}
		if c.BearerToken() != user || c.Facts().ActsAsUser() || c.Bookkeeping().BearerToken() != sa || !f.projectUser[id] {
			t.Errorf("step %s: token %q, facts as user %v, bookkeeping %q, project user %v", id, c.BearerToken(), c.Facts().ActsAsUser(), c.Bookkeeping().BearerToken(), f.projectUser[id])
		}
	}
}

// A run's runner leaves the table once the run ended; the record is what
// the status shows, and none once it is gone.
func TestProjectRecipeRunnerRetires(t *testing.T) {
	f := newProjectRecipeFake(t)
	startProjectRecipe(t, "workbench")
	f.wait(t)
	if projectRunners.lookup("uid-team-a") != nil {
		t.Fatal("the ended run's runner stayed")
	}
	if _, st, _ := statusAs(t, "user:alice"); st.Run == nil || st.Run.State != types.RecipeRunSucceeded {
		t.Fatalf("status from the record: %+v", st.Run)
	}
	f.mu.Lock()
	delete(f.records, "uid-team-a")
	f.mu.Unlock()
	if _, st, _ := statusAs(t, "user:alice"); st.Run != nil {
		t.Fatalf("a run is shown after its record was pruned: %+v", st.Run)
	}
}

// The playground step needs a chat model of the project the playground
// can use now, as the Playground part's Set up: a model only reached
// inside the cluster (as the recipe's own) does not count, nor a Models as
// a Service one (not offered to users there). Refused before the run.
func TestProjectRecipePlaygroundNeedsAUsableModel(t *testing.T) {
	f := newProjectRecipeFake(t)
	for _, models := range [][]types.PlaygroundModel{
		{{Name: "in-cluster", Source: "namespace", Ready: true, Chat: true, Unusable: "KServe currently reports its address without the port."}},
		{{Name: "maas-chat", Source: "maas", Ready: true, Chat: true}},
	} {
		f.mu.Lock()
		f.playground = models
		f.mu.Unlock()
		w := projectRecipeCall(t, HandleProjectRecipeRun, "/api/recipes/project/run", "user:alice", `{"project":"team-a","steps":["model","playground"]}`)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "None of the project's chat models can be used by the playground") {
			t.Fatalf("%v: %d %s", models, w.Code, w.Body.String())
		}
	}
	if len(f.ranSteps()) != 0 || len(f.saved) != 0 || locks.projectOp("uid-team-a") != "" {
		t.Fatal("a refused run ran, was recorded or kept its lock")
	}
	f.mu.Lock()
	f.playground = []types.PlaygroundModel{{Name: "gw-model", Source: "namespace", Ready: true, Chat: true}}
	f.mu.Unlock()
	startProjectRecipe(t, "playground")
	f.wait(t)
	if run := f.record(t); run.State != types.RecipeRunSucceeded {
		t.Fatalf("with a usable model of the project: %s", run.State)
	}
}

// A project run keeps no API server text: a step that failed with a 403
// naming a user is recorded, shown and reported with its status only.
func TestProjectRecipeRecordKeepsNoServerText(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.result["workbench"] = &types.OperationResponse{Success: false, ErrorCode: "forbidden",
		Message: `Stopped waiting for the model: k8s API error 403 (Forbidden): llminferenceservices.serving.kserve.io "qwen35-2b" is forbidden: User "rhoai-user1" cannot get resource "llminferenceservices" in API group "serving.kserve.io" in the namespace "team-a"; your OpenShift account is not allowed to do this.`}
	startProjectRecipe(t, "workbench")
	f.wait(t)
	run := f.record(t)
	for _, text := range []string{run.Steps[0].Message, run.StopReason} {
		if strings.Contains(text, "rhoai-user1") || strings.Contains(text, "cannot get resource") || !strings.Contains(text, "HTTP 403") {
			t.Fatalf("the record keeps %q", text)
		}
	}
	for _, raw := range f.saved {
		if strings.Contains(raw, "rhoai-user1") {
			t.Fatalf("a record write kept the name: %s", raw)
		}
	}
	if got := sanitizeRunText(`denied for user "bob" by system:serviceaccount:ns:sa`); strings.Contains(got, "bob") || strings.Contains(got, "ns:sa") {
		t.Fatalf("sanitized %q", got)
	}
}

// Clean up's preview: what it removes and what it leaves unchanged (its
// steps' own checks), for the starter; it takes no lock and changes
// nothing. The confirmed workbenches reach the Clean up's record.
func TestProjectRecipeCleanupPreviewAndConfirmations(t *testing.T) {
	f := newProjectRecipeFake(t)
	startProjectRecipe(t, "project-s3", "project-pipeline-server", "workbench")
	f.wait(t)
	run := f.record(t)
	f.mu.Lock()
	f.done["workbench"] = true
	saves := len(f.saved)
	f.mu.Unlock()
	preview := `{"project":"team-a","runId":"` + run.ID + `","preview":true}`
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:bob", preview); w.Code != http.StatusForbidden {
		t.Fatalf("bob's preview: %d %s", w.Code, w.Body.String())
	}
	w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", preview)
	var p types.ProjectRecipeCleanupPreview
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p) != nil {
		t.Fatalf("preview: %d %s", w.Code, w.Body.String())
	}
	if !slices.Equal(p.Remove, []string{"project-pipeline-server", "project-s3"}) || p.Unchanged["workbench"] == "" {
		t.Fatalf("preview %+v", p)
	}
	// A part removed in part (MLflow samples it cannot tell as the run's):
	// listed to remove, and what it leaves unchanged with why.
	f.mu.Lock()
	f.leaves["project-s3"] = "Agent skill was added again since the run, so it is left unchanged."
	f.mu.Unlock()
	w = projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", preview)
	p = types.ProjectRecipeCleanupPreview{}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p) != nil || !slices.Contains(p.Remove, "project-s3") || !strings.Contains(p.Unchanged["project-s3"], "added again since") {
		t.Fatalf("preview of a part removed in part: %d %s", w.Code, w.Body.String())
	}
	f.mu.Lock()
	delete(f.leaves, "project-s3")
	f.mu.Unlock()
	f.mu.Lock()
	wrote := len(f.saved) - saves
	f.mu.Unlock()
	if wrote != 0 || locks.projectOp("uid-team-a") != "" {
		t.Fatal("the preview wrote a record or took the lock")
	}
	body := `{"project":"team-a","runId":"` + run.ID + `","confirmWorkbenches":{"wb":"00000000-0000-0000-0000-000000000001"}}`
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", body); w.Code != http.StatusAccepted {
		t.Fatalf("clean up: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	if cw := f.record(t).ProjectRecipe.ConfirmWorkbenches; cw["wb"] != "00000000-0000-0000-0000-000000000001" {
		t.Fatalf("confirmations %v", cw)
	}
}

// A Clean up that stopped at the pipeline server's removal (a workbench
// uses its connection, not confirmed) is finished by Clean up again with
// the confirmation: the same run resumes with it, and removes what is left.
func TestProjectRecipeCleanupAgainWithConfirmation(t *testing.T) {
	f := newProjectRecipeFake(t)
	startProjectRecipe(t, "project-s3", "project-pipeline-server")
	f.wait(t)
	setup := f.record(t)
	f.mu.Lock()
	f.result["project-pipeline-server"] = &types.OperationResponse{Success: false, ErrorCode: "validation",
		Message: "Workbench my-wb uses the dashboard connection and was not confirmed. Review it in the Delete dialog."}
	f.mu.Unlock()
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", `{"project":"team-a","runId":"`+setup.ID+`"}`); w.Code != http.StatusAccepted {
		t.Fatalf("clean up: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	first := f.record(t)
	if first.State != types.RecipeRunFailed || !first.ProjectRecipe.Cleanup || first.Steps[0].ID != "project-pipeline-server" {
		t.Fatalf("first clean up: %s %+v", first.State, first.Steps)
	}
	if _, st, _ := statusAs(t, "user:alice"); !slices.Equal(st.Cleanup, []string{"project-s3", "project-pipeline-server"}) && !slices.Equal(st.Cleanup, []string{"project-pipeline-server", "project-s3"}) {
		t.Fatalf("what is left to clean up: %v", st.Cleanup)
	}
	f.mu.Lock()
	f.result["project-pipeline-server"] = nil
	f.mu.Unlock()
	body := `{"project":"team-a","runId":"` + first.ID + `","confirmWorkbenches":{"my-wb":"00000000-0000-0000-0000-000000000007"}}`
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", body); w.Code != http.StatusAccepted {
		t.Fatalf("clean up again: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	again := f.record(t)
	if again.ID != first.ID || again.State != types.RecipeRunSucceeded || again.ProjectRecipe.CleanupOf != setup.ID || again.ProjectRecipe.ConfirmWorkbenches["my-wb"] != "00000000-0000-0000-0000-000000000007" {
		t.Fatalf("clean up again: %s %s %+v", again.ID, again.State, again.ProjectRecipe)
	}
}

// A step that left its part's create pending (it may have made it, the run
// could not tell) keeps the create's nonce in the run's record only: no
// status answer carries it, to its starter or to another member. Clean up
// is offered for the step; its preview and Clean up resolve it with a
// project-scoped client of the caller's token. A part that cannot be
// checked yet is shown as such in the preview and refuses Clean up, the
// run's record kept; once it can, the preview lists the resolved part to
// remove and Clean up removes it and succeeds.
func TestProjectRecipeCleanupResolvesPendingParts(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.mu.Lock()
	f.pending["workbench"] = true
	f.needsPart = true
	f.result["workbench"] = &types.OperationResponse{Success: false, ErrorCode: "internal", Message: "The workbench could not be recorded."}
	f.mu.Unlock()
	started, release := f.hold()
	startProjectRecipe(t, "workbench")
	<-started
	// The step's create-id is in the record before its action runs: an
	// updater that stops from here on leaves it.
	planned := f.record(t).PendingParts
	close(release)
	f.wait(t)
	setup := f.record(t)
	if len(planned) != 1 || planned[0].Part != "workbench" || len(planned[0].Nonce) != 32 || len(setup.CreatedParts) != 0 || !slices.Equal(setup.PendingParts, planned) {
		t.Fatalf("planned %v; created %v, pending %v", planned, setup.CreatedParts, setup.PendingParts)
	}
	pendingNonce := planned[0].Nonce
	for _, token := range []string{"user:alice", "user:bob", "user:admin"} {
		code, st, body := statusAs(t, token)
		if code != http.StatusOK || strings.Contains(body, pendingNonce) || strings.Contains(body, "pendingParts") {
			t.Fatalf("%s's status: %d %s", token, code, body)
		}
		if token == "user:alice" && !slices.Equal(st.Cleanup, []string{"workbench"}) {
			t.Fatalf("clean up offers %v", st.Cleanup)
		}
	}
	const made = "00000000-0000-0000-0000-0000000000aa"
	var calls, adopted atomic.Int32
	var unreadable, notRecorded atomic.Bool
	unreadable.Store(true)
	orig := resolveProjectRecipePending
	t.Cleanup(func() { resolveProjectRecipePending = orig })
	resolveProjectRecipePending = func(c *cluster.Client, run *types.RecipeRun, spec *types.ProjectRecipe, adopt bool) (map[string]string, []string) {
		calls.Add(1)
		if c.BearerToken() != "user:alice" || !c.ProjectScoped() || !c.ProjectUser() {
			t.Error("the pending parts were not read with alice's project-scoped client")
		}
		if run.ID != setup.ID || len(run.PendingParts) != 1 || !spec.Cleanup || !slices.Equal(spec.Steps, []string{"workbench"}) {
			t.Errorf("resolved %s %v for %+v", run.ID, run.PendingParts, spec)
		}
		if adopt {
			// Only Clean up resolves, under the project's lock.
			adopted.Add(1)
			if locks.projectOp("uid-team-a") == "" {
				t.Error("the pending parts were resolved without the project's lock")
			}
		}
		if unreadable.Load() {
			return map[string]string{"workbench": "whether the run made it cannot be checked now (HTTP 500); try again"}, nil
		}
		spec.Parts = append(slices.DeleteFunc(spec.Parts, func(p types.RecipeCreatedPart) bool { return p.Part == "workbench" }), types.RecipeCreatedPart{Part: "workbench", UID: made})
		if notRecorded.Load() && !adopt {
			// Made by the run, its record does not hold it yet.
			return nil, []string{"workbench"}
		}
		return nil, nil
	}
	preview := func() types.ProjectRecipeCleanupPreview {
		t.Helper()
		w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", `{"project":"team-a","runId":"`+setup.ID+`","preview":true}`)
		var p types.ProjectRecipeCleanupPreview
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p) != nil || strings.Contains(w.Body.String(), pendingNonce) {
			t.Fatalf("preview: %d %s", w.Code, w.Body.String())
		}
		return p
	}
	if p := preview(); len(p.Remove) != 0 || len(p.Unchanged) != 0 || !strings.Contains(p.Unresolved["workbench"], "cannot be checked now") {
		t.Fatalf("preview while unreadable %+v", p)
	}
	cleanup := `{"project":"team-a","runId":"` + setup.ID + `"}`
	w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", cleanup)
	if w.Code != http.StatusServiceUnavailable || decodeError(t, w)["errorCode"] != "unknown" || !strings.Contains(w.Body.String(), "cannot be checked now") {
		t.Fatalf("clean up while unreadable: %d %s", w.Code, w.Body.String())
	}
	if run := f.record(t); run.ID != setup.ID || run.ProjectRecipe.Cleanup || len(run.PendingParts) != 1 || locks.projectOp("uid-team-a") != "" || adopted.Load() != 0 {
		t.Fatalf("the refused clean up changed the record (%s %+v), kept the lock or recorded parts (%d)", run.ID, run.ProjectRecipe, adopted.Load())
	}
	// A Clean up refused for another reason (the role revoked: a step's
	// action may not run) writes nothing either: no part is recorded.
	unreadable.Store(false)
	f.revoked.Store(true)
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", cleanup); w.Code == http.StatusAccepted || adopted.Load() != 0 {
		t.Fatalf("clean up with the role revoked: %d %s; parts recorded %d times", w.Code, w.Body.String(), adopted.Load())
	}
	f.revoked.Store(false)
	unreadable.Store(true)
	unreadable.Store(false)
	if p := preview(); !slices.Equal(p.Remove, []string{"workbench"}) || len(p.Unresolved) != 0 {
		t.Fatalf("preview %+v", p)
	}
	// One the part's record does not hold yet (the step's Check would not
	// find it as the tool's): the preview lists it to remove all the same.
	f.mu.Lock()
	f.needsPart, f.done["workbench"] = false, true
	f.mu.Unlock()
	notRecorded.Store(true)
	if p := preview(); !slices.Equal(p.Remove, []string{"workbench"}) || len(p.Unchanged) != 0 || len(p.Unresolved) != 0 {
		t.Fatalf("preview of a part not recorded yet %+v", p)
	}
	notRecorded.Store(false)
	f.mu.Lock()
	f.needsPart, f.done["workbench"] = true, false
	f.mu.Unlock()
	f.mu.Lock()
	f.result["workbench"] = nil
	f.mu.Unlock()
	if w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", cleanup); w.Code != http.StatusAccepted {
		t.Fatalf("clean up: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	run := f.record(t)
	if calls.Load() != 7 || adopted.Load() != 1 || run.State != types.RecipeRunSucceeded || !run.ProjectRecipe.Cleanup || !slices.Equal(run.ProjectRecipe.Parts, []types.RecipeCreatedPart{{Part: "workbench", UID: made}}) {
		t.Fatalf("clean up %s: parts %v (resolved %d times)", run.State, run.ProjectRecipe.Parts, calls.Load())
	}
	if ran := f.ranSteps(); !slices.Equal(ran, []string{"workbench", "workbench"}) {
		t.Fatalf("ran %v: the removal did not run", ran)
	}
}

// A recipe's Clean up deletes the workbench and keeps its storage, as the
// page's Delete does: a user who may not delete PVCs is not refused it,
// before the run (the run's preflight) or at the step (its gate).
func TestProjectRecipeCleanupKeepsTheWorkbenchStorage(t *testing.T) {
	f := newProjectRecipeFake(t)
	startProjectRecipe(t, "workbench")
	f.wait(t)
	setup := f.record(t)
	env := &projectGateEnv{}
	fakeReviews(env, func(r cluster.ProjectRequest) bool {
		return r.Verb == "delete" && r.Resource == "persistentvolumeclaims"
	}, nil)
	w := projectRecipeCall(t, HandleProjectRecipeCleanup, "/api/recipes/project/cleanup", "user:alice", `{"project":"team-a","runId":"`+setup.ID+`"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("clean up: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	if run := f.record(t); run.State != types.RecipeRunSucceeded || !slices.Equal(f.ranSteps(), []string{"workbench", "workbench"}) || env.reviews < 2 {
		t.Fatalf("clean up run %s ran %v (%d reviews): %s", run.State, f.ranSteps(), env.reviews, run.StopReason)
	}
}

// A project editor resumes a run recorded before its model (Qwen3 1.7B)
// was retired: the check that the tool's model of it is in the project
// reads with a step's client (the ServiceAccount's bookkeeping, where the
// tool records its models), and the model step is authorized for that
// model alone, not for every model of the catalog. Without the model, the
// Resume is refused before any step.
func TestProjectRecipeResumeOfARetiredModel(t *testing.T) {
	f := newProjectRecipeFake(t)
	f.result["model"] = &types.OperationResponse{Success: false, Message: "failed", ErrorCode: "timeout"}
	startProjectRecipe(t, "model")
	f.wait(t)
	run := f.record(t)
	run.ProjectRecipe.Model = "qwen3-1-7b"
	raw, _ := json.Marshal(run)
	f.mu.Lock()
	f.records["uid-team-a"], f.result["model"], f.done["model"] = string(raw), nil, true
	ran := len(f.ran)
	f.mu.Unlock()
	// alice may not deploy any other model.
	reviewProjectActions = func(_ *cluster.Client, ids []string, project, _ string, _ []string) (map[string]cluster.ActionReview, error) {
		out := map[string]cluster.ActionReview{}
		for _, id := range ids {
			rv := cluster.ActionReview{}
			a, _ := cluster.ProjectActionByID(id)
			for _, r := range a.Requests {
				if id == "models.setup" && r.Target != "" && r.Target != "qwen3-1-7b" && r.Verb == "create" {
					req := cluster.AccessRequest{Verb: r.Verb, Group: r.Group, Resource: r.Resource, Namespace: project, Name: r.Name}
					rv.Missing = append(rv.Missing, cluster.MissingPermission{Request: req, Text: cluster.MissingTextFor(req, r.Source, project), Source: r.Source, Target: r.Target})
				}
			}
			out[id] = rv
		}
		return out, nil
	}
	orig := projectRetiredModelProblem
	t.Cleanup(func() { projectRetiredModelProblem = orig })
	present := ""
	projectRetiredModelProblem = func(c *cluster.Client, spec types.ProjectRecipe) string {
		if c.BearerToken() != "user:alice" || c.Bookkeeping().BearerToken() == "user:alice" {
			t.Errorf("probe client: token %q, bookkeeping %q", c.BearerToken(), c.Bookkeeping().BearerToken())
		}
		if spec.Model != "qwen3-1-7b" {
			t.Errorf("probe of %q", spec.Model)
		}
		return present
	}
	present = "Qwen3 1.7B (CPU, tool calling) (qwen3-1-7b) was retired. Project team-a has no model of it from this tool, so this run cannot finish."
	w := projectRecipeCall(t, HandleProjectRecipeResume, "/api/recipes/project/resume", "user:alice", `{"project":"team-a","runId":"`+run.ID+`"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "has no model of it from this tool") {
		t.Fatalf("resume without the model: %d %s", w.Code, w.Body.String())
	}
	present = ""
	w = projectRecipeCall(t, HandleProjectRecipeResume, "/api/recipes/project/resume", "user:alice", `{"project":"team-a","runId":"`+run.ID+`"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("editor's resume with the model there: %d %s", w.Code, w.Body.String())
	}
	f.wait(t)
	if got := f.record(t); got.State != types.RecipeRunSucceeded || len(f.ranSteps()) != ran {
		t.Fatalf("resume: %s %v, ran %v", got.State, got.Steps, f.ranSteps())
	}
}
