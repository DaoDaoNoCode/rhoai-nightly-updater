package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/workbench"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Pending creates (record.CreateTracked): an object created and then
// neither recorded nor deleted again is remembered with a nonce, and
// adopted only when it carries that nonce; resolution never deletes and
// never drops an entry without reading its object.

func snapshotPathForTest() string {
	return "/api/v1/namespaces/" + record.GetActivityNamespace() + "/configmaps/" + record.SnapshotConfigMapName
}

// armAfterCreate runs arm under the fake's lock once the create (not its
// dry run) of collection was sent: the pending entry, written before it,
// goes through.
func armAfterCreate(f *resourceFake, collection string, arm func()) {
	prev := f.beforeRequest
	f.beforeRequest = func(r *http.Request) {
		if prev != nil {
			prev(r)
		}
		if r.Method == http.MethodPost && r.URL.Path == collection && r.URL.Query().Get("dryRun") == "" {
			f.mu.Lock()
			arm()
			f.mu.Unlock()
		}
	}
}

// answerCreate answers the create (not its dry run) of collection with
// answer, under the fake's lock (after putWorkbenchCluster's intercept).
func answerCreate(f *resourceFake, collection string, answer func(w http.ResponseWriter, body []byte)) {
	prev := f.intercept
	f.intercept = func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.Method == http.MethodPost && r.URL.Path == collection && r.URL.Query().Get("dryRun") == "" {
			answer(w, body)
			return true
		}
		return prev != nil && prev(w, r, body)
	}
}

