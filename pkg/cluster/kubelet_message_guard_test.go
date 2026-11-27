package cluster

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// kubeletTextReaders are the files that decode a container's waiting or
// terminated message (directly, or through a type that does), or read
// events, each with why what it shows is safe. A kubelet's pull message
// and a pull's Failed event quote the registry's answer, which can carry a
// signed URL, so an image-pull one is shown only through rhoai.PullDetail,
// PullFailureWords, PullFailureNote or EventDetail
// (internal/rhoai/pull_error.go), or envkit.PodIssue.Words.
//
// The scan follows types and the functions that return them (a caller
// that only receives such a value, x := pkg.F(), is listed too); a value
// passed on further (mlflow_ready.go reads the state ApplyPodIssue wrote)
// is not.
var kubeletTextReaders = map[string]string{
	"../cluster/internal/catalog/bundle_unpack.go":                "a pull: rhoai.PullErrorKind only",
	"../cluster/internal/catalog/catalog_validation.go":           "PodPull.Summary: rhoai.PullFailureWords; QuayLoginRejected only matches (the robot's name is shown)",
	"../cluster/internal/components/diagnostics_pods.go":          "a pull: rhoai.PullDetail; LatestWarningEvent: rhoai.EventDetail; crash, config and scheduling messages are not a registry's answer",
	"../cluster/internal/dashdev/dashboard_operator.go":           "WaitingMessage of a pull: rhoai.PullDetail; a terminated message is the container's own",
	"../cluster/internal/diagnostics/diagnostics.go":              "pod issues reach the page through components.PodGroupProblem",
	"../cluster/internal/components/rollout.go":                   "components.ListPods: owners, phase and PodScheduled conditions only",
	"../cluster/internal/diagnostics/diagnostics_leftovers.go":    "components.ClassifyPod: the message of a crash loop or restarts only",
	"../cluster/internal/workbench/workbench_run.go":              "listProjectPods: names, labels and volumes only",
	"../cluster/internal/diagnostics/diagnostics_certificates.go": "messages and events are only matched for a Secret's name",
	"../cluster/internal/envkit/workload_pods.go":                 "PodIssue.Words: rhoai.PullFailureNote for a pull",
	"../cluster/internal/mlflow/mlflow.go":                        "envkit.ApplyPodIssue",
	"../cluster/internal/observability/observability_status.go":   "waiting reasons only; FailedMount events only matched",
	"../cluster/internal/serving/models.go":                       "a pull: rhoai.PullFailureWords; the newest event: rhoai.EventDetail; messages also matched (ManifestUnknown)",
	"../cluster/internal/storage/project_s3_run.go":               "envkit.PodIssue.Words",
	"../cluster/internal/storage/s3_migrate.go":                   "the pod issue: envkit.PodIssue.Words; the terminated message is the copy Job's own result",
	"../cluster/internal/storage/s3_storage.go":                   "envkit.PodIssue.Words and ApplyPodIssue",
	"../cluster/internal/workbench/workbench_reads.go":            "decodes only; workbench_status.go words it",
	"../cluster/internal/workbench/workbench_status.go":           "a pull: rhoai.PullFailureNote; other terminal reasons are not a registry's answer",
	"../cluster/project_actions.go":                               "names the events permission of the model preflight; reads none",
}

// kubeletMessageCarriers are the types that carry a kubelet's message
// without a JSON tag of their own ("dir.Type").
var kubeletMessageCarriers = []string{
	"../cluster/internal/envkit.PodIssue",
	"../cluster/internal/components.PodIssue",
	"../cluster/internal/catalog.PodPull",
}

const modulePkg = "github.com/juntwang/rhoai-nightly-updater/pkg/"

type guardFile struct {
	path    string
	dir     string
	file    *ast.File
	imports map[string]string // name -> dir
}

