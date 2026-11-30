package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/clock/clocktest"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kueue"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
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

// createIDOf is obj's create-id annotation (record.CreateIDAnnotation).
func createIDOf(obj map[string]any) string {
	ann, _ := obj["metadata"].(map[string]any)["annotations"].(map[string]any)
	s, _ := ann[record.CreateIDAnnotation].(string)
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
	want := "Storage nightly-workbench-storage in proj was created, but this tool could not record it as its own (the record write failed: HTTP 500) nor delete it again (the delete failed: HTTP 500). It stays, remembered as a pending create of this tool"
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
	if pvc == nil || e.Kind != "PersistentVolumeClaim" || e.Part != workbench.PendingPart || e.By != "alice" || e.ActorRole != record.ActorRoleUser || len(e.Nonce) != 32 || createIDOf(pvc) != e.Nonce {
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
		ensureMap(obj, "metadata")["creationTimestamp"] = kube.Clock().Now().UTC().Format(time.RFC3339)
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

// clearFailures drops every injected failure.
func clearFailures(f *resourceFake) {
	f.mu.Lock()
	f.fail = map[string]int{}
	f.mu.Unlock()
}

// The record's change fails at its second apply (the pending entry's
// removal) after its first recorded the storage: the storage is this
// tool's and is not deleted again; the entry stays until the next Set up
// removes it.
func TestPendingCreatePartialFinalizeKeepsTheRecordedObject(t *testing.T) {
	f, c := newResourceFake(t)
	putWorkbenchCluster(t, f, true)
	u := workbenchUser(f, c)
	snapshot := snapshotPathForTest()
	created := false
	armAfterCreate(f, wbPVCs, func() { created = true })
	prev := f.intercept
	failed := 0
	f.intercept = func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if created && failed == 0 && r.Method == http.MethodPatch && r.URL.Path == snapshot && strings.Contains(string(body), record.PendingCreatesKey) && !strings.Contains(string(body), `\"nonce\"`) {
			failed++
			f.status(w, http.StatusInternalServerError, "boom")
			return true
		}
		return prev != nil && prev(w, r, body)
	}
	if res := wbSteps(t, u, types.WorkbenchRequest{Action: "setup", Project: "proj"}); !res.Success {
		t.Fatalf("%+v", res)
	}
	rec, _ := workbench.ReadRecord(c.WithContext(context.Background()))
	got, _ := rec.Get("proj")
	if failed != 1 || got.StorageUID == "" || !f.has(wbPVC) || got.StorageUID != f.get(wbPVC)["metadata"].(map[string]any)["uid"] || len(f.callsTo(http.MethodDelete, wbPVC)) != 0 {
		t.Fatalf("failed %d, record %+v, storage %v, deletes %d", failed, got, f.has(wbPVC), len(f.callsTo(http.MethodDelete, wbPVC)))
	}
	if p := pendingEntries(t, c); len(p) != 1 {
		t.Fatalf("pending %+v", p)
	}
	if res := wbSteps(t, u, types.WorkbenchRequest{Action: "setup", Project: "proj"}); !res.Success {
		t.Fatalf("again %+v", res)
	}
	if p := pendingEntries(t, c); len(p) != 0 {
		t.Fatalf("pending left %+v", p)
	}
}

// A user's create kept pending is adopted by a cluster-admin's Delete
// (as Clean up runs it) as the user's: who made it, their role and project
// UID, not the admin.
func TestPendingCreateAdoptedAsItsCreator(t *testing.T) {
	f, c := newResourceFake(t)
	putWorkbenchCluster(t, f, true)
	u := workbenchUser(f, c)
	armAfterCreate(f, wbPVCs, func() {
		f.fail["PATCH "+snapshotPathForTest()] = http.StatusInternalServerError
		f.fail["DELETE "+wbPVC] = http.StatusInternalServerError
	})
	if res := wbSteps(t, u, types.WorkbenchRequest{Action: "setup", Project: "proj"}); res.Success {
		t.Fatalf("%+v", res)
	}
	clearFailures(f)
	admin := userClientOf(c, fakeUserToken)
	admin.SetUsername("kube:admin")
	wbSteps(t, admin, types.WorkbenchRequest{Action: "teardown", Project: "proj"})
	rec, _ := workbench.ReadRecord(c.WithContext(context.Background()))
	got, _ := rec.Get("proj")
	nsUID := f.get(wbProjectNS)["metadata"].(map[string]any)["uid"]
	if got.StorageUID == "" || got.By != "alice" || got.ActorRole != record.ActorRoleUser || got.ProjectUID != nsUID {
		t.Fatalf("record %+v", got)
	}
	if p := pendingEntries(t, c); len(p) != 0 {
		t.Fatalf("pending left %+v", p)
	}
}

// Distributed workloads: a LocalQueue kept pending is adopted by the next
// Set up; one whose record is about another setup now is left alone.
func TestPendingCreateKueueKeptThenAdopted(t *testing.T) {
	for _, otherSetup := range []bool{false, true} {
		t.Run(fmt.Sprintf("record about another setup %v", otherSetup), func(t *testing.T) {
			f, u := putKueueCluster(t)
			armAfterCreate(f, kqLQs, func() {
				f.fail["PATCH "+snapshotPathForTest()] = http.StatusInternalServerError
				f.fail["DELETE "+kqLQ] = http.StatusInternalServerError
			})
			res, _ := runKueueOp(t, u, types.KueueRequest{Action: "setup", Project: "proj"})
			if res.Success || !strings.Contains(res.Message, "remembered as a pending create") {
				t.Fatalf("%+v", res)
			}
			clearFailures(f)
			lqUID := f.get(kqLQ)["metadata"].(map[string]any)["uid"]
			if otherSetup {
				if err := record.WriteSnapshotKey(u.WithContext(context.Background()), kueue.RecordKey, "rhoai-nightly-updater-kueue", `{"project":"other","projectUID":"other-uid"}`); err != nil {
					t.Fatal(err)
				}
				// The opt-out resolves too, and changes no queue.
				runKueueOp(t, u, types.KueueRequest{Action: "optout"})
				if kueueRecord(t, u).LocalQueueUID != "" || !f.has(kqLQ) {
					t.Fatalf("adopted into another setup: %+v", kueueRecord(t, u))
				}
			} else {
				if res, _ := runKueueOp(t, u, types.KueueRequest{Action: "setup", Project: "proj"}); !res.Success {
					t.Fatalf("again %+v", res)
				}
				if got := kueueRecord(t, u).LocalQueueUID; got != lqUID {
					t.Fatalf("LocalQueue %v recorded %q", lqUID, got)
				}
			}
			if p := pendingEntries(t, u); len(p) != 0 {
				t.Fatalf("pending left %+v", p)
			}
		})
	}
}

// The Queue hardware profile adopted after its create: as created
// (generation 1) its resourceVersion is the opt-out's baseline and the
// opt-out deletes it; changed since (generation 2) it is recorded as
// changed outside this tool and the opt-out keeps it.
func TestPendingCreateProfileBaseline(t *testing.T) {
	for _, generation := range []int{1, 2} {
		t.Run(fmt.Sprintf("generation %d", generation), func(t *testing.T) {
			f, u := putKueueCluster(t)
			if res, _ := runKueueOp(t, u, types.KueueRequest{Action: "setup", Project: "proj"}); !res.Success {
				t.Fatalf("setup %+v", res)
			}
			profiles := strings.TrimSuffix(kqProfile, "/"+kueue.ProfileName)
			armAfterCreate(f, profiles, func() {
				f.fail["PATCH "+snapshotPathForTest()] = http.StatusInternalServerError
				f.fail["DELETE "+kqProfile] = http.StatusInternalServerError
			})
			if res, _ := runKueueOp(t, u, types.KueueRequest{Action: "optin"}); res.Success {
				t.Fatalf("opt-in %+v", res)
			}
			clearFailures(f)
			f.mu.Lock()
			meta := ensureMap(f.objects[func() fakeKey { k, _ := parseFakePath(kqProfile); return k }()], "metadata")
			meta["generation"] = generation
			rv := meta["resourceVersion"]
			f.mu.Unlock()
			if res, _ := runKueueOp(t, u, types.KueueRequest{Action: "optin"}); !res.Success {
				t.Fatalf("opt-in again %+v", res)
			}
			o := kueueRecord(t, u).OptIn
			want := fmt.Sprint(rv)
			if generation != 1 {
				want = kueue.ProfileEditedOutside
			}
			if o == nil || o.ProfileUID == "" || o.ProfileResourceVersion != want {
				t.Fatalf("opt-in record %+v, want baseline %q", o, want)
			}
			deletes := len(f.callsTo(http.MethodDelete, kqProfile))
			runKueueOp(t, u, types.KueueRequest{Action: "optout"})
			if generation == 1 && f.has(kqProfile) || generation != 1 && (!f.has(kqProfile) || len(f.callsTo(http.MethodDelete, kqProfile)) != deletes) {
				t.Fatalf("profile there %v after the opt-out", f.has(kqProfile))
			}
		})
	}
}

// Models: a model kept pending is adopted by the next Set up.
func TestPendingCreateModelKeptThenAdopted(t *testing.T) {
	mc := newModelsCluster(t)
	u := projectModelUser(mc)
	armAfterCreate(mc.f, strings.TrimSuffix(testModelPath, "/qwen25-05b-instruct"), func() {
		mc.f.fail["PATCH "+snapshotPathForTest()] = http.StatusInternalServerError
		mc.f.fail["DELETE "+testModelPath] = http.StatusInternalServerError
	})
	req := types.ProjectModelRequest{Action: "setup", Project: "proj", Model: "qwen25-05b-instruct"}
	if res, _ := runProjectModelForTest(t, u, req); res.Success || !strings.Contains(res.Message, "remembered as a pending create") {
		t.Fatalf("%+v", res)
	}
	clearFailures(mc.f)
	if res, _ := runProjectModelForTest(t, u, req); !res.Success {
		t.Fatalf("again %+v", res)
	}
	rec, err := serving.ReadModelsRecord(u.WithContext(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	if e := rec[serving.ModelRecordKey("proj", "qwen25-05b-instruct")]; e.UID == "" || e.UID != mc.f.get(testModelPath)["metadata"].(map[string]any)["uid"] {
		t.Fatalf("record %+v", e)
	}
	if p := pendingEntries(t, u); len(p) != 0 {
		t.Fatalf("pending left %+v", p)
	}
}

// fakeKind is a PendingKind over objects held by the test: read answers
// as readErr says, created objects keep the annotations they were sent
// with and are made now (kube.Clock); Record writes recordKey's entry
// (when set) through the users' caps; deletes counts the undos.
type fakeKind struct {
	objects        map[string]kube.ObjectMeta
	readErr        error
	recordErr      error
	recordedUIDErr error
	recorded       []string
	nextUID        int
	deletes        int
	onUndo         func()
}

func newFakeKind() *fakeKind {
	return &fakeKind{objects: map[string]kube.ObjectMeta{}, readErr: &kube.K8sError{Status: http.StatusServiceUnavailable}}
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
		Record: func(tc *kube.Client, e record.PendingCreate, meta kube.ObjectMeta) error {
			if k.recordErr != nil {
				return k.recordErr
			}
			if recordKey != "" {
				entry := e.Project + "/" + e.Name
				o := e.Owner()
				data, _ := json.Marshal(map[string]string{"uid": meta.UID, "by": o.By, "actorRole": o.ActorRole, "projectUID": o.ProjectUID})
				if err := record.AdmitUserEntryNamed(tc, recordKey, entry, e.Project, nil, data); err != nil {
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
		RecordedUID: func(c *kube.Client, project, name string) (string, error) {
			if k.recordedUIDErr != nil {
				return "", k.recordedUIDErr
			}
			raw, err := record.ReadSnapshotKey(c, recordKey)
			all := map[string]struct {
				UID string `json:"uid"`
			}{}
			if raw != "" {
				_ = json.Unmarshal([]byte(raw), &all)
			}
			return all[project+"/"+name].UID, err
		},
	}
}

// create is a TrackedCreate of project/name whose create stores the
// object (made) and fails with createErr.
func (k *fakeKind) create(kind record.PendingKind, project, name string, made bool, createErr error) record.TrackedCreate {
	return record.TrackedCreate{Kind: kind, Project: project, Name: name, Entry: project + "/" + name, Object: map[string]any{"metadata": map[string]any{"name": name}},
		Create: func(o map[string]any) (kube.ObjectMeta, bool, error) {
			k.nextUID++
			meta := kube.ObjectMeta{Name: name, Namespace: project, UID: fmt.Sprintf("thing-%d", k.nextUID), Annotations: map[string]string{},
				CreationTimestamp: kube.Clock().Now().UTC().Format(time.RFC3339)}
			for key, v := range o["metadata"].(map[string]any)["annotations"].(map[string]any) {
				meta.Annotations[key] = v.(string)
			}
			if made {
				k.objects[project+"/"+name] = meta
			}
			return meta, createErr == nil, createErr
		},
		Undo: func(string) error {
			k.deletes++
			if k.onUndo != nil {
				k.onUndo()
			}
			return nil
		},
	}
}

var (
	errTimeout  = &kube.K8sError{Status: http.StatusGatewayTimeout}
	errRejected = &kube.K8sError{Status: http.StatusUnprocessableEntity}
)

// A failed read of the object keeps the entry; a second create of the same
// object is refused while it stays; resolution keeps it while the read
// fails and adopts a made object with the nonce. Nothing is deleted.
func TestPendingCreateReadErrorKeepsTheEntryAndRefusesTheSlot(t *testing.T) {
	_, c := newResourceFake(t)
	k := newFakeKind()
	kind := k.kind("")
	res := record.CreateTracked(c, k.create(kind, "proj", "x", true, errTimeout))
	if res.Outcome != record.TrackedCreateFailed || !res.Kept || len(pendingEntries(t, c)) != 1 {
		t.Fatalf("%+v %v", res, pendingEntries(t, c))
	}
	again := record.CreateTracked(c, k.create(kind, "proj", "x", true, nil))
	if again.Outcome != record.TrackedNotStarted || record.ErrorCode(again.Err) != record.ErrorCodePendingCreate || k.nextUID != 1 {
		t.Fatalf("second create: %+v (creates %d)", again, k.nextUID)
	}
	record.ResolvePending(c, "proj", kind)
	if len(pendingEntries(t, c)) != 1 || len(k.recorded) != 0 {
		t.Fatal("an entry whose object cannot be read was resolved")
	}
	k.readErr = nil
	record.ResolvePending(c, "proj", kind)
	if len(pendingEntries(t, c)) != 0 || len(k.recorded) != 1 || k.recorded[0] != "thing-1" {
		t.Fatalf("not adopted: %v %v", pendingEntries(t, c), k.recorded)
	}
	if k.deletes != 0 {
		t.Fatalf("%d deletes", k.deletes)
	}
}

// A refused create (a 4xx) made nothing: its entry goes on the 404 at
// once. One that timed out may still store its object: its entry stays
// on a 404 until the server's limit and the margin passed since it
// started. An object with the nonce made outside the create's window is
// not adopted.
func TestPendingCreateTimeoutKeepsTheEntryUntilItsBound(t *testing.T) {
	clk := clocktest.NewFake()
	t.Cleanup(kube.SetClockForTest(clk))
	_, c := newResourceFake(t)
	k := newFakeKind()
	k.readErr = nil
	kind := k.kind("")
	if res := record.CreateTracked(c, k.create(kind, "proj", "refused", false, errRejected)); res.Outcome != record.TrackedCreateFailed || res.Kept || len(pendingEntries(t, c)) != 0 {
		t.Fatalf("refused: %+v %v", res, pendingEntries(t, c))
	}
	if res := record.CreateTracked(c, k.create(kind, "proj", "late", false, errTimeout)); !res.Kept {
		t.Fatalf("timed out: %+v", res)
	}
	clk.Advance(record.PendingCreateBound - time.Second)
	record.ResolvePending(c, "proj", kind)
	if len(pendingEntries(t, c)) != 1 {
		t.Fatal("dropped on a 404 while the create could still store its object")
	}
	clk.Advance(2 * time.Second)
	record.ResolvePending(c, "proj", kind)
	if len(pendingEntries(t, c)) != 0 {
		t.Fatal("kept after the create's bound")
	}
	// Made with the nonce, but before the create could have made it.
	k.readErr = &kube.K8sError{Status: http.StatusServiceUnavailable}
	if res := record.CreateTracked(c, k.create(kind, "proj", "old", true, errTimeout)); !res.Kept {
		t.Fatalf("%+v", res)
	}
	m := k.objects["proj/old"]
	m.CreationTimestamp = clk.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	k.objects["proj/old"] = m
	k.readErr = nil
	record.ResolvePending(c, "proj", kind)
	if len(k.recorded) != 0 || len(pendingEntries(t, c)) != 0 || k.deletes != 0 {
		t.Fatalf("recorded %v, pending %v, deletes %d", k.recorded, pendingEntries(t, c), k.deletes)
	}
}

// The create's bound passes while the object is read (the read began
// before it, answered 404, and the create may have committed after that
// read): the entry is kept, since only a read begun after the bound says
// the create stored nothing. The next resolution, whose read begins after
// the bound, drops it.
func TestPendingCreateBoundPassingDuringTheReadKeepsTheEntry(t *testing.T) {
	clk := clocktest.NewFake()
	t.Cleanup(kube.SetClockForTest(clk))
	_, c := newResourceFake(t)
	k := newFakeKind()
	k.readErr = nil
	kind := k.kind("")
	if res := record.CreateTracked(c, k.create(kind, "proj", "late", false, errTimeout)); !res.Kept {
		t.Fatalf("timed out: %+v", res)
	}
	clk.Advance(record.PendingCreateBound - time.Second)
	read := kind.Read
	crossing := true
	kind.Read = func(c *kube.Client, project, name string) (kube.ObjectMeta, bool, error) {
		meta, found, err := read(c, project, name)
		if crossing {
			crossing = false
			clk.Advance(2 * time.Second) // the bound passes while the GET is under way
		}
		return meta, found, err
	}
	record.ResolvePending(c, "proj", kind)
	if len(pendingEntries(t, c)) != 1 {
		t.Fatal("dropped on a 404 read that began before the create's bound")
	}
	record.ResolvePending(c, "proj", kind)
	if len(pendingEntries(t, c)) != 0 {
		t.Fatal("kept after a 404 read begun after the bound")
	}
}

// A project recipe's Clean up removal (WithoutPendingResolution) leaves
// every pending create alone: the Clean up resolved its own run's before
// it began, and a part's removal must not adopt or drop another run's (a
// model's teardown resolves every model of the project otherwise).
func TestPendingCreateResolutionSkippedForARecipeCleanup(t *testing.T) {
	_, c := newResourceFake(t)
	k := newFakeKind() // its object cannot be read: the create's entry is kept
	kind := k.kind("")
	if res := record.CreateTracked(c, k.create(kind, "proj", "theirs", true, errTimeout)); !res.Kept {
		t.Fatalf("%+v", res)
	}
	k.readErr = nil
	reads := 0
	read := kind.Read
	kind.Read = func(c *kube.Client, project, name string) (kube.ObjectMeta, bool, error) {
		reads++
		return read(c, project, name)
	}
	skip := c.WithContext(record.WithoutPendingResolution(context.Background()))
	record.ResolvePending(skip, "proj", kind)
	if reads != 0 || len(k.recorded) != 0 || len(pendingEntries(t, c)) != 1 {
		t.Fatalf("%d reads, recorded %v, pending %v", reads, k.recorded, pendingEntries(t, c))
	}
	record.ResolvePending(c, "proj", kind)
	if reads != 1 || len(pendingEntries(t, c)) != 0 {
		t.Fatalf("an action of its own: %d reads, pending %v", reads, pendingEntries(t, c))
	}
}

// The record's change fails: a fresh read of the record decides. The
// object it does not hold is deleted again; while it cannot be read the
// object stays, not deleted, and the entry with it. The entry's removal
// after the delete again removes only its own entry (its nonce), not one
// written for the object since.
func TestPendingCreateFinalizeFailureReadsTheRecord(t *testing.T) {
	t.Run("record unreadable", func(t *testing.T) {
		_, c := newResourceFake(t)
		k := newFakeKind()
		k.recordErr, k.recordedUIDErr = errTimeout, errTimeout
		res := record.CreateTracked(c, k.create(k.kind(""), "proj", "x", true, nil))
		if res.Outcome != record.TrackedKept || k.deletes != 0 || len(pendingEntries(t, c)) != 1 {
			t.Fatalf("%+v deletes %d", res, k.deletes)
		}
	})
	t.Run("not recorded", func(t *testing.T) {
		f, c := newResourceFake(t)
		k := newFakeKind()
		k.recordErr = errTimeout
		const other = "ffffffffffffffffffffffffffffffff"
		k.onUndo = func() {
			pending := pendingEntries(t, c)
			for slot, e := range pending {
				e.Nonce = other
				pending[slot] = e
			}
			raw, _ := json.Marshal(pending)
			if err := record.WriteSnapshotKey(c.WithContext(context.Background()), record.PendingCreatesKey, "rhoai-nightly-updater-pending-creates", string(raw)); err != nil {
				t.Fatal(err)
			}
		}
		res := record.CreateTracked(c, k.create(k.kind(""), "proj", "x", true, nil))
		pending := pendingEntries(t, c)
		if res.Outcome != record.TrackedUndone || k.deletes != 1 || len(pending) != 1 {
			t.Fatalf("%+v deletes %d pending %v", res, k.deletes, pending)
		}
		for _, e := range pending {
			if e.Nonce != other {
				t.Fatalf("pending %+v", e)
			}
		}
		_ = f
	})
}

// userSnapshot writes the snapshot ConfigMap with data (keys kept: the
// pending creates written so far).
func userSnapshot(t *testing.T, f *resourceFake, data map[string]string) {
	t.Helper()
	old, _ := f.get(snapshotPathForTest())["data"].(map[string]any)
	merged := map[string]string{}
	for k, v := range old {
		merged[k] = v.(string)
	}
	for k, v := range data {
		merged[k] = v
	}
	cm, _ := json.Marshal(map[string]any{"metadata": map[string]any{"name": record.SnapshotConfigMapName}, "data": merged})
	f.putJSON(snapshotPathForTest(), string(cm))
}

// bigEntry is a user's workbenches entry (of bob, in project big) that
// takes size bytes of the budget.
func bigEntry(size int) string {
	name := "big/" + workbench.Name
	value := func(pad int) string {
		v, _ := json.Marshal(map[string]string{"by": "bob", "actorRole": record.ActorRoleUser, "projectUID": "ns-big", "pad": strings.Repeat("x", pad)})
		return string(v)
	}
	pad := size - len(name) - 4 - len(value(0))
	raw, _ := json.Marshal(map[string]json.RawMessage{name: json.RawMessage(value(pad))})
	return string(raw)
}

func aliceIn(c *Client, project string) *Client {
	u := userClientOf(c, fakeUserToken)
	u.SetUsername("alice")
	u.SetProjectUser("ns-" + project)
	return u
}

// The byte budget: a pending entry reserves room for the largest entry of
// its class (refused when only that room is missing), and recording its
// object does not count the pending entry it replaces.
func TestPendingCreateByteBudget(t *testing.T) {
	t.Run("reserve", func(t *testing.T) {
		f, c := newResourceFake(t)
		userSnapshot(t, f, map[string]string{workbench.RecordKey: bigEntry(record.MaxUserRecordBytes - 1000)})
		k := newFakeKind()
		res := record.CreateTracked(aliceIn(c, "p"), k.create(k.kind(workbench.RecordKey), "p", workbench.Name, true, nil))
		if res.Outcome != record.TrackedNotStarted || record.ErrorCode(res.Err) != record.ErrorCodeRecordsFull || k.nextUID != 0 {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("record replaces the pending entry", func(t *testing.T) {
		f, c := newResourceFake(t)
		k := newFakeKind()
		kind := k.kind(workbench.RecordKey)
		if res := record.CreateTracked(aliceIn(c, "p"), k.create(kind, "p", workbench.Name, true, errTimeout)); !res.Kept {
			t.Fatalf("%+v", res)
		}
		userSnapshot(t, f, map[string]string{workbench.RecordKey: bigEntry(record.MaxUserRecordBytes - 300)})
		k.readErr = nil
		record.ResolvePending(aliceIn(c, "p"), "p", kind)
		if len(k.recorded) != 1 || len(pendingEntries(t, c)) != 0 {
			t.Fatalf("not recorded: %v %v", k.recorded, pendingEntries(t, c))
		}
	})
}

// The entry ceiling counts users' pending entries that add an entry of
// the class.
func TestPendingCreateCountsInTheEntryCeiling(t *testing.T) {
	f, c := newResourceFake(t)
	entries := map[string]any{}
	for i := range record.MaxUserRecordEntries - 1 {
		entries[fmt.Sprintf("q%d/%s", i, workbench.Name)] = map[string]string{"uid": "wb", "by": fmt.Sprintf("u%d", i), "actorRole": record.ActorRoleUser, "projectUID": fmt.Sprintf("ns-q%d", i)}
	}
	raw, _ := json.Marshal(entries)
	userSnapshot(t, f, map[string]string{workbench.RecordKey: string(raw)})
	k := newFakeKind()
	kind := k.kind(workbench.RecordKey)
	if res := record.CreateTracked(aliceIn(c, "p"), k.create(kind, "p", workbench.Name, true, errTimeout)); !res.Kept {
		t.Fatalf("the last entry: %+v", res)
	}
	carol := userClientOf(c, fakeUserToken)
	carol.SetUsername("carol")
	carol.SetProjectUser("ns-r")
	res := record.CreateTracked(carol, k.create(kind, "r", workbench.Name, true, nil))
	if res.Outcome != record.TrackedNotStarted || !strings.Contains(record.ErrorText(carol, res.Err), fmt.Sprintf("(%d entries)", record.MaxUserRecordEntries)) {
		t.Fatalf("%+v", res)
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
	userSnapshot(t, f, map[string]string{workbench.RecordKey: string(raw)})
	last := fmt.Sprintf("p%d", record.MaxUserRecordProjectsPerUser)
	k := newFakeKind()
	kind := k.kind(workbench.RecordKey)
	if res := record.CreateTracked(aliceIn(c, last), k.create(kind, last, workbench.Name, true, errTimeout)); res.Outcome != record.TrackedCreateFailed || !res.Kept {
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
	other := fmt.Sprintf("p%d", record.MaxUserRecordProjectsPerUser+1)
	res := record.CreateTracked(aliceIn(c, other), k.create(kind, other, workbench.Name, true, nil))
	if res.Outcome != record.TrackedNotStarted || record.ErrorCode(res.Err) != record.ErrorCodeRecordsFull || k.nextUID != 1 {
		t.Fatalf("%+v", res)
	}
	k.readErr = nil
	record.ResolvePending(aliceIn(c, last), last, kind)
	if len(k.recorded) != 1 || len(pendingEntries(t, c)) != 0 {
		t.Fatalf("not adopted: %v %v", k.recorded, pendingEntries(t, c))
	}
}

// Another user of the project resolving alice's pending create records it
// as alice's, admitted by her caps (which it was reserved in), not theirs:
// bob is at his own per-user cap.
func TestPendingCreateResolvedByAnotherUserIsAdmittedAsTheCreators(t *testing.T) {
	f, c := newResourceFake(t)
	entries := map[string]any{}
	for i := range record.MaxUserRecordProjectsPerUser {
		p := fmt.Sprintf("b%d", i)
		f.putJSON("/api/v1/namespaces/"+p, fmt.Sprintf(`{"metadata":{"name":%q,"uid":"ns-%s"},"status":{"phase":"Active"}}`, p, p))
		entries[p+"/"+workbench.Name] = map[string]string{"uid": "wb-" + p, "by": "bob", "actorRole": record.ActorRoleUser, "projectUID": "ns-" + p}
	}
	f.putJSON("/api/v1/namespaces/p", `{"metadata":{"name":"p","uid":"ns-p"},"status":{"phase":"Active"}}`)
	raw, _ := json.Marshal(entries)
	userSnapshot(t, f, map[string]string{workbench.RecordKey: string(raw)})
	k := newFakeKind()
	kind := k.kind(workbench.RecordKey)
	if res := record.CreateTracked(aliceIn(c, "p"), k.create(kind, "p", workbench.Name, true, errTimeout)); !res.Kept {
		t.Fatalf("%+v", res)
	}
	bob := userClientOf(c, fakeUserToken)
	bob.SetUsername("bob")
	bob.SetProjectUser("ns-p")
	k.readErr = nil
	record.ResolvePending(bob, "p", kind)
	if len(k.recorded) != 1 || len(pendingEntries(t, c)) != 0 {
		t.Fatalf("not adopted: %v %v", k.recorded, pendingEntries(t, c))
	}
	got, _ := record.ReadSnapshotKey(c.WithContext(context.Background()), workbench.RecordKey)
	all := map[string]map[string]string{}
	_ = json.Unmarshal([]byte(got), &all)
	if e := all["p/"+workbench.Name]; e["uid"] != "thing-1" || e["by"] != "alice" || e["actorRole"] != record.ActorRoleUser {
		t.Fatalf("record %v", e)
	}
}

// ResolvePending resolves the given project's entries only.
func TestPendingCreateResolveStaysInItsProject(t *testing.T) {
	_, c := newResourceFake(t)
	k := newFakeKind()
	kind := k.kind("")
	for _, p := range []string{"proj", "other"} {
		if res := record.CreateTracked(c, k.create(kind, p, "x", true, errTimeout)); !res.Kept {
			t.Fatalf("%+v", res)
		}
	}
	k.readErr = nil
	record.ResolvePending(c, "proj", kind)
	left := pendingEntries(t, c)
	if len(left) != 1 || len(k.recorded) != 1 {
		t.Fatalf("left %v, recorded %v", left, k.recorded)
	}
	for _, e := range left {
		if e.Project != "other" {
			t.Fatalf("left %+v", e)
		}
	}
}

// The background check forgets a pending entry whose namespace is gone or
// was made again (another UID); one whose namespace is there, and a
// cluster-scoped object's, stay.
func TestPendingCreatePrunedWithItsProject(t *testing.T) {
	f, c := newResourceFake(t)
	f.putJSON("/api/v1/namespaces/proj", `{"metadata":{"name":"proj","uid":"ns-proj"},"status":{"phase":"Active"}}`)
	f.putJSON("/api/v1/namespaces/remade", `{"metadata":{"name":"remade","uid":"ns-new"},"status":{"phase":"Active"}}`)
	k := newFakeKind()
	kind := k.kind("")
	for _, p := range []string{"proj", "remade", "gone", ""} {
		u := userClientOf(c, fakeUserToken)
		u.SetUsername("kube:admin")
		if p == "proj" || p == "remade" {
			u.SetProjectUser(map[string]string{"proj": "ns-proj", "remade": "ns-old"}[p])
		}
		if res := record.CreateTracked(u, k.create(kind, p, "x", false, errTimeout)); !res.Kept {
			t.Fatalf("%s: %+v", p, res)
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
	// Even when every project reads as gone, a cluster-scoped object's
	// entry stays.
	if _, err := record.ForgetGonePendingCreates(c, func(string, string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if p := pendingEntries(t, c); len(p) != 1 {
		t.Fatalf("left %v", p)
	}
}

// A change whose apply answered without a resourceVersion is not written
// on: it starts over from a fresh read, so its later write cannot pass on
// a version that does not hold the first one.
func TestPendingCreateApplyWithoutVersionStartsOver(t *testing.T) {
	f, c := newResourceFake(t)
	k := newFakeKind()
	snapshot := snapshotPathForTest()
	answered := false
	f.intercept = func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if !answered && r.Method == http.MethodPatch && r.URL.Path == snapshot && strings.Contains(string(body), `"`+workbench.RecordKey+`"`) {
			answered = true
			f.write(w, http.StatusOK, map[string]any{"metadata": map[string]any{"name": record.SnapshotConfigMapName}})
			return true
		}
		return false
	}
	res := record.CreateTracked(c, k.create(k.kind(workbench.RecordKey), "proj", "x", true, nil))
	raw, err := record.ReadSnapshotKey(c.WithContext(context.Background()), workbench.RecordKey)
	if err != nil {
		t.Fatal(err)
	}
	if !answered || res.Outcome != record.TrackedRecorded || !strings.Contains(raw, "thing-1") || len(pendingEntries(t, c)) != 0 {
		t.Fatalf("answered %v, %+v, record %q, pending %v", answered, res, raw, pendingEntries(t, c))
	}
}

// A status shows a pending create as one neutral line (no names, no
// nonce) and writes nothing.
func TestPendingCreateStatusShowsPendingWithoutWriting(t *testing.T) {
	f, c := newResourceFake(t)
	putWorkbenchCluster(t, f, true)
	k := newFakeKind()
	tc := k.create(k.kind(""), "proj", "x", false, errTimeout)
	tc.Kind.Part = workbench.PendingPart
	if res := record.CreateTracked(c, tc); !res.Kept {
		t.Fatalf("%+v", res)
	}
	var nonce string
	for _, e := range pendingEntries(t, c) {
		nonce = e.Nonce
	}
	before := len(f.mutations()) + len(f.callsTo(http.MethodPatch, snapshotPathForTest()))
	gets := len(f.callsTo(http.MethodGet, snapshotPathForTest()))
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
	if n := len(f.callsTo(http.MethodGet, snapshotPathForTest())) - gets; n != 1 {
		t.Fatalf("the status read the snapshot %d times", n)
	}
	if p := pendingEntries(t, c); len(p) != 1 {
		t.Fatalf("the status resolved: %v", p)
	}
}

// A project recipe's workbench step whose Notebook create is left pending
// records that create's nonce, reported by CreateTracked through the real
// action (never shown). The preview counts the workbench as the run's (by
// its create-id, made in its create's window) without a write; Clean up,
// under the lock, adopts it first (the record then holds its UID, the
// pending entry is gone), counts it with that UID, and its removal deletes
// it: the run's evidence is never dropped while the workbench stays. A
// workbench a separate setup of the same user made (another create-id) is
// never counted.
func TestProjectRecipePendingWorkbenchResolvedByCreateID(t *testing.T) {
	f, c := newResourceFake(t)
	putWorkbenchCluster(t, f, true)
	u := workbenchUser(f, c)
	snapshot := snapshotPathForTest()
	armed := true
	armAfterCreate(f, wbNotebooks, func() {
		if armed {
			armed = false
			f.fail["PATCH "+snapshot] = http.StatusInternalServerError
			f.fail["DELETE "+wbNotebook] = http.StatusInternalServerError
		}
	})
	steps := ProjectRecipeSteps(types.ProjectRecipe{Project: "proj", Steps: []string{recipeStepWorkbench}})
	st := &RecipeState{}
	res, err := steps[0].Run(u, st, func(UpdateStepEvent) {})
	if err != nil || res.Success {
		t.Fatalf("setup %+v %v", res, err)
	}
	var nonce string
	for _, e := range pendingEntries(t, c) {
		if e.Kind == "Notebook" {
			nonce = e.Nonce
		}
	}
	nb := f.get(wbNotebook)
	if nonce == "" || nb == nil || createIDOf(nb) != nonce || len(st.Created) != 0 ||
		!slices.Equal(st.Pending, []types.RecipePendingPart{{Part: recipeStepWorkbench, Nonce: nonce}}) {
		t.Fatalf("pending %v, created %v, entry nonce %q", st.Pending, st.Created, nonce)
	}
	if strings.Contains(res.Message+strings.Join(res.Logs, " "), nonce) {
		t.Fatal("the nonce is shown")
	}
	f.mu.Lock()
	delete(f.fail, "PATCH "+snapshot)
	delete(f.fail, "DELETE "+wbNotebook)
	f.mu.Unlock()
	run := &types.RecipeRun{ID: "r1", User: "alice", ProjectRecipe: &types.ProjectRecipe{Project: "proj", Steps: []string{recipeStepWorkbench}}, PendingParts: st.Pending}
	resolve := func(adopt bool) (types.ProjectRecipe, []string) {
		t.Helper()
		spec, ok := ProjectRecipeCleanup(run)
		if !ok {
			t.Fatal("no clean up offered")
		}
		unresolved, adoptable := ProjectRecipeResolvePending(u, run, &spec, adopt)
		if len(unresolved) != 0 {
			t.Fatalf("unresolved %v", unresolved)
		}
		return spec, adoptable
	}
	uid := nb["metadata"].(map[string]any)["uid"].(string)
	want := []types.RecipeCreatedPart{{Part: recipeStepWorkbench, UID: uid}}
	// Another run's Clean up (another create-id) resolves only its own
	// pending creates: this one stays pending, its workbench not adopted.
	other := &types.RecipeRun{ID: "r0", User: "alice", ProjectRecipe: &types.ProjectRecipe{Project: "proj", Steps: []string{recipeStepWorkbench}},
		PendingParts: []types.RecipePendingPart{{Part: recipeStepWorkbench, Nonce: "0123456789abcdef0123456789abcdef"}}}
	otherSpec, _ := ProjectRecipeCleanup(other)
	if unresolved, _ := ProjectRecipeResolvePending(u, other, &otherSpec, true); len(unresolved) != 0 || len(otherSpec.Parts) != 0 || len(pendingEntries(t, c)) != 1 {
		t.Fatalf("another run's clean up: unresolved %v, parts %v, pending %v", unresolved, otherSpec.Parts, pendingEntries(t, c))
	}
	patches := len(f.callsTo(http.MethodPatch, snapshot))
	if spec, adoptable := resolve(false); !slices.Equal(spec.Parts, want) || !slices.Equal(adoptable, []string{recipeStepWorkbench}) {
		t.Fatalf("preview: parts %v, adoptable %v", spec.Parts, adoptable)
	}
	if n := len(f.callsTo(http.MethodPatch, snapshot)) - patches; n != 0 || len(pendingEntries(t, c)) != 1 {
		t.Fatalf("the preview wrote the snapshot %d times; pending %v", n, pendingEntries(t, c))
	}
	spec, adoptable := resolve(true)
	if !slices.Equal(spec.Parts, want) || len(adoptable) != 0 || len(pendingEntries(t, c)) != 0 {
		t.Fatalf("clean up: parts %v, adoptable %v, pending %v", spec.Parts, adoptable, pendingEntries(t, c))
	}
	removal := ProjectRecipeSteps(spec)[0]
	if chk, err := removal.Check(u, &RecipeState{}); err != nil || chk.Done {
		t.Fatalf("removal check %+v %v", chk, err)
	}
	if res, err := removal.Run(u, &RecipeState{}, func(UpdateStepEvent) {}); err != nil || !res.Success || f.has(wbNotebook) {
		t.Fatalf("removal %+v %v: the workbench the run made is left", res, err)
	}
	// A separate Set up by the same user, right after: another workbench,
	// another create-id, recorded as the tool's; not the run's.
	if res := wbSteps(t, u, types.WorkbenchRequest{Action: "setup", Project: "proj"}); !res.Success {
		t.Fatalf("separate setup: %+v", res)
	}
	for _, adopt := range []bool{false, true} {
		if spec, adoptable := resolve(adopt); len(spec.Parts) != 0 || len(adoptable) != 0 {
			t.Fatalf("a separate setup's workbench counted as the run's: %v %v", spec.Parts, adoptable)
		}
	}
}

// The updater stops right after a project recipe step's create (the
// process dies: only the run's record, written before the step started,
// is left; its planned create-id). Whether the create was recorded as the
// tool's or is still pending, Resume claims the workbench as the run's by
// that create-id, and the run's Clean up removes it. A workbench of
// someone else in its place (no create-id of the run) is not claimed.
func TestProjectRecipeResumeClaimsWhatACrashedAttemptMade(t *testing.T) {
	for _, recorded := range []bool{false, true} {
		f, c := newResourceFake(t)
		putWorkbenchCluster(t, f, true)
		u := workbenchUser(f, c)
		steps := ProjectRecipeSteps(types.ProjectRecipe{Project: "proj", Steps: []string{recipeStepWorkbench}})
		saved := &RecipeState{}
		steps[0].Prepare(saved) // the runner's record write before the step starts
		snapshot := snapshotPathForTest()
		if !recorded {
			// The process dies after the create: nothing after it happens.
			armed := true
			armAfterCreate(f, wbNotebooks, func() {
				if armed {
					armed = false
					f.fail["PATCH "+snapshot] = http.StatusInternalServerError
					f.fail["DELETE "+wbNotebook] = http.StatusInternalServerError
				}
			})
		}
		dying := saved.Clone()
		if _, err := steps[0].Run(u, &dying, func(UpdateStepEvent) {}); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		delete(f.fail, "PATCH "+snapshot)
		delete(f.fail, "DELETE "+wbNotebook)
		f.mu.Unlock()
		nb := f.get(wbNotebook)
		if nb == nil || createIDOf(nb) != saved.Pending[0].Nonce {
			t.Fatalf("recorded %v: the workbench does not carry the planned create-id", recorded)
		}
		uid := nb["metadata"].(map[string]any)["uid"].(string)
		// Resume: a new process, from the record (dying's State is lost).
		resumed := saved.Clone()
		steps = ProjectRecipeSteps(types.ProjectRecipe{Project: "proj", Steps: []string{recipeStepWorkbench}})
		chk, err := steps[0].Check(u, &resumed)
		switch {
		case err != nil || chk.Blocked != "":
			t.Fatalf("recorded %v: resume check %+v %v", recorded, chk, err)
		case !chk.Done:
			if res, err := steps[0].Run(u, &resumed, func(UpdateStepEvent) {}); err != nil || !res.Success {
				t.Fatalf("recorded %v: resume %+v %v", recorded, res, err)
			}
		}
		if !slices.Equal(resumed.Created, []types.RecipeCreatedPart{{Part: recipeStepWorkbench, UID: uid}}) || creates(f, wbNotebooks) != 1 {
			t.Fatalf("recorded %v: claimed %v (%d creates)", recorded, resumed.Created, creates(f, wbNotebooks))
		}
		run := &types.RecipeRun{ID: "r1", User: "alice", ProjectRecipe: &types.ProjectRecipe{Project: "proj", Steps: []string{recipeStepWorkbench}}, CreatedParts: resumed.Created, PendingParts: resumed.Pending}
		spec, ok := ProjectRecipeCleanup(run)
		if unresolved, _ := ProjectRecipeResolvePending(u, run, &spec, true); !ok || len(unresolved) != 0 {
			t.Fatalf("clean up %+v %v", spec, ok)
		}
		removal := ProjectRecipeSteps(spec)[0]
		if chk, err := removal.Check(u, &RecipeState{}); err != nil || chk.Done {
			t.Fatalf("recorded %v: removal check %+v %v", recorded, chk, err)
		}
		if res, err := removal.Run(u, &RecipeState{}, func(UpdateStepEvent) {}); err != nil || !res.Success || f.has(wbNotebook) {
			t.Fatalf("recorded %v: clean up %+v %v", recorded, res, err)
		}
		// Someone else's workbench in its place: not the run's.
		f.putJSON(wbNotebook, `{"metadata":{"name":"nightly-workbench","namespace":"proj","uid":"someone-else","creationTimestamp":"2026-11-27T10:00:00Z"}}`)
		other := saved.Clone()
		if chk, err := steps[0].Check(u, &other); err != nil || chk.Blocked == "" || len(other.Created) != 0 {
			t.Fatalf("recorded %v: another workbench: %+v %v, claimed %v", recorded, chk, err, other.Created)
		}
		run.CreatedParts = nil
		spec, _ = ProjectRecipeCleanup(run)
		if ProjectRecipeResolvePending(u, run, &spec, true); len(spec.Parts) != 0 {
			t.Fatalf("recorded %v: another workbench counted at Clean up: %v", recorded, spec.Parts)
		}
	}
}

// recipeStepWorkbench is the project recipe step of the workbench.
const recipeStepWorkbench = "workbench"
