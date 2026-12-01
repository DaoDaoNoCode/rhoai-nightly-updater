package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Project recipes (the non-admin design, section 1 row "Project recipe",
// sections 5.2, 5.4 and 7; B7): a signed-in user, or a cluster-admin
// acting in the project, runs project steps (cluster.ProjectRecipeSteps)
// in one of their existing data science projects. The run is the
// environment recipe runner's (recipe_runner.go) with a project scope
// (projectScope), not a second runner:
//
//   - the request passes the project actions' gate first (who they are,
//     their sign-in, their role, the project is one of theirs), its steps
//     are checked strictly (a cluster step is refused, whatever the
//     client sent: cluster.ValidateProjectRecipe), and every step's
//     project action must be allowed (projectActionVerdicts: the
//     prerequisites, then the access reviews with their token) before
//     anything runs: a run with a step they may not run is refused, never
//     run with the step left out;
//   - the run holds the project's lock (by namespace UID) from its start
//     to its end, with the lease heartbeat of every lock, and one mutation
//     slot (drain.go);
//   - before each step it passes their sign-in check and the step's
//     project action gate again with their token (projectScope.gate): a
//     role revoked mid-run stops the run before the next step, nothing of
//     that step done;
//   - each step calls the Environment page's project action, unchanged,
//     with their client (marked a project user's when they are not a
//     cluster-admin), its activity scoped to the project and its cancel
//     checked at the action's own safe points;
//   - the run is recorded under recipeRun.p.<namespace UID> of the
//     operation ConfigMap (cluster.SaveProjectRecipeRun: at most 8 KiB, 32
//     kept, pruned after 7 days or once the project is gone), with the
//     ServiceAccount, never with a token.
//
// Stop, Resume, Cancel (POST /api/operation/cancel of the run's operation)
// and Clean up are for whoever started the run and for cluster-admins;
// anyone else in the project sees the run without its user's name. A
// cluster-admin's Resume or Clean up runs with the cluster-admin's own
// token: the token is the request's, never the record's. Clean up removes
// only the parts the run recorded as its own, each with its page's
// removal (a project recipe run of removal steps).

// Seams of the project recipes; tests replace them.
var (
	projectRecipeSteps = cluster.ProjectRecipeSteps
	// beginProjectRecipeAction records Begun on the run's lock entry.
	beginProjectRecipeAction = beginProjectAction
	saveProjectRecipeRun     = cluster.SaveProjectRecipeRun
	readProjectRecipeRun     = cluster.ReadProjectRecipeRun
)

// maxProjectRecipeRequestBytes bounds a project recipe request.
const maxProjectRecipeRequestBytes = 4096

// projectRecipeLabel is the operation label of a project recipe run.
const projectRecipeLabel = "Project recipe"

// projectRecipeCancelNote is what a cancel of a project recipe run leaves
// (the confirmation's words; cancellableActions).
const projectRecipeCancelNote = "It starts no other step. A step that runs stops at its next safe point when its action has them, " +
	"or finishes first. What the steps set up by then stays; the recipe's Clean up removes the parts the run set up, as each part's Delete does."

// projectRunnerTable is this process's project recipe runners, by the
// project's namespace UID: the run that runs there, or the last one.
type projectRunnerTable struct {
	mu    sync.Mutex
	byUID map[string]*recipeRunner
}

var projectRunners = &projectRunnerTable{}

// get is the runner of the project, made when it has none.
func (t *projectRunnerTable) get(uid string) *recipeRunner {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byUID == nil {
		t.byUID = map[string]*recipeRunner{}
	}
	rr := t.byUID[uid]
	if rr == nil {
		rr = &recipeRunner{}
		t.byUID[uid] = rr
	}
	return rr
}

// lookup is the runner of the project, nil when it has none.
func (t *projectRunnerTable) lookup(uid string) *recipeRunner {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.byUID[uid]
}

// retire removes the project's runner once its run ended and its last
// writes settled, when it is still rr (no other run started since): the
// record is what is shown from then on.
func (t *projectRunnerTable) retire(uid string, rr *recipeRunner) {
	t.mu.Lock()
	if cur := t.byUID[uid]; cur == rr {
		rr.mu.Lock()
		running := rr.running
		rr.mu.Unlock()
		if !running {
			delete(t.byUID, uid)
		}
	}
	t.mu.Unlock()
	projectRecipeEnded(uid)
}

// projectRecipeEnded is told each project run that ended and retired;
// tests replace it.
var projectRecipeEnded = func(string) {}

// API server text a project run's record and status never keep (a step's
// message can quote an error of an action): a K8sError's server message
// (its status stays), and any user or ServiceAccount name.
var (
	k8sErrorText = regexp.MustCompile(`k8s API error (\d{3}) \([^)]*\)(: [^;]*)?`)
	userNameText = regexp.MustCompile(`(?i)\buser "[^"]*"`)
	saNameText   = regexp.MustCompile(`system:serviceaccount:[^\s"';,]+`)
)

// sanitizeRunText is s without API server text: an API error by its HTTP
// status only, no user or ServiceAccount name.
func sanitizeRunText(s string) string {
	s = k8sErrorText.ReplaceAllString(s, "HTTP $1")
	s = userNameText.ReplaceAllString(s, "a user")
	return saNameText.ReplaceAllString(s, "a ServiceAccount")
}

// playgroundNeedsModelMessage refuses the playground step without a chat
// model the playground can use: the playground action's own reason, and
// why the recipe's own model does not count.
const playgroundNeedsModelMessage = "None of the project's chat models can be used by the playground. Ask a cluster-admin to expose a model through the inference gateway. A model this recipe sets up is reached only inside the cluster, so the playground cannot use it."

// projectPlaygroundModels reads the models the playground can use in the
// project as its status does, with the run's ServiceAccount client and the
// user's; tests replace it.
var projectPlaygroundModels = func(sa, u *cluster.Client, project string) ([]types.PlaygroundModel, error) {
	st, err := getPlaygroundStatus(sa, u, project)
	if err != nil {
		return nil, err
	}
	return st.Models, nil
}

// playgroundUsable: the project has a chat model the playground can use
// now, as the playground's Set up on the page requires (its own default:
// the project's ready chat models, Models as a Service ones left out for
// users). A model the run sets up is not there yet, and is reached only
// inside the cluster anyway.
func playgroundUsable(models []types.PlaygroundModel) bool {
	return slices.ContainsFunc(models, func(m types.PlaygroundModel) bool {
		return m.Source == "namespace" && m.Ready && m.Chat && m.Unusable == ""
	})
}

// sampleIdentityPattern is the form of an MLflow sample's identity
// (types.SampleStatus Identity): key=value pairs of IDs and times.
var sampleIdentityPattern = regexp.MustCompile(`^[a-z]+=[0-9A-Za-z-]{1,64}(,[a-z]+=[0-9A-Za-z-]{1,64}){0,3}$`)

// uidPattern is the form of a Kubernetes object UID.
var uidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// otherRunMessage refuses a run over another member's run (blocksOthers).
const otherRunMessage = "Another member's project recipe run in this project stopped, failed or created parts that are not cleaned up yet. Whoever started it, or a cluster-admin, resumes or cleans it up first. Nothing was changed."

// blocksOthers: the recorded run is another user's than user, and it did
// not end well or created parts not cleaned up: a new run would replace
// its record, and with it its Resume and Clean up.
func blocksOthers(run *types.RecipeRun, user string) bool {
	if run == nil || run.ProjectRecipe == nil || run.User == user {
		return false
	}
	return run.State != types.RecipeRunSucceeded || len(cluster.ProjectRecipeCreatedSteps(run)) > 0
}

// requestStopBy asks the running run to stop after its step, for user
// (admin: a cluster-admin); false when none runs that they may stop.
func (rr *recipeRunner) requestStopBy(user string, admin bool) bool {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	if !rr.running || rr.run == nil || !admin && (user == "" || rr.run.User != user) {
		return false
	}
	rr.stop = true
	return true
}

// projectScope is what a project recipe run adds to the runner: its
// project and the signed-in user, whose token stays in this process's
// memory for the run (never written, never logged).
type projectScope struct {
	project, uid string
	user, token  string
	// saToken is the ServiceAccount token of the request (the fallback
	// when the mounted one cannot be read again).
	saToken string
	// starterAdmin: the user was a cluster-admin when the run started
	// (its activity entries' actorRole).
	starterAdmin bool
	// cleanup: the run is a Clean up (its steps remove parts).
	cleanup bool
}

// bookkeeper is a ServiceAccount client with the token as it is now.
func (p *projectScope) bookkeeper(ctx context.Context) *cluster.Client {
	b := cluster.NewClientWithContext(ctx, p.serviceAccountToken())
	b.SetUsername(p.user)
	return b
}

// serviceAccountToken is the ServiceAccount token as it is now (it
// rotates), or the request's when it cannot be read again.
func (p *projectScope) serviceAccountToken() string {
	if token := getClusterToken(); token != "" {
		return token
	}
	return p.saToken
}

// userClient is the signed-in user's client of the run, with their token:
// the steps' (each on its own context).
func (p *projectScope) userClient(ctx context.Context) *cluster.Client {
	c := cluster.NewUserClient(ctx, p.token)
	c.SetUsername(p.user)
	return c
}

// stepContext is a step's context: its activity scoped to the project,
// and the run's cancel checked at its action's safe points.
func (p *projectScope) stepContext(ctx context.Context, opID string) context.Context {
	ctx = cluster.WithActionScope(ctx, p.project, p.uid)
	return cluster.WithCancelCheck(ctx, func() *cluster.ActionCancelledError { return inflight.cancelRequest(opID) })
}

// activityClient writes the run's own activity entries: scoped to the
// project, and a user's when the starter is not a cluster-admin.
func (p *projectScope) activityClient(ctx context.Context) *cluster.Client {
	b := p.bookkeeper(cluster.WithActionScope(ctx, p.project, p.uid))
	if !p.starterAdmin {
		b.SetProjectUser(p.uid)
	}
	return b
}

// sessionGate is the runner's check before steps start (recipeExec.gate):
// the user's sign-in can still carry a step.
func (p *projectScope) sessionGate(ctx context.Context) (string, string) {
	return stepSessionProblem(ctx, p.token)
}

// gate passes the step's project action gate again (withProjectMutationAuth
// checks 4 to 8) with the user's token: their role now, the project still
// one of theirs and the very project the run started in (its UID), and
// the action's verdict (prerequisites, access reviews). It returns whether
// they are a cluster-admin, and why the step may not run (nil: it may).
func (p *projectScope) gate(ctx context.Context, step cluster.RecipeStep) (bool, *recipeHalt) {
	halt := func(msg, code string) *recipeHalt { return &recipeHalt{kind: haltGate, msg: msg, code: code} }
	admin, err := mutationPermission(ctx, p.token)
	if err != nil {
		return false, halt("Cannot verify your permissions. Nothing was changed; Resume once the API server answers.", "authorization_unavailable")
	}
	u := projectCheckClient(ctx, p.token, p.user, p.serviceAccountToken(), admin)
	if !admin {
		ok, err := isUserProject(u, p.project)
		switch {
		case err != nil:
			return false, halt("Cannot list your data science projects. Nothing was changed; Resume once the API server answers.", "authorization_unavailable")
		case !ok:
			return false, halt(notYourProjectMessage(p.project)+" Nothing was changed.", cluster.ErrorCodeForbiddenForUser)
		}
	}
	if uid, err := readProjectUID(u, p.project); err != nil || uid != p.uid {
		return admin, halt(fmt.Sprintf("Project %s is not the project the run started in any more (it was deleted, or cannot be read). Nothing was changed.", p.project), "conflict")
	}
	v := verdictOf(projectActionVerdicts(u, admin, []string{step.Action}, p.project, stepTargets(step)), step.Action)
	if v.reason != "" {
		return admin, halt(v.reason+" Nothing was changed.", v.code)
	}
	return admin, nil
}

// withProjectRecipeAuth wraps a project recipe route: who the user is
// (requestUser, with their own token), then the handler, which passes the
// project actions' gate (projectRecipeGate) before it reads or locks
// anything. Like withProjectMutationAuth it marks a change's route for the
// RBAC tests: what it reaches acts with the user's token.
func withProjectRecipeAuth(fn func(w http.ResponseWriter, r *http.Request, username string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		RecordRequest()
		username, r, ok := requestUser(w, r)
		if !ok {
			return
		}
		fn(w, r, username)
	}
}

// projectRecipeCaller is a request that passed the gate's checks before
// the lock: who, with which token and role, and their client for the
// checks.
type projectRecipeCaller struct {
	user, token, saToken string
	admin                bool
	u                    *cluster.Client
	rateLimitKey         string
	slot                 time.Time
}

// projectRecipeGate runs the project actions' gate (withProjectMutationAuth)
// up to the lock for a request on project: the sign-in, the role, the
// project one of theirs (before any ServiceAccount read), the rate limit.
// It answers the refusal itself and returns false when the handler stops.
func projectRecipeGate(w http.ResponseWriter, r *http.Request, username, project string) (*projectRecipeCaller, bool) {
	caller, ok := projectRecipeCheck(w, r, username, project)
	if !ok {
		return nil, false
	}
	key := username + ":" + r.URL.Path
	slot, acquired := mutationLimiter.tryAcquire(key)
	if !acquired {
		wait := mutationLimiter.retryAfter(key)
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		writeError(w, fmt.Sprintf("This tool allows one change per user every %d seconds on this action. Nothing was changed; try again in %d %s.", int(mutationLimiter.window/time.Second), wait, map[bool]string{true: "second", false: "seconds"}[wait == 1]), http.StatusTooManyRequests, "user_rate_limited")
		return nil, false
	}
	caller.rateLimitKey, caller.slot = key, slot
	return caller, true
}

// projectRecipeCheck is projectRecipeGate without the rate limit (a Stop
// changes nothing).
func projectRecipeCheck(w http.ResponseWriter, r *http.Request, username, project string) (*projectRecipeCaller, bool) {
	saToken := getClusterToken()
	if saToken == "" {
		writeError(w, "cluster token not available", http.StatusInternalServerError)
		return nil, false
	}
	userToken := extractUserToken(r)
	if msg, code, status := sessionProblem(r.Context(), userToken); msg != "" {
		writeError(w, msg+" Nothing was changed.", status, code)
		return nil, false
	}
	admin, err := mutationPermission(r.Context(), userToken)
	if err != nil {
		writeAuthError(w, err, "Cannot verify your permissions. Nothing was changed.")
		return nil, false
	}
	u := projectCheckClient(r.Context(), userToken, username, saToken, admin)
	if !admin && !userProjectCheck(w, u, project, "Nothing was changed.") {
		return nil, false
	}
	return &projectRecipeCaller{user: username, token: userToken, saToken: saToken, admin: admin, u: u}, true
}

// projectRecipeStart is a project recipe request that holds the project's
// lock and has not begun: abandon gives the lock (and the user's rate
// limit slot) back.
type projectRecipeStart struct {
	caller    *projectRecipeCaller
	project   string
	uid       string
	sw        *statusWriter
	op        *Operation
	runCtx    context.Context
	cancelRun context.CancelCauseFunc
	scope     *projectScope
	// slot: the run's mutation slot is taken; handedOff: the runner owns
	// the lock; ended: abandon ran.
	slot, handedOff, ended bool
	// reviewed, for a Clean up sent with confirmRemove, are the steps the
	// user reviewed as removed (recipeExec.reviewed); nil otherwise.
	reviewed map[string]bool
}

func (st *projectRecipeStart) abandon() {
	if st.ended || st.handedOff {
		return
	}
	st.ended = true
	if st.slot {
		mutations.end()
	}
	releaseProjectLock(st.uid)
	st.cancelRun(nil)
	mutationLimiter.release(st.caller.rateLimitKey, st.caller.slot)
}

// lockProjectRecipe takes the project's lock for a project recipe run:
// the project's namespace UID read with the caller's token, then the lock
// (one action per project, one per user, none while a cluster operation
// runs). It answers the refusal itself.
func lockProjectRecipe(w http.ResponseWriter, r *http.Request, caller *projectRecipeCaller, project string) (*projectRecipeStart, bool) {
	uid, status, code, reason := projectStartProblem(caller.u, project, caller.admin)
	if reason != "" {
		mutationLimiter.release(caller.rateLimitKey, caller.slot)
		writeError(w, reason+" Nothing was changed.", status, code)
		return nil, false
	}
	scope := &projectScope{project: project, uid: uid, user: caller.user, token: caller.token, saToken: caller.saToken, starterAdmin: caller.admin}
	runCtx, cancelRun := context.WithCancelCause(context.WithoutCancel(r.Context()))
	st := &projectRecipeStart{caller: caller, project: project, uid: uid, runCtx: runCtx, cancelRun: cancelRun, scope: scope}
	st.sw = &statusWriter{ResponseWriter: w, path: r.URL.Path, user: caller.user, admin: caller.admin, bookkeeper: scope.bookkeeper(runCtx)}
	refusal := acquireProjectLock(uid, caller.user, func() *Operation {
		st.op = inflight.startProject("project-recipe", projectRecipeLabel, caller.user, project, uid, scope.bookkeeper(runCtx))
		inflight.update(st.op.ID, func(o *Operation) { o.freshBookkeeper, o.cancelNote = scope.bookkeeper, projectRecipeCancelNote })
		st.sw.opID = st.op.ID
		return st.op
	}, cancelRun)
	if refusal != nil {
		cancelRun(nil)
		mutationLimiter.release(caller.rateLimitKey, caller.slot)
		writeLockRefusal(st.sw, refusal)
		return nil, false
	}
	return st, true
}

// projectRecipeRefusal answers the steps of a run the caller may not run
// (each with why), refusing the whole run: the status and errorCode of the
// first, with every step's reason in problems. Nothing was changed.
func projectRecipeRefusal(u *cluster.Client, admin bool, spec types.ProjectRecipe, steps []cluster.RecipeStep, prior *types.RecipeRun) (int, string, []types.RecipeProblem) {
	var ids []string
	for _, s := range steps {
		ids = append(ids, s.Action)
	}
	// One review for every step: the verdict for any target, with each
	// target's own (a step that names one gets that one's).
	verdicts := projectActionVerdicts(u, admin, ids, spec.Project, nil)
	status, code := 0, ""
	var problems []types.RecipeProblem
	for _, s := range steps {
		v := verdictOf(verdicts, s.Action)
		if tv, ok := v.targets[s.Target]; ok && s.Target != "" {
			v = tv
		} else if s.Target != "" {
			// A target the capabilities do not offer (a model retired since
			// the run started): its own verdict, as the step's gate gives it,
			// never the action's over every target.
			v = verdictOf(projectActionVerdicts(u, admin, []string{s.Action}, spec.Project, stepTargets(s)), s.Action)
		}
		if v.reason == "" {
			continue
		}
		// A cluster-admin who resumes a user's run: a part they do not
		// set up themselves, which the run set up already, is skipped by
		// its check (the step's gate allows only that).
		if v.code == notForClusterAdminsCode && endedWellBefore(prior, s.ID) {
			continue
		}
		if status == 0 {
			status, code = v.status, v.code
		}
		problems = append(problems, types.RecipeProblem{Field: "steps", Message: s.Title + ": " + v.reason})
	}
	return status, code, problems
}

// stepTargets are what a project recipe's step chooses among its action's
// targets (cluster.RecipeStep.Target), nil for any.
func stepTargets(step cluster.RecipeStep) []string {
	if step.Target == "" {
		return nil
	}
	return []string{step.Target}
}

// endedWellBefore: step id of prior (a run resumed) succeeded or was found
// set up.
func endedWellBefore(prior *types.RecipeRun, id string) bool {
	if prior == nil {
		return false
	}
	return slices.ContainsFunc(prior.Steps, func(s types.RecipeRunStep) bool {
		return s.ID == id && (s.Status == types.RecipeStepSuccess || s.Status == types.RecipeStepSkipped)
	})
}

// beginProjectRecipe checks every step of spec is one the caller may run,
// begins the run (the lock entry's Begun, the record) and starts the
// runner: 202 with its ID, or the refusal, with the lock given back. prior
// is the run a resume continues (its ID, start and created parts kept),
// nil for a new one.
//
// owner is who the run belongs to: the caller of a new run, the recorded
// owner of a resume or a Clean up (a cluster-admin's runs with their token
// and is recorded as RunBy, the owner keeps the run).
//
// adopt, for a Clean up, records the creates its run left pending as this
// tool's (ResolvePendingParts with adopt), on spec, once every other
// refusal passed and before anything else is written; what it cannot tell
// refuses the Clean up (only those records may have changed then).
func beginProjectRecipe(w http.ResponseWriter, st *projectRecipeStart, spec types.ProjectRecipe, prior *types.RecipeRun, owner string, adopt func(*types.ProjectRecipe) map[string]string) {
	spec.Project, spec.ProjectUID = st.project, st.uid
	steps := projectRecipeSteps(spec)
	if len(steps) == 0 {
		st.abandon()
		writeError(w, "The project recipe has no step. Nothing was changed.", http.StatusBadRequest, "validation")
		return
	}
	// A resumed run that sets up a model retired since it started finishes
	// only over the tool's model of it already in the project (checked
	// before any step, with a step's read client: the user's token and the
	// ServiceAccount's bookkeeping, where the tool records its models).
	if prior != nil {
		ctx, cancel := context.WithTimeout(st.runCtx, recipeRecordTimeout)
		problem := projectRetiredModelProblem(cleanupReadClient(ctx, st.scope, st.caller.admin), spec)
		cancel()
		if problem != "" {
			st.abandon()
			writeRecipeRefusal(w, http.StatusConflict, "prerequisites", "The project recipe cannot run in "+st.project+" now. Nothing was changed.", []types.RecipeProblem{{Field: "model", Message: problem}}, nil)
			return
		}
	}
	if status, code, problems := projectRecipeRefusal(st.caller.u, st.caller.admin, spec, steps, prior); len(problems) > 0 {
		st.abandon()
		slog.Info("project recipe refused: a step may not run", "project", st.project, "steps", len(problems), "code", code)
		writeRecipeRefusal(w, status, code, fmt.Sprintf("The project recipe has steps you cannot run in %s now. Nothing was changed.", st.project), problems, nil)
		return
	}
	if slices.Contains(spec.Steps, cluster.RecipeStepPlayground) && !spec.Cleanup && (prior == nil || !endedWellBefore(prior, cluster.RecipeStepPlayground)) {
		ctx, cancel := context.WithTimeout(st.runCtx, recipeRecordTimeout)
		models, err := projectPlaygroundModels(st.scope.bookkeeper(ctx), st.caller.u.WithContext(ctx), st.project)
		cancel()
		switch {
		case err != nil:
			st.abandon()
			writeError(w, fmt.Sprintf("Cannot read the models the playground can use in %s. Nothing was changed; try again.", st.project), http.StatusServiceUnavailable, "prerequisites_unknown")
			return
		case !playgroundUsable(models):
			st.abandon()
			writeRecipeRefusal(w, http.StatusConflict, "prerequisites", "The project recipe has steps that cannot run in "+st.project+" now. Nothing was changed.",
				[]types.RecipeProblem{{Field: "steps", Message: "Playground: " + playgroundNeedsModelMessage}}, nil)
			return
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	run := &types.RecipeRun{
		ID: newOperationID(), OperationID: st.op.ID, BootID: bootID, Pod: os.Getenv("HOSTNAME"), User: owner,
		StartedAt: now, State: types.RecipeRunRunning, ProjectRecipe: &spec,
	}
	if owner != st.caller.user {
		run.RunBy = st.caller.user
	}
	state := cluster.RecipeState{}
	if prior != nil {
		run.ID, run.StartedAt, run.ResumedAt = prior.ID, prior.StartedAt, now
		for _, p := range prior.CreatedParts {
			state.AddCreated(p)
		}
		for _, p := range prior.PendingParts {
			state.AddPending(p)
		}
	}
	state.RunID = run.ID
	run.CreatedParts = slices.Clone(state.Created)
	run.PendingParts = slices.Clone(state.Pending)
	for _, s := range steps {
		typical, most := s.Seconds()
		run.Steps = append(run.Steps, types.RecipeRunStep{ID: s.ID, Title: s.Title, Status: types.RecipeStepPending, TypicalSeconds: typical, MaxSeconds: most})
	}
	if !mutations.begin() {
		st.abandon()
		w.Header().Set("Retry-After", "30")
		writeError(w, "The updater is restarting. No changes were made; retry once it is back.", http.StatusServiceUnavailable, "shutting_down")
		return
	}
	st.slot = true
	// What a refusal from here on says was changed: nothing, or, once
	// adopt ran, the records of the parts it took on.
	unchanged := "Nothing was changed"
	if adopt != nil {
		unchanged = "This tool may have taken on parts the last run made as its own; nothing was removed"
		if unresolved := adopt(&spec); len(unresolved) > 0 {
			st.abandon()
			w.Header().Set("Retry-After", "30")
			writeRecipeRefusal(w, http.StatusServiceUnavailable, "unknown", fmt.Sprintf("Cannot take on now some parts the last project recipe run in %s made. Nothing was removed; try again.", st.project), unresolvedProblems(spec, unresolved), nil)
			return
		}
		// The steps run on the parts as adopt confirmed them (their UIDs),
		// never on what was read before it.
		steps = projectRecipeSteps(spec)
	}
	name := "project recipe in " + st.project
	if spec.Cleanup {
		name = "Clean up of the project recipe in " + st.project
	}
	// The lock entry records Begun before the record says running, so a
	// process that dies from here on leaves an interrupted action.
	if err := beginProjectRecipeAction(st.op.ID, recipeTarget(name, 0, len(steps), nil)); err != nil {
		st.abandon()
		slog.Warn("project recipe not begun: its lock entry could not be written", "operation", st.op.ID, "error", err)
		w.Header().Set("Retry-After", strconv.Itoa(int(lockUnavailableRetryAfter.Seconds())))
		msg := lockUnavailableMessage
		if adopt != nil {
			msg = "Cannot verify that no other updater pod is running an operation (the operation lock could not be read or written). " + unchanged + "; try again."
		}
		writeError(w, msg, http.StatusServiceUnavailable, "lock_unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(st.runCtx, recipeRecordTimeout)
	err := saveProjectRecipeRun(st.scope.bookkeeper(ctx), run, true)
	cancel()
	if err != nil {
		st.abandon()
		if errors.Is(err, cluster.ErrProjectRecipeRunsFull) {
			writeError(w, fmt.Sprintf("The updater keeps the records of at most %d project recipe runs, and that many run now. %s; try again once one ended.", cluster.MaxProjectRecipeRuns, unchanged), http.StatusConflict, "records_full")
			return
		}
		slog.Warn("project recipe refused: its record cannot be written", "error", err)
		writeError(w, "Cannot record the project recipe run in the updater's operation ConfigMap. "+unchanged+"; try again.", http.StatusServiceUnavailable, "record_unavailable")
		return
	}
	rr := projectRunners.get(st.uid)
	done := make(chan struct{})
	rr.mu.Lock()
	rr.run, rr.opID, rr.running, rr.stop, rr.steps, rr.done = run, st.op.ID, true, false, nil, done
	rr.mu.Unlock()
	client := st.scope.userClient(st.runCtx)
	doneMessage := fmt.Sprintf("Every part you chose was set up in %s.", st.project)
	if spec.Cleanup {
		doneMessage = fmt.Sprintf("Removed what this recipe set up in %s.", st.project)
	}
	st.scope.cleanup = spec.Cleanup
	x := &recipeExec{
		runCtx: st.runCtx, cancelRun: st.cancelRun, opID: st.op.ID, user: st.caller.user,
		gate:   st.scope.sessionGate,
		client: client, newBookkeeper: st.scope.bookkeeper, state: state, steps: steps, done: done,
		rr: rr, name: name, kind: "project-recipe", doneMessage: doneMessage,
		saveRun: saveProjectRecipeRun, release: func() { releaseProjectLock(st.uid) }, project: st.scope, reviewed: st.reviewed,
		retire: func() { projectRunners.retire(st.uid, rr) }, written: copyRecipeRun(run),
	}
	verb := "Started"
	if prior != nil {
		verb = "Resumed"
	}
	slog.Info("project recipe run", "verb", verb, "run", run.ID, "project", st.project, "steps", len(steps), "cleanup", spec.Cleanup)
	st.handedOff = true
	go x.execute()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, types.RecipeRunAccepted{RunID: run.ID}, "project-recipe-run")
}

// unresolvedProblems are the steps of spec whose part cannot be told now,
// each with why (ResolvePendingParts).
func unresolvedProblems(spec types.ProjectRecipe, unresolved map[string]string) []types.RecipeProblem {
	var problems []types.RecipeProblem
	for _, s := range projectRecipeSteps(spec) {
		if why := unresolved[s.ID]; why != "" {
			problems = append(problems, types.RecipeProblem{Field: "steps", Message: s.Title + ": " + why + "."})
		}
	}
	return problems
}

// decodeProjectRecipeRun reads the body of a request that names a
// project's recorded run, and checks the project's name.
func decodeProjectRecipeRun(w http.ResponseWriter, r *http.Request, needRunID bool) (types.ProjectRecipeRunRequest, bool) {
	var req types.ProjectRecipeRunRequest
	if !decodeBody(w, r, pipelineServerBodyLimit, &req, false) {
		return req, false
	}
	if !validConfirmWorkbenches(req.ConfirmWorkbenches) {
		writeError(w, fmt.Sprintf("confirmWorkbenches maps at most %d workbench names to their UIDs", maxConfirmWorkbenches), http.StatusBadRequest, "validation")
		return req, false
	}
	if len(req.ConfirmRemove) > maxConfirmRemove || slices.ContainsFunc(req.ConfirmRemove, func(id string) bool { return len(id) > maxStepIDBytes }) {
		writeError(w, fmt.Sprintf("confirmRemove names at most %d steps", maxConfirmRemove), http.StatusBadRequest, "validation")
		return req, false
	}
	if !namespaceRegex.MatchString(req.Project) {
		writeError(w, "a valid project is required", http.StatusBadRequest, "validation")
		return req, false
	}
	if needRunID && !operationIDPattern.MatchString(req.RunID) {
		writeError(w, "the run's ID is required", http.StatusBadRequest, "validation")
		return req, false
	}
	return req, true
}

// HandleProjectRecipeRun starts a project recipe run in one of the
// caller's projects: 202 with its ID once it runs; 400 validation (a
// cluster step, an unknown one, a model not of the catalog), 403 or 409
// when a step may not run (every one named), 409 cluster_busy while
// another action runs in the project or the caller runs one.
var HandleProjectRecipeRun = withProjectRecipeAuth(func(w http.ResponseWriter, r *http.Request, username string) {
	var req types.ProjectRecipeRequest
	if !decodeBody(w, r, maxProjectRecipeRequestBytes, &req, false) {
		return
	}
	if !namespaceRegex.MatchString(req.Project) {
		writeError(w, "a valid project is required", http.StatusBadRequest, "validation")
		return
	}
	spec, problems := cluster.ValidateProjectRecipe(req)
	if len(problems) > 0 {
		writeRecipeRefusal(w, http.StatusBadRequest, "validation", "The project recipe is not valid. Nothing was changed.", problems, nil)
		return
	}
	caller, ok := projectRecipeGate(w, r, username, req.Project)
	if !ok {
		return
	}
	st, ok := lockProjectRecipe(w, r, caller, req.Project)
	if !ok {
		return
	}
	defer st.abandon()
	defer recoverOperation(w, "project-recipe-run")
	// A run replaces the project's record: never another member's that
	// they still have to resume or clean up.
	ctx, cancel := context.WithTimeout(st.runCtx, recipeRecordTimeout)
	prior, err := readProjectRecipeRun(st.scope.bookkeeper(ctx), st.uid)
	cancel()
	if err != nil {
		slog.Warn("project recipe: the run record cannot be read", "error", err)
		writeError(w, "Cannot read the recorded project recipe run. Nothing was changed.", http.StatusServiceUnavailable, "record_unavailable")
		return
	}
	if !caller.admin && blocksOthers(prior, caller.user) {
		writeError(w, otherRunMessage, http.StatusConflict, "other_members_run")
		return
	}
	slog.Info("mutation", "op", "project-recipe-run", "project", req.Project, "steps", spec.Steps)
	beginProjectRecipe(w, st, spec, nil, caller.user, nil)
})

// priorProjectRun reads the project's recorded run for a resume or a
// Clean up under the held lock, and answers why it cannot go on: none
// recorded, another one than runID, or one the caller did not start (and
// they are not a cluster-admin).
func priorProjectRun(w http.ResponseWriter, st *projectRecipeStart, runID, what string) (*types.RecipeRun, bool) {
	ctx, cancel := context.WithTimeout(st.runCtx, recipeRecordTimeout)
	prior, err := readProjectRecipeRun(st.scope.bookkeeper(ctx), st.uid)
	cancel()
	switch {
	case err != nil:
		slog.Warn("project recipe: the run record cannot be read", "error", err)
		writeError(w, "Cannot read the recorded project recipe run. Nothing was changed.", http.StatusServiceUnavailable, "record_unavailable")
	case prior == nil || prior.ProjectRecipe == nil:
		writeError(w, fmt.Sprintf("No project recipe run is recorded in %s. Nothing was changed.", st.project), http.StatusNotFound, "not_found")
	case prior.ID != runID:
		writeError(w, "The recorded run of this project is another one (another run started since). Reload, then try again. Nothing was changed.", http.StatusConflict, "conflict")
	case !st.caller.admin && prior.User != st.caller.user:
		writeError(w, fmt.Sprintf("Only who started this run, or a cluster-admin, can %s it. Nothing was changed.", what), http.StatusForbidden, cluster.ErrorCodeForbiddenForUser)
	default:
		return prior, true
	}
	return nil, false
}

// recordedSpec checks a recorded run's recipe again, as strictly as a
// request's: the record is not trusted more than a client.
func recordedSpec(rec types.ProjectRecipe) (types.ProjectRecipe, []types.RecipeProblem) {
	spec, problems := cluster.ValidateRecordedProjectRecipe(types.ProjectRecipeRequest{Project: rec.Project, Steps: rec.Steps, Model: rec.Model})
	if len(rec.ConfirmWorkbenches) > 0 {
		if !validConfirmWorkbenches(rec.ConfirmWorkbenches) {
			problems = append(problems, types.RecipeProblem{Field: "confirmWorkbenches", Message: "The recorded workbench confirmations are not valid."})
		}
		spec.ConfirmWorkbenches = maps.Clone(rec.ConfirmWorkbenches)
	}
	if rec.Cleanup {
		spec.Cleanup, spec.CleanupOf = true, rec.CleanupOf
		for _, p := range rec.Parts {
			if !slices.Contains(spec.Steps, p.Part) || !uidPattern.MatchString(p.UID) {
				problems = append(problems, types.RecipeProblem{Field: "parts", Message: "A recorded part is not one of the Clean up's steps, or has no valid UID."})
				break
			}
			spec.Parts = append(spec.Parts, p)
		}
		if len(rec.Samples) > 0 {
			if problem := cluster.ValidateMLflowSamplesRequest(types.MLflowSamplesRequest{Project: rec.Project, Action: "remove", Samples: rec.Samples}); problem != "" {
				problems = append(problems, types.RecipeProblem{Field: "samples", Message: problem})
			}
			spec.Samples = slices.Clone(rec.Samples)
		}
		for id, identity := range rec.SampleIdentities {
			if !slices.Contains(rec.Samples, id) || !sampleIdentityPattern.MatchString(identity) {
				problems = append(problems, types.RecipeProblem{Field: "sampleIdentities", Message: "A recorded sample identity is not one of the Clean up's samples, or is not valid."})
				break
			}
		}
		if len(rec.SampleIdentities) > 0 {
			spec.SampleIdentities = maps.Clone(rec.SampleIdentities)
		}
	}
	return spec, problems
}

// HandleProjectRecipeResume runs the project's recorded run again from its
// start, each step's check skipping what is set up: for whoever started it
// and for cluster-admins, with the caller's own token.
var HandleProjectRecipeResume = withProjectRecipeAuth(func(w http.ResponseWriter, r *http.Request, username string) {
	req, ok := decodeProjectRecipeRun(w, r, true)
	if !ok {
		return
	}
	caller, ok := projectRecipeGate(w, r, username, req.Project)
	if !ok {
		return
	}
	st, ok := lockProjectRecipe(w, r, caller, req.Project)
	if !ok {
		return
	}
	defer st.abandon()
	defer recoverOperation(w, "project-recipe-resume")
	prior, ok := priorProjectRun(w, st, req.RunID, "resume")
	if !ok {
		return
	}
	spec, problems := recordedSpec(*prior.ProjectRecipe)
	if len(problems) > 0 {
		writeRecipeRefusal(w, http.StatusUnprocessableEntity, "validation", "The recorded project recipe is not valid for this updater. Nothing was changed.", problems, nil)
		return
	}
	if prior.State == types.RecipeRunSucceeded {
		writeError(w, "The recorded run ended with every step done: there is nothing to resume. Nothing was changed.", http.StatusConflict, "already_done")
		return
	}
	slog.Info("mutation", "op", "project-recipe-resume", "project", req.Project, "run", prior.ID)
	beginProjectRecipe(w, st, spec, prior, prior.User, nil)
})

// HandleProjectRecipeCleanup removes what the project's recorded run
// created (cluster.ProjectRecipeCleanup), as a run of removal steps; a
// Clean up that did not end is resumed. For whoever started the run and
// for cluster-admins, with the caller's own token.
var HandleProjectRecipeCleanup = withProjectRecipeAuth(func(w http.ResponseWriter, r *http.Request, username string) {
	req, ok := decodeProjectRecipeRun(w, r, true)
	if !ok {
		return
	}
	if req.Preview {
		projectRecipeCleanupPreview(w, r, username, req)
		return
	}
	caller, ok := projectRecipeGate(w, r, username, req.Project)
	if !ok {
		return
	}
	st, ok := lockProjectRecipe(w, r, caller, req.Project)
	if !ok {
		return
	}
	defer st.abandon()
	defer recoverOperation(w, "project-recipe-cleanup")
	prior, ok := priorProjectRun(w, st, req.RunID, "clean up")
	if !ok {
		return
	}
	cleanup, found := cluster.ProjectRecipeCleanup(prior)
	if found && len(req.ConfirmWorkbenches) > 0 {
		cleanup.ConfirmWorkbenches = req.ConfirmWorkbenches
	}
	if !found {
		writeError(w, fmt.Sprintf("The last project recipe run in %s recorded nothing it created that Clean up removes. Nothing was changed.", req.Project), http.StatusConflict, "nothing_to_clean")
		return
	}
	// The recorded Clean up is checked first, then the parts a step left
	// pending that it made after all are read (the run's create-ids, the
	// objects as the steps read them); one that cannot be told now refuses
	// the Clean up, so the run's record (its evidence) stays for a Clean up
	// again. Nothing is written before every refusal: the creates are
	// recorded as this tool's (the run's own only, adopt) once the run is
	// about to begin.
	spec, problems := recordedSpec(cleanup)
	if len(problems) > 0 {
		writeRecipeRefusal(w, http.StatusUnprocessableEntity, "validation", "The recorded project recipe is not valid for this updater. Nothing was changed.", problems, nil)
		return
	}
	client := cleanupReadClient(st.runCtx, st.scope, st.caller.admin)
	// The read-only pass works on a copy: the UIDs it finds for parts not
	// taken on yet are provisional, and only adopt (under the lock, with
	// writes) confirms them in spec.
	provisional := spec
	provisional.Parts = slices.Clone(spec.Parts)
	unresolved, adoptable := resolveProjectRecipePending(client, prior, &provisional, false)
	if len(unresolved) > 0 {
		w.Header().Set("Retry-After", "30")
		writeRecipeRefusal(w, http.StatusServiceUnavailable, "unknown", fmt.Sprintf("Cannot check now whether the last project recipe run in %s made some of its parts. Nothing was changed; try again.", req.Project), unresolvedProblems(spec, unresolved), nil)
		return
	}
	// A Clean up the user reviewed (confirmRemove) removes nothing they
	// were not shown as removed: a part its preview skipped or left
	// unchanged that is removable now (MLflow back, say) refuses it, under
	// the lock and before anything is written; its steps check again as
	// they run (recipeExec.reviewed).
	if req.ConfirmRemove != nil {
		st.reviewed = make(map[string]bool, len(req.ConfirmRemove))
		for _, id := range req.ConfirmRemove {
			st.reviewed[id] = true
		}
		for _, s := range projectRecipeSteps(provisional) {
			if st.reviewed[s.ID] {
				continue
			}
			removes, _, err := cleanupStepRemoves(client, s, adoptable)
			if err != nil {
				w.Header().Set("Retry-After", "30")
				writeError(w, fmt.Sprintf("Cannot check now what Clean up would remove in %s (%s: %s). Nothing was changed; try again.", req.Project, s.Title, cluster.FactReadProblem(err)), http.StatusServiceUnavailable, "unknown")
				return
			}
			if removes {
				writeError(w, fmt.Sprintf("What Clean up would remove in %s changed since you reviewed it. Open Clean up again to review it. Nothing was changed.", req.Project), http.StatusConflict, "conflict")
				return
			}
		}
	}
	adopt := func(spec *types.ProjectRecipe) map[string]string {
		unresolved, _ := resolveProjectRecipePending(client, prior, spec, true)
		return unresolved
	}
	resumed := prior
	if !prior.ProjectRecipe.Cleanup {
		resumed = nil // a new run: the Clean up of prior
	}
	slog.Info("mutation", "op", "project-recipe-cleanup", "project", req.Project, "of", prior.ID, "steps", spec.Steps)
	beginProjectRecipe(w, st, spec, resumed, prior.User, adopt)
})

// projectRecipeCleanupPreview answers what Clean up of the project's
// recorded run would remove and leave unchanged now: the same checks as
// its steps, with the caller's client as a step's, under the same gate
// (the starter or a cluster-admin); it takes no lock and changes nothing.
func projectRecipeCleanupPreview(w http.ResponseWriter, r *http.Request, username string, req types.ProjectRecipeRunRequest) {
	caller, ok := projectRecipeCheck(w, r, username, req.Project)
	if !ok {
		return
	}
	uid, status, code, reason := projectStartProblem(caller.u, req.Project, caller.admin)
	if reason != "" {
		writeError(w, reason+" Nothing was read.", status, code)
		return
	}
	scope := &projectScope{project: req.Project, uid: uid, user: caller.user, token: caller.token, saToken: caller.saToken, starterAdmin: caller.admin}
	ctx, cancel := context.WithTimeout(r.Context(), recipeRecordTimeout)
	defer cancel()
	run, err := readProjectRecipeRun(scope.bookkeeper(ctx), uid)
	switch {
	case err != nil:
		writeError(w, "Cannot read the recorded project recipe run. Nothing was read.", http.StatusServiceUnavailable, "record_unavailable")
		return
	case run == nil || run.ProjectRecipe == nil || run.ID != req.RunID:
		writeError(w, "The recorded run of this project is another one, or none. Reload, then try again.", http.StatusConflict, "conflict")
		return
	case !caller.admin && run.User != username:
		writeError(w, "Only who started this run, or a cluster-admin, can clean it up.", http.StatusForbidden, cluster.ErrorCodeForbiddenForUser)
		return
	}
	c := cleanupReadClient(r.Context(), scope, caller.admin)
	out := types.ProjectRecipeCleanupPreview{Remove: []string{}}
	if spec, found := cluster.ProjectRecipeCleanup(run); found {
		unresolved, adoptable := resolveProjectRecipePending(c, run, &spec, false)
		for _, s := range projectRecipeSteps(spec) {
			if why := unresolved[s.ID]; why != "" {
				if out.Unresolved == nil {
					out.Unresolved = map[string]string{}
				}
				out.Unresolved[s.ID] = sanitizeRunText(why)
				continue
			}
			removes, reason, _ := cleanupStepRemoves(c, s, adoptable)
			if removes {
				out.Remove = append(out.Remove, s.ID)
			}
			// Removed in part (MLflow samples this tool cannot tell as the
			// run's), or left as it is: what it leaves unchanged, and why.
			if !removes || reason != "" {
				if out.Unchanged == nil {
					out.Unchanged = map[string]string{}
				}
				out.Unchanged[s.ID] = sanitizeRunText(reason)
			}
		}
	}
	writeJSON(w, out, "project-recipe-cleanup-preview")
}

// maxConfirmRemove bounds the steps a Clean up's confirmRemove names (a
// project recipe has far fewer), and maxStepIDBytes each step ID.
const (
	maxConfirmRemove = 32
	maxStepIDBytes   = 64
)

// cleanupStepRemoves reports whether Clean up's step s would remove
// something now, as its preview tells it: a part the run made that Clean
// up takes on first (adoptable), or one its check does not find done (or
// cannot check: err). reason is what its check says it leaves unchanged.
func cleanupStepRemoves(c *cluster.Client, s cluster.RecipeStep, adoptable []string) (removes bool, reason string, err error) {
	if slices.Contains(adoptable, s.ID) {
		return true, "", nil
	}
	chk, err := s.Check(c, &cluster.RecipeState{})
	if err != nil {
		return true, "", err
	}
	return !chk.Done, chk.Reason, nil
}

// projectRetiredModelProblem is cluster.ProjectRecipeRetiredModelProblem;
// tests replace it.
var projectRetiredModelProblem = cluster.ProjectRecipeRetiredModelProblem

// resolveProjectRecipePending is cluster.ProjectRecipeResolvePending; tests
// replace it.
var resolveProjectRecipePending = cluster.ProjectRecipeResolvePending

// cleanupReadClient is the client a Clean up's checks read with, as a
// step's: the user's token, the ServiceAccount's bookkeeping and facts, in
// the project's scope (a user's when they are not a cluster-admin).
func cleanupReadClient(ctx context.Context, scope *projectScope, admin bool) *cluster.Client {
	c := scope.userClient(ctx)
	sa := scope.bookkeeper(ctx)
	c.SetBookkeeping(sa)
	c.SetFacts(sa)
	c.SetProjectScope()
	if !admin {
		c.SetProjectUser(scope.uid)
	}
	return c
}

// HandleProjectRecipeStop asks the project's running run, in this updater
// pod, to stop after its step: for whoever started it and for
// cluster-admins. It takes no lock and changes nothing in the cluster.
var HandleProjectRecipeStop = withProjectRecipeAuth(func(w http.ResponseWriter, r *http.Request, username string) {
	w.Header().Set("X-Skip-Rate-Limit", "true")
	req, ok := decodeProjectRecipeRun(w, r, false)
	if !ok {
		return
	}
	caller, ok := projectRecipeCheck(w, r, username, req.Project)
	if !ok {
		return
	}
	uid, status, code, reason := projectStartProblem(caller.u, req.Project, caller.admin)
	if reason != "" {
		writeError(w, reason+" Nothing was changed.", status, code)
		return
	}
	if rr := projectRunners.lookup(uid); rr == nil || !rr.requestStopBy(username, caller.admin) {
		writeError(w, "No project recipe run of yours runs in this project in this updater process. Nothing was changed.", http.StatusConflict, "not_running")
		return
	}
	slog.Info("mutation", "op", "project-recipe-stop", "project", req.Project)
	writeJSON(w, map[string]any{"stopRequested": true}, "project-recipe-stop")
})

// HandleProjectRecipeStatus answers the project's last project recipe run
// (?project=; tier per-role): a user who is not a cluster-admin names one
// of their projects, checked with their token before anything is read
// with the ServiceAccount. Someone who did not start the run and is not a
// cluster-admin sees it without its user's name, and may not control it.
var HandleProjectRecipeStatus = withAuth(func(c *cluster.Client, w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	if !namespaceRegex.MatchString(project) {
		writeError(w, "a valid project is required", http.StatusBadRequest, "validation")
		return
	}
	admin, ok := requestRole(w, r)
	if !ok {
		return
	}
	user := resolveUsername(r)
	u := userReadClient(r.Context(), c, extractUserToken(r), user, admin)
	if !admin && !userProjectCheck(w, u, project, "Nothing was read.") {
		return
	}
	uid, status, code, reason := projectStartProblem(u, project, admin)
	if reason != "" {
		writeError(w, reason+" Nothing was read.", status, code)
		return
	}
	writeJSON(w, projectRecipeStatus(c, project, uid, user, admin), "project-recipe")
})

// projectRecipeStatus is the project's run: this process's while it runs
// it, otherwise the record, which is authoritative (none recorded: none),
// running in another pod while that pod holds the project's lock for the
// run's operation, otherwise interrupted. Who may not control the run sees
// its steps' titles, states and error codes only.
func projectRecipeStatus(c *cluster.Client, project, uid, user string, admin bool) types.ProjectRecipeStatus {
	out := types.ProjectRecipeStatus{Project: project, Steps: cluster.ProjectRecipeStepCatalog()}
	var local *types.RecipeRunStatus
	if rr := projectRunners.lookup(uid); rr != nil {
		local = rr.status()
	}
	st := types.RecipeRunStatus{}
	if local != nil && local.Running {
		st = *local
	} else {
		run, err := readProjectRecipeRun(c, uid)
		switch {
		case err != nil:
			slog.Debug("could not read the project recipe run record", "error", err)
			return out
		case run == nil:
			return out
		case run.BootID == bootID && local != nil && local.Run.ID == run.ID && local.Run.OperationID == run.OperationID:
			st = *local
		default:
			st.Run = run
			if run.State == types.RecipeRunRunning {
				rec, err := readOperationState(c)
				if err == nil && rec != nil {
					if l := rec.ProjectLocks[uid]; leaseHeldElsewhere(l) && l.BootID == run.BootID && l.ID == run.OperationID {
						st.Running, st.Remote, st.Ending = true, true, run.Ending
					} else {
						st.Interrupted = true
					}
				}
			}
		}
	}
	if st.Run == nil || st.Run.ProjectRecipe == nil {
		return out
	}
	run := copyRecipeRun(st.Run)
	// The pending creates' nonces stay in the record: no answer carries them.
	run.PendingParts = nil
	out.CanControl = admin || run.User == user
	out.Running, out.Remote, out.Interrupted = st.Running, st.Remote, st.Interrupted
	out.StopRequested, out.Ending = st.StopRequested, st.Ending
	// A cancel asked for in this pod shows at once, while the running step
	// finishes or reaches its next safe point (the loop records its ending
	// only when it next decides).
	out.CancelRequested = st.Running && !st.Remote && inflight.cancelRequest(run.OperationID) != nil
	out.BlockedByOtherRun = !admin && !st.Running && blocksOthers(run, user)
	if !out.CanControl {
		out.Run = memberView(run)
		return out
	}
	out.Run, out.Progress = run, st.Progress
	if !out.Running {
		out.Cleanup = cluster.ProjectRecipeCreatedSteps(st.Run)
	}
	return out
}

// memberView is what another member of the project sees of a run: its
// steps' IDs, titles, states and error codes, and the run's state and
// error code; no names, messages, times, pod, operation or parts.
func memberView(run *types.RecipeRun) *types.RecipeRun {
	out := &types.RecipeRun{ID: run.ID, State: run.State, ErrorCode: run.ErrorCode}
	if run.ProjectRecipe != nil {
		out.ProjectRecipe = &types.ProjectRecipe{Project: run.ProjectRecipe.Project, Steps: slices.Clone(run.ProjectRecipe.Steps), Cleanup: run.ProjectRecipe.Cleanup}
	}
	for _, s := range run.Steps {
		out.Steps = append(out.Steps, types.RecipeRunStep{ID: s.ID, Title: s.Title, Status: s.Status, ErrorCode: s.ErrorCode, TypicalSeconds: s.TypicalSeconds, MaxSeconds: s.MaxSeconds})
	}
	return out
}
