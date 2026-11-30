package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/clock/clocktest"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The review round of the create id: the reviewed action binds Finish, the
// create's window starts right before the create is sent, a clear refusal
// lifts the wait, and a DSC being deleted is not finished on.

// realPosts counts the creates of a DSC that were sent (not dry runs).
func realPosts(f *resourceFake) int {
	n := 0
	for _, p := range f.callsTo(http.MethodPost, dscV3List) {
		if !p.dryRun() {
			n++
		}
	}
	return n
}

// testClock gives the test its own auto-advancing fake clock, so it can
// move the time past a bound with Advance.
func testClock(t *testing.T) *clocktest.Fake {
	t.Helper()
	clk := clocktest.NewAutoFake()
	t.Cleanup(kube.SetClockForTest(clk))
	return clk
}

// A token reviewed for "take the DSC" never creates one: the DSC is gone
// and the create's bound has passed when it is sent.
func TestFinishAdoptTokenNeverCreates(t *testing.T) {
	clk := testClock(t)
	f, c := stoppedAfterCreate(t)
	m, _ := GetDSCManager(c)
	if m.PendingHardReset == nil {
		t.Fatal("not offered")
	}
	k, _ := parseFakePath(dscV3Path)
	f.mu.Lock()
	delete(f.objects, k)
	f.mu.Unlock()
	clk.Advance(record.PendingCreateBound + time.Minute)
	posts := realPosts(f)
	fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: m.PendingHardReset.Token})
	if fin.Success || fin.ErrorCode != "conflict" || !strings.Contains(fin.Message, "changed since you reviewed it") {
		t.Fatalf("finish = %+v", fin)
	}
	if realPosts(f) != posts {
		t.Fatal("created on a token reviewed for taking the DSC")
	}
}

// createFailedWith runs a hard reset whose create gets status (after its
// dry run passed) and returns the world, ready for Finish.
func createFailedWith(t *testing.T, status int) (*resourceFake, *Client) {
	t.Helper()
	f, c := ownedFieldsWorld(t)
	operatorRemovesDSCAfter(f, 2)
	serveDSCApply(t, f, nil)
	f.fail["POST "+dscV3List] = status
	res, _ := runHardResetKeeping(t, c, true)
	if res.Success || !strings.Contains(res.Message, "creating the release default failed") {
		t.Fatalf("result = %+v", res)
	}
	f.mu.Lock()
	delete(f.fail, "POST "+dscV3List)
	f.mu.Unlock()
	selfManagedDSCI(f, dsc.SelfManagedPlatform)
	return f, c
}

// A token reviewed for "create" never takes a DSC that appeared since (the
// timed-out create stored late): Finish refuses, nothing is written.
func TestFinishCreateTokenNeverAdopts(t *testing.T) {
	f, c := createFailedWith(t, http.StatusGatewayTimeout)
	m, _ := GetDSCManager(c)
	if m.Exists || m.PendingHardReset == nil {
		t.Fatalf("pending = %+v", m.PendingHardReset)
	}
	rec := readHardResetRecord(t, f)
	if rec.CreateID == "" {
		t.Fatal("no create id after an uncertain create")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(rec.Object), &obj); err != nil {
		t.Fatal(err)
	}
	meta := ensureMap(obj, "metadata")
	meta["annotations"] = map[string]any{record.CreateIDAnnotation: rec.CreateID}
	meta["creationTimestamp"] = rec.CreateStartedAt
	f.put(dscV3Path, obj)
	before := writesTo(f)
	fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: m.PendingHardReset.Token})
	if fin.Success || fin.ErrorCode != "conflict" || !strings.Contains(fin.Message, "changed since you reviewed it") {
		t.Fatalf("finish = %+v", fin)
	}
	if writesTo(f) != before {
		t.Fatal("wrote on a token reviewed for the create")
	}
}

// The create's window starts right before the create is sent: a slow list
// and dry run do not push the created DSC out of it, and a run stopped
// before its UID is recorded is still finished by taking that DSC.
func TestCreateWindowStartsRightBeforeTheCreate(t *testing.T) {
	clk := testClock(t)
	f, c := ownedFieldsWorld(t)
	operatorRemovesDSCAfter(f, 2)
	serveDSCApply(t, f, nil)
	ctx, cancel := context.WithCancelCause(context.Background())
	created := false
	f.beforeRequest = func(r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == dscV3List && r.URL.Query().Get("dryRun") == "All":
			clk.Advance(3 * time.Minute) // a slow dry run
		case r.Method == http.MethodPost && r.URL.Path == dscV3List:
			created = true
		case created && r.Method == http.MethodPatch && r.URL.Path == operationRecordPath():
			cancel(ErrOperationLockLost)
			f.mu.Lock()
			f.fail["PATCH "+operationRecordPath()] = http.StatusInternalServerError
			f.mu.Unlock()
		}
	}
	res, _ := runHardResetKeeping(t, c.WithContext(ctx), true)
	if !res.Success {
		t.Fatalf("result = %+v", res)
	}
	f.mu.Lock()
	f.beforeRequest = nil
	delete(f.fail, "PATCH "+operationRecordPath())
	f.mu.Unlock()
	selfManagedDSCI(f, dsc.SelfManagedPlatform)
	m, err := GetDSCManager(c)
	if err != nil || m.PendingHardReset == nil {
		t.Fatalf("not offered: %+v, %v", m.PendingHardReset, err)
	}
	fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: m.PendingHardReset.Token})
	if !fin.Success {
		t.Fatalf("finish = %+v", fin)
	}
	assertOwnersBack(t, f)
}

