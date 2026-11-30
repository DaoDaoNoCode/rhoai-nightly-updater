package recipe

import (
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

const withModels = latest + "  project: {mode: create, name: demo}\n  features: {models: {enabled: true%s}}\n"

func modelsSource(model string) string {
	extra := ""
	if model != "" {
		extra = ", model: " + model
	}
	return source(strings.Replace(withModels, "%s", extra, 1))
}

// A new run refuses a retired model with a plain message (no silent
// substitution) and records the default it resolves an empty model to; a
// recorded run (Resume) keeps its retired model, and an empty model in a
// run recorded before 5.0.0 is that time's default, Qwen2.5.
func TestValidate_RetiredModels(t *testing.T) {
	_, problems := Validate([]byte(modelsSource("qwen3-1-7b")))
	if len(problems) != 1 || problems[0].Field != "spec.features.models.model" || !strings.Contains(problems[0].Message, "was retired from this tool's model catalog") ||
		!strings.Contains(problems[0].Message, "leave the model out for the default (qwen35-0-8b)") {
		t.Fatalf("new run of a retired model: %+v", problems)
	}
	r, problems := Validate([]byte(modelsSource("")))
	if len(problems) != 0 || r.Spec.Features.Models.Model != "qwen35-0-8b" || modelName(r) != "qwen35-0-8b" {
		t.Fatalf("new run of the default: %q %+v", r.Spec.Features.Models.Model, problems)
	}
	r, problems = ValidateRecorded([]byte(modelsSource("qwen3-1-7b")))
	if len(problems) != 0 || modelName(r) != "qwen3-1-7b" {
		t.Fatalf("recorded run of a retired model: %q %+v", modelName(r), problems)
	}
	r, problems = ValidateRecorded([]byte(modelsSource("")))
	if len(problems) != 0 || r.Spec.Features.Models.Model != "qwen25-05b-instruct" {
		t.Fatalf("recorded run from before 5.0.0: %q %+v", r.Spec.Features.Models.Model, problems)
	}
	// A recorded state from before 5.0.0 that names no model: its steps act
	// on Qwen2.5, not on today's default.
	old := types.EnvironmentRecipe{}
	old.Spec.Features.Models.Enabled = true
	if modelName(old) != "qwen25-05b-instruct" || modelTitle(old) != "Model Qwen2.5 0.5B Instruct (CPU)" {
		t.Fatalf("pre-upgrade run: %q %q", modelName(old), modelTitle(old))
	}
}

// A project recipe's new run refuses a retired model; its recorded run
// (Resume, Clean up) still takes it.
func TestValidateProjectRecipe_RetiredModels(t *testing.T) {
	req := types.ProjectRecipeRequest{Project: "team-a", Steps: []string{StepModel}, Model: "granite-embedding-125m-english"}
	if _, problems := ValidateProjectRecipe(req); len(problems) != 1 || problems[0].Field != "model" || !strings.Contains(problems[0].Message, "was retired") {
		t.Fatalf("new run: %+v", problems)
	}
	if spec, problems := ValidateRecordedProjectRecipe(req); len(problems) != 0 || spec.Model != "granite-embedding-125m-english" {
		t.Fatalf("recorded run: %+v %+v", spec, problems)
	}
	if spec, problems := ValidateProjectRecipe(types.ProjectRecipeRequest{Project: "team-a", Steps: []string{StepModel}}); len(problems) != 0 || spec.Model != "qwen35-0-8b" {
		t.Fatalf("the default: %+v %+v", spec, problems)
	}
}
