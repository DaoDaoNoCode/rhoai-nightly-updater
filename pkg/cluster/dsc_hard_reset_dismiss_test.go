package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Dismiss the recorded hard reset: only the record goes, nothing on the
// cluster changes, and only a token reviewed for dismissing it does it.

// nonRecordWrites counts the writes since call n that are not to the
// operation ConfigMap (the record).
func nonRecordWrites(f *resourceFake, from int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls[from:] {
		if c.Method != http.MethodGet && !c.dryRun() && c.Path != operationRecordPath() {
			out = append(out, c.Method+" "+c.Path)
		}
	}
	return out
}

func callCount(f *resourceFake) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func dismiss(t *testing.T, c *Client, token string) *types.OperationResponse {
	t.Helper()
	res, err := DismissDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: token})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// The stuck cases: a record whose Finish refuses for good (another CSV),
// and one of 5.0.0-alpha.4 (no create id) with the DSC it created present.
// Both are offered for dismissal, and dismissing clears only the record.
func TestDismissClearsOnlyTheRecord(t *testing.T) {
	for _, tc := range []struct {
		name  string
		world func(t *testing.T) (*resourceFake, *Client)
	}{
		{"marks Finish refuses for good", func(t *testing.T) (*resourceFake, *Client) {
			f, c := stoppedWhileRestoring(t)
			rec := readHardResetRecord(t, f)
			rec.OperatorCSV = "rhods-operator.3.5.0"
			writeRecord(t, f, rec)
			return f, c
		}},
		{"an alpha.4 record without a create id", func(t *testing.T) (*resourceFake, *Client) {
			f, c := stoppedAfterCreate(t)
			rec := readHardResetRecord(t, f)
			rec.CreateID, rec.CreateStartedAt = "", ""
			writeRecord(t, f, rec)
			return f, c
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := tc.world(t)
			m, err := GetDSCManager(c)
			if err != nil || m.PendingHardReset == nil || m.PendingHardReset.DismissToken == "" || m.PendingHardReset.FieldMarks != 4 {
				t.Fatalf("pending = %+v, %v", m.PendingHardReset, err)
			}
			if tc.name == "an alpha.4 record without a create id" && (m.PendingHardReset.Token != "" || !strings.Contains(m.PendingHardReset.Blocked, "now exists")) {
				t.Fatalf("a record Finish cannot act on offers Finish: %+v", m.PendingHardReset)
			}
			from := callCount(f)
			res := dismiss(t, c, m.PendingHardReset.DismissToken)
			if !res.Success || !strings.Contains(res.Message, "Nothing on the cluster changed") || !strings.Contains(res.Message, "4 field marks it kept count as set by someone else") {
				t.Fatalf("dismiss = %+v", res)
			}
			if w := nonRecordWrites(f, from); len(w) != 0 {
				t.Fatalf("wrote besides the record: %v", w)
			}
			if hardResetRecordOf(t, f) != "" {
				t.Fatal("record left")
			}
			if m, _ := GetDSCManager(c); m.PendingHardReset != nil {
				t.Fatalf("still offered: %+v", m.PendingHardReset)
			}
		})
	}
}

// A token reviewed for Finish never dismisses, the dismiss token never
// finishes, and a record changed since the review is refused.
func TestDismissNeedsItsOwnToken(t *testing.T) {
	f, c := stoppedWhileRestoring(t)
	m, _ := GetDSCManager(c)
	p := m.PendingHardReset
	if p == nil || p.Token == "" || p.DismissToken == "" || p.Token == p.DismissToken {
		t.Fatalf("pending = %+v", p)
	}
	before, recBefore := writesTo(f), hardResetRecordOf(t, f)
	if res := dismiss(t, c, p.Token); res.Success || res.ErrorCode != "conflict" || !strings.Contains(res.Message, "changed since you reviewed it") {
		t.Fatalf("dismiss with the Finish token = %+v", res)
	}
	if fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: "default-dsc", Token: p.DismissToken}); fin.Success || fin.ErrorCode != "conflict" {
		t.Fatalf("finish with the dismiss token = %+v", fin)
	}
	if writesTo(f) != before || hardResetRecordOf(t, f) != recBefore {
		t.Fatal("wrote after a token of another action")
	}
	rec := readHardResetRecord(t, f)
	rec.AnnotationMarks = nil
	writeRecord(t, f, rec)
	before, recBefore = writesTo(f), hardResetRecordOf(t, f)
	if res := dismiss(t, c, p.DismissToken); res.Success || !strings.Contains(res.Message, "changed since you reviewed it") {
		t.Fatalf("dismiss of an edited record = %+v", res)
	}
	if writesTo(f) != before || hardResetRecordOf(t, f) != recBefore {
		t.Fatal("wrote after a refusal")
	}
	if m, _ := GetDSCManager(c); m.PendingHardReset.DismissToken != dsc.PendingHardResetToken(&rec, dsc.FinishDismiss, "") {
		t.Fatal("the dismiss token is not bound to the record")
	}
}

// While an earlier create may still be stored, Dismiss is refused as Finish
// is: forgetting the record would lose the create id that tells the DSC.
func TestDismissWaitsForAnEarlierCreate(t *testing.T) {
	f, c := createFailedWith(t, http.StatusGatewayTimeout)
	m, _ := GetDSCManager(c)
	before, recBefore := writesTo(f), hardResetRecordOf(t, f)
	res := dismiss(t, c, m.PendingHardReset.DismissToken)
	if res.Success || res.ErrorCode != "conflict" || !strings.Contains(res.Message, "may still store it") {
		t.Fatalf("dismiss = %+v", res)
	}
	if writesTo(f) != before || hardResetRecordOf(t, f) != recBefore {
		t.Fatal("wrote during the hold")
	}
}

// A record write that fails is reported; nothing else is written.
func TestDismissReportsAFailedClear(t *testing.T) {
	f, c := stoppedWhileRestoring(t)
	m, _ := GetDSCManager(c)
	f.mu.Lock()
	f.fail["PATCH "+operationRecordPath()] = http.StatusInternalServerError
	f.mu.Unlock()
	from := callCount(f)
	res := dismiss(t, c, m.PendingHardReset.DismissToken)
	if res.Success || !strings.Contains(res.Message, "Cannot clear the recorded hard reset (HTTP 500)") {
		t.Fatalf("dismiss = %+v", res)
	}
	if w := nonRecordWrites(f, from); len(w) != 0 {
		t.Fatalf("wrote besides the record: %v", w)
	}
}
