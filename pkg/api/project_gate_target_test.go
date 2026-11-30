package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// denyModelPatch makes the preflight deny patch on the LLMInferenceService
// of each model named, and nothing else, as an access review would.
func denyModelPatch(names ...string) {
	reviewProjectActions = func(_ *cluster.Client, ids []string, project, _ string, _ []string) (map[string]cluster.ActionReview, error) {
		out := map[string]cluster.ActionReview{}
		for _, id := range ids {
			a, _ := cluster.ProjectActionByID(id)
			rv := cluster.ActionReview{}
			for _, r := range a.Requests {
				if r.Verb == "patch" && slices.Contains(names, r.Name) {
					req := cluster.AccessRequest{Verb: r.Verb, Group: r.Group, Resource: r.Resource, Name: r.Name, Namespace: project}
					rv.Missing = append(rv.Missing, cluster.MissingPermission{Request: req, Text: cluster.MissingTextFor(req, r.Source, project), Source: r.Source, Target: r.Target})
				}
			}
			out[id] = rv
		}
		return out, nil
	}
}

// A model's deploy needs the permissions on that model only: one missing
// on another catalog model does not refuse it; one missing on it refuses
// with that model alone and who grants it once; a request without a model
// is the catalog's default, scoped the same way.
func TestModelPreflightIsScopedToTheRequestedModel(t *testing.T) {
	env := newProjectGateEnv(t, roleEditor)
	const path = "/api/resources/models/project/stream"
	def := cluster.ProjectModelTarget(types.ProjectModelRequest{})
	if def == "" || def == "smollm2-135m-instruct" {
		t.Fatalf("the catalog's default is %q", def)
	}

	denyModelPatch("smollm2-135m-instruct")
	w := serveProjectAction(t, path, `{"action":"setup","project":"team-a","model":"smollm2-135m-instruct"}`)
	msg, _ := decodeError(t, w)["error"].(string)
	if w.Code != http.StatusForbidden || !strings.Contains(msg, "patch llminferenceservices.serving.kserve.io smollm2-135m-instruct") || strings.Count(msg, "edit role") != 1 || strings.Contains(msg, def) || env.runs != 0 {
		t.Fatalf("denied on the model: %d %q", w.Code, msg)
	}

	denyModelPatch(def)
	w = serveProjectAction(t, path, `{"action":"setup","project":"team-a"}`)
	msg, _ = decodeError(t, w)["error"].(string)
	if w.Code != http.StatusForbidden || !strings.Contains(msg, def) || env.runs != 0 {
		t.Fatalf("no model named, the default denied: %d %q", w.Code, msg)
	}

	denyModelPatch("qwen35-2b", def)
	w = serveProjectAction(t, path, `{"action":"setup","project":"team-a","model":"smollm2-135m-instruct"}`)
	if w.Code != http.StatusOK || env.runs != 1 {
		t.Fatalf("denied on other models only: %d %s", w.Code, w.Body.String())
	}
}

