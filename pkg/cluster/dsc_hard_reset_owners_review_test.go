package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The review round of the hard reset's marks: Finish trusts only known
// marks and the reviewed record, the marks come from the read the delete is
// bound to, the record stays until they are back, an apply never drops a
// field its manager owns, and a legacy record finishes without marks.

func operationRecordPath() string {
	return rhoai.NamespacedPath("v1", "configmaps", record.GetActivityNamespace(), record.OperationConfigMapName)
}

// readHardResetRecord returns the stored hard reset record.
func readHardResetRecord(t *testing.T, f *resourceFake) types.DSCHardResetRecord {
	t.Helper()
	var rec types.DSCHardResetRecord
	if err := json.Unmarshal([]byte(hardResetRecordOf(t, f)), &rec); err != nil {
		t.Fatalf("record: %v", err)
	}
	return rec
}

// writeRecordJSON stores raw as the hard reset record (someone editing the
// ConfigMap).
func writeRecordJSON(t *testing.T, f *resourceFake, raw string) {
	t.Helper()
	cm := f.get(operationRecordPath())
	ensureMap(cm, "data")[record.DSCHardResetKey] = raw
	f.put(operationRecordPath(), cm)
}

func writeRecord(t *testing.T, f *resourceFake, rec types.DSCHardResetRecord) {
	t.Helper()
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	writeRecordJSON(t, f, string(raw))
}

// stoppedBeforeCreate is ownedFieldsWorld after a hard reset that kept
// everything and timed out, once the operator removed the old DSC: Finish
// may create it now.
func stoppedBeforeCreate(t *testing.T) (*resourceFake, *Client) {
	t.Helper()
	f, c := ownedFieldsWorld(t)
	if res, _ := runHardResetKeeping(t, c, true); res.Success || res.ErrorCode != "timeout" {
		t.Fatalf("result = %+v", res)
	}
	f.mu.Lock()
	k, _ := parseFakePath(dscV3Path)
	delete(f.objects, k)
	f.mu.Unlock()
	f.put("/apis/dscinitialization.opendatahub.io/v2/dscinitializations/default-dsci", map[string]any{
		"metadata": map[string]any{"name": "default-dsci"}, "status": map[string]any{"release": map[string]any{"name": dsc.SelfManagedPlatform}}})
	serveDSCApply(t, f, nil)
	return f, c
}

