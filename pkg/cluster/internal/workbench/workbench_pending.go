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
		Record: func(tc *kube.Client, project, _ string, meta kube.ObjectMeta) error {
			return updateRecord(tc, project, func(e *Recorded) {
				e.StorageUID, e.At, e.By, e.ActorRole, e.ProjectUID = meta.UID, kube.NowRFC3339(), kube.GetUser(tc), record.ActorRole(tc), tc.ProjectUID()
			})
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
		Record: func(tc *kube.Client, project, _ string, meta kube.ObjectMeta) error {
			return updateRecord(tc, project, func(e *Recorded) {
				e.UID, e.At, e.By, e.ActorRole, e.ProjectUID = meta.UID, kube.NowRFC3339(), kube.GetUser(tc), record.ActorRole(tc), tc.ProjectUID()
			})
		},
	}
}

// resolvePending resolves the pending creates of project's workbench and
// storage (record.ResolvePending), at the start of each action that
// changes them.
func (r *run) resolvePending(project string) {
	record.ResolvePending(r.c, project, storagePending(), notebookPending())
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
