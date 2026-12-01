package cluster

import (
	"net/http"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/features"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Set up patches only the DataScienceCluster its check reviewed (ownership,
// GitOps, component states). One replaced under the same name since then
// (a new UID) is refused before its values are recorded or it is patched,
// whether it is replaced before the first read of the write loop or
// between a conflict and its retry.
func TestPrerequisites_DoesNotAdoptAReplacedDSC(t *testing.T) {
	replace := func(pc *prereqCluster) {
		pc.f.putJSON(tDSC, `{"metadata":{"uid":"replacement","resourceVersion":"100"},"spec":{"components":{
			"aipipelines":{"managementState":"Removed"},"mlflowoperator":{"managementState":"Removed"},
			"kserve":{"managementState":"Removed"},"ogx":{"managementState":"Removed"},"dashboard":{"managementState":"Removed"}}}}`)
	}
	when := map[string]func(r *http.Request) bool{
		// The dry runs are the last requests before the write loop reads it.
		"before the first read": func(r *http.Request) bool {
			return r.Method == http.MethodPatch && r.URL.Path == tDSC && r.URL.Query().Get("dryRun") != ""
		},
		// The bound patch answers 409; the retry reads the replacement.
		"between a conflict and its retry": func(r *http.Request) bool {
			return r.Method == http.MethodPatch && r.URL.Path == tDSC && r.URL.Query().Get("dryRun") == ""
		},
	}
	runs := map[string]func(t *testing.T, pc *prereqCluster) *types.OperationResponse{
		"one feature": func(t *testing.T, pc *prereqCluster) *types.OperationResponse {
			res, _ := runPrereqs(t, pc.c, "pipelines")
			return res
		},
		"a set": func(t *testing.T, pc *prereqCluster) *types.OperationResponse {
			res, _ := runPrereqSet(t, pc.c, []features.SetItem{{Feature: "pipelines"}})
			return res
		},
	}
	for wname, match := range when {
		for rname, run := range runs {
			t.Run(wname+"/"+rname, func(t *testing.T) {
				pc := newPrereqCluster(t)
				replaced, before := false, 0
				pc.f.beforeRequest = func(r *http.Request) {
					if !replaced && match(r) {
						replaced, before = true, recordWrites(pc.f)
						replace(pc)
					}
				}
				res := run(t, pc)
				if !replaced {
					t.Fatal("the DataScienceCluster was never replaced")
				}
				if res.Success || res.ErrorCode != "conflict" {
					t.Fatalf("setup: %+v", res)
				}
				if got := componentState(pc.f, "aipipelines"); got != "Removed" {
					t.Fatalf("the replacement was patched: aipipelines %s", got)
				}
				// One feature records the values it reads right before its
				// patches: none read after the replacement.
				if rname == "one feature" {
					if n := recordWrites(pc.f) - before; n != 0 {
						t.Fatalf("recorded the replacement's values (%d record writes)", n)
					}
				}
			})
		}
	}
}
