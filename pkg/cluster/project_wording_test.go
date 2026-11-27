package cluster

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strconv"
	"testing"
)

// The messages of the project actions and the project recipe reach users
// who are not cluster-admins (the user Environment page, the recipe
// card): they name things as the page shows them. No "recorded as this
// tool's" (say what that means: this tool still manages it, Delete
// removes it), no PVC or PersistentVolumeClaim (a storage volume). The
// check reads every string literal of the files that word those messages;
// a literal that is exactly a Kubernetes kind (an object's kind field) is
// not a message.
func TestProjectMessagesUsePlainWords(t *testing.T) {
	files := []string{
		"internal/storage/project_s3_run.go",
		"internal/storage/project_pipeline.go",
		"internal/workbench/workbench_run.go",
		"internal/serving/models_project.go",
		"internal/mlflow/samples_mlflow.go",
		"internal/recipe/recipe_project_steps.go",
		"../api/project_recipe.go",
		"../api/operation_cancel.go",
		"../api/recipe_runner.go",
		"internal/features/playground.go",
		"internal/record/pending_creates.go",
		"internal/record/user_records.go",
	}
	banned := regexp.MustCompile(`recorded as|\bPVCs?\b|PersistentVolumeClaim`)
	kinds := map[string]bool{"PersistentVolumeClaim": true}
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil || kinds[s] {
				return true
			}
			if m := banned.FindString(s); m != "" {
				t.Errorf("%s: a message says %q: %q", fset.Position(lit.Pos()), m, s)
			}
			return true
		})
	}
}
