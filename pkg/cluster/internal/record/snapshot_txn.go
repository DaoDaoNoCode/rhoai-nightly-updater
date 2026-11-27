package record

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// The snapshot ConfigMap's read-change-write cycles, safe across updater
// pods (UpdateSnapshot).
//
// Each record key is applied whole (server-side apply, a field manager
// per key), so two writers that read the same old value of a key and each
// add an entry would keep only the second one's. Within one pod the
// snapshot writer serializes the cycles; across pods (two run while a
// replaced pod drains) the write is conditional: UpdateSnapshot gives its
// change a client that carries a transaction, the change's first read of
// the ConfigMap (ReadSnapshotData) notes its resourceVersion, and every
// apply of the change (ApplySnapshotKeys) carries it, which the API server
// takes as a precondition (a 409 Conflict when the ConfigMap changed
// since). When the first read found no ConfigMap, the change's first
// write creates it with a create-only request instead, which another pod's
// creation meanwhile refuses (409 AlreadyExists). On a conflict
// UpdateSnapshot runs the change again from a fresh read: read, admit (the
// users' caps) and merge, every time.

type snapshotTxnKey struct{}

// snapshotTxn is one attempt of an UpdateSnapshot change.
type snapshotTxn struct {
	read bool
	rv   string
	// missing: the first read found no ConfigMap (the first write creates
	// it). unknown: this attempt created it, but the answer did not say
	// its resourceVersion: a later write of the attempt starts the change
	// over from a fresh read instead of writing.
	missing, unknown bool
}

// errSnapshotVersionUnknown restarts a change (UpdateSnapshot retries a
// conflict) whose attempt created the ConfigMap without learning its
// resourceVersion, before it writes again. Nothing was sent.
var errSnapshotVersionUnknown = &kube.K8sError{Status: http.StatusConflict, Reason: "Conflict", K8sMessage: "the snapshot ConfigMap's version after its create is not known; reading it again"}

func txnOf(c *kube.Client) *snapshotTxn {
	if c == nil || c.Context() == nil {
		return nil
	}
	t, _ := c.Context().Value(snapshotTxnKey{}).(*snapshotTxn)
	return t
}

// snapshotConflictRetries bounds the attempts of one change: each conflict
// means another pod wrote the ConfigMap meanwhile.
const snapshotConflictRetries = 8

// ReadSnapshotData reads the snapshot ConfigMap's data (found false when
// it does not exist) with c's bookkeeping client. Inside UpdateSnapshot the
// first read notes the ConfigMap's resourceVersion: the change's writes are
// conditional on it. Errors are the read's own (kube.IsDecodeError tells a
// parse error).
func ReadSnapshotData(c *kube.Client) (map[string]string, bool, error) {
	if v := viewOf(c); v != nil && txnOf(c) == nil {
		if !v.done {
			v.data, v.found, v.err = readSnapshotData(c)
			v.done = true
		}
		return v.data, v.found, v.err
	}
	return readSnapshotData(c)
}

// snapshotViewKey marks a client whose reads of the snapshot ConfigMap
// all answer from its first one (SnapshotView).
type snapshotViewKey struct{}

type snapshotView struct {
	done  bool
	data  map[string]string
	found bool
	err   error
}

func viewOf(c *kube.Client) *snapshotView {
	if c == nil || c.Context() == nil {
		return nil
	}
	v, _ := c.Context().Value(snapshotViewKey{}).(*snapshotView)
	return v
}

// SnapshotView is c whose reads of the snapshot ConfigMap (outside an
// UpdateSnapshot change) are one read, made at the first of them: for a
// status, which reads several keys and writes none.
func SnapshotView(c *kube.Client) *kube.Client {
	ctx := c.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	return c.WithContext(context.WithValue(ctx, snapshotViewKey{}, &snapshotView{}))
}

func readSnapshotData(c *kube.Client) (map[string]string, bool, error) {
	var cm struct {
		Metadata kube.ObjectMeta   `json:"metadata"`
		Data     map[string]string `json:"data"`
	}
	found, err := c.Bookkeeping().GetIntoOptional(rhoai.NamespacedPath("v1", "configmaps", GetActivityNamespace(), SnapshotConfigMapName), &cm)
	if err != nil {
		return nil, false, err
	}
	if t := txnOf(c); t != nil && !t.read {
		t.read, t.rv, t.missing = true, cm.Metadata.ResourceVersion, !found
	}
	return cm.Data, found, nil
}

// ApplySnapshotKeys server-side applies data (keys of the snapshot
// ConfigMap) as manager; other managers' keys stay. Inside UpdateSnapshot
// it is conditional on the change's first read.
func ApplySnapshotKeys(c *kube.Client, manager string, data map[string]any) error {
	ns := GetActivityNamespace()
	meta := map[string]any{"name": SnapshotConfigMapName, "namespace": ns}
	t := txnOf(c)
	if t != nil && t.missing {
		// Create-only: another pod's creation since the read is a 409
		// (AlreadyExists), and the change runs again from a fresh read.
		cm, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta, "data": data})
		body, _, err := c.Bookkeeping().Do(http.MethodPost, rhoai.NamespacedPath("v1", "configmaps", ns, ""), "application/json", cm, url.Values{"fieldManager": {manager}})
		if err != nil {
			return err
		}
		created, err := kube.ParseObjectMeta(body)
		t.missing = false
		if err != nil || created.ResourceVersion == "" {
			t.unknown = true
			return nil
		}
		t.rv = created.ResourceVersion
		return nil
	}
	if t != nil && t.unknown {
		return errSnapshotVersionUnknown
	}
	if t != nil && t.rv != "" {
		meta["resourceVersion"] = t.rv
	}
	cm, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta, "data": data})
	query := url.Values{"fieldManager": {manager}, "force": {"true"}}
	body, _, err := c.Bookkeeping().Do(http.MethodPatch, rhoai.NamespacedPath("v1", "configmaps", ns, SnapshotConfigMapName), "application/apply-patch+yaml", cm, query)
	if err != nil || t == nil {
		return err
	}
	// A later write of the change (a pending create's record and its
	// removal, CreateTracked) is conditional on what this one made.
	if applied, perr := kube.ParseObjectMeta(body); perr == nil && applied.ResourceVersion != "" {
		t.rv = applied.ResourceVersion
	} else {
		t.unknown = true
	}
	return nil
}

// UpdateSnapshot runs change (reads of snapshot keys, their change and
// their writes, with the client it is given) once this process's other
// changes of the snapshot ended, so two project actions of one pod never
// write a key from the same old value; and again from a fresh read when
// another pod wrote the ConfigMap meanwhile (a conflict of the conditional
// write), at most snapshotConflictRetries times. Called with a client of
// such a change (tc), it runs change as part of that one: its conflict
// starts the outer change over.
func UpdateSnapshot(c *kube.Client, change func(tc *kube.Client) error) error {
	if txnOf(c) != nil {
		return change(c)
	}
	return snapshotWriter.do(c.Context(), func() error {
		var err error
		for range snapshotConflictRetries {
			tc := c.WithContext(context.WithValue(c.Context(), snapshotTxnKey{}, &snapshotTxn{}))
			if err = change(tc); err == nil || !kube.IsK8sConflict(err) {
				return err
			}
		}
		return err
	})
}
