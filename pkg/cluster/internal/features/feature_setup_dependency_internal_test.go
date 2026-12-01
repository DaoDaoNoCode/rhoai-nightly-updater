package features

import (
	"slices"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
)

// Which operators KServe's dependency check names that Set up installs,
// and needs, is decided in one place (featureSetupFor): today every
// exposure installs Connectivity Link when it is named. Narrowed to
// cert-manager, a condition that names only Connectivity Link is neither
// planned, nor waited for, nor a reason not to end set up.
func TestDependencyInstalls_OnePlaceDecides(t *testing.T) {
	msg := "Red Hat Connectivity Link not installed"
	named := components.ParseMissingDependencies(msg)
	hasRHCL := func(ops []envkit.OperatorSpec) bool {
		return slices.ContainsFunc(ops, func(o envkit.OperatorSpec) bool { return o.ID == serving.RHCLOperator.ID })
	}
	for _, exposure := range []string{"", serving.ExposureInternal, serving.ExposureDefault} {
		fs := featureSetupFor("models", exposure)
		p := &featurePlan{fs: fs, dscName: "default-dsc", depStatus: "False", depMsg: msg}
		if !hasRHCL(withNamedDependencies(fs.operators, named, fs.dependencyInstalls)) || !p.needsAny(msg) {
			t.Errorf("%q: Connectivity Link named is not installed and needed", exposure)
		}
	}
	fs := featureSetupFor("models", serving.ExposureInternal)
	fs.dependencyInstalls = []envkit.OperatorSpec{certManagerOperator}
	p := &featurePlan{fs: fs, dscName: "default-dsc", depStatus: "False", depMsg: msg}
	if hasRHCL(withNamedDependencies(fs.operators, named, fs.dependencyInstalls)) || p.needsAny(msg) {
		t.Error("narrowed: Connectivity Link is still installed or needed")
	}
	if pt := dependencyPart(p); pt.State != "ready" {
		t.Errorf("narrowed: part %+v", pt)
	}
	// What this tool does not know stays needed, and what it names with
	// Connectivity Link too.
	if !p.needsAny("Some Operator not installed") || !p.needsAny("Red Hat Connectivity Link not installed; cert-manager operator not installed") || !p.needsAny("not met for another reason") {
		t.Error("narrowed: a needed mention is not needed")
	}
}
