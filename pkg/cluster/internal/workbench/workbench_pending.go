package workbench

import (
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
)

// PendingPart is the part of the workbench's pending creates
// (record.CreateTracked).
const PendingPart = "workbench"

// storagePending is how a pending create of the workbench's storage is
// read and recorded.
func storagePending() record.PendingKind {
	return record.PendingKind{Part: PendingPart, Kind: "PersistentVolumeClaim", RecordKey: RecordKey,
		Read: func(c *kube.Client, project, _ string) (kube.ObjectMeta, bool, error) {
			pvc, found, err := readStorage(c, project)
			return pvc.Metadata, found, err
		},
		Record: func(tc *kube.Client, p record.PendingCreate, meta kube.ObjectMeta) error {
			return recordPending(tc, p, func(e *Recorded) { e.StorageUID = meta.UID })
		},
		RecordedUID: func(c *kube.Client, project, _ string) (string, error) {
			rec, err := ReadRecord(c)
			e, _ := rec.Get(project)
			return e.StorageUID, err
		},
	}
}

// notebookPending is how a pending create of the workbench is read and
// recorded.
func notebookPending() record.PendingKind {
	return record.PendingKind{Part: PendingPart, Kind: "Notebook", RecordKey: RecordKey,
		Read: func(c *kube.Client, project, _ string) (kube.ObjectMeta, bool, error) {
			nb, found, err := readNotebook(c, project)
			return nb.Metadata, found, err
		},
		Record: func(tc *kube.Client, p record.PendingCreate, meta kube.ObjectMeta) error {
			return recordPending(tc, p, func(e *Recorded) { e.UID = meta.UID })
		},
		RecordedUID: func(c *kube.Client, project, _ string) (string, error) {
			rec, err := ReadRecord(c)
			e, _ := rec.Get(project)
			return e.UID, err
		},
	}
}

// recordPending records p's object (set: its UID field) in p's project's
// entry, as made by p's creator. An entry of the project's earlier
// namespace (another UID) is not adopted into (record.ErrNotAdoptable).
func recordPending(tc *kube.Client, p record.PendingCreate, set func(e *Recorded)) error {
	rec, err := ReadRecord(tc)
	if err != nil {
		return err
	}
	if cur, ok := rec.Get(p.Project); ok && cur.ProjectUID != "" && p.ProjectUID != "" && cur.ProjectUID != p.ProjectUID {
		return record.ErrNotAdoptable
	}
	o := p.Owner()
	return updateRecord(tc, p.Project, func(e *Recorded) {
		set(e)
		e.At, e.By, e.ActorRole, e.ProjectUID = o.At, o.By, o.ActorRole, o.ProjectUID
	})
}

// resolvePending resolves the pending creates of project's workbench and
// storage (record.ResolvePending), at the start of each action that
// changes them.
func (r *run) resolvePending(project string) {
	record.ResolvePending(r.c, project, storagePending(), notebookPending())
}

// ResolvePendingOf resolves, with c, the pending creates of project's
// workbench and storage whose create-id is one of nonces
// (record.ResolvePendingOf), under the project's lock: a project recipe's
// Clean up, for what its run may have made.
func ResolvePendingOf(c *kube.Client, project string, nonces []string) {
	record.ResolvePendingOf(c, project, nonces, storagePending(), notebookPending())
}

// createTracked creates obj (send: its create) through
// record.CreateTracked; del deletes it again by UID.
func (r *run) createTracked(kind record.PendingKind, project, name string, obj map[string]any, send func(o map[string]any) ([]byte, error), del func(dc *kube.Client, uid string) error) record.TrackedResult {
	return record.CreateTracked(r.c, record.TrackedCreate{Kind: kind, Project: project, Name: name, Entry: recordKey(project), Object: obj,
		Create: func(o map[string]any) (kube.ObjectMeta, bool, error) {
			body, err := send(o)
			if err != nil {
				return kube.ObjectMeta{}, false, err
			}
			meta, _ := kube.ParseObjectMeta(body)
			return meta, true, nil
		},
		Undo: func(uid string) error {
			return r.undoCreate(func(dc *kube.Client) error { return del(dc, uid) })
		},
		After: r.recordMade,
	})
}