// A create refused outright (a 4xx) stored nothing: the record forgets the
// create, so Finish is not held for the create's bound.
func TestRefusedCreateDoesNotHoldFinish(t *testing.T) {
	f, c := createFailedWith(t, http.StatusUnprocessableEntity)
	if rec := readHardResetRecord(t, f); rec.CreateID != "" || rec.CreateStartedAt != "" {
		t.Fatalf("record keeps the refused create: %+v", rec)
	}
	if m, _ := GetDSCManager(c); m.PendingHardReset == nil || m.PendingHardReset.EarlierCreatePending {
		t.Fatalf("pending = %+v", m.PendingHardReset)
	}
	if fin := finish(t, c); !fin.Success {
		t.Fatalf("finish = %+v", fin)
	}
}

// When the record cannot forget a refused create, the wait stays (fail
// closed).
func TestRefusedCreateKeepsTheWaitWhenTheRecordCannotBeWritten(t *testing.T) {
	f, c := ownedFieldsWorld(t)
	operatorRemovesDSCAfter(f, 2)
	serveDSCApply(t, f, nil)
	f.fail["POST "+dscV3List] = http.StatusUnprocessableEntity
	f.beforeRequest = func(r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == dscV3List && r.URL.Query().Get("dryRun") == "" {
			f.mu.Lock()
			f.fail["PATCH "+operationRecordPath()] = http.StatusInternalServerError
			f.mu.Unlock()
		}
	}
	if res, _ := runHardResetKeeping(t, c, true); res.Success {
		t.Fatalf("result = %+v", res)
	}
	f.mu.Lock()
	f.beforeRequest = nil
	delete(f.fail, "POST "+dscV3List)
	delete(f.fail, "PATCH "+operationRecordPath())
	f.mu.Unlock()
	selfManagedDSCI(f, dsc.SelfManagedPlatform)
	if rec := readHardResetRecord(t, f); rec.CreateID == "" {
		t.Fatal("no create id recorded")
	}
	posts := realPosts(f)
	if fin := finish(t, c); fin.Success || !strings.Contains(fin.Message, "may still store it") {
		t.Fatalf("finish = %+v", fin)
	}
	if realPosts(f) != posts {
		t.Fatal("created while the earlier create may still be stored")
	}
}

// A create that cannot be sent in time to fit the window is not sent: the
// stamp's write took longer than the window leaves for it.
func TestCreateIsNotSentAfterItsDeadline(t *testing.T) {
	clk := testClock(t)
	f, c := ownedFieldsWorld(t)
	operatorRemovesDSCAfter(f, 2)
	serveDSCApply(t, f, nil)
	dryRun := false
	f.beforeRequest = func(r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == dscV3List && r.URL.Query().Get("dryRun") == "All":
			dryRun = true
		case dryRun && r.Method == http.MethodPatch && r.URL.Path == operationRecordPath():
			dryRun = false
			clk.Advance(record.PendingCreateBound) // the stamp's write is slow
		}
	}
	res, _ := runHardResetKeeping(t, c, true)
	if res.Success || realPosts(f) != 0 {
		t.Fatalf("result = %+v, creates %d", res, realPosts(f))
	}
}

// A DSC being deleted is neither taken as the reset's nor marked.
func TestFinishRefusesADSCBeingDeleted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		world func(t *testing.T) (*resourceFake, *Client)
	}{
		{"taking it", stoppedAfterCreate},
		{"marks only", stoppedWhileRestoring},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := tc.world(t)
			m, _ := GetDSCManager(c)
			if m.PendingHardReset == nil {
				t.Fatal("not offered")
			}
			k, _ := parseFakePath(dscV3Path)
			f.mu.Lock()
			meta := ensureMap(f.objects[k], "metadata")
			meta["deletionTimestamp"] = "2026-11-30T10:00:00Z"
			meta["finalizers"] = []any{"platform.opendatahub.io/finalizer"}
			f.mu.Unlock()
			before, recBefore := writesTo(f), hardResetRecordOf(t, f)
			fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: m.PendingHardReset.Token})
			if fin.Success || !strings.Contains(fin.Message, "DataScienceCluster default-dsc is being deleted") || !strings.Contains(fin.Message, "Nothing was changed") {
				t.Fatalf("finish = %+v", fin)
			}
			if writesTo(f) != before || hardResetRecordOf(t, f) != recBefore {
				t.Fatal("wrote on a DSC being deleted")
			}
		})
	}
}

// The ordinary Create DataScienceCluster holds while a hard reset's create
// may still be stored, and while the record that says so cannot be read.
func TestCreateDefaultWaitsForAHardResetsEarlierCreate(t *testing.T) {
	t.Run("may still be stored", func(t *testing.T) {
		f, c := createFailedWith(t, http.StatusGatewayTimeout)
		res, err := CreateDefaultDSC(c)
		if err != nil || res.Success || res.ErrorCode != "conflict" || !strings.Contains(res.Message, "may still store it for up to "+record.PendingCreateBound.String()) {
			t.Fatalf("create = %+v, %v", res, err)
		}
		if realPosts(f) != 1 { // the hard reset's own
			t.Fatalf("creates = %d", realPosts(f))
		}
	})
	t.Run("the record cannot be read", func(t *testing.T) {
		f, c := createFailedWith(t, http.StatusGatewayTimeout)
		f.mu.Lock()
		f.fail["GET "+operationRecordPath()] = http.StatusInternalServerError
		f.mu.Unlock()
		res, err := CreateDefaultDSC(c)
		if err != nil || res.Success || !strings.Contains(res.Message, "Cannot check whether an earlier create of a hard reset is still pending") {
			t.Fatalf("create = %+v, %v", res, err)
		}
		if realPosts(f) != 1 {
			t.Fatalf("creates = %d", realPosts(f))
		}
	})
}
