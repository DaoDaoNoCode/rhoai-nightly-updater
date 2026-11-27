package types

// KeycloakStatus is the MaaS tab's "Test sign-in (Keycloak)" part (GET
// /api/resources/maas/keycloak, cluster-admins only): a Red Hat build of
// Keycloak this tool runs as a test identity provider for MaaS's external
// OIDC sign-in. Every cluster object it shows is read with the signed-in
// admin's own token; the ServiceAccount reads only this tool's record.
type KeycloakStatus struct {
	// TenantReady: the MaaS tenant (AITenant ai-tenants/models-as-a-service)
	// exists and is Ready. The part is offered only then.
	TenantReady     bool   `json:"tenantReady"`
	TenantMessage   string `json:"tenantMessage,omitempty"`
	TenantNamespace string `json:"tenantNamespace,omitempty"`
	// Recorded: this tool's record names objects it created for the test
	// sign-in (Clean up has something to do).
	Recorded bool `json:"recorded"`
	// Connected: the tenant's spec.oidc carries this tool's mark and its
	// issuerUrl is this tool's Keycloak realm.
	Connected bool `json:"connected"`
	// ForeignOIDC says why the tenant's OIDC settings are not this tool's
	// (someone else set them); Set up refuses then. Drifted says that the
	// settings carry this tool's mark but name another issuer; Clean up
	// leaves them.
	ForeignOIDC string `json:"foreignOidc,omitempty"`
	Drifted     string `json:"drifted,omitempty"`
	// Issuer is the realm's issuer URL, GatewayHost the MaaS gateway's host
	// name (the client's redirect and the models call).
	Issuer      string `json:"issuer,omitempty"`
	ClientID    string `json:"clientId,omitempty"`
	GatewayHost string `json:"gatewayHost,omitempty"`
	Namespace   string `json:"namespace"`
	// Parts are the operator, the database, Keycloak, the realm and the
	// tenant connection, in that order.
	Parts []KeycloakPart `json:"parts"`
	// Users are the realm's three test users.
	Users []KeycloakUser `json:"users"`
	// Warning: the issuer's certificate is not publicly trusted, so MaaS's
	// gateway may not reach its keys (RHOAIENG-103684).
	Warning string `json:"warning,omitempty"`
	// SetupBlockedReason says why Set up cannot run now ("" when it can).
	SetupBlockedReason string   `json:"setupBlockedReason,omitempty"`
	SetupPlan          []string `json:"setupPlan"`
	CleanupPlan        []string `json:"cleanupPlan"`
	// CleanupKept names what Clean up leaves, with the commands that
	// remove it by hand.
	CleanupKept     []string `json:"cleanupKept"`
	CleanupCommands string   `json:"cleanupCommands"`
	// ReadProblem names a read that failed (the parts it fed say unknown).
	ReadProblem string `json:"readProblem,omitempty"`
	// Pending is one neutral line when a create of the test sign-in could
	// not be recorded yet (record.PendingNote); the next Set up or Clean
	// up records or forgets it.
	Pending string `json:"pending,omitempty"`
}

// KeycloakPart is one piece of the test sign-in, as read.
type KeycloakPart struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// State: ready, waiting, missing, problem or unknown.
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

// KeycloakUser is one of the realm's test users.
type KeycloakUser struct {
	Username string `json:"username"`
	// Kind: org-admin, org-member or no-org.
	Kind        string `json:"kind"`
	Description string `json:"description"`
}

// KeycloakRequest is POST /api/resources/maas/keycloak/stream: set up or
// clean up the test sign-in.
type KeycloakRequest struct {
	Action string `json:"action"`
}

// KeycloakCheck is what GET /api/resources/maas/keycloak/check?user= found
// for one test user: the decoded claims of a password-grant access token
// next to what MaaS requires, and the answer of MaaS's model list to that
// token. It never holds the token or a password.
type KeycloakCheck struct {
	User string `json:"user"`
	// OK: a token was issued, every claim meets MaaS's requirement and the
	// models call answered 200.
	OK bool `json:"ok"`
	// TokenProblem says why no token was issued ("" when one was).
	TokenProblem string          `json:"tokenProblem,omitempty"`
	Claims       []KeycloakClaim `json:"claims"`
	// ModelsStatus is the HTTP status of GET /maas-api/v1/models with the
	// token (0 when it was not called or did not answer).
	ModelsStatus  int    `json:"modelsStatus"`
	ModelsMessage string `json:"modelsMessage,omitempty"`
}

// KeycloakClaim is one claim of the token and MaaS's requirement for it.
type KeycloakClaim struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Want  string `json:"want"`
	OK    bool   `json:"ok"`
}

// KeycloakPassword is a test user's password, read on request with the
// signed-in admin's token (never cached: Cache-Control no-store), and the
// oc command that reads it the same way.
type KeycloakPassword struct {
	User     string `json:"user"`
	Password string `json:"password"`
	Command  string `json:"command"`
}
