package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/clock/clocktest"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The two gaps of Finish the hard reset: a run stopped between its create
// and the record update, and the marks-only Finish skipping the guards.

// writesTo counts the requests that may change something (not a read, not
// a server-side dry run).
func writesTo(f *resourceFake) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Method != http.MethodGet && !c.dryRun() {
			n++
		}
	}
	return n
}

// liveDSCUIDOf is the UID of the DSC stored now.
func liveDSCUIDOf(t *testing.T, f *resourceFake) string {
	t.Helper()
	return dscMeta(t, f.get(dscV3Path)).UID
}

// selfManagedDSCI makes the DSCInitialization report self-managed RHOAI
// (the new DSC's status, as the fake's operator writes it, names none).
func selfManagedDSCI(f *resourceFake, platform string) {
	f.put("/apis/dscinitialization.opendatahub.io/v2/dscinitializations/default-dsci", map[string]any{
		"metadata": map[string]any{"name": "default-dsci"}, "status": map[string]any{"release": map[string]any{"name": platform}}})
}

// stoppedAfterCreate runs a hard reset that keeps everything and is stopped
// right after its create: the create succeeds, and the record write that
// follows fails as the run dies (the lock lost).
func stoppedAfterCreate(t *testing.T) (*resourceFake, *Client) {
	t.Helper()
	f, c := ownedFieldsWorld(t)
	operatorRemovesDSCAfter(f, 2)
	serveDSCApply(t, f, nil)
	ctx, cancel := context.WithCancelCause(context.Background())
	stopping := c.WithContext(ctx)
	created := false
	f.beforeRequest = func(r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == dscV3List && r.URL.Query().Get("dryRun") == "":
			created = true
		case created && r.Method == http.MethodPatch && r.URL.Path == operationRecordPath():
			cancel(ErrOperationLockLost)
			f.mu.Lock()
			f.fail["PATCH "+operationRecordPath()] = http.StatusInternalServerError
			f.mu.Unlock()
		}
	}
	res, _ := runHardResetKeeping(t, stopping, true)
	if !res.Success || !strings.Contains(res.Message, "The reset was stopped") {
		t.Fatalf("result = %+v", res)
	}
	f.mu.Lock()
	f.beforeRequest = nil
	delete(f.fail, "PATCH "+operationRecordPath())
	f.mu.Unlock()
	if rec := readHardResetRecord(t, f); rec.Phase != "" || rec.NewUID != "" {
		t.Fatalf("the record got the phase: %+v", rec)
	}
	if len(appliesTo(f))+len(markPatches(f)) != 0 {
		t.Fatal("marks written after the stop")
	}
	selfManagedDSCI(f, dsc.SelfManagedPlatform)
	return f, c
}

// Gap 1: the run stopped between the create and the record update. The
// Components page offers Finish for the DSC that carries the reset's id,
// and Finish takes it as the reset's and puts back the marks.
func TestFinishAdoptsTheDSCTheResetCreatedBeforeItsRecordUpdate(t *testing.T) {
	f, c := stoppedAfterCreate(t)
	rec := readHardResetRecord(t, f)
	m, err := GetDSCManager(c)
	if err != nil || !m.Exists || m.PendingHardReset == nil || !m.PendingHardReset.Adopt || m.PendingHardReset.Phase != "" {
		t.Fatalf("not offered: %+v, %v", m.PendingHardReset, err)
	}
	if raw, _ := json.Marshal(m); strings.Contains(string(raw), rec.CreateID) {
		t.Fatal("the Components page's answer carries the create id")
	}
	fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: m.PendingHardReset.Token})
	if !fin.Success || !strings.Contains(fin.Message, "Put back this tool's marks") {
		t.Fatalf("finish = %+v", fin)
	}
	if raw, _ := json.Marshal(fin); strings.Contains(string(raw), rec.CreateID) {
		t.Fatal("the result carries the create id")
	}
	if !activityNames(f, "default-dsc: the DataScienceCluster this hard reset created (uid ") {
		t.Error("no activity entry for the adoption")
	}
	assertOwnersBack(t, f)
	if hardResetRecordOf(t, f) != "" {
		t.Fatal("record left after Finish")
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
}

