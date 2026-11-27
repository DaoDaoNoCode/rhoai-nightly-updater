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
		Record: func(tc *kube.Client, _, _ string, meta kube.ObjectMeta) error {
			return recordModel(tc, meta)
		},
	}
}

// resolveModelsPending resolves the pending creates of project's models
// (record.ResolvePending), at the start of each action that changes them,
// under the project's (or the cluster) lock.
func resolveModelsPending(c *kube.Client, project string) {
	if project != "" {
		record.ResolvePending(c, project, modelPending())
	}
}
