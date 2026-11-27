package cluster

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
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
// The scan follows types, not values: a file that only receives such a
// value from a call (x := pkg.F()) is not listed; the callers below were
// checked by hand (diagnostics_leftovers.go reads crash-loop messages
// only, mlflow_ready.go the state ApplyPodIssue wrote).
var kubeletTextReaders = map[string]string{
	"../cluster/internal/catalog/bundle_unpack.go":                "a pull: rhoai.PullErrorKind only",
	"../cluster/internal/catalog/catalog_validation.go":           "PodPull.Summary: rhoai.PullFailureWords; QuayLoginRejected only matches (the robot's name is shown)",
	"../cluster/internal/components/diagnostics_pods.go":          "a pull: rhoai.PullDetail; LatestWarningEvent: rhoai.EventDetail; crash, config and scheduling messages are not a registry's answer",
	"../cluster/internal/dashdev/dashboard_operator.go":           "WaitingMessage of a pull: rhoai.PullDetail; a terminated message is the container's own",
	"../cluster/internal/diagnostics/diagnostics.go":              "pod issues reach the page through components.PodGroupProblem",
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
		g := guardFile{path: filepath.ToSlash(p), dir: filepath.ToSlash(filepath.Dir(p)), file: f, imports: map[string]string{}}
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
		files = append(files, g)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// decoding holds "dir.Type" of the named types that decode a message,
	// to a fixed point (a type holding such a type decodes one too).
	decoding := map[string]bool{}
	for _, carrier := range kubeletMessageCarriers {
		decoding[carrier] = true
	}
	var refers func(g guardFile, expr ast.Expr) bool
	refers = func(g guardFile, expr ast.Expr) bool {
		hit := false
		ast.Inspect(expr, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Field:
				// Only its type: a field's name is not a type.
				hit = hit || decodesKubeletMessage(n) || refers(g, n.Type)
				return false
			case *ast.SelectorExpr:
				if x, ok := n.X.(*ast.Ident); ok && g.imports[x.Name] != "" && decoding[g.imports[x.Name]+"."+n.Sel.Name] {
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
	found := map[string]bool{}
	for _, g := range files {
		ast.Inspect(g.file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.TypeSpec:
				return true
			case *ast.Field:
				if refers(g, n.Type) {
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
			case *ast.BasicLit:
				if s, err := strconv.Unquote(n.Value); n.Kind == token.STRING && err == nil && (s == "events" || strings.Contains(s, "/events")) {
					found[g.path] = true
				}
			}
			return true
		})
	}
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

// decodesKubeletMessage: a struct field tagged json:"waiting" or
// json:"terminated" whose own struct has a Message field.
func decodesKubeletMessage(field *ast.Field) bool {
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
	st, ok := typ.(*ast.StructType)
	if !ok {
		return false
	}
	for _, f := range st.Fields.List {
		for _, n := range f.Names {
			if n.Name == "Message" {
				return true
			}
		}
	}
	return false
}
