package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
)

// GET /api/diagnostics is admin-only: its ServiceAccount client carries the
// signed-in cluster-admin's own client, with which what holds kserve
// (ModelExpressServers) is read, as the leftovers fix reads it later. A
// non-admin never reaches the handler.
func TestDiagnosticsReadCarriesTheSignedInAdminsClient(t *testing.T) {
	inCluster(t)
	allowMutations(t)
	prev := runDiagnostics
	t.Cleanup(func() { runDiagnostics = prev })
	var got *cluster.Client
	calls := 0
	runDiagnostics = func(c *cluster.Client) (*cluster.DiagnosticsResponse, error) {
		got, calls = c, calls+1
		return &cluster.DiagnosticsResponse{}, nil
	}
	mux := http.NewServeMux()
	Register(mux)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/diagnostics", nil)
	r.Header.Set("X-Forwarded-Access-Token", "sha256~admin-token")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusOK || got == nil {
		t.Fatalf("diagnostics: %d %s", w.Code, w.Body.String())
	}
	if u := got.SignedInUser(); got.ActsAsUser() || u == nil || !u.ActsAsUser() || u.Context() != got.Context() {
		t.Fatalf("signed-in user's client %+v (read acts as user: %v)", u, got.ActsAsUser())
	}
	mutationPermission = func(context.Context, string) (bool, error) { return false, nil }
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || calls != 1 {
		t.Fatalf("non-admin: %d %s, handler calls %d", w.Code, w.Body.String(), calls)
	}
}
