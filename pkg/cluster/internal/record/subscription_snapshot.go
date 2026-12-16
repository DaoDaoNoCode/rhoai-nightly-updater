package record

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

const SnapshotConfigMapName = "rhoai-nightly-updater-snapshot"

// The operator Subscription recorded, in the snapshot ConfigMap, by each
// Update, Reinstall and Refresh right before it deletes the Subscription
// (pending: operator recordBeforeDelete), and when the operation ends (not
// pending: StepTracker.Finish, LiveSubscription). Those operations delete
// the Subscription before they recreate it; if the pod is killed in
// between, the cluster has no Subscription and its name, source, channel,
// approval mode and spec.config would be lost. The operations read the
// record when no Subscription exists.
//
// It is written by server-side apply under its own field manager, so
// SaveDeploymentSnapshot (manager rhoai-nightly-updater, which applies only
// data.snapshot) never removes it, and the RBAC is the snapshot ConfigMap's
// existing patch grant (create when the ConfigMap does not exist yet).
const (
	SubscriptionSnapshotKey     = "operator-subscription"
	SubscriptionSnapshotManager = "rhoai-nightly-updater-subscription"
)

type SubscriptionSnapshot struct {
	RecordedAt string `json:"recordedAt"`
	// Name is the Subscription's metadata.name, so an operation that finds
	// none after a crash creates it again under its own name (Jenkins /
	// ods-ci installs name it otherwise than rhods-operator). "" in records
	// written before 5.0.0.
	Name string `json:"name,omitempty"`
	// Pending: written right before an operation deletes the Subscription
	// (operator recordBeforeDelete), and cleared by the record of the live
	// Subscription when the operation ends (LiveSubscription, from
	// StepTracker.Finish). An
	// operation that finds no Subscription uses Name only while Pending is
	// set: an operation stopped between the delete and the create. A
	// Subscription an administrator deleted after an operation ended comes
	// back as rhods-operator.
	Pending      bool           `json:"pending,omitempty"`
	Spec         map[string]any `json:"spec"`
	InstalledCSV string         `json:"installedCSV,omitempty"`
}

// ErrSnapshotDamaged: the recorded Subscription cannot be parsed.
var ErrSnapshotDamaged = errors.New("the recorded operator Subscription cannot be parsed")

// SaveSubscriptionSnapshot records the name, spec and installed CSV of sub
// (a Subscription object); pending as SubscriptionSnapshot.Pending.
func SaveSubscriptionSnapshot(c *kube.Client, sub map[string]any, pending bool) error {
	spec, _ := sub["spec"].(map[string]any)
	if spec == nil {
		return fmt.Errorf("the Subscription has no spec")
	}
	status, _ := sub["status"].(map[string]any)
	installed, _ := status["installedCSV"].(string)
	meta, _ := sub["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	data, err := json.Marshal(SubscriptionSnapshot{RecordedAt: kube.NowRFC3339(), Name: name, Pending: pending, Spec: spec, InstalledCSV: installed})
	if err != nil {
		return err
	}
	ns := GetActivityNamespace()
	cm, _ := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": SnapshotConfigMapName, "namespace": ns},
		"data":       map[string]any{SubscriptionSnapshotKey: string(data)},
	})
	query := url.Values{"fieldManager": {SubscriptionSnapshotManager}, "force": {"true"}}
	if _, _, err := c.Bookkeeping().Do(http.MethodPatch, rhoai.NamespacedPath("v1", "configmaps", ns, SnapshotConfigMapName), "application/apply-patch+yaml", cm, query); err != nil {
		return fmt.Errorf("record the operator Subscription: %w", err)
	}
	return nil
}

// LoadSubscriptionSnapshot returns the recorded Subscription, or nil when
// none was recorded.
func LoadSubscriptionSnapshot(c *kube.Client) (*SubscriptionSnapshot, error) {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	found, err := c.Bookkeeping().GetIntoOptional(rhoai.NamespacedPath("v1", "configmaps", GetActivityNamespace(), SnapshotConfigMapName), &cm)
	if err != nil {
		if kube.IsDecodeError(err) {
			return nil, fmt.Errorf("%w: parse the snapshot ConfigMap: %w", ErrSnapshotDamaged, err)
		}
		return nil, fmt.Errorf("read the recorded operator Subscription: %w", err)
	}
	if !found {
		return nil, nil
	}
	raw := cm.Data[SubscriptionSnapshotKey]
	if raw == "" {
		return nil, nil
	}
	var snap SubscriptionSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSnapshotDamaged, err)
	}
	if snap.Spec == nil {
		return nil, nil
	}
	return &snap, nil
}

// LiveSubscription records the Subscription at path (the one the operation
// worked on) when an operation ends, on its own short context (the
// operation's may have ended; see postOperationContext), not pending: the
// operation is over. When there is none (a failed operation whose restore
// left none), the pending record stays. Errors are only logged.
func LiveSubscription(c *kube.Client, path string) {
	ctx, cancel := PostOperationContext(c, subscriptionRecordTimeout)
	defer cancel()
	c = c.WithContext(ctx)
	body, found, err := c.GetOptional(path)
	if err != nil {
		slog.Warn("could not read the operator Subscription to record it", "error", err)
		return
	}
	if !found {
		return // none left (a failed operation's restore): the record stays
	}
	var sub map[string]any
	if err := json.Unmarshal(body, &sub); err != nil {
		return
	}
	if err := SaveSubscriptionSnapshot(c, sub, false); err != nil {
		slog.Warn("could not record the operator Subscription", "error", err)
	}
}