// The capabilities' answer per model is the gate's answer for a request
// naming that model, from the same reviews: with one model allowed and the
// others denied, each target's answer (allowed, or refused with what it
// misses) is what the gate answers its deploy and its delete. The answer
// for the action as a whole stays as it was (refused while any model is).
func TestCapabilityTargetsMatchTheGate(t *testing.T) {
	env := newProjectGateEnv(t, roleEditor)
	const allowed = "smollm2-135m-instruct"
	// Setup and teardown take every catalog model, the retired ones too
	// (set up again only in place, over the tool's own model of it).
	setupTargets, targets := cluster.ProjectActionTargets("models.setup"), cluster.ProjectActionTargets("models.teardown")
	if !slices.Contains(setupTargets, allowed) || !slices.Contains(setupTargets, "qwen3-1-7b") || !slices.Equal(setupTargets, targets) {
		t.Fatalf("targets: setup %v, teardown %v", setupTargets, targets)
	}
	var denied []string
	for _, m := range targets {
		if m != allowed {
			denied = append(denied, m)
		}
	}
	// The user may patch and delete the allowed model only.
	reviewProjectActions = func(_ *cluster.Client, ids []string, project, _ string, _ []string) (map[string]cluster.ActionReview, error) {
		env.reviews++
		out := map[string]cluster.ActionReview{}
		for _, id := range ids {
			a, _ := cluster.ProjectActionByID(id)
			rv := cluster.ActionReview{}
			for _, r := range a.Requests {
				if (r.Verb == "patch" || r.Verb == "delete") && slices.Contains(denied, r.Name) {
					req := cluster.AccessRequest{Verb: r.Verb, Group: r.Group, Resource: r.Resource, Name: r.Name, Namespace: project}
					rv.Missing = append(rv.Missing, cluster.MissingPermission{Request: req, Text: cluster.MissingTextFor(req, r.Source, project), Source: r.Source, Target: r.Target})
				}
			}
			out[id] = rv
		}
		return out, nil
	}
	w, caps := getCapabilities(t, "team-a")
	if w.Code != http.StatusOK {
		t.Fatalf("capabilities: %d %s", w.Code, w.Body.String())
	}
	n := 0
	for _, tc := range []struct {
		id, action string
		targets    []string
	}{{"models.setup", "setup", setupTargets}, {"models.teardown", "teardown", targets}} {
		targets := tc.targets
		cp := caps.Actions[tc.id]
		if cp.Allowed || cp.Code != missingPermissionsCode || len(cp.Targets) != len(targets) {
			t.Fatalf("%s as a whole: %+v", tc.id, cp)
		}
		for _, m := range targets {
			got, ok := cp.Targets[m]
			if !ok {
				t.Fatalf("%s: no answer for %s", tc.id, m)
			}
			// A user of their own per request: the per-user limit of changes.
			n++
			gate := httptest.NewRecorder()
			mux := http.NewServeMux()
			Register(mux)
			mux.ServeHTTP(gate, postJSON(t, "/api/resources/models/project/stream", fmt.Sprintf("user:u%d", n), `{"action":"`+tc.action+`","project":"team-a","model":"`+m+`"}`))
			switch {
			case got.Allowed != (gate.Code == http.StatusOK) || got.Allowed != (m == allowed):
				t.Errorf("%s %s: capability %+v, gate %d %s", tc.id, m, got, gate.Code, gate.Body.String())
			case !got.Allowed:
				body := decodeError(t, gate)
				var gateMissing []string
				for _, x := range body["missing"].([]any) {
					gateMissing = append(gateMissing, x.(string))
				}
				if body["errorCode"] != got.Code || !slices.Equal(gateMissing, got.Missing) || body["error"] != got.Reason+" Nothing was changed." || strings.Count(got.Reason, m) != 1 {
					t.Errorf("%s %s: capability %+v, gate %v", tc.id, m, got, body)
				}
			}
		}
	}
}

// Setting up a retired model again in place (models.setup naming it) passes
// the same gate as any project model setup: an editor's runs, a viewer's
// is refused with what is missing, before anything runs.
func TestProjectModelSetupOfARetiredModelPerRole(t *testing.T) {
	const body = `{"action":"setup","project":"team-a","model":"qwen25-05b-instruct"}`
	for role, want := range map[string]int{roleEditor: http.StatusOK, roleProjectAdmin: http.StatusOK, roleViewer: http.StatusForbidden} {
		t.Run(role, func(t *testing.T) {
			env := newProjectGateEnv(t, role)
			w := serveProjectAction(t, "/api/resources/models/project/stream", body)
			if w.Code != want || (want == http.StatusOK) != (env.runs == 1) {
				t.Fatalf("%d (runs %d) %s", w.Code, env.runs, w.Body.String())
			}
			if want != http.StatusOK && decodeError(t, w)["errorCode"] != missingPermissionsCode {
				t.Fatalf("refusal %s", w.Body.String())
			}
		})
	}
}