// TestKubeletMessagesAreReviewed fails when a file starts or stops
// decoding a container's waiting or terminated message, or reading events,
// so each such reader is checked for the rule above before it is added.
func TestKubeletMessagesAreReviewed(t *testing.T) {
	var files []guardFile
	fset := token.NewFileSet()
	err := filepath.WalkDir("..", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		files = append(files, newGuardFile(filepath.ToSlash(p), f))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	found := kubeletMessageReaders(files, kubeletMessageCarriers)
	for p := range found {
		if _, ok := kubeletTextReaders[p]; !ok {
			t.Errorf("%s decodes a kubelet message or reads events: show an image-pull one only through the helpers of internal/rhoai/pull_error.go, then list it in kubeletTextReaders with why it is safe", p)
		}
	}
	for p := range kubeletTextReaders {
		if !found[p] {
			t.Errorf("%s no longer decodes a kubelet message or reads events: remove it from kubeletTextReaders", p)
		}
	}
}

// The scan finds a message under a named struct, through a type that
// holds one, and in a caller that only receives one from a function.
func TestKubeletMessageReadersFixture(t *testing.T) {
	sources := map[string]string{
		"../x/a/types.go": `package a
type WaitingState struct{ Reason, Message string }
type Status struct {
	Waiting *WaitingState ` + "`json:\"waiting\"`" + `
}
type Plain struct{ Reason string }
`,
		"../x/a/inspect.go": `package a
func Inspect() (Status, error) { return Status{}, nil }
`,
		"../x/b/caller.go": `package b
import "github.com/juntwang/rhoai-nightly-updater/pkg/x/a"
func Show() string { s, _ := a.Inspect(); _ = s; return "" }
`,
		"../x/b/holder.go": `package b
import "github.com/juntwang/rhoai-nightly-updater/pkg/x/a"
type Holder struct{ S []a.Status }
`,
		"../x/b/clean.go": `package b
import "github.com/juntwang/rhoai-nightly-updater/pkg/x/a"
func Clean(p a.Plain) string { return p.Reason }
`,
	}
	fset := token.NewFileSet()
	var files []guardFile
	for p, src := range sources {
		f, err := parser.ParseFile(fset, p, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, newGuardFile(p, f))
	}
	found := kubeletMessageReaders(files, nil)
	want := map[string]bool{"../x/a/types.go": true, "../x/a/inspect.go": true, "../x/b/caller.go": true, "../x/b/holder.go": true}
	if !maps.Equal(found, want) {
		t.Fatalf("found %v, want %v", found, want)
	}
}

func newGuardFile(p string, f *ast.File) guardFile {
	g := guardFile{path: p, dir: path.Dir(p), file: f, imports: map[string]string{}}
	for _, im := range f.Imports {
		ip, _ := strconv.Unquote(im.Path.Value)
		if !strings.HasPrefix(ip, modulePkg) {
			continue
		}
		name := path.Base(ip)
		if im.Name != nil {
			name = im.Name.Name
		}
		g.imports[name] = "../" + strings.TrimPrefix(ip, modulePkg)
	}
	return g
}

// kubeletMessageReaders are the files that decode a kubelet's waiting or
// terminated message, hold or use a type that does (to a fixed point),
// call a function that returns one, or read events. carriers are more
// such types ("dir.Type").
func kubeletMessageReaders(files []guardFile, carriers []string) map[string]bool {
	// withMessage holds "dir.Type" of the named structs with a Message
	// field, for a waiting or terminated field of a named type.
	withMessage := map[string]bool{}
	for _, g := range files {
		ast.Inspect(g.file, func(n ast.Node) bool {
			if ts, ok := n.(*ast.TypeSpec); ok {
				if st, ok := ts.Type.(*ast.StructType); ok && structHasMessage(st) {
					withMessage[g.dir+"."+ts.Name.Name] = true
				}
			}
			return true
		})
	}
	named := func(g guardFile, expr ast.Expr) string {
		switch e := expr.(type) {
		case *ast.Ident:
			return g.dir + "." + e.Name
		case *ast.SelectorExpr:
			if x, ok := e.X.(*ast.Ident); ok && g.imports[x.Name] != "" {
				return g.imports[x.Name] + "." + e.Sel.Name
			}
		}
		return ""
	}
	decodes := func(g guardFile, field *ast.Field) bool {
		if field.Tag == nil {
			return false
		}
		tag, err := strconv.Unquote(field.Tag.Value)
		if err != nil {
			return false
		}
		name, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
		if name != "waiting" && name != "terminated" {
			return false
		}
		typ := field.Type
		if star, ok := typ.(*ast.StarExpr); ok {
			typ = star.X
		}
		if st, ok := typ.(*ast.StructType); ok {
			return structHasMessage(st)
		}
		return withMessage[named(g, typ)]
	}
	decoding := map[string]bool{}
	for _, carrier := range carriers {
		decoding[carrier] = true
	}
	var refers func(g guardFile, expr ast.Expr) bool
	refers = func(g guardFile, expr ast.Expr) bool {
		hit := false
		ast.Inspect(expr, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Field:
				// Only its type: a field's name is not a type.
				hit = hit || decodes(g, n) || refers(g, n.Type)
				return false
			case *ast.SelectorExpr:
				if decoding[named(g, n)] {
					hit = true
				}
				return false
			case *ast.Ident:
				if decoding[g.dir+"."+n.Name] {
					hit = true
				}
			}
			return !hit
		})
		return hit
	}
	for changed := true; changed; {
		changed = false
		for _, g := range files {
			ast.Inspect(g.file, func(n ast.Node) bool {
				ts, ok := n.(*ast.TypeSpec)
				if ok && !decoding[g.dir+"."+ts.Name.Name] && refers(g, ts.Type) {
					decoding[g.dir+"."+ts.Name.Name] = true
					changed = true
				}
				return true
			})
		}
	}
	// returning holds "dir.Func" of the functions that return such a type:
	// a caller that only receives the value (x := pkg.F()) reads it too.
	returning := map[string]bool{}
	for _, g := range files {
		for _, decl := range g.file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || fd.Type.Results == nil {
				continue
			}
			for _, r := range fd.Type.Results.List {
				if refers(g, r.Type) {
					returning[g.dir+"."+fd.Name.Name] = true
				}
			}
		}
	}
	found := map[string]bool{}
	for _, g := range files {
		ast.Inspect(g.file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.TypeSpec:
				return true
			case *ast.Field:
				if decodes(g, n) || refers(g, n.Type) {
					found[g.path] = true
				}
			case *ast.ValueSpec:
				if n.Type != nil && refers(g, n.Type) {
					found[g.path] = true
				}
			case *ast.CompositeLit:
				if n.Type != nil && refers(g, n.Type) {
					found[g.path] = true
				}
			case *ast.CallExpr:
				if returning[named(g, n.Fun)] {
					found[g.path] = true
				}
			case *ast.BasicLit:
				if s, err := strconv.Unquote(n.Value); n.Kind == token.STRING && err == nil && (s == "events" || strings.Contains(s, "/events")) {
					found[g.path] = true
				}
			}
			return true
		})
	}
	return found
}

func structHasMessage(st *ast.StructType) bool {
	for _, f := range st.Fields.List {
		for _, n := range f.Names {
			if n.Name == "Message" {
				return true
			}
		}
	}
	return false
}
