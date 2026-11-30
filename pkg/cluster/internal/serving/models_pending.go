package serving

import (
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
)

// ModelsPendingPart is the part of the models' pending creates
// (record.CreateTracked).
const ModelsPendingPart = "models"

// modelPending is how a pending create of a catalog model (its
// LLMInferenceService) is read and recorded.
func modelPending() record.PendingKind {
	return record.PendingKind{Part: ModelsPendingPart, Kind: "LLMInferenceService", RecordKey: ModelsRecordKey,
		Read: func(c *kube.Client, project, name string) (kube.ObjectMeta, bool, error) {
			obj, found, err := ReadToolModel(c, project, name)
			return obj.Metadata, found, err
		},
		Record: func(tc *kube.Client, p record.PendingCreate, meta kube.ObjectMeta) error {
			rec, err := ReadModelsRecord(tc)
			if err != nil {
				return err
			}
			// An entry of the project's earlier namespace is not adopted into.
			if cur, ok := rec[ModelRecordKey(p.Project, p.Name)]; ok && cur.ProjectUID != "" && p.ProjectUID != "" && cur.ProjectUID != p.ProjectUID {
				return record.ErrNotAdoptable
			}
			return recordModelAs(tc, meta, p.Owner())
		},
		RecordedUID: func(c *kube.Client, project, name string) (string, error) {
			rec, err := ReadModelsRecord(c)
			return rec[ModelRecordKey(project, name)].UID, err
		},
	}
}

// ModelsPendingNote is the pending line of project's models
// (record.PendingNote), for the project's own view.
func ModelsPendingNote(c *kube.Client, project string) string {
	return record.PendingNote(c, ModelsPendingPart, func(p string) bool { return p == project })
}

// ResolveModelsPending resolves the pending creates of project's models
// (record.ResolvePending), at the start of each action that changes them
// and of a project recipe's Clean up, under the project's (or the
// cluster) lock.
func ResolveModelsPending(c *kube.Client, project string) {
	if project != "" {
		record.ResolvePending(c, project, modelPending())
	}
}
