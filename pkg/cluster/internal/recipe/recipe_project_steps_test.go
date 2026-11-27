package recipe

import (
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// A project recipe's steps are put in run order and chained one after the
// other; the model is the catalog's name; each step carries its project
// action, and the model step its target.
func TestProjectRecipe_OrderActionsAndModel(t *testing.T) {
	spec, problems := ValidateProjectRecipe(types.ProjectRecipeRequest{Project: "p", Steps: []string{"playground", "model", "project-s3", "workbench", "project-pipeline-server", "mlflow-samples"}})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	if !slices.Equal(spec.Steps, projectStepOrder) {
		t.Fatalf("order %v", spec.Steps)
	}
	def, _ := serving.CatalogEntry("")
	if spec.Model != def.Name {
		t.Fatalf("model %q, want the catalog's default %q", spec.Model, def.Name)
	}
	steps := ProjectSteps(spec)
	for i, s := range steps {
		if s.Action != projectStepDefs[s.ID].setup || s.Check == nil || s.Run == nil {
			t.Errorf("step %s: action %q", s.ID, s.Action)
		}
		if i > 0 && !slices.Equal(s.After, []string{steps[i-1].ID}) {
			t.Errorf("step %s comes after %v", s.ID, s.After)
		}
		if typical, most := s.Seconds(); typical <= 0 || most > 15*60 {
			t.Errorf("step %s: %d/%d seconds", s.ID, typical, most)
		}
	}
	if m := steps[3]; m.ID != StepModel || m.Target != def.Name {
		t.Fatalf("model step %+v", m)
	}
	spec.Cleanup = true
	removals := ProjectSteps(spec)
	if removals[0].ID != StepMLflowSamples || removals[0].Action != "mlflow-samples.remove" || !strings.HasPrefix(removals[0].Title, "Remove") {
		t.Fatalf("first removal %+v", removals[0])
	}
}

// What a project recipe refuses: no step, a step twice, a cluster step
// (named as such), an unknown one, a model not of the catalog, a model
// without the model step.
func TestProjectRecipe_Validation(t *testing.T) {
	for _, c := range []struct {
		req  types.ProjectRecipeRequest
		want string
	}{
		{types.ProjectRecipeRequest{Project: "p"}, "at least one step"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"workbench", "workbench"}}, "twice"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"kueue"}}, "cluster step"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"s3"}}, "shared S3 storage"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"gateway"}}, "not a step of a project recipe"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"model"}, Model: "gpt-9"}, "not a model"},
		{types.ProjectRecipeRequest{Project: "p", Steps: []string{"workbench"}, Model: "qwen3-1-7b"}, "model step is not chosen"},
	} {
		_, problems := ValidateProjectRecipe(c.req)
		if len(problems) == 0 || !strings.Contains(problems[0].Message, c.want) {
			t.Errorf("%+v: %v, want %q", c.req, problems, c.want)
		}
	}
	// Every step of an environment recipe is a cluster step here.
	for id := range clusterStepNames {
		if _, ok := projectStepDefs[id]; ok {
			t.Errorf("%s is both a cluster and a project step", id)
		}
	}
}

// Clean up removes what the run created only (its created parts: the
// samples it added by ID), and a Clean up that did not end is run again.
func TestProjectRecipe_Cleanup(t *testing.T) {
	run := &types.RecipeRun{ID: "r1", ProjectRecipe: &types.ProjectRecipe{Project: "p", ProjectUID: "u", Steps: []string{"project-s3", "workbench", "mlflow-samples"}},
		CreatedParts: []types.RecipeCreatedPart{{Part: "workbench"}, {Part: "mlflow-samples:training"}, {Part: "maas-platform"}}}
	spec, ok := ProjectCleanup(run)
	if !ok || !spec.Cleanup || spec.CleanupOf != "r1" || !slices.Equal(spec.Steps, []string{"workbench", "mlflow-samples"}) || !slices.Equal(spec.Samples, []string{"training"}) {
		t.Fatalf("clean up %+v %v", spec, ok)
	}
	cleanup := &types.RecipeRun{ID: "r2", ProjectRecipe: &spec, Steps: []types.RecipeRunStep{{ID: "mlflow-samples", Status: types.RecipeStepSuccess}, {ID: "workbench", Status: types.RecipeStepFailed}}}
	again, ok := ProjectCleanup(cleanup)
	if !ok || !slices.Equal(again.Steps, []string{"workbench"}) || again.CleanupOf != "r1" {
		t.Fatalf("again %+v %v", again, ok)
	}
	cleanup.Steps[1].Status = types.RecipeStepSuccess
	if _, ok := ProjectCleanup(cleanup); ok {
		t.Fatal("a clean up that succeeded offers another")
	}
	if _, ok := ProjectCleanup(&types.RecipeRun{ProjectRecipe: &types.ProjectRecipe{Steps: []string{"workbench"}}}); ok {
		t.Fatal("a run that created nothing offers a clean up")
	}
}