// stoppedWhileRestoring is a hard reset stopped right after its create had
// recorded phase restoring-marks: Finish puts back only the marks.
func stoppedWhileRestoring(t *testing.T) (*resourceFake, *Client) {
	t.Helper()
	f, c := ownedFieldsWorld(t)
	operatorRemovesDSCAfter(f, 2)
	serveDSCApply(t, f, nil)
	ctx, cancel := context.WithCancelCause(context.Background())
	stopping := c.WithContext(ctx)
	created := false
	f.beforeRequest = func(r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == dscV3List && r.URL.Query().Get("dryRun") == "":
			created = true
		case created && r.Method == http.MethodGet && r.URL.Path == dscV3Path:
			cancel(ErrOperationLockLost)
		}
	}
	if res, _ := runHardResetKeeping(t, stopping, true); !res.Success {
		t.Fatalf("result = %+v", res)
	}
	f.beforeRequest = nil
	if rec := readHardResetRecord(t, f); rec.Phase != types.DSCHardResetRestoring {
		t.Fatalf("record = %+v", rec)
	}
	selfManagedDSCI(f, dsc.SelfManagedPlatform)
	return f, c
}

// Gap 2: Finish of the marks alone runs the create path's guards, and a
// failed one refuses before anything is written.
func TestFinishMarksOnlyRunsTheOperationGuards(t *testing.T) {
	for _, tc := range []struct {
		name, want, code string
		breakIt          func(t *testing.T, f *resourceFake)
	}{
		{"the CRD stores another version", "now stores v2, not v3", "prerequisites", func(t *testing.T, f *resourceFake) {
			crd := f.get(components.DSCCRDPath)
			for _, v := range ensureMap(crd, "spec")["versions"].([]any) {
				vm := v.(map[string]any)
				vm["storage"] = vm["name"] == "v2"
			}
			f.put(components.DSCCRDPath, crd)
		}},
		{"the CRD cannot be read", "Cannot read the DataScienceCluster CRD", "", func(t *testing.T, f *resourceFake) {
			f.fail["GET "+components.DSCCRDPath] = http.StatusInternalServerError
		}},
		{"another installed operator", "The installed operator is rhods-operator.3.7.0 now, not rhods-operator.3.6.0", "prerequisites", func(t *testing.T, f *resourceFake) {
			sub := "/apis/operators.coreos.com/v1alpha1/namespaces/redhat-ods-operator/subscriptions/rhods-operator"
			f.put(sub, map[string]any{"status": map[string]any{"installedCSV": "rhods-operator.3.7.0"}})
			csv := f.get("/apis/operators.coreos.com/v1alpha1/namespaces/redhat-ods-operator/clusterserviceversions/rhods-operator.3.6.0")
			f.put("/apis/operators.coreos.com/v1alpha1/namespaces/redhat-ods-operator/clusterserviceversions/rhods-operator.3.7.0", deepCopyObject(csv))
		}},
		{"Managed RHOAI", "Managed RHOAI recreates default-dsc itself", "managed_platform", func(t *testing.T, f *resourceFake) {
			selfManagedDSCI(f, "OpenShift AI Cloud Service")
		}},
		{"the operator does not run", "the RHOAI operator must be running", "prerequisites", func(t *testing.T, f *resourceFake) {
			f.put(rhodsOperator, map[string]any{"status": map[string]any{"readyReplicas": 0}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := stoppedWhileRestoring(t)
			m, err := GetDSCManager(c)
			if err != nil || m.PendingHardReset == nil {
				t.Fatalf("pending = %+v, %v", m, err)
			}
			tc.breakIt(t, f)
			before, recBefore := writesTo(f), hardResetRecordOf(t, f)
			fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: m.PendingHardReset.Token})
			if fin.Success || !strings.Contains(fin.Message, tc.want) || !strings.Contains(fin.Message, "Nothing was changed") || (tc.code != "" && fin.ErrorCode != tc.code) {
				t.Fatalf("finish = %+v", fin)
			}
			if writesTo(f) != before || hardResetRecordOf(t, f) != recBefore {
				t.Fatalf("wrote after the refusal: %d writes (before %d)", writesTo(f), before)
			}
		})
	}
}

