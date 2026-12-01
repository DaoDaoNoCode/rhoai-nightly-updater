package cluster

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
)

// The hard reset's delete of the DataScienceCluster without a definite
// answer (rc.2, HR-1): only a refusal of the delete clears the record at
// once; after a lost answer, a timeout or a 5xx the DataScienceCluster is
// read until the delete's bound, and the record stays whatever the reads
// find (the API server may still apply the delete).

// dscDeletedAt marks the stored DataScienceCluster as being deleted, as
// the API server does with a delete of an object with finalizers (f.mu
// held).
func dscDeletedAt(f *resourceFake) {
	k, _ := parseFakePath(dscV3Path)
	ensureMap(f.objects[k], "metadata")["deletionTimestamp"] = time.Now().UTC().Format(time.RFC3339)
}

// realDSCDelete reports whether r is the hard reset's delete of the
// DataScienceCluster (not its dry run).
func realDSCDelete(r *http.Request, body []byte) bool {
	return r.Method == http.MethodDelete && r.URL.Path == dscV3Path && !kube.IsDryRun(r.Method, r.URL, body)
}

// dscReadsAfterDelete counts the GETs of the DataScienceCluster sent after
// its (real) delete.
func dscReadsAfterDelete(f *resourceFake) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, deleted := 0, false
	for _, c := range f.calls {
		switch {
		case c.Method == http.MethodDelete && c.Path == dscV3Path && !c.dryRun():
			deleted = true
		case deleted && c.Method == http.MethodGet && c.Path == dscV3Path:
			n++
		}
	}
	return n
}

// The API server deletes the DataScienceCluster, but its answer is lost
// (the connection breaks): the DataScienceCluster is read, is being
// deleted, and the reset goes on to wait for it, keeping its record, so
// Finish the hard reset is offered when the wait ends without a create.
func TestHardResetLostDeleteAnswerKeepsTheRecord(t *testing.T) {
	f, c := managerWorld(t, nil)
	f.intercept = func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if !realDSCDelete(r, body) {
			return false
		}
		dscDeletedAt(f)
		panic(http.ErrAbortHandler) // applied, and the answer never arrives
	}
	res, steps := runHardReset(t, c, nil)
	if res.Success || res.ErrorCode != "timeout" || !strings.Contains(res.Message, "Finish the hard reset") || !strings.Contains(res.Message, "kind: DataScienceCluster") {
		t.Fatalf("result = %+v", res)
	}
	if hardResetRecordOf(t, f) == "" {
		t.Fatal("the record of a reset whose delete was applied is gone")
	}
	if got := stepNames(steps); !strings.Contains(got, "delete:success wait_deleted:running") {
		t.Fatalf("steps = %s", got)
	}
	if posts := f.callsTo(http.MethodPost, dscV3List); len(posts) != 0 {
		t.Fatalf("created while the old DSC is still being deleted: %+v", posts)
	}
	// The delete asks the API server to give up within kube.CreateTimeout
	// (its dry run does not need to).
	deletes := f.callsTo(http.MethodDelete, dscV3Path)
	if len(deletes) != 2 || deletes[0].Query.Has("timeout") || deletes[1].Query.Get("timeout") != kube.CreateTimeoutQuery() {
		t.Fatalf("deletes = %+v", deletes)
	}
}

// The delete times out (504) and lands a little later, between two reads:
// the reset sees the DataScienceCluster being deleted, keeps its record and
// waits for it.
func TestHardResetDeleteThatLandsAfterATimeoutKeepsTheRecord(t *testing.T) {
	f, c := managerWorld(t, nil)
	f.fail["DELETE "+dscV3Path] = http.StatusGatewayTimeout
	f.beforeServe = func(method, path string) {
		if method != http.MethodGet || path != dscV3Path || dscReadsAfterDelete(f) != 2 {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		dscDeletedAt(f)
	}
	res, steps := runHardReset(t, c, nil)
	if res.Success || res.ErrorCode != "timeout" || !strings.Contains(res.Message, "Finish the hard reset") {
		t.Fatalf("result = %+v", res)
	}
	if hardResetRecordOf(t, f) == "" {
		t.Fatal("the record of a reset whose delete was applied is gone")
	}
	if got := stepNames(steps); !strings.Contains(got, "delete:success wait_deleted:running") {
		t.Fatalf("steps = %s", got)
	}
}

// A delete refused outright (409: the DataScienceCluster changed since the
// check) deleted nothing: the record is cleared at once, without reading
// the DataScienceCluster again.
func TestHardResetRefusedDeleteClearsTheRecord(t *testing.T) {
	for _, code := range []int{http.StatusConflict, http.StatusNotFound, http.StatusForbidden, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			f, c := managerWorld(t, nil)
			f.fail["DELETE "+dscV3Path] = code
			res, _ := runHardReset(t, c, nil)
			if res.Success || !strings.Contains(res.Message, "Nothing was changed") {
				t.Fatalf("result = %+v", res)
			}
			if code == http.StatusConflict && (res.ErrorCode != "conflict" || !strings.Contains(res.Message, "since the last check")) {
				t.Fatalf("result = %+v", res)
			}
			if hardResetRecordOf(t, f) != "" {
				t.Fatal("the record of a reset that deleted nothing is kept")
			}
			if n := dscReadsAfterDelete(f); n != 0 {
				t.Fatalf("read the DSC %d times after a refused delete", n)
			}
		})
	}
}

