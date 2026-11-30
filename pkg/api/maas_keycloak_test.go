package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The test sign-in's handlers never act with the ServiceAccount: each
// cluster call gets the signed-in admin's own client (their token), with
// the ServiceAccount only as its bookkeeping client (the tool's record).
func TestKeycloakHandlersUseTheAdminsToken(t *testing.T) {
	setupDevMode(t)
	setAdmin(t)
	var got []*cluster.Client
	getKeycloakStatus = func(u *cluster.Client) (*types.KeycloakStatus, error) {
		got = append(got, u)
		return &types.KeycloakStatus{}, nil
	}
	checkKeycloakUser = func(u *cluster.Client, user string) (*types.KeycloakCheck, error) {
		got = append(got, u)
		return &types.KeycloakCheck{User: user}, nil
	}
	revealKeycloakPassword = func(u *cluster.Client, user string) (*types.KeycloakPassword, error) {
		got = append(got, u)
		return &types.KeycloakPassword{User: user, Password: "pw"}, nil
	}
	t.Cleanup(func() {
		getKeycloakStatus, checkKeycloakUser, revealKeycloakPassword = cluster.GetKeycloakStatus, cluster.CheckKeycloakUser, cluster.RevealKeycloakPassword
	})
	mux := http.NewServeMux()
	Register(mux)
	for _, path := range []string{"/api/resources/maas/keycloak", "/api/resources/maas/keycloak/check?user=rnu-kc:org-admin", "/api/resources/maas/keycloak/password?user=rnu-kc:no-org"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, getAs(t, path, "user:admin"))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		if strings.Contains(path, "?") && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: Cache-Control %q", path, w.Header().Get("Cache-Control"))
		}
	}
	if len(got) != 3 {
		t.Fatalf("calls: %d", len(got))
	}
	for _, u := range got {
		if !u.ActsAsUser() || u.TestOptions().Token != "user:admin" || u.Bookkeeping().ActsAsUser() || u.Bookkeeping().TestOptions().Token != "test-cluster-token" {
			t.Fatalf("client: as user %v, token %q; bookkeeping as user %v", u.ActsAsUser(), u.TestOptions().Token, u.Bookkeeping().ActsAsUser())
		}
	}
	// A non-admin is refused before any read; an unknown test user too.
	got = nil
	for _, tc := range []struct {
		path, token string
		code        int
	}{
		{"/api/resources/maas/keycloak", "user:carol", http.StatusForbidden},
		{"/api/resources/maas/keycloak/password?user=rnu-kc:no-org", "user:carol", http.StatusForbidden},
		{"/api/resources/maas/keycloak/check?user=kube:admin", "user:admin", http.StatusBadRequest},
		{"/api/resources/maas/keycloak/password", "user:admin", http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, getAs(t, tc.path, tc.token))
		if w.Code != tc.code {
			t.Fatalf("%s as %s: %d %s", tc.path, tc.token, w.Code, w.Body.String())
		}
	}
	if len(got) != 0 {
		t.Fatalf("a refused request read the cluster: %d", len(got))
	}
}

// A check or password read of a test sign-in that is not set up answers
// 409 with the reason.
func TestKeycloakUnavailableIsAConflict(t *testing.T) {
	setupDevMode(t)
	setAdmin(t)
	revealKeycloakPassword = func(*cluster.Client, string) (*types.KeycloakPassword, error) {
		return nil, &cluster.KeycloakUnavailable{Reason: "The test sign-in is not set up."}
	}
	t.Cleanup(func() { revealKeycloakPassword = cluster.RevealKeycloakPassword })
	mux := http.NewServeMux()
	Register(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, getAs(t, "/api/resources/maas/keycloak/password?user=rnu-kc:no-org", "user:admin"))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "not set up") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

// Set up and Clean up run with the admin's own client, as one operation.
func TestKeycloakStreamActsWithTheAdminsToken(t *testing.T) {
	inCluster(t)
	allowMutations(t)
	fakeSession(t, fullToken(sessionNow.Add(-time.Hour)), nil)
	installFakeRecord(t)
	var got *cluster.Client
	var req types.KeycloakRequest
	runKeycloak = func(c *cluster.Client, r types.KeycloakRequest, _ func(cluster.UpdateStepEvent)) (*types.OperationResponse, error) {
		got, req = c, r
		return &types.OperationResponse{Success: true}, nil
	}
	t.Cleanup(func() { runKeycloak = cluster.RunKeycloak })
	w := httptest.NewRecorder()
	HandleKeycloakStream(w, postJSON(t, "/api/resources/maas/keycloak/stream", "sha256~alice-token", `{"action":"teardown"}`))
	if w.Code != http.StatusOK || got == nil || !got.ActsAsUser() || req.Action != "teardown" {
		t.Fatalf("%d %s; client %v", w.Code, w.Body.String(), got)
	}
	got = nil
	mutationLimiter = newRateLimiter()
	w = httptest.NewRecorder()
	HandleKeycloakStream(w, postJSON(t, "/api/resources/maas/keycloak/stream", "sha256~alice-token", `{"action":"delete-everything"}`))
	if w.Code != http.StatusBadRequest || got != nil {
		t.Fatalf("invalid action: %d", w.Code)
	}
}