func finish(t *testing.T, c *Client) *types.OperationResponse {
	t.Helper()
	pending, err := dsc.PendingHardReset(c, nil)
	if err != nil || pending == nil {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	res, err := FinishDSCHardReset(c, types.DSCFinishRequest{Name: pending.Name, Token: pending.Token})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func createdDSC(f *resourceFake) bool {
	for _, p := range f.callsTo(http.MethodPost, dscV3List) {
		if !p.dryRun() {
			return true
		}
	}
	return false
}

// Item 1: a record edited after the review is refused (the token covers the
// marks), and one that names a pair this tool does not write, or a portal
// mark without a state, is refused before anything is created.
func TestFinishRefusesForgedOrEditedMarks(t *testing.T) {
	t.Run("edited after the review", func(t *testing.T) {
		f, c := stoppedBeforeCreate(t)
		pending, _ := dsc.PendingHardReset(c, nil)
		rec := readHardResetRecord(t, f)
		rec.FieldOwners = rec.FieldOwners[:1]
		writeRecord(t, f, rec)
		res, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: pending.Name, Token: pending.Token})
		if res.Success || res.ErrorCode != "conflict" || !strings.Contains(res.Message, "changed since you reviewed it") || createdDSC(f) {
			t.Fatalf("finish = %+v", res)
		}
	})
	for _, tc := range []struct {
		name string
		edit func(rec *types.DSCHardResetRecord)
		want string
	}{
		{"MaaS's manager on kueue", func(rec *types.DSCHardResetRecord) {
			rec.FieldOwners = append(rec.FieldOwners, types.DSCFieldOwner{Manager: serving.MaaSDSCManager, Path: []string{"spec", "components", "kueue", "managementState"}})
		}, "names field manager " + serving.MaaSDSCManager + " on spec.components.kueue.managementState"},
		{"a component manager on another component", func(rec *types.DSCHardResetRecord) {
			rec.FieldOwners = append(rec.FieldOwners, types.DSCFieldOwner{Manager: kueueManager, Path: []string{"spec", "components", "aigateway", "managementState"}})
		}, "names field manager " + kueueManager},
		{"a component the CRD does not know", func(rec *types.DSCHardResetRecord) {
			rec.FieldOwners = append(rec.FieldOwners, types.DSCFieldOwner{Manager: "rhoai-nightly-updater-dsc-nosuch", Path: []string{"spec", "components", "nosuch", "managementState"}})
		}, "rhoai-nightly-updater-dsc-nosuch"},
		{"another field of a component", func(rec *types.DSCHardResetRecord) {
			rec.FieldOwners = append(rec.FieldOwners, types.DSCFieldOwner{Manager: kueueManager, Path: []string{"spec", "components", "kueue", "defaultLocalQueueName"}})
		}, "kueue.defaultLocalQueueName"},
		{"a portal mark that is no state", func(rec *types.DSCHardResetRecord) {
			rec.AnnotationMarks[0].Value = "Managed; anything"
		}, "names annotation " + serving.MaaSPortalAnnotation},
		{"the portal mark by another manager", func(rec *types.DSCHardResetRecord) {
			rec.AnnotationMarks[0].Manager = serving.MaaSDSCManager
		}, "names annotation " + serving.MaaSPortalAnnotation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := stoppedBeforeCreate(t)
			rec := readHardResetRecord(t, f)
			tc.edit(&rec)
			writeRecord(t, f, rec)
			res := finish(t, c) // a fresh review of the forged record
			if res.Success || res.ErrorCode != "validation" || !strings.Contains(res.Message, tc.want) || !strings.Contains(res.Message, "Nothing was changed") {
				t.Fatalf("finish = %+v", res)
			}
			if createdDSC(f) || len(appliesTo(f))+len(markPatches(f)) != 0 {
				t.Fatal("created or marked after the refusal")
			}
		})
	}
	t.Run("the states the schema allows, and unset", func(t *testing.T) {
		f, c := stoppedBeforeCreate(t)
		rec := readHardResetRecord(t, f)
		rec.AnnotationMarks[0].Value = serving.MaaSPortalUnset
		writeRecord(t, f, rec)
		if res := finish(t, c); !res.Success {
			t.Fatalf("finish = %+v", res)
		}
		if got := dscMeta(t, f.get(dscV3Path)).Annotations[serving.MaaSPortalAnnotation]; got != serving.MaaSPortalUnset {
			t.Fatalf("mark = %q", got)
		}
	})
}

// Item 2: the marks are those of the read the delete is bound to: here only
// the portal's annotation changes between the plan's read and that one.
func TestHardResetRecordsTheMarksOfTheReadTheDeleteIsBoundTo(t *testing.T) {
	f, c := ownedFieldsWorld(t)
	operatorRemovesDSCAfter(f, 2)
	serveDSCApply(t, f, nil)
	deletes := 0
	f.beforeRequest = func(r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != dscV3Path {
			return
		}
		if deletes++; deletes == 1 { // the dry run: after the plan's read, before deleteCheck's
			f.mu.Lock()
			defer f.mu.Unlock()
			k, _ := parseFakePath(dscV3Path)
			meta := ensureMap(f.objects[k], "metadata")
			ensureMap(meta, "annotations")[serving.MaaSPortalAnnotation] = serving.MaaSPortalUnset
			f.bumpRV(meta)
		}
	}
	res, _ := runHardResetKeeping(t, c, true)
	if !res.Success || strings.Contains(res.Message, "The DataScienceCluster exists. ") {
		t.Fatalf("result = %+v", res)
	}
	if m := recordedHardReset(t, f).AnnotationMarks; len(m) != 1 || m[0].Value != serving.MaaSPortalUnset {
		t.Fatalf("recorded marks = %+v (from the plan's read?)", m)
	}
	if got := dscMeta(t, f.get(dscV3Path)).Annotations[serving.MaaSPortalAnnotation]; got != serving.MaaSPortalUnset {
		t.Fatalf("mark on the new DSC = %q", got)
	}
	// The delete was bound to the read the marks came from.
	var del fakeCall
	for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
		if !d.dryRun() {
			del = d
		}
	}
	if !strings.Contains(del.Body, `"resourceVersion":"166624436"`) {
		t.Fatalf("delete = %s", del.Body)
	}
}

