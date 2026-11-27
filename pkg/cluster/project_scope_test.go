package cluster

import (
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/workbench"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// A cluster-admin's workbench setup in a project recipe step (a client
// marked SetProjectScope) writes nothing outside the project on a hosted
// control plane: the internal registry's copy of the pull secret (in the
// applications namespace) is left to the Workbench tab, as for a project
// user. The same setup without the scope does try the copy.
func TestProjectScopedAdminWritesOnlyInTheProject(t *testing.T) {
	for _, scoped := range []bool{true, false} {
		f, c := newResourceFake(t)
		putWorkbenchCluster(t, f, true)
		f.putJSON("/apis/config.openshift.io/v1/infrastructures/cluster", `{"metadata":{"name":"cluster"},"status":{"controlPlaneTopology":"External"}}`)
		f.putJSON("/apis/dscinitialization.opendatahub.io/v2/dscinitializations/default-dsci", `{"metadata":{"name":"default-dsci"},"spec":{"applicationsNamespace":"redhat-ods-applications"}}`)
		u := userClientOf(c, fakeUserToken)
		if scoped {
			u.SetProjectScope()
		}
		if u.ProjectUser() {
			t.Fatal("the scope made the client a project user's")
		}
		var shown []string
		res, _ := RunWorkbench(u, types.WorkbenchRequest{Action: "setup", Project: "proj"}, func(e UpdateStepEvent) { shown = append(shown, e.Message) })
		noted := strings.Contains(strings.Join(append(shown, res.Message), " "), workbench.HostedPullCopyNote)
		var outside []string
		for _, m := range f.mutations() {
			if !strings.Contains(m, "/namespaces/proj/") {
				outside = append(outside, m)
			}
		}
		if scoped && (len(outside) > 0 || !noted) {
			t.Fatalf("project-scoped: writes outside the project %v, note shown %v (%s)", outside, noted, res.Message)
		}
		if !scoped && noted {
			t.Fatalf("without the scope a cluster-admin's setup skipped the registry copy: %s", res.Message)
		}
	}
}
