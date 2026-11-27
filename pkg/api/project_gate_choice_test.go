package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
)

// fakeReviews makes the preflight answer as cluster.ReviewProjectActions
// does: a request deny matches is missing, one whose review fail matches
// is not checked (its review failed); each with its row's target.
func fakeReviews(env *projectGateEnv, deny, fail func(cluster.ProjectRequest) bool) {
	reviewProjectActions = func(_ *cluster.Client, ids []string, project, _ string) (map[string]cluster.ActionReview, error) {
		env.reviews++
		out := map[string]cluster.ActionReview{}
		for _, id := range ids {
			a, _ := cluster.ProjectActionByID(id)
			rv := cluster.ActionReview{}
			for _, r := range a.Requests {
				req := cluster.AccessRequest{Verb: r.Verb, Group: r.Group, Resource: r.Resource, Name: r.Name, Namespace: project}
				m := cluster.MissingPermission{Request: req, Text: cluster.MissingTextFor(req, r.Source, project), Source: r.Source, Target: r.Target}
				switch {
				case fail != nil && fail(r):
					rv.Unchecked = append(rv.Unchecked, m)
					rv.ReviewErr = errors.New("an access review with your token could not be made (HTTP 500)")
				case deny != nil && deny(r):
					rv.Missing = append(rv.Missing, m)
				}
			}
			out[id] = rv
		}
		return out, nil
	}
}

// serveAs posts body to path as user (a user of their own per request: the
// per-user limit of changes).
func serveAs(t *testing.T, user, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	Register(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, postJSON(t, path, "user:"+user, body))
	return w
}

// One access review that fails refuses only the actions, and the targets,
// whose runs need its request: they cannot be checked (fail closed, 503
// authorization_unavailable), the others keep their verdict, at the gate
// and in the capabilities alike. An answer with a failed review is not
// cached.
func TestFailedReviewRefusesOnlyWhatNeedsIt(t *testing.T) {
	env := newProjectGateEnv(t, roleEditor)
	// The review of "list pods" fails (the workbench's teardown and setup,
	// a model's deploy send it), and the one of patch on model qwen3-1-7b.
	fakeReviews(env, nil, func(r cluster.ProjectRequest) bool {
		return r.Verb == "list" && r.Resource == "pods" || r.Verb == "patch" && r.Name == "qwen3-1-7b"
	})
	w, caps := getCapabilities(t, "team-a")
	if w.Code != http.StatusOK {
		t.Fatalf("capabilities: %d %s", w.Code, w.Body.String())
	}
	for id, cp := range caps.Actions {
		a, _ := cluster.ProjectActionByID(id)
		needs := slices.ContainsFunc(a.Requests, func(r cluster.ProjectRequest) bool {
			return r.Verb == "list" && r.Resource == "pods" || r.Verb == "patch" && r.Name == "qwen3-1-7b"
		})
		switch {
		case !a.ForUsers:
		case needs && (cp.Allowed || cp.Code != "authorization_unavailable" || !strings.Contains(cp.Reason, "could not be made")):
			t.Errorf("%s needs a failed review: %+v", id, cp)
		case !needs && cp.Code == "authorization_unavailable":
			t.Errorf("%s needs no failed review, yet: %+v", id, cp)
		}
	}
	if cp := caps.Actions["workbench.stop"]; !cp.Allowed {
		t.Fatalf("the stop: %+v", cp)
	}
	// models.teardown sends no pods list: one model's failed patch review
	// does not concern it.
	if cp := caps.Actions["models.teardown"]; !cp.Allowed {
		t.Fatalf("a model's delete: %+v", cp)
	}
	// A model's deploy lists pods: every target is not told.
	if tv := caps.Actions["models.setup"].Targets["smollm2-135m-instruct"]; tv.Allowed || tv.Code != "authorization_unavailable" {
		t.Fatalf("a model's deploy: %+v", tv)
	}
	// The gate: the action that needs it refuses before it runs, the other
	// runs.
	w = serveAs(t, "u1", "/api/resources/workbench/stream", `{"action":"teardown","project":"team-a"}`)
	if w.Code != http.StatusServiceUnavailable || decodeError(t, w)["errorCode"] != "authorization_unavailable" || env.runs != 0 {
		t.Fatalf("the teardown: %d %s", w.Code, w.Body.String())
	}
	if w := serveAs(t, "u2", "/api/resources/workbench/stream", `{"action":"stop","project":"team-a"}`); w.Code != http.StatusOK || env.runs != 1 {
		t.Fatalf("the stop: %d %s", w.Code, w.Body.String())
	}
	// Not cached: the next read asks again.
	before := env.reviews
	getCapabilities(t, "team-a")
	if env.reviews == before {
		t.Fatal("an answer with a failed review was cached")
	}

	// Per target: only the model whose review failed is not told.
	fakeReviews(env, nil, func(r cluster.ProjectRequest) bool { return r.Verb == "delete" && r.Name == "qwen3-1-7b" })
	_, caps = getCapabilities(t, "team-a")
	cp := caps.Actions["models.teardown"]
	if cp.Allowed || cp.Code != "authorization_unavailable" || !cp.Targets["smollm2-135m-instruct"].Allowed || cp.Targets["qwen3-1-7b"].Code != "authorization_unavailable" {
		t.Fatalf("per model: %+v", cp)
	}
	if w := serveAs(t, "u3", "/api/resources/models/project/stream", `{"action":"teardown","project":"team-a","model":"smollm2-135m-instruct"}`); w.Code != http.StatusOK {
		t.Fatalf("another model's delete: %d %s", w.Code, w.Body.String())
	}
	if w := serveAs(t, "u4", "/api/resources/models/project/stream", `{"action":"teardown","project":"team-a","model":"qwen3-1-7b"}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("the model's delete: %d %s", w.Code, w.Body.String())
	}
}