// The create carries the reset's create id (an annotation, in the POST
// alone) and the server-side timeout; the id is recorded before the create
// and is nowhere in the record's object, its YAML, the steps or the result.
func TestHardResetRecordsItsCreateIDBeforeTheCreate(t *testing.T) {
	f, c := ownedFieldsWorld(t)
	operatorRemovesDSCAfter(f, 2)
	serveDSCApply(t, f, nil)
	var atCreate types.DSCHardResetRecord
	f.beforeRequest = func(r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == dscV3List && r.URL.Query().Get("dryRun") == "" {
			atCreate = readHardResetRecord(t, f)
		}
	}
	res, steps := runHardResetKeeping(t, c, true)
	if !res.Success {
		t.Fatalf("result = %+v", res)
	}
	if atCreate.CreateID == "" || atCreate.CreateStartedAt == "" {
		t.Fatalf("record at the create = %+v", atCreate)
	}
	var post fakeCall
	for _, p := range f.callsTo(http.MethodPost, dscV3List) {
		if !p.dryRun() {
			post = p
		}
	}
	if post.Query.Get("timeout") != kube.CreateTimeoutQuery() {
		t.Fatalf("create query = %v", post.Query)
	}
	var sent map[string]any
	_ = json.Unmarshal([]byte(post.Body), &sent)
	if got := ensureMap(ensureMap(sent, "metadata"), "annotations")[record.CreateIDAnnotation]; got != atCreate.CreateID {
		t.Fatalf("create id sent = %v", got)
	}
	if strings.Contains(atCreate.Object, atCreate.CreateID) || strings.Contains(atCreate.YAML, atCreate.CreateID) || strings.Contains(atCreate.Object, record.CreateIDAnnotation) {
		t.Fatal("the recorded object carries the create id")
	}
	all, _ := json.Marshal([]any{res, steps})
	if strings.Contains(string(all), atCreate.CreateID) {
		t.Fatal("the steps or the result carry the create id")
	}
	if dscMeta(t, f.get(dscV3Path)).Annotations[record.CreateIDAnnotation] != atCreate.CreateID {
		t.Fatal("the created DSC lacks the create id")
	}
}

// A DSC the reset cannot tell as its own is not adopted: neither offered
// nor finished, and nothing is written.
func TestFinishRefusesADSCWithoutTheResetsCreateID(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, f *resourceFake)
	}{
		{"a DSC without the create id", func(t *testing.T, f *resourceFake) {
			k, _ := parseFakePath(dscV3Path)
			f.mu.Lock()
			delete(ensureMap(ensureMap(f.objects[k], "metadata"), "annotations"), record.CreateIDAnnotation)
			f.mu.Unlock()
		}},
		{"another create id", func(t *testing.T, f *resourceFake) {
			k, _ := parseFakePath(dscV3Path)
			f.mu.Lock()
			ensureMap(ensureMap(f.objects[k], "metadata"), "annotations")[record.CreateIDAnnotation] = strings.Repeat("0", 32)
			f.mu.Unlock()
		}},
		{"made before the create's window", func(t *testing.T, f *resourceFake) {
			rec := readHardResetRecord(t, f)
			start, _ := time.Parse(time.RFC3339, rec.CreateStartedAt)
			k, _ := parseFakePath(dscV3Path)
			f.mu.Lock()
			ensureMap(f.objects[k], "metadata")["creationTimestamp"] = start.Add(-2 * time.Minute).Format(time.RFC3339)
			f.mu.Unlock()
		}},
		{"made after the create's window", func(t *testing.T, f *resourceFake) {
			rec := readHardResetRecord(t, f)
			start, _ := time.Parse(time.RFC3339, rec.CreateStartedAt)
			k, _ := parseFakePath(dscV3Path)
			f.mu.Lock()
			ensureMap(f.objects[k], "metadata")["creationTimestamp"] = start.Add(record.PendingCreateBound + time.Minute).Format(time.RFC3339)
			f.mu.Unlock()
		}},
		{"a record from before the create id (alpha.4)", func(t *testing.T, f *resourceFake) {
			rec := readHardResetRecord(t, f)
			rec.CreateID, rec.CreateStartedAt = "", ""
			writeRecord(t, f, rec)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := stoppedAfterCreate(t)
			tc.edit(t, f)
			// Only dismissing the record is offered.
			if m, err := GetDSCManager(c); err != nil || m.PendingHardReset == nil || m.PendingHardReset.Token != "" || m.PendingHardReset.Adopt || m.PendingHardReset.Blocked == "" {
				t.Fatalf("offered: %+v, %v", m.PendingHardReset, err)
			}
			rec := readHardResetRecord(t, f)
			before, recBefore := writesTo(f), hardResetRecordOf(t, f)
			fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: dsc.PendingHardResetToken(&rec, dsc.FinishAdopt, liveDSCUIDOf(t, f))})
			if fin.Success || fin.ErrorCode != "conflict" || !strings.Contains(fin.Message, "now exists, so there is nothing to finish") {
				t.Fatalf("finish = %+v", fin)
			}
			if writesTo(f) != before || hardResetRecordOf(t, f) != recBefore {
				t.Fatal("wrote after the refusal")
			}
		})
	}
}