// Item 3: the run stops right after the create, or between the restores of
// two managers: the record stays (phase restoring-marks, the new UID), the
// Components page offers Finish for the DSC that exists, and Finish puts
// back the rest, then clears the record.
func TestHardResetStoppedWhileRestoringIsFinishedByFinish(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stopAt int // the n-th read of the new DSC after the create
	}{
		{"right after the create", 1},
		{"between two managers' restores", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := ownedFieldsWorld(t)
			operatorRemovesDSCAfter(f, 2)
			serveDSCApply(t, f, nil)
			ctx, cancel := context.WithCancelCause(context.Background())
			stopping := c.WithContext(ctx)
			created, reads := false, 0
			f.beforeRequest = func(r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == dscV3List && r.URL.Query().Get("dryRun") == "":
					created = true
				case created && r.Method == http.MethodGet && r.URL.Path == dscV3Path:
					if reads++; reads == tc.stopAt {
						cancel(ErrOperationLockLost)
					}
				}
			}
			res, _ := runHardResetKeeping(t, stopping, true)
			if !res.Success || !strings.Contains(res.Message, "The reset was stopped ("+ErrOperationLockLost.Error()+") while it put back these marks: use Finish the hard reset") {
				t.Fatalf("result = %+v", res)
			}
			if strings.Contains(res.Message, "lost this tool's mark") || strings.Contains(res.Message, "Clean up will then") {
				t.Fatalf("a stop is no lost mark: %s", res.Message)
			}
			if tc.stopAt == 2 && len(appliesTo(f)) != 1 {
				t.Fatalf("applies before the stop = %+v", appliesTo(f))
			}
			f.beforeRequest = nil
			// The guards Finish runs read the platform (the new DSC's
			// status, as the fake's operator writes it, names none).
			selfManagedDSCI(f, dsc.SelfManagedPlatform)
			rec := readHardResetRecord(t, f)
			newUID := dscMeta(t, f.get(dscV3Path)).UID
			if rec.Phase != types.DSCHardResetRestoring || rec.NewUID != newUID || newUID == liveDSCUID {
				t.Fatalf("record phase %q uid %q, DSC %q", rec.Phase, rec.NewUID, newUID)
			}
			m, err := GetDSCManager(c)
			if err != nil || !m.Exists || m.PendingHardReset == nil || m.PendingHardReset.Phase != types.DSCHardResetRestoring {
				t.Fatalf("manager = %+v, %v", m.PendingHardReset, err)
			}
			fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: m.PendingHardReset.Token})
			if !fin.Success || !strings.Contains(fin.Message, "Put back this tool's marks") {
				t.Fatalf("finish = %+v", fin)
			}
			assertOwnersBack(t, f)
			if hardResetRecordOf(t, f) != "" {
				t.Fatal("record left after Finish")
			}
			if m, _ := GetDSCManager(c); m.PendingHardReset != nil {
				t.Fatalf("still offered: %+v", m.PendingHardReset)
			}
			posts := 0
			for _, p := range f.callsTo(http.MethodPost, dscV3List) {
				if !p.dryRun() {
					posts++
				}
			}
			if posts != 1 {
				t.Fatalf("created %d times", posts)
			}
		})
	}
	t.Run("a DSC that is not the one it created", func(t *testing.T) {
		f, c := ownedFieldsWorld(t)
		rec := types.DSCHardResetRecord{Name: "default-dsc", APIVersion: rhoai.DSCGroup + "/v3", Object: `{"apiVersion":"` + rhoai.DSCGroup + `/v3"}`, OperatorCSV: "rhods-operator.3.6.0",
			Phase: types.DSCHardResetRestoring, NewUID: "another-uid", FieldOwners: []types.DSCFieldOwner{{Manager: kueueManager, Path: []string{"spec", "components", "kueue", "managementState"}}}}
		f.put(operationRecordPath(), map[string]any{"data": map[string]any{}})
		writeRecord(t, f, rec)
		if m, _ := GetDSCManager(c); m.PendingHardReset == nil || m.PendingHardReset.Token != "" || m.PendingHardReset.Blocked == "" {
			t.Fatalf("Finish offered for another DSC: %+v", m.PendingHardReset)
		}
		res, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: dsc.PendingHardResetToken(&rec, dsc.FinishMarks, liveDSCUIDOf(t, f))})
		if res.Success || res.ErrorCode != "conflict" || len(appliesTo(f)) != 0 {
			t.Fatalf("finish = %+v", res)
		}
	})
}

