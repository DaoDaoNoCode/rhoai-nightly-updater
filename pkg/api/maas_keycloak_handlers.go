package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The MaaS tab's test sign-in (Keycloak), for cluster-admins only. Every
// cluster read uses the signed-in admin's own token (userReadClient); the
// ServiceAccount reads only this tool's record. None of these handlers
// logs a token, a password or the client secret.

// getKeycloakStatus, checkKeycloakUser, revealKeycloakPassword and
// runKeycloak are the cluster calls; tests replace them.
var (
	getKeycloakStatus      = cluster.GetKeycloakStatus
	checkKeycloakUser      = cluster.CheckKeycloakUser
	revealKeycloakPassword = cluster.RevealKeycloakPassword
	runKeycloak            = cluster.RunKeycloak
)

// HandleKeycloakStatus reports the test sign-in part by part (tier admin),
// read with the admin's own token.
var HandleKeycloakStatus = withAuth(func(c *cluster.Client, w http.ResponseWriter, r *http.Request) {
	u := userReadClient(r.Context(), c, extractUserToken(r), resolveUsername(r), adminVerified(r))
	st, err := getKeycloakStatus(u)
	if err != nil {
		writeUserReadError(w, "Cannot read the test sign-in", err)
		return
	}
	writeJSON(w, st, "maas-keycloak")
})

// keycloakUserParam is ?user=, one of the realm's three test users.
func keycloakUserParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	user := r.URL.Query().Get("user")
	if problem := cluster.ValidateKeycloakUser(user); problem != "" {
		writeError(w, problem, http.StatusBadRequest, "validation")
		return "", false
	}
	return user, true
}

// writeKeycloakError answers a failed check or password read: a 409 when
// the test sign-in is not set up, else as a user-token read.
func writeKeycloakError(w http.ResponseWriter, what string, err error) {
	var unavailable *cluster.KeycloakUnavailable
	if errors.As(err, &unavailable) {
		writeError(w, unavailable.Reason, http.StatusConflict, "unavailable")
		return
	}
	writeUserReadError(w, what, err)
}

// HandleKeycloakCheck gets a password-grant token for one test user
// (?user=) and answers with its decoded claims next to MaaS's requirements
// and the status of MaaS's model list with that token. The token itself is
// never answered, logged or kept (Cache-Control no-store all the same).
var HandleKeycloakCheck = withAuth(func(c *cluster.Client, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, ok := keycloakUserParam(w, r)
	if !ok {
		return
	}
	u := userReadClient(r.Context(), c, extractUserToken(r), resolveUsername(r), adminVerified(r))
	res, err := checkKeycloakUser(u, user)
	if err != nil {
		writeKeycloakError(w, "Cannot check the test user", err)
		return
	}
	slog.Info("keycloak check", "user", resolveUsername(r), "testUser", user, "ok", res.OK, "modelsStatus", res.ModelsStatus)
	writeJSON(w, res, "maas-keycloak-check")
})

// HandleKeycloakPassword answers one test user's password (?user=), read
// with the admin's own token on each request, never cached
// (Cache-Control: no-store) and never logged: the log line names who read
// it, not the value.
var HandleKeycloakPassword = withAuth(func(c *cluster.Client, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, ok := keycloakUserParam(w, r)
	if !ok {
		return
	}
	u := userReadClient(r.Context(), c, extractUserToken(r), resolveUsername(r), adminVerified(r))
	pw, err := revealKeycloakPassword(u, user)
	if err != nil {
		writeKeycloakError(w, "Cannot read the password", err)
		return
	}
	slog.Info("credential read", "op", "maas-keycloak-password", "user", resolveUsername(r), "testUser", user)
	writeJSON(w, pw, "maas-keycloak-password")
})

// HandleKeycloakStream sets up or cleans up the test sign-in as one
// operation streaming its steps, with the admin's own token.
var HandleKeycloakStream = withMutationAuth(func(c *cluster.Client, w http.ResponseWriter, r *http.Request) {
	if !lockCluster(w) {
		return
	}
	defer releaseClusterMutationLock()
	var req types.KeycloakRequest
	if !decodeBody(w, r, 1024, &req, false) {
		return
	}
	if problem := cluster.ValidateKeycloakRequest(req); problem != "" {
		writeError(w, problem, http.StatusBadRequest, "validation")
		return
	}
	beginOperation(w, req.Action+" MaaS test sign-in (Keycloak)")
	slog.Info("mutation", "op", "maas-keycloak", "action", req.Action)
	_, runErr := streamOperation(w, "maas-keycloak", func(emit func(cluster.UpdateStepEvent)) (*types.OperationResponse, error) {
		return runKeycloak(c, req, emit)
	})
	if runErr != nil {
		slog.Error("maas keycloak operation failed", "error", runErr)
	}
})
