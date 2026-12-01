package features

import (
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
)

// Connectivity Link that KServe's dependency check names is installed for
// a model reached through a gateway or MaaS; for one reached inside the
// cluster it is a note (the part is ready). cert-manager is installed
// whatever the exposure. Every operator Set up waits for KServe to see is
// one it plans up front, for every exposure a request may name: nothing
// is left to install once KServe names it.
func TestDependencyInstalls_ByExposure(t *testing.T) {
	has := func(ops []envkit.OperatorSpec, id string) bool {
		return slices.ContainsFunc(ops, func(o envkit.OperatorSpec) bool { return o.ID == id })
	}
	for exposure, rhcl := range map[string]bool{"": false, serving.ExposureInternal: false, serving.ExposureDefault: true, serving.ExposureGateway: true, serving.ExposureMaaS: true} {
		if !serving.ValidExposure(exposure) {
			t.Fatalf("%q is not a valid exposure", exposure)
		}
		fs := featureSetupFor("models", exposure)
		if has(fs.operators, serving.RHCLOperator.ID) != rhcl || !has(fs.operators, serving.CertManagerOperator.ID) {
			t.Errorf("%q: operators %v", exposure, fs.operators)
		}
		for _, dep := range fs.dependencyInstalls {
			if !has(fs.operators, dep.ID) {
				t.Errorf("%q: Set up waits for %s but does not plan it", exposure, dep.ID)
			}
		}
	}
	for _, fs := range featureSetups {
		if fs.dependency != "" && fs.id != "models" {
			t.Errorf("%s has a dependency condition: its installs need the same check", fs.id)
		}
	}
	fs := featureSetupFor("models", serving.ExposureInternal)
	p := &featurePlan{fs: fs, dscName: "default-dsc"}
	setDep := func(msg string) {
		p.depStatus, p.depMsg = "False", msg
		p.dsc = rhoai.DSCRead{Object: map[string]any{"status": map[string]any{"conditions": []any{
			map[string]any{"type": serving.LLMDependenciesCondition, "status": "False", "message": msg}}}}}
	}
	setDep("Red Hat Connectivity Link not installed")
	if pt := dependencyPart(p); pt.State != "ready" || !strings.Contains(pt.Message, "models reached inside the cluster do not use it") {
		t.Errorf("part %+v", pt)
	}
	if note, manual := dependencyNote(p, p.dsc.Object); manual || !strings.HasPrefix(note, "KServe reports Red Hat Connectivity Link not installed;") {
		t.Errorf("note %q, manual %v", note, manual)
	}
	// What this tool does not install, or cannot read, is for a
	// cluster-admin: KServe's words, and that this tool does not block on it.
	for _, m := range []string{"Some Operator not installed", "Red Hat Connectivity Link subscription check failed: forbidden"} {
		setDep(m)
		if pt := dependencyPart(p); pt.State != "manual" || !strings.Contains(pt.Message, `KServe reports "`+m+`".`) || !strings.Contains(pt.Message, "does not block on it") {
			t.Errorf("%q: part %+v", m, pt)
		}
	}
}
