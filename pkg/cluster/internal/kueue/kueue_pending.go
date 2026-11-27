package kueue

import (
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
)

// PendingPart is the part of the distributed workloads' pending creates
// (record.CreateTracked).
const PendingPart = "kueue"

// queuePending is how a pending create of a queue object of kind is read
// (read, by its project for a LocalQueue) and recorded (its UID field,
// uid).
func queuePending(kind string, read func(c *kube.Client, project string) (Queue, bool, error), uid func(r *Record) *string) record.PendingKind {
	return record.PendingKind{Part: PendingPart, Kind: kind, RecordKey: RecordKey,
		Read: func(c *kube.Client, project, _ string) (kube.ObjectMeta, bool, error) {
			q, found, err := read(c, project)
			return q.Metadata, found, err
		},
		Record: func(tc *kube.Client, _, _ string, meta kube.ObjectMeta) error {
			_, err := updateRecord(tc, func(e *Record) { *uid(e) = meta.UID })
			return err
		},
	}
}

// samplePending is how a pending create of a Ray sample is read and
// recorded.
func samplePending(kind string) record.PendingKind {
	apiKind := "RayCluster"
	if kind == SampleRayJob {
		apiKind = "RayJob"
	}
	return record.PendingKind{Part: PendingPart, Kind: apiKind, RecordKey: RecordKey,
		Read: func(c *kube.Client, project, _ string) (kube.ObjectMeta, bool, error) {
			s, found, err := readSample(c, kind, project)
			return s.Metadata, found, err
		},
		Record: func(tc *kube.Client, _, _ string, meta kube.ObjectMeta) error {
			_, err := updateRecord(tc, func(e *Record) { e.setSampleUID(kind, meta.UID) })
			return err
		},
	}
}

// profilePending is how a pending create of the Queue hardware profile is
// read and recorded (with the resourceVersion it is recorded at).
func profilePending() record.PendingKind {
	return record.PendingKind{Part: PendingPart, Kind: "HardwareProfile", RecordKey: RecordKey,
		Read: func(c *kube.Client, apps, _ string) (kube.ObjectMeta, bool, error) {
			return readProfile(c, apps)
		},
		Record: func(tc *kube.Client, apps, _ string, meta kube.ObjectMeta) error {
			_, err := updateRecord(tc, func(e *Record) {
				if e.OptIn == nil {
					e.OptIn = &OptIn{}
				}
				e.OptIn.ProfileUID, e.OptIn.ProfileNamespace, e.OptIn.ProfileResourceVersion = meta.UID, apps, meta.ResourceVersion
			})
			return err
		},
	}
}

func flavorPending() record.PendingKind {
	return queuePending("ResourceFlavor", func(c *kube.Client, _ string) (Queue, bool, error) { return readFlavor(c) }, func(r *Record) *string { return &r.FlavorUID })
}

func clusterQueuePending() record.PendingKind {
	return queuePending("ClusterQueue", func(c *kube.Client, _ string) (Queue, bool, error) { return readClusterQueue(c) }, func(r *Record) *string { return &r.ClusterQueueUID })
}

func localQueuePending() record.PendingKind {
	return queuePending("LocalQueue", readLocalQueue, func(r *Record) *string { return &r.LocalQueueUID })
}

// sampleName is the name of the sample of kind.
func sampleName(kind string) string {
	if kind == SampleRayJob {
		return RayJobName
	}
	return RayClusterName
}

// pendingOf is the PendingKind of queue object kind.
func pendingOf(kind string) record.PendingKind {
	switch kind {
	case "ResourceFlavor":
		return flavorPending()
	case "ClusterQueue":
		return clusterQueuePending()
	}
	return localQueuePending()
}

// resolvePending resolves every pending create of the distributed
// workloads (record.ResolvePending), at the start of each action that
// changes them, under the cluster lock.
func (r *run) resolvePending() {
	record.ResolvePending(r.c, "", flavorPending(), clusterQueuePending(), localQueuePending(), samplePending(SampleRayCluster), samplePending(SampleRayJob), profilePending())
}

// createTracked creates obj (send: its create) through
// record.CreateTracked; project is the object's namespace ("" for a
// cluster-scoped one), del deletes it again by UID.
func (r *run) createTracked(kind record.PendingKind, project, name string, obj map[string]any, send func(o map[string]any) (kube.ObjectMeta, error), del func(uid string) error) record.TrackedResult {
	return record.CreateTracked(r.c, record.TrackedCreate{Kind: kind, Project: project, Name: name, Entry: RecordKey, Object: obj,
		Create: func(o map[string]any) (kube.ObjectMeta, bool, error) {
			meta, err := send(o)
			return meta, err == nil, err
		},
		Undo: del,
	})
}
