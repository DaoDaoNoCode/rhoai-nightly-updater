package envkit

import (
	"errors"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
)

// NoteUpgrade: a write is a move, a refusal is nothing, any other failure
// is unknown; Text says each, and "Nothing was changed." only when nothing
// is noted.
func TestMovedRecords_NoteUpgrade(t *testing.T) {
	const a, b, c = "Secret ns/a", "Secret ns/b", "Secret ns/c"
	var m MovedRecords
	m.NoteUpgrade(a, false, &kube.K8sError{Status: 422})
	m.NoteUpgrade(a, false, &kube.K8sError{Status: 409})
	m.NoteUpgrade(a, false, nil)
	if !m.Empty() || m.Text() != "Nothing was changed." {
		t.Fatalf("refusals noted: %+v %q", m, m.Text())
	}
	m.NoteUpgrade(a, false, &kube.K8sError{Status: 503})
	if got, want := m.Text(), "This tool changed no configuration. Whether it moved its own field-ownership record of Secret ns/a to server-side apply is unknown: that request got no definite answer."; got != want {
		t.Fatalf("Text() = %q\nwant %q", got, want)
	}
	m.NoteUpgrade(b, false, errors.New("read tcp: connection reset by peer"))
	m.NoteUpgrade(c, true, nil)
	if got, want := m.Text(), "This tool changed no configuration; it only moved its own field-ownership record of Secret ns/c to server-side apply. Whether it also moved its records of Secret ns/a and Secret ns/b is unknown: those requests got no definite answer."; got != want {
		t.Fatalf("Text() = %q\nwant %q", got, want)
	}
	// A later write of an unknown one is a move.
	m.NoteUpgrade(a, true, nil)
	m.NoteUpgrade(b, true, nil)
	if got, want := m.Text(), "This tool changed no configuration; it only moved its own field-ownership records of Secret ns/c, Secret ns/a and Secret ns/b to server-side apply."; got != want {
		t.Fatalf("Text() = %q\nwant %q", got, want)
	}
	var nilM *MovedRecords
	nilM.NoteUpgrade(a, true, nil)
	nilM.NoteUpgrade(a, false, &kube.K8sError{Status: 500})
}

func TestMovedRecords_Merge(t *testing.T) {
	var gw, model MovedRecords
	gw.Add("Gateway g")
	gw.NoteUpgrade("GatewayClass x", false, &kube.K8sError{Status: 500})
	model.Add("LLMInferenceService p/m")
	model.Merge(gw)
	model.Merge(gw)
	if got, want := model.Text(), "This tool changed no configuration; it only moved its own field-ownership records of LLMInferenceService p/m and Gateway g to server-side apply. Whether it also moved its record of GatewayClass x is unknown: that request got no definite answer."; got != want {
		t.Fatalf("Text() = %q\nwant %q", got, want)
	}
}
