package cluster

import (
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The MaaS test sign-in (Keycloak; internal/serving), under the names
// pkg/api uses. Each takes the signed-in admin's own client.

// KeycloakUnavailable is serving.KeycloakUnavailable.
type KeycloakUnavailable = serving.KeycloakUnavailable

// GetKeycloakStatus is serving.GetKeycloakStatus.
func GetKeycloakStatus(u *Client) (*types.KeycloakStatus, error) {
	return serving.GetKeycloakStatus(u)
}

// ValidateKeycloakRequest is serving.ValidateKeycloakRequest.
func ValidateKeycloakRequest(req types.KeycloakRequest) string {
	return serving.ValidateKeycloakRequest(req)
}

// ValidateKeycloakUser is serving.ValidateKeycloakUser.
func ValidateKeycloakUser(name string) string {
	return serving.ValidateKeycloakUser(name)
}

// RunKeycloak is serving.RunKeycloak.
func RunKeycloak(c *Client, req types.KeycloakRequest, onStep func(UpdateStepEvent)) (*types.OperationResponse, error) {
	return serving.RunKeycloak(c, req, onStep)
}

// CheckKeycloakUser is serving.CheckKeycloakUser.
func CheckKeycloakUser(u *Client, user string) (*types.KeycloakCheck, error) {
	return serving.CheckKeycloakUser(u, user)
}

// RevealKeycloakPassword is serving.RevealKeycloakPassword.
func RevealKeycloakPassword(u *Client, user string) (*types.KeycloakPassword, error) {
	return serving.RevealKeycloakPassword(u, user)
}