// The delete fails with a 5xx, and the DataScienceCluster is still there,
// not being deleted, when read after the delete's bound: this tool's bound
// is its own, and an API server that answered with a 5xx may still apply
// the delete, so the reset stops and keeps its record (rc.2 review), and
// the result does not claim that nothing changed. The Components page
// shows the record with Dismiss only, saying the DataScienceCluster is
// still there.
func TestHardResetUnansweredDeleteNotAppliedKeepsTheRecordAfterItsBound(t *testing.T) {
	f, c := managerWorld(t, nil)
	f.fail["DELETE "+dscV3Path] = http.StatusServiceUnavailable
	var sent, lastRead time.Time
	f.beforeRequest = func(r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == dscV3Path && r.URL.Query().Has("timeout"):
			sent = kube.Clock().Now()
		case !sent.IsZero() && r.Method == http.MethodGet && r.URL.Path == dscV3Path:
			lastRead = kube.Clock().Now()
		}
	}
	res, steps := runHardReset(t, c, nil)
	if res.Success || !strings.Contains(res.Message, "Read at ") || !strings.Contains(res.Message, "it was still there and not being deleted; this tool cannot rule out that the API server still applies the delete") ||
		!strings.Contains(res.Message, "The reset stopped here and keeps its record") || !strings.Contains(res.Message, "If the DataScienceCluster stays, dismiss the recorded hard reset on the Components page") ||
		!strings.Contains(res.Message, "Finish the hard reset") || strings.Contains(res.Message, "Nothing was changed") || strings.Contains(res.Message, "can no longer apply") {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(stepMessages(steps), "to see whether the delete was applied") || strings.Contains(stepMessages(steps), "can no longer apply") {
		t.Fatalf("steps = %s", stepMessages(steps))
	}
	if hardResetRecordOf(t, f) == "" {
		t.Fatal("the record is gone while the API server may still apply the delete")
	}
	if sent.IsZero() || lastRead.Sub(sent) < record.PendingCreateBound {
		t.Fatalf("decided %s after the delete, before its bound %s", lastRead.Sub(sent), record.PendingCreateBound)
	}
	if obj := f.get(dscV3Path); obj == nil || ensureMap(obj, "metadata")["deletionTimestamp"] != nil {
		t.Fatal("the DSC should be untouched")
	}
	m, err := GetDSCManager(c)
	if err != nil {
		t.Fatal(err)
	}
	p := m.PendingHardReset
	if p == nil || p.Token != "" || !p.CanDismiss || p.Blocked != "DataScienceCluster default-dsc, which the hard reset was to delete, is still there and is not being deleted; only the reset's record is left. If the DataScienceCluster is deleted after all, Finish the hard reset is offered." {
		t.Fatalf("pending = %+v", p)
	}
}

// The same unanswered delete, applied after the reset stopped reading:
// the kept record offers Finish the hard reset once the DataScienceCluster
// is gone.
func TestHardResetUnansweredDeleteThatLandsAfterItsBoundOffersFinish(t *testing.T) {
	f, c := managerWorld(t, nil)
	f.fail["DELETE "+dscV3Path] = http.StatusServiceUnavailable
	if res, _ := runHardReset(t, c, nil); res.Success || hardResetRecordOf(t, f) == "" {
		t.Fatalf("result = %+v, record %q", res, hardResetRecordOf(t, f))
	}
	f.deleteObject(dscV3Path)
	m, err := GetDSCManager(c)
	if err != nil {
		t.Fatal(err)
	}
	p := m.PendingHardReset
	if p == nil || p.Token == "" || p.Blocked != "" {
		t.Fatalf("pending = %+v", p)
	}
}

// The delete fails with a 5xx and the DataScienceCluster cannot be read
// afterwards: the outcome is unknown, so the record is kept and the result
// says what to check.
func TestHardResetUnansweredDeleteUnreadableKeepsTheRecord(t *testing.T) {
	f, c := managerWorld(t, nil)
	f.fail["DELETE "+dscV3Path] = http.StatusServiceUnavailable
	f.beforeRequest = func(r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Path == dscV3Path && r.URL.Query().Has("timeout") {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.fail["GET "+dscV3Path] = http.StatusInternalServerError
		}
	}
	res, _ := runHardReset(t, c, nil)
	if res.Success || !strings.Contains(res.Message, "whether the API server applied it is unknown") || !strings.Contains(res.Message, "oc get datasciencecluster default-dsc -o yaml") ||
		!strings.Contains(res.Message, "Finish the hard reset") || strings.Contains(res.Message, "Nothing was changed") {
		t.Fatalf("result = %+v", res)
	}
	if hardResetRecordOf(t, f) == "" {
		t.Fatal("the record is gone while the delete's outcome is unknown")
	}
	if dscReadsAfterDelete(f) < 2 {
		t.Fatal("the DSC was not read again until the delete's bound")
	}
}

// The reset is stopped while it reads the DataScienceCluster after an
// unanswered delete: the record is kept and the outcome is unknown.
func TestHardResetStoppedAfterAnUnansweredDeleteKeepsTheRecord(t *testing.T) {
	f, c := managerWorld(t, nil)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	f.fail["DELETE "+dscV3Path] = http.StatusServiceUnavailable
	f.beforeServe = func(method, path string) {
		if method == http.MethodGet && path == dscV3Path && dscReadsAfterDelete(f) == 1 {
			cancel(errStoppedForTest)
		}
	}
	res, _ := runHardReset(t, c.WithContext(ctx), nil)
	if res.Success || res.ErrorCode != "interrupted" || !strings.Contains(res.Message, "whether the API server applied it is unknown") || !strings.Contains(res.Message, errStoppedForTest.Error()) {
		t.Fatalf("result = %+v", res)
	}
	if hardResetRecordOf(t, f) == "" {
		t.Fatal("the record is gone while the delete's outcome is unknown")
	}
}

var errStoppedForTest = stoppedForTest("stopped by the test")

type stoppedForTest string

func (e stoppedForTest) Error() string { return string(e) }