// A failed read of the DSC refuses: nothing is adopted or written.
func TestFinishRefusesWhenTheDSCCannotBeRead(t *testing.T) {
	f, c := stoppedAfterCreate(t)
	rec := readHardResetRecord(t, f)
	before := writesTo(f)
	f.mu.Lock()
	f.fail["GET "+dscV3List] = http.StatusInternalServerError
	f.mu.Unlock()
	fin, err := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: dsc.PendingHardResetToken(&rec, dsc.FinishAdopt, liveDSCUIDOf(t, f))})
	if err == nil && (fin == nil || fin.Success) {
		t.Fatalf("finish = %+v", fin)
	}
	if writesTo(f) != before || readHardResetRecord(t, f).Phase != "" {
		t.Fatal("wrote after a failed read")
	}
}

// Adopting runs the guards first: a failed one refuses with nothing written
// (the record keeps no phase).
func TestFinishAdoptRunsTheGuardsFirst(t *testing.T) {
	f, c := stoppedAfterCreate(t)
	m, _ := GetDSCManager(c)
	if m.PendingHardReset == nil {
		t.Fatal("not offered")
	}
	f.put(rhodsOperator, map[string]any{"status": map[string]any{"readyReplicas": 0}})
	before, recBefore := writesTo(f), hardResetRecordOf(t, f)
	fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: m.PendingHardReset.Token})
	if fin.Success || !strings.Contains(fin.Message, "This tool's marks are not put back now: the RHOAI operator must be running") ||
		strings.Contains(fin.Message, "Create the DataScienceCluster again") {
		t.Fatalf("finish = %+v", fin)
	}
	if writesTo(f) != before || hardResetRecordOf(t, f) != recBefore {
		t.Fatal("wrote after the refusal")
	}
}

// The adoption cannot be recorded: Finish refuses before any mark is
// written to the DSC.
func TestFinishAdoptRefusesWhenTheRecordCannotBeWritten(t *testing.T) {
	f, c := stoppedAfterCreate(t)
	m, _ := GetDSCManager(c)
	if m.PendingHardReset == nil {
		t.Fatal("not offered")
	}
	f.mu.Lock()
	f.fail["PATCH "+operationRecordPath()] = http.StatusInternalServerError
	f.mu.Unlock()
	fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: m.PendingHardReset.Token})
	if fin.Success || !strings.Contains(fin.Message, "Cannot record that DataScienceCluster default-dsc is the one this hard reset created (HTTP 500)") ||
		!strings.Contains(fin.Message, "Nothing was changed") {
		t.Fatalf("finish = %+v", fin)
	}
	if len(appliesTo(f))+len(markPatches(f)) != 0 {
		t.Fatal("marks written without the record")
	}
}

// A record without marks: Finish adopts the DSC and clears the record,
// writing nothing to the DSC.
func TestFinishAdoptWithoutMarksClearsTheRecord(t *testing.T) {
	f, c := stoppedAfterCreate(t)
	rec := readHardResetRecord(t, f)
	rec.FieldOwners, rec.AnnotationMarks = nil, nil
	writeRecord(t, f, rec)
	m, _ := GetDSCManager(c)
	if m.PendingHardReset == nil || !m.PendingHardReset.Adopt {
		t.Fatalf("pending = %+v", m.PendingHardReset)
	}
	fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: m.PendingHardReset.Token})
	if !fin.Success || !strings.Contains(fin.Message, "DataScienceCluster default-dsc is the one this hard reset created: the hard reset is finished.") {
		t.Fatalf("finish = %+v", fin)
	}
	if len(appliesTo(f))+len(markPatches(f)) != 0 {
		t.Fatal("marks written for a record without marks")
	}
	if hardResetRecordOf(t, f) != "" {
		t.Fatal("record left")
	}
}