// Item 4: an apply replaces its manager's earlier apply, so a field that
// manager's Apply entry already owns on the new DSC goes into the body at
// its current value (the fake drops what an apply leaves out, as the API
// server does); an entry that owns what a body cannot name is not applied.
func TestHardResetApplyKeepsWhatTheManagerAlreadyApplied(t *testing.T) {
	prior := func(fields map[string]any) func(f *resourceFake) {
		return func(f *resourceFake) {
			prev := f.onGet
			done := false
			f.onGet = func(k fakeKey, obj map[string]any) {
				prev(k, obj)
				if done || k.plural != "datascienceclusters" || ensureMap(obj, "metadata")["uid"] == liveDSCUID {
					return
				}
				done = true
				for _, o := range []map[string]any{f.objects[k], obj} {
					meta := ensureMap(o, "metadata")
					entries, _ := meta["managedFields"].([]any)
					meta["managedFields"] = append(entries, map[string]any{"manager": serving.MaaSDSCManager, "operation": "Apply", "fieldsV1": fields})
				}
			}
		}
	}
	t.Run("an earlier apply's field", func(t *testing.T) {
		f, c := ownedFieldsWorld(t)
		operatorRemovesDSCAfter(f, 2)
		serveDSCApply(t, f, nil)
		prior(fieldsOf("spec.components.aigateway.batchGateway.managementState", maasState))(f)
		res, _ := runHardResetKeeping(t, c, true)
		if !res.Success || strings.Contains(res.Message, "The DataScienceCluster exists. ") {
			t.Fatalf("result = %+v", res)
		}
		if s, ok := components.LookupState(comps(f.get(dscV3Path)), []string{"aigateway", "batchGateway"}); !ok || s != "Removed" {
			t.Fatalf("batchGateway = %q, %v: dropped by the apply", s, ok)
		}
		var maas string
		for _, a := range appliesTo(f) {
			if a.Query.Get("fieldManager") == serving.MaaSDSCManager {
				maas = a.Body
			}
		}
		if !strings.Contains(maas, `"batchGateway":{"managementState":"Removed"}`) {
			t.Fatalf("MaaS's apply = %s", maas)
		}
		assertOwnersBack(t, f)
	})
	t.Run("something a body cannot name", func(t *testing.T) {
		f, c := ownedFieldsWorld(t)
		operatorRemovesDSCAfter(f, 2)
		serveDSCApply(t, f, nil)
		prior(map[string]any{"f:spec": map[string]any{"f:components": map[string]any{"f:aigateway": map[string]any{"f:managementState": map[string]any{}}}},
			"f:status": map[string]any{"f:conditions": map[string]any{`k:{"type":"Ready"}`: map[string]any{}}}})(f)
		res, _ := runHardResetKeeping(t, c, true)
		if !res.Success || !strings.Contains(res.Message, serving.MaaSDSCManager+" already owns fields an apply of these alone would drop, so this tool did not apply it") {
			t.Fatalf("result = %+v", res)
		}
		for _, a := range appliesTo(f) {
			if a.Query.Get("fieldManager") == serving.MaaSDSCManager {
				t.Fatalf("applied as MaaS's manager: %s", a.Body)
			}
		}
	})
}

