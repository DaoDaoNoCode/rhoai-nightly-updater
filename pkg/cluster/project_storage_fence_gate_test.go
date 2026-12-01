package cluster

import (
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// rc.1: the pipeline server's gate on project storage checks the fence's
// rules too, not only who owns the NetworkPolicy. A policy widened in
// place keeps its UID (and this tool's record of it); one whose rules
// cannot be checked is not a verified fence either. Then the status shows
// the fence problem, does not offer the pipeline server, and its setup
// refuses: one decision for both.
func TestProjectStorageServesOnlyBehindItsFence(t *testing.T) {
	for name, change := range map[string]func(f *resourceFake){
		"widened in place": func(f *resourceFake) {
			path := psPolicies + "/" + storage.ProjectS3NetworkPolicy
			f.put(path, mergeMeta(f.get(path), map[string]any{"spec": map[string]any{"podSelector": map[string]any{}, "ingress": []any{map[string]any{}}}}))
		},
		"rules cannot be checked": func(f *resourceFake) {
			// RHOAI's applications namespace, which the rules name, is unknown.
			f.deleteObject(dsciV2List + "/default-dsci")
			rhoai.NamespacesCache.Purge()
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, u := newProjectStorageEnv(t)
			if res := runPS(t, u, types.ProjectStorageRequest{Project: "proj", Action: "setup"}); !res.Success {
				t.Fatalf("setup %+v", res)
			}
			uid := f.get(psPolicies + "/" + storage.ProjectS3NetworkPolicy)["metadata"].(map[string]any)["uid"]
			change(f)
			if got := f.get(psPolicies + "/" + storage.ProjectS3NetworkPolicy)["metadata"].(map[string]any)["uid"]; got != uid {
				t.Fatalf("the policy was replaced (%v -> %v), not changed in place", uid, got)
			}
			st := GetProjectStorageStatus(u, "proj")
			if st.NetworkPolicyProblem == "" || st.ReadyForPipelineServer {
				t.Fatalf("status: fence problem %q, ready for a pipeline server %v", st.NetworkPolicyProblem, st.ReadyForPipelineServer)
			}
			before := len(writesOf(f))
			res := runPP(t, u, types.ProjectPipelineServerRequest{Project: "proj", Action: "setup"})
			if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, storage.ProjectS3NetworkPolicy) {
				t.Fatalf("pipeline server setup: %+v", res)
			}
			if w := writesOf(f)[before:]; len(w) != 0 {
				t.Fatalf("wrote %v", w)
			}
		})
	}
}