// The create id cannot be recorded before the create: nothing is created,
// in the hard reset and in Finish.
func TestNoCreateWithoutTheCreateIDRecorded(t *testing.T) {
	t.Run("hard reset", func(t *testing.T) {
		f, c := ownedFieldsWorld(t)
		operatorRemovesDSCAfter(f, 2)
		serveDSCApply(t, f, nil)
		deletes := 0
		f.beforeRequest = func(r *http.Request) {
			// The second delete of the DSC is the real one (after its dry
			// run): from then on the record cannot be written.
			if r.Method == http.MethodDelete && r.URL.Path == dscV3Path {
				if deletes++; deletes < 2 {
					return
				}
				f.mu.Lock()
				f.fail["PATCH "+operationRecordPath()] = http.StatusInternalServerError
				f.mu.Unlock()
			}
		}
		res, _ := runHardResetKeeping(t, c, true)
		if res.Success || !strings.Contains(res.Message, "the create could not be recorded before it was sent (HTTP 500), so nothing was created.") ||
			!strings.Contains(res.Message, "Finish the hard reset") {
			t.Fatalf("result = %+v", res)
		}
		// The dry run may go first (it stores nothing); the create may not.
		if createdDSC(f) || realPosts(f) != 0 {
			t.Fatal("created without the create id recorded")
		}
	})
	t.Run("finish", func(t *testing.T) {
		f, c := stoppedBeforeCreate(t)
		f.mu.Lock()
		f.fail["PATCH "+operationRecordPath()] = http.StatusInternalServerError
		f.mu.Unlock()
		res := finish(t, c)
		if res.Success || !strings.Contains(res.Message, "The hard reset is not finished: the create could not be recorded before it was sent (HTTP 500), so nothing was created.") {
			t.Fatalf("finish = %+v", res)
		}
		if realPosts(f) != 0 {
			t.Fatal("created without the create id recorded")
		}
	})
}

// A create of the reset that failed on the server may still be stored
// until its bound passes: Finish creates nothing before then, and after it
// creates the object with a new create id.
func TestFinishWaitsOutAnEarlierCreatesBound(t *testing.T) {
	clk := clocktest.NewAutoFake()
	t.Cleanup(kube.SetClockForTest(clk))
	f, c := ownedFieldsWorld(t)
	operatorRemovesDSCAfter(f, 2)
	serveDSCApply(t, f, nil)
	f.fail["POST "+dscV3List] = http.StatusGatewayTimeout
	res, _ := runHardResetKeeping(t, c, true)
	if res.Success || !strings.Contains(res.Message, "creating the release default failed") {
		t.Fatalf("result = %+v", res)
	}
	first := readHardResetRecord(t, f)
	delete(f.fail, "POST "+dscV3List)
	selfManagedDSCI(f, dsc.SelfManagedPlatform)
	if m, _ := GetDSCManager(c); m.PendingHardReset == nil || !m.PendingHardReset.EarlierCreatePending {
		t.Fatalf("pending = %+v: the page must say the earlier create may still be stored", m.PendingHardReset)
	}
	before := writesTo(f)
	early := finish(t, c)
	if early.Success || early.ErrorCode != "conflict" || !strings.Contains(early.Message, "may still store it for up to "+record.PendingCreateBound.String()) {
		t.Fatalf("finish = %+v", early)
	}
	if writesTo(f) != before {
		t.Fatal("wrote before the bound passed")
	}
	clk.Advance(record.PendingCreateBound + time.Second)
	if m, _ := GetDSCManager(c); m.PendingHardReset == nil || m.PendingHardReset.EarlierCreatePending {
		t.Fatalf("pending after the bound = %+v", m.PendingHardReset)
	}
	if fin := finish(t, c); !fin.Success {
		t.Fatalf("finish = %+v", fin)
	}
	ann := dscMeta(t, f.get(dscV3Path)).Annotations[record.CreateIDAnnotation]
	if ann == "" || ann == first.CreateID {
		t.Fatalf("create id on the DSC = %q (first %q)", ann, first.CreateID)
	}
}
