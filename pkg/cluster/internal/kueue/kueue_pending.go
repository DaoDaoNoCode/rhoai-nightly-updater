package kueue

import (
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
)

// PendingPart is the part of the distributed workloads' pending creates
// (record.CreateTracked).
const PendingPart = "kueue"

// ProfileEditedOutside is the recorded resourceVersion of a hardware profile
// adopted after a spec change (metadata.generation above 1): it was changed
// since its create, so the opt-out keeps it as it keeps one changed later.
const ProfileEditedOutside = "changed-before-it-was-recorded"

// within is what the record is about: one setup on the cluster, in its
// project with that namespace UID (record.PendingCreate.Within).
func within(rec Record) string { return rec.Project + "/" + rec.ProjectUID }

// adopt records p's object with change, in one read-change-write, unless
// the record is about another setup now (another project, or the project
// made again): record.ErrNotAdoptable.
func adopt(tc *kube.Client, p record.PendingCreate, change func(r *Record)) error {
	rec, err := ReadRecord(tc)
	if err != nil {
		return err
	}
	if within(rec) != p.Within {
		return record.ErrNotAdoptable
	}
	_, err = updateRecord(tc, change)
	return err
}

// queuePending is how a pending create of a queue object of kind is read
// (read, by its project for a LocalQueue) and recorded (its UID field,
// uid).
func queuePending(kind string, read func(c *kube.Client, project string) (Queue, bool, error), uid func(r *Record) *string) record.PendingKind {
	return record.PendingKind{Part: PendingPart, Kind: kind, RecordKey: RecordKey,
		Read: func(c *kube.Client, project, _ string) (kube.ObjectMeta, bool, error) {
			q, found, err := read(c, project)
			return q.Metadata, found, err
		},
		Record: func(tc *kube.Client, p record.PendingCreate, meta kube.ObjectMeta) error {
			return adopt(tc, p, func(e *Record) { *uid(e) = meta.UID })
		},
		RecordedUID: func(c *kube.Client, _, _ string) (string, error) {
			rec, err := ReadRecord(c)
			return *uid(&rec), err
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
		Record: func(tc *kube.Client, p record.PendingCreate, meta kube.ObjectMeta) error {
			return adopt(tc, p, func(e *Record) { e.setSampleUID(kind, meta.UID) })
		},
		RecordedUID: func(c *kube.Client, _, _ string) (string, error) {
			rec, err := ReadRecord(c)
			return rec.SampleUID(kind), err
		},
	}
}

// profilePending is how a pending create of the Queue hardware profile is
// read and recorded: with the resourceVersion it is recorded at as the
// opt-out's baseline only while its spec is as created (generation 1,
// which a create sets; 0 where it is not reported); after a spec change
// (a generation above 1) as changed outside this tool
// (ProfileEditedOutside), which the opt-out keeps.
func profilePending() record.PendingKind {
	return record.PendingKind{Part: PendingPart, Kind: "HardwareProfile", RecordKey: RecordKey,
		Read: func(c *kube.Client, apps, _ string) (kube.ObjectMeta, bool, error) {
			return readProfileMeta(c, apps)
		},
		Record: func(tc *kube.Client, p record.PendingCreate, meta kube.ObjectMeta) error {
			baseline := meta.ResourceVersion
			if meta.Generation > 1 {
				baseline = ProfileEditedOutside
			}
			return adopt(tc, p, func(e *Record) {
				if e.OptIn == nil {
					e.OptIn = &OptIn{}
				}
				e.OptIn.ProfileUID, e.OptIn.ProfileNamespace, e.OptIn.ProfileResourceVersion = meta.UID, p.Project, baseline
			})
		},
		RecordedUID: func(c *kube.Client, _, _ string) (string, error) {
			rec, err := ReadRecord(c)
			if rec.OptIn == nil {
				return "", err
			}
			return rec.OptIn.ProfileUID, err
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
// record.CreateTracked, for the setup the record is about now (rec);
// project is the object's namespace ("" for a cluster-scoped one), del
// deletes it again by UID.
func (r *run) createTracked(kind record.PendingKind, rec Record, project, name string, obj map[string]any, send func(o map[string]any) (kube.ObjectMeta, error), del func(uid string) error) record.TrackedResult {
	return record.CreateTracked(r.c, record.TrackedCreate{Kind: kind, Project: project, Name: name, Entry: RecordKey, Within: within(rec), Object: obj,
		Create: func(o map[string]any) (kube.ObjectMeta, bool, error) {
			meta, err := send(o)
			return meta, err == nil, err
		},
		Undo: del,
	})
}