// Item 6: a record from before the marks were kept (neither key) finishes
// the reset with no mark written.
func TestFinishLegacyRecordCreatesWithoutMarks(t *testing.T) {
	f, c := stoppedBeforeCreate(t)
	var raw map[string]any
	if err := json.Unmarshal([]byte(hardResetRecordOf(t, f)), &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw, "fieldOwners")
	delete(raw, "annotationMarks")
	legacy, _ := json.Marshal(raw)
	if strings.Contains(string(legacy), "fieldOwners") || strings.Contains(string(legacy), "annotationMarks") {
		t.Fatal("keys still there")
	}
	writeRecordJSON(t, f, string(legacy))
	res := finish(t, c)
	if !res.Success || strings.Contains(res.Message, "The DataScienceCluster exists. ") {
		t.Fatalf("finish = %+v", res)
	}
	if !createdDSC(f) || len(appliesTo(f))+len(markPatches(f)) != 0 {
		t.Fatalf("created %v, applies %d, mark patches %d", createdDSC(f), len(appliesTo(f)), len(markPatches(f)))
	}
	if _, ok := dscMeta(t, f.get(dscV3Path)).Annotations[serving.MaaSPortalAnnotation]; ok {
		t.Fatal("a legacy record put a mark on the DSC")
	}
	if hardResetRecordOf(t, f) != "" {
		t.Fatal("record left")
	}
}

// The reset created its DSC (restoring-marks) and that DSC was deleted
// since: Finish refuses to create it again, so the page offers no Finish,
// only Dismiss, and says why and what Create DataScienceCluster does.
func TestHardResetWhoseCreatedDSCIsGoneOffersOnlyDismiss(t *testing.T) {
	f, c := ownedFieldsWorld(t)
	rec := types.DSCHardResetRecord{Name: "default-dsc", APIVersion: rhoai.DSCGroup + "/v3", Object: `{"apiVersion":"` + rhoai.DSCGroup + `/v3"}`, OperatorCSV: "rhods-operator.3.6.0",
		StartedAt: "2026-11-30T10:00:00Z", Phase: types.DSCHardResetRestoring, NewUID: liveDSCUIDOf(t, f),
		FieldOwners: []types.DSCFieldOwner{{Manager: kueueManager, Path: []string{"spec", "components", "kueue", "managementState"}}}}
	f.put(operationRecordPath(), map[string]any{"data": map[string]any{}})
	writeRecord(t, f, rec)
	f.mu.Lock()
	k, _ := parseFakePath(dscV3Path)
	delete(f.objects, k)
	f.mu.Unlock()
	m, err := GetDSCManager(c)
	if err != nil || m.Exists || m.PendingHardReset == nil {
		t.Fatalf("manager = %+v, %v", m, err)
	}
	p := m.PendingHardReset
	if p.Token != "" || !strings.Contains(p.Blocked, "which is gone now") || !strings.Contains(p.Blocked, "Create DataScienceCluster creates the release default") ||
		strings.Contains(p.Blocked, "Nothing was changed") || !p.CanDismiss || p.DismissToken == "" {
		t.Fatalf("pending = %+v: only Dismiss is offered, with the reason", p)
	}
	// What the server does with the create the page used to offer.
	res, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: dsc.PendingHardResetToken(&rec, dsc.FinishCreate, "")})
	if res.Success || res.ErrorCode != "conflict" || !strings.Contains(res.Message, "which is gone now") {
		t.Fatalf("finish = %+v", res)
	}
	if posts := f.callsTo(http.MethodPost, dscV3List); len(posts) != 0 {
		t.Fatalf("created: %+v", posts)
	}
}