func pendingEntries(t *testing.T, c *Client) map[string]record.PendingCreate {
	t.Helper()
	p, err := record.ReadPendingCreates(c.WithContext(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// workbenchUser is alice, a project user of proj.
func workbenchUser(f *resourceFake, c *Client) *Client {
	u := userClientOf(c, fakeUserToken)
	u.SetUsername("alice")
	u.SetProjectUser(f.get(wbProjectNS)["metadata"].(map[string]any)["uid"].(string))
	return u
}

func creates(f *resourceFake, collection string) int {
	n := 0
	for _, c := range f.callsTo(http.MethodPost, collection) {
		if !c.dryRun() {
			n++
		}
	}
	return n
}

func annotationOf(obj map[string]any, key string) string {
	ann, _ := obj["metadata"].(map[string]any)["annotations"].(map[string]any)
	s, _ := ann[key].(string)
	return s
}

// The record write and the delete again both fail: the storage stays,
// remembered as a pending create (its annotation is the entry's nonce),
// and the message says so without the nonce. The next Set up adopts it:
// recorded with its UID, the entry gone, nothing created twice.
func TestPendingCreateKeptThenAdoptedBySetup(t *testing.T) {
	f, c := newResourceFake(t)
	putWorkbenchCluster(t, f, true)
	u := workbenchUser(f, c)
	snapshot := snapshotPathForTest()
	armAfterCreate(f, wbPVCs, func() {
		f.fail["PATCH "+snapshot] = http.StatusInternalServerError
		f.fail["DELETE "+wbPVC] = http.StatusInternalServerError
	})
	res := wbSteps(t, u, types.WorkbenchRequest{Action: "setup", Project: "proj"})
	want := "PersistentVolumeClaim nightly-workbench-storage in proj was created, but this tool could not record it as its own (the record write failed: HTTP 500) nor delete it again (the delete failed: HTTP 500). It stays, remembered as a pending create of this tool"
	if res.Success || !strings.HasPrefix(res.Message, want) || res.ErrorCode != "internal" {
		t.Fatalf("%+v", res)
	}
	pending := pendingEntries(t, c)
	if len(pending) != 1 {
		t.Fatalf("pending %+v", pending)
	}
	var e record.PendingCreate
	for _, e = range pending {
	}
	pvc := f.get(wbPVC)
	if pvc == nil || e.Kind != "PersistentVolumeClaim" || e.Part != workbench.PendingPart || e.By != "alice" || e.ActorRole != record.ActorRoleUser || len(e.Nonce) != 32 || annotationOf(pvc, record.CreateIDAnnotation) != e.Nonce {
		t.Fatalf("entry %+v, storage %v", e, pvc)
	}
	if strings.Contains(res.Message+strings.Join(res.Logs, " "), e.Nonce) {
		t.Fatal("the nonce is shown")
	}
	if f.has(wbNotebook) {
		t.Fatal("the workbench was created after the storage was left unrecorded")
	}

	f.mu.Lock()
	delete(f.fail, "PATCH "+snapshot)
	delete(f.fail, "DELETE "+wbPVC)
	f.mu.Unlock()
	if res := wbSteps(t, u, types.WorkbenchRequest{Action: "setup", Project: "proj"}); !res.Success {
		t.Fatalf("setup again: %+v", res)
	}
	rec, err := workbench.ReadRecord(c.WithContext(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := rec.Get("proj")
	if got.StorageUID != pvc["metadata"].(map[string]any)["uid"] || got.UID == "" || got.ActorRole != record.ActorRoleUser {
		t.Fatalf("record %+v", got)
	}
	if p := pendingEntries(t, c); len(p) != 0 {
		t.Fatalf("pending left %+v", p)
	}
	if n := creates(f, wbPVCs); n != 1 {
		t.Fatalf("the storage was created %d times", n)
	}
	if len(f.callsTo(http.MethodDelete, wbPVC)) != 1 {
		t.Fatal("the adopted storage was deleted")
	}
}

// A create that fails although it made the object (a timeout after the
// API server stored it): the object, with the nonce, is adopted at once.
func TestPendingCreateAmbiguousCreateIsAdopted(t *testing.T) {
	f, c := newResourceFake(t)
	putWorkbenchCluster(t, f, true)
	u := workbenchUser(f, c)
	answerCreate(f, wbPVCs, func(w http.ResponseWriter, body []byte) {
		var obj map[string]any
		_ = json.Unmarshal(body, &obj)
		f.putLocked(wbPVC, obj)
		f.status(w, http.StatusGatewayTimeout, "the request timed out")
	})
	if res := wbSteps(t, u, types.WorkbenchRequest{Action: "setup", Project: "proj"}); !res.Success {
		t.Fatalf("%+v", res)
	}
	rec, _ := workbench.ReadRecord(c.WithContext(context.Background()))
	got, _ := rec.Get("proj")
	if got.StorageUID == "" || got.StorageUID != f.get(wbPVC)["metadata"].(map[string]any)["uid"] || !f.has(wbNotebook) {
		t.Fatalf("record %+v", got)
	}
	if p := pendingEntries(t, c); len(p) != 0 {
		t.Fatalf("pending left %+v", p)
	}
}

// An object of that name without the nonce (another's, made meanwhile):
// left alone (not recorded, not deleted) and the entry dropped.
func TestPendingCreateNonceMismatchIsLeftAlone(t *testing.T) {
	for _, tc := range []struct{ name, nonce string }{{"no create-id", ""}, {"another create-id", "0123456789abcdef0123456789abcdef"}} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newResourceFake(t)
			putWorkbenchCluster(t, f, true)
			u := workbenchUser(f, c)
			answerCreate(f, wbPVCs, func(w http.ResponseWriter, _ []byte) {
				meta := map[string]any{"labels": map[string]any{kube.ManagedByLabelKey: kube.ManagedByLabelValue}}
				if tc.nonce != "" {
					meta["annotations"] = map[string]any{record.CreateIDAnnotation: tc.nonce}
				}
				f.putLocked(wbPVC, map[string]any{"metadata": meta})
				f.status(w, http.StatusGatewayTimeout, "the request timed out")
			})
			res := wbSteps(t, u, types.WorkbenchRequest{Action: "setup", Project: "proj"})
			if res.Success || strings.Contains(res.Message, record.PendingKeptNote) {
				t.Fatalf("%+v", res)
			}
			rec, _ := workbench.ReadRecord(c.WithContext(context.Background()))
			if got, _ := rec.Get("proj"); got.StorageUID != "" {
				t.Fatalf("another's storage was recorded: %+v", got)
			}
			if !f.has(wbPVC) || len(f.callsTo(http.MethodDelete, wbPVC)) != 0 {
				t.Fatal("another's storage was deleted")
			}
			if p := pendingEntries(t, c); len(p) != 0 {
				t.Fatalf("pending left %+v", p)
			}
		})
	}
}

// fakeKind is a PendingKind over objects held by the test: read answers
// as readErr says, created objects keep the annotations they were sent
// with.
type fakeKind struct {
	objects  map[string]kube.ObjectMeta
	readErr  error
	recorded []string
	nextUID  int
}

func (k *fakeKind) kind(recordKey string) record.PendingKind {
	return record.PendingKind{Part: "test", Kind: "Thing", RecordKey: recordKey,
		Read: func(_ *kube.Client, project, name string) (kube.ObjectMeta, bool, error) {
			if k.readErr != nil {
				return kube.ObjectMeta{}, false, k.readErr
			}
			m, ok := k.objects[project+"/"+name]
			return m, ok, nil
		},
		Record: func(tc *kube.Client, project, name string, meta kube.ObjectMeta) error {
			if recordKey != "" {
				entry := project + "/" + name
				data, _ := json.Marshal(map[string]string{"uid": meta.UID, "by": kube.GetUser(tc), "actorRole": record.ActorRole(tc), "projectUID": tc.ProjectUID()})
				if err := record.AdmitUserEntryNamed(tc, recordKey, entry, project, nil, data); err != nil {
					return err
				}
				raw, _ := record.ReadSnapshotKey(tc, recordKey)
				all := map[string]json.RawMessage{}
				if raw != "" {
					_ = json.Unmarshal([]byte(raw), &all)
				}
				all[entry] = data
				out, _ := json.Marshal(all)
				if err := record.WriteSnapshotKey(tc, recordKey, "test-manager", string(out)); err != nil {
					return err
				}
			}
			k.recorded = append(k.recorded, meta.UID)
			return nil
		},
	}
}

// create is a TrackedCreate of project/name whose create stores the
// object (made) and fails with createErr.
func (k *fakeKind) create(t *testing.T, kind record.PendingKind, project, name string, made bool, createErr error) record.TrackedCreate {
	return record.TrackedCreate{Kind: kind, Project: project, Name: name, Entry: project + "/" + name, Object: map[string]any{"metadata": map[string]any{"name": name}},
		Create: func(o map[string]any) (kube.ObjectMeta, bool, error) {
			k.nextUID++
			meta := kube.ObjectMeta{Name: name, Namespace: project, UID: fmt.Sprintf("thing-%d", k.nextUID), Annotations: map[string]string{}}
			for key, v := range o["metadata"].(map[string]any)["annotations"].(map[string]any) {
				meta.Annotations[key] = v.(string)
			}
			if made {
				k.objects[project+"/"+name] = meta
			}
			return meta, createErr == nil, createErr
		},
		Undo: func(string) error {
			t.Fatal("an object that was not made was deleted")
			return nil
		},
	}
}

// A failed read of the object keeps the entry (a timed-out create may
// have made it); a second create of the same object is refused while it
// stays; resolution keeps it while the read fails, adopts a made object
// with the nonce, and drops it on a definite 404. Nothing is deleted.
func TestPendingCreateReadErrorKeepsTheEntryAndRefusesTheSlot(t *testing.T) {
	f, c := newResourceFake(t)
	k := &fakeKind{objects: map[string]kube.ObjectMeta{}, readErr: &kube.K8sError{Status: http.StatusServiceUnavailable}}
	kind := k.kind("")
	timeout := &kube.K8sError{Status: http.StatusGatewayTimeout}
	res := record.CreateTracked(c, k.create(t, kind, "proj", "x", true, timeout))
	if res.Outcome != record.TrackedCreateFailed || !res.Kept || len(pendingEntries(t, c)) != 1 {
		t.Fatalf("%+v %v", res, pendingEntries(t, c))
	}
	again := record.CreateTracked(c, k.create(t, kind, "proj", "x", true, nil))
	if again.Outcome != record.TrackedNotStarted || record.ErrorCode(again.Err) != record.ErrorCodePendingCreate || k.nextUID != 1 {
		t.Fatalf("second create: %+v (creates %d)", again, k.nextUID)
	}
	record.ResolvePending(c, "proj", kind)
	if len(pendingEntries(t, c)) != 1 || len(k.recorded) != 0 {
		t.Fatal("an entry whose object cannot be read was resolved")
	}
	// Readable: the object made with the nonce is adopted.
	k.readErr = nil
	record.ResolvePending(c, "proj", kind)
	if len(pendingEntries(t, c)) != 0 || len(k.recorded) != 1 || k.recorded[0] != "thing-1" {
		t.Fatalf("not adopted: %v %v", pendingEntries(t, c), k.recorded)
	}
	// A create that made nothing: dropped on the 404 right away.
	res = record.CreateTracked(c, k.create(t, kind, "proj", "y", false, timeout))
	if res.Outcome != record.TrackedCreateFailed || res.Kept || len(pendingEntries(t, c)) != 0 {
		t.Fatalf("%+v %v", res, pendingEntries(t, c))
	}
	for _, m := range f.mutations() {
		if strings.HasPrefix(m, "DELETE ") {
			t.Fatalf("resolution deleted %s", m)
		}
	}
}

// A user's pending entry counts in the users' caps as the entry it
// becomes: its project for the per-user cap (another project's create is
// refused), its bytes with room for the largest entry; recording its
// object later is admitted even with the user at the cap.
func TestPendingCreateCountsInTheUsersCaps(t *testing.T) {
	f, c := newResourceFake(t)
	entries := map[string]any{}
	for i := 1; i <= record.MaxUserRecordProjectsPerUser+1; i++ {
		p := fmt.Sprintf("p%d", i)
		f.putJSON("/api/v1/namespaces/"+p, fmt.Sprintf(`{"metadata":{"name":%q,"uid":"ns-%s"},"status":{"phase":"Active"}}`, p, p))
		if i < record.MaxUserRecordProjectsPerUser {
			entries[p+"/"+workbench.Name] = map[string]string{"uid": "wb-" + p, "by": "alice", "actorRole": record.ActorRoleUser, "projectUID": "ns-" + p}
		}
	}
	raw, _ := json.Marshal(entries)
	cm, _ := json.Marshal(map[string]any{"metadata": map[string]any{"name": record.SnapshotConfigMapName}, "data": map[string]string{workbench.RecordKey: string(raw)}})
	f.putJSON(snapshotPathForTest(), string(cm))
	userIn := func(p string) *Client {
		u := userClientOf(c, fakeUserToken)
		u.SetUsername("alice")
		u.SetProjectUser("ns-" + p)
		return u
	}
	last := fmt.Sprintf("p%d", record.MaxUserRecordProjectsPerUser)
	k := &fakeKind{objects: map[string]kube.ObjectMeta{}, readErr: &kube.K8sError{Status: http.StatusServiceUnavailable}}
	kind := k.kind(workbench.RecordKey)
	// The tenth project's create stays pending.
	if res := record.CreateTracked(userIn(last), k.create(t, kind, last, workbench.Name, true, &kube.K8sError{Status: http.StatusGatewayTimeout})); res.Outcome != record.TrackedCreateFailed || !res.Kept {
		t.Fatalf("%+v", res)
	}
	owners, err := record.ReadRecordOwners(c)
	if err != nil {
		t.Fatal(err)
	}
	counted := false
	for _, o := range owners {
		if o.Key == record.PendingCreatesKey {
			counted = o.Project == last && o.By == "alice" && o.ActorRole == record.ActorRoleUser && o.Bytes > record.MaxUserRecordEntryBytes
		}
	}
	if !counted {
		t.Fatalf("the pending entry is not counted: %+v", owners)
	}
	// An eleventh project is refused before anything is sent.
	other := fmt.Sprintf("p%d", record.MaxUserRecordProjectsPerUser+1)
	res := record.CreateTracked(userIn(other), k.create(t, kind, other, workbench.Name, true, nil))
	if res.Outcome != record.TrackedNotStarted || record.ErrorCode(res.Err) != record.ErrorCodeRecordsFull || k.nextUID != 1 {
		t.Fatalf("%+v", res)
	}
	// Recording the pending object is admitted.
	k.readErr = nil
	record.ResolvePending(userIn(last), last, kind)
	if len(k.recorded) != 1 || len(pendingEntries(t, c)) != 0 {
		t.Fatalf("not adopted: %v %v", k.recorded, pendingEntries(t, c))
	}
}

// The background check forgets a pending entry whose namespace is gone;
// one whose namespace is there, and a cluster-scoped object's, stay.
func TestPendingCreatePrunedWithItsProject(t *testing.T) {
	f, c := newResourceFake(t)
	f.putJSON("/api/v1/namespaces/proj", `{"metadata":{"name":"proj"},"status":{"phase":"Active"}}`)
	k := &fakeKind{objects: map[string]kube.ObjectMeta{}, readErr: &kube.K8sError{Status: http.StatusServiceUnavailable}}
	kind := k.kind("")
	for _, project := range []string{"proj", "gone", ""} {
		if res := record.CreateTracked(c, k.create(t, kind, project, "x", false, &kube.K8sError{Status: http.StatusGatewayTimeout})); !res.Kept {
			t.Fatalf("%s: %+v", project, res)
		}
	}
	SweepGoneProjectRecords(c)
	left := map[string]bool{}
	for _, e := range pendingEntries(t, c) {
		left[e.Project] = true
	}
	if len(left) != 2 || !left["proj"] || !left[""] {
		t.Fatalf("left %v", left)
	}
}

// A status shows a pending create as one neutral line (no names, no
// nonce) and writes nothing.
func TestPendingCreateStatusShowsPendingWithoutWriting(t *testing.T) {
	f, c := newResourceFake(t)
	putWorkbenchCluster(t, f, true)
	k := &fakeKind{objects: map[string]kube.ObjectMeta{}, readErr: &kube.K8sError{Status: http.StatusServiceUnavailable}}
	tc := k.create(t, k.kind(""), "proj", "x", false, &kube.K8sError{Status: http.StatusGatewayTimeout})
	tc.Kind.Part = workbench.PendingPart
	if res := record.CreateTracked(c, tc); !res.Kept {
		t.Fatalf("%+v", res)
	}
	var nonce string
	for _, e := range pendingEntries(t, c) {
		nonce = e.Nonce
	}
	before := len(f.mutations()) + len(f.callsTo(http.MethodPatch, snapshotPathForTest()))
	st, err := GetWorkbenchStatus(c, userClientOf(c, fakeUserToken), "proj")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st.Pending, "1 object this tool created is not recorded yet (pending)") || strings.Contains(st.Pending, nonce) {
		t.Fatalf("pending %q", st.Pending)
	}
	if after := len(f.mutations()) + len(f.callsTo(http.MethodPatch, snapshotPathForTest())); after != before {
		t.Fatalf("the status wrote: %v", f.mutations())
	}
	if p := pendingEntries(t, c); len(p) != 1 {
		t.Fatalf("the status resolved: %v", p)
	}
}
