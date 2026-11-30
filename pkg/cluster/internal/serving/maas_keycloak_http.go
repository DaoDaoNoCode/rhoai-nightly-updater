package serving

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/mlflow"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The test sign-in's calls outside the API server: Keycloak's token
// endpoint (the password grant, for a test user), MaaS's API on its gateway
// with that user's own token (the model list, and the user's own API keys),
// and the issuer's discovery document with the system's trust only. HTTPS
// only, never a redirect (a token goes only to the address called), bounded
// timeouts; no token, password or client secret is logged, returned or kept
// past the call. The signed-in admin's OpenShift token is never sent to
// the MaaS gateway: a project editor can attach a route there and read the
// bearer tokens sent to it (SECURITY.md, "Which token is used where").

// keycloakHTTPClient sends the token requests and the MaaS calls. It
// trusts what the samples trust (the system roots and the cluster's CA,
// which signs the default ingress certificate on many clusters). Tests
// replace it.
var keycloakHTTPClient = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: mlflow.RefuseRedirect,
	Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     mlflow.SamplesTLSConfig(os.Getenv, os.ReadFile),
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	},
}

// keycloakPublicTrustClient fetches the issuer's discovery document with
// the system's roots only: MaaS's gateway (Authorino) fetches the issuer's
// keys with its own trust, and spec.oidc has no CA field (RHOAIENG-103684),
// so an issuer a public CA does not sign is likely refused there. Tests
// replace it.
var keycloakPublicTrustClient = func() *http.Client {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	return &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: mlflow.RefuseRedirect,
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
			TLSHandshakeTimeout: 10 * time.Second,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		},
	}
}()

// keycloakHTTPS is https://host+path, refused unless host is a plain host
// name (or host:port): no scheme, path, user or query sneaks in.
func keycloakHTTPS(host, path string) (string, error) {
	u, err := url.Parse("https://" + host)
	if err != nil || u.Host != host || u.User != nil || u.Path != "" || u.RawQuery != "" || host == "" {
		return "", fmt.Errorf("%q is not a host name", host)
	}
	return "https://" + host + path, nil
}

// keycloakIssuerCheck refuses a URL that is not this realm's https issuer.
func keycloakIssuerCheck(issuer string) error {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "/realms/"+keycloakRealm || u.User != nil || u.RawQuery != "" {
		return fmt.Errorf("%q is not this realm's https issuer", issuer)
	}
	return nil
}

// keycloakDo sends one request with client and reads up to 64 KiB of the
// answer. A redirect is returned as an error.
func keycloakDo(ctx context.Context, client *http.Client, method, target, contentType string, body []byte, bearer string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	kube.NoteRequest(req)
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if mlflow.IsRedirect(resp.StatusCode) {
		return resp.StatusCode, nil, errors.New(mlflow.RedirectMessage(resp))
	}
	return resp.StatusCode, data, nil
}

// keycloakTrustWarning reads the issuer's discovery document with the
// system's trust only, once the realm exists. Only a certificate the system
// does not trust (or one for another host) means "not publicly trusted":
// MaaS's gateway (Authorino) then likely cannot fetch the realm's keys, and
// spec.oidc has no CA field (RHOAIENG-103684). Any other failure says what
// it was without blaming the certificate; "" when it answers 200.
func keycloakTrustWarning(ctx context.Context, issuer string) string {
	status, _, err := keycloakDo(ctx, keycloakPublicTrustClient, http.MethodGet, issuer+"/.well-known/openid-configuration", "", nil, "")
	switch {
	case err == nil && status == http.StatusOK:
		return ""
	case err != nil && keycloakCertificateError(err):
		return fmt.Sprintf("The issuer's certificate is not trusted with only publicly trusted certificates (%s). The router's default certificate is probably not signed by a public CA, and MaaS's gateway then likely cannot fetch the realm's keys: OIDC tokens get 401 (%s, no CA field in spec.oidc yet). Check shows the result.", kube.TruncateText(err.Error(), 200), KeycloakTrustTicket)
	case err != nil:
		return "The issuer's discovery document could not be read from the updater (" + kube.TruncateText(err.Error(), 200) + "); its certificate was not checked. Check shows whether MaaS accepts the realm's tokens."
	}
	return fmt.Sprintf("The issuer's discovery document answered HTTP %d (its certificate is publicly trusted); MaaS needs it to answer 200. Check shows whether MaaS accepts the realm's tokens.", status)
}

// keycloakCertificateError: err is a TLS certificate verification failure
// (an unknown authority, an invalid certificate, or one for another host).
func keycloakCertificateError(err error) bool {
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var host x509.HostnameError
	var verify *tls.CertificateVerificationError
	return errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &host) || errors.As(err, &verify)
}

// keycloakOAuthErrors are the error codes of RFC 6749 section 5.2: the only
// part of a refused token request that is shown. The error_description and
// any other field are free-form server text (it could quote what was sent)
// and are never shown, returned or logged.
var keycloakOAuthErrors = map[string]bool{
	"invalid_request": true, "invalid_client": true, "invalid_grant": true, "unauthorized_client": true,
	"unsupported_grant_type": true, "invalid_scope": true,
}

// keycloakPasswordToken gets user's access token with the password grant
// (Keycloak's token endpoint), the client authenticating with its secret.
// The token is returned to the caller only; an error says the HTTP status
// and the OAuth error code, never server text, and never the password or
// the client secret.
func keycloakPasswordToken(ctx context.Context, issuer, clientSecret, user, password string) (string, error) {
	form := url.Values{
		"grant_type": {"password"}, "client_id": {KeycloakClientID}, "client_secret": {clientSecret},
		"username": {user}, "password": {password}, "scope": {"openid"},
	}
	status, body, err := keycloakDo(ctx, keycloakHTTPClient, http.MethodPost, issuer+"/protocol/openid-connect/token", "application/x-www-form-urlencoded", []byte(form.Encode()), "")
	if err != nil {
		text := kube.TruncateText(err.Error(), 200)
		for _, v := range []string{password, clientSecret, url.QueryEscape(password), url.QueryEscape(clientSecret)} {
			if v != "" {
				text = strings.ReplaceAll(text, v, "[redacted]")
			}
		}
		return "", fmt.Errorf("keycloak's token endpoint did not answer: %s", text)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	_ = json.Unmarshal(body, &tok)
	if status != http.StatusOK || tok.AccessToken == "" {
		code := ""
		if keycloakOAuthErrors[tok.Error] {
			code = " " + tok.Error
		}
		return "", fmt.Errorf("keycloak issued no token (HTTP %d%s)", status, code)
	}
	return tok.AccessToken, nil
}

// keycloakClaims decodes a JWT's payload (its signature is Keycloak's;
// this only shows what the token says).
func keycloakClaims(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("the token is not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, errors.New("the token's payload is not base64url")
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, errors.New("the token's payload is not JSON")
	}
	return claims, nil
}

var lowercaseUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// claimStrings is a claim as a list of strings (a string is one).
func claimStrings(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func claimText(v any) string {
	switch t := v.(type) {
	case nil:
		return "(absent)"
	case string:
		return t
	case []any:
		return strings.Join(claimStrings(t), ", ")
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// keycloakClaimChecks compares the token's claims with what MaaS requires
// of user (models-as-a-service rhoai-3.7-ea.1: pkg/authpolicy/oidc.go for
// iss, azp, aud and the purpose claim; the org_id pattern of
// maasauthpolicy_controller.go; org_name and roles count only with org_id,
// maasauthpolicy_identity.go; the usage logs' admin is roles admins,
// lokiproxy/handler.go; the consumer portal refuses an unverified email).
func keycloakClaimChecks(claims map[string]any, issuer string, u keycloakTestUser) []types.KeycloakClaim {
	str := func(name string) string { s, _ := claims[name].(string); return s }
	var out []types.KeycloakClaim
	add := func(name, want string, ok bool) {
		out = append(out, types.KeycloakClaim{Name: name, Value: claimText(claims[name]), Want: want, OK: ok})
	}
	add("iss", issuer, str("iss") == issuer)
	add("azp", KeycloakClientID+" (spec.oidc.clientId)", str("azp") == KeycloakClientID)
	add("aud", "contains "+KeycloakClientID+" (spec.oidc.audience)", slices.Contains(claimStrings(claims["aud"]), KeycloakClientID))
	add(keycloakTokenPurposeKey, keycloakTokenPurpose+" (spec.oidc.accessTokenPurpose)", str(keycloakTokenPurposeKey) == keycloakTokenPurpose)
	add("preferred_username", u.Username+" (MaaS's user name, and the owner of its API keys)", str("preferred_username") == u.Username)
	groups := claimStrings(claims["groups"])
	add("groups", "a flat list with "+keycloakUsersGroup, slices.Contains(groups, keycloakUsersGroup))
	if u.Org {
		add("org_id", "a lowercase UUID", lowercaseUUID.MatchString(str("org_id")))
		add("org_name", keycloakOrgName, str("org_name") == keycloakOrgName)
	} else {
		add("org_id", "absent (a user in no organization)", claims["org_id"] == nil)
	}
	if u.Admin {
		add("roles", "contains admins (the usage logs' organization admin)", slices.Contains(claimStrings(claims["roles"]), "admins"))
	} else {
		add("roles", "without admins", !slices.Contains(claimStrings(claims["roles"]), "admins"))
	}
	ev, _ := claims["email_verified"].(bool)
	add("email_verified", "true (the consumer portal refuses an unverified email)", ev)
	return out
}

// keycloakUnavailable says why a check or a password read cannot run now.
type KeycloakUnavailable struct{ Reason string }

func (e *KeycloakUnavailable) Error() string { return e.Reason }

// keycloakSecrets reads the realm's client secret and user's password with
// c, the signed-in admin's own client.
func keycloakSecrets(c *kube.Client, u keycloakTestUser) (clientSecret, password string, err error) {
	_, data, found, err := readKeycloakSecret(c, keycloakRealmSecret)
	if err != nil {
		return "", "", fmt.Errorf("read Secret %s/%s: %w", KeycloakNamespace, keycloakRealmSecret, err)
	}
	if !found || data[keycloakClientSecretKey] == "" || data[u.Key] == "" {
		return "", "", &KeycloakUnavailable{Reason: "Secret " + KeycloakNamespace + "/" + keycloakRealmSecret + " is missing or incomplete: set up the test sign-in again."}
	}
	return data[keycloakClientSecretKey], data[u.Key], nil
}

// CheckKeycloakUser gets a token for test user name and shows its claims
// next to MaaS's requirements, then calls MaaS's model list with it. c is
// the signed-in admin's own client; the token never leaves this function.
func CheckKeycloakUser(c *kube.Client, name string) (*types.KeycloakCheck, error) {
	u, ok := keycloakUser(name)
	if !ok {
		return nil, &KeycloakUnavailable{Reason: ValidateKeycloakUser(name)}
	}
	if err := keycloakUserOnly(c); err != nil {
		return nil, err
	}
	rec, err := ReadKeycloakRecord(c)
	if err != nil {
		return nil, err
	}
	if rec.Issuer == "" || !rec.RealmDone {
		return nil, &KeycloakUnavailable{Reason: "The test sign-in is not set up: there is no realm to sign in to."}
	}
	// The issuer the password goes to is checked first, from the live
	// Keycloak CR and its admitted Route (keycloakLiveIssuer).
	ten, tenFound, err := readKeycloakTenant(c)
	if err != nil {
		return nil, err
	}
	var tp *keycloakTenant
	if tenFound {
		tp = &ten
	}
	issuer, why, err := keycloakLiveIssuer(c, rec, tp)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return nil, &KeycloakUnavailable{Reason: "No password is sent to the realm: " + why + "."}
	}
	clientSecret, password, err := keycloakSecrets(c, u)
	if err != nil {
		return nil, err
	}
	res := &types.KeycloakCheck{User: name, Claims: []types.KeycloakClaim{}}
	token, err := keycloakPasswordToken(c.Context(), issuer, clientSecret, u.Username, password)
	if err != nil {
		res.TokenProblem = kube.SentenceStart(err.Error())
		return res, nil
	}
	claims, err := keycloakClaims(token)
	if err != nil {
		res.TokenProblem = kube.SentenceStart(err.Error())
		return res, nil
	}
	res.Claims = keycloakClaimChecks(claims, issuer, u)
	host, err := keycloakGatewayHost(c)
	switch {
	case err != nil:
		res.ModelsMessage = "Cannot read the MaaS gateway: " + err.Error()
	case host == "":
		res.ModelsMessage = "The MaaS gateway has no host name"
	default:
		res.ModelsStatus, res.ModelsMessage = keycloakModelsCall(c.Context(), host, token)
	}
	res.OK = res.ModelsStatus == http.StatusOK
	for _, cl := range res.Claims {
		res.OK = res.OK && cl.OK
	}
	return res, nil
}

// keycloakModelsCall is GET /maas-api/v1/models with a test user's token.
func keycloakModelsCall(ctx context.Context, host, token string) (int, string) {
	target, err := keycloakHTTPS(host, "/maas-api/v1/models")
	if err != nil {
		return 0, err.Error()
	}
	status, body, err := keycloakDo(ctx, keycloakHTTPClient, http.MethodGet, target, "", nil, token)
	if err != nil {
		return status, "The models call did not answer: " + kube.TruncateText(err.Error(), 200)
	}
	switch status {
	case http.StatusOK:
		var list struct {
			Data []json.RawMessage `json:"data"`
		}
		_ = json.Unmarshal(body, &list)
		noun := "models"
		if len(list.Data) == 1 {
			noun = "model"
		}
		return status, fmt.Sprintf("MaaS accepted the token and lists %d %s for this user", len(list.Data), noun)
	case http.StatusUnauthorized:
		return status, "MaaS refused the token (401): its gateway does not accept this issuer yet, or cannot fetch its keys (" + KeycloakTrustTicket + " when the certificate is not publicly trusted)"
	case http.StatusForbidden:
		return status, "MaaS authenticated the token but refused the request (403)"
	}
	return status, fmt.Sprintf("MaaS answered HTTP %d", status)
}

// RevealKeycloakPassword reads test user name's password with c, the
// signed-in admin's own client, and the oc command that reads it the same
// way.
func RevealKeycloakPassword(c *kube.Client, name string) (*types.KeycloakPassword, error) {
	u, ok := keycloakUser(name)
	if !ok {
		return nil, &KeycloakUnavailable{Reason: ValidateKeycloakUser(name)}
	}
	if err := keycloakUserOnly(c); err != nil {
		return nil, err
	}
	_, password, err := keycloakSecrets(c, u)
	if err != nil {
		return nil, err
	}
	return &types.KeycloakPassword{User: name, Password: password, Command: KeycloakPasswordCommand(name)}, nil
}

// KeycloakPasswordCommand reads a test user's password with the user's
// own oc session.
func KeycloakPasswordCommand(name string) string {
	u, _ := keycloakUser(name)
	return "oc get secret " + keycloakRealmSecret + " -n " + KeycloakNamespace + " -o jsonpath='{.data." + u.Key + "}' | base64 -d; echo"
}

// keycloakKeysLeft is what revoking a test user's keys did: how many were
// revoked, and why revocation is not verified ("" when it is).
type keycloakKeysLeft struct {
	user    string
	revoked int
	problem string
	// accepted: the gateway accepted the user's token on the strict-auth
	// route (the baseline the drop wait compares refusals with).
	accepted bool
}

// revokeKeycloakUserKeys lists test user u's active MaaS API keys and
// revokes each, with u's own Keycloak token (maas-api rhoai-3.7-ea.1
// cmd/main.go: POST /v1/api-keys/search scopes a non-admin to its own keys,
// DELETE /v1/api-keys/:id lets the owner revoke). Keys made by a Keycloak
// user keep working after spec.oidc is removed (spike), so this runs
// before it is. An empty list is trusted only once a strict-auth route
// (GET /v1/api-keys/config) accepted the same token: the search route
// answers an empty list to a request with no identity at all.
//
// listOnly (a legacy name, rnu-kc-<kind>, which an OpenShift user can also
// have, and MaaS owns keys by name only): the keys are listed and counted,
// never revoked; they stay for the admin to check by hand.
func revokeKeycloakUserKeys(ctx context.Context, host, issuer, clientSecret, name, password string, listOnly bool) keycloakKeysLeft {
	out := keycloakKeysLeft{user: name}
	token, err := keycloakPasswordToken(ctx, issuer, clientSecret, name, password)
	if err != nil {
		out.problem = err.Error()
		return out
	}
	config, err1 := keycloakHTTPS(host, "/maas-api/v1/api-keys/config")
	search, err2 := keycloakHTTPS(host, "/maas-api/v1/api-keys/search")
	if err := errors.Join(err1, err2); err != nil {
		out.problem = err.Error()
		return out
	}
	if status, _, err := keycloakDo(ctx, keycloakHTTPClient, http.MethodGet, config, "", nil, token); err != nil || status != http.StatusOK {
		out.problem = fmt.Sprintf("MaaS did not accept the test user's token on a route that requires it (HTTP %d%s), so an empty key list would prove nothing", status, errSuffixText(err))
		return out
	}
	out.accepted = true
	revoked := map[string]bool{}
	// A revoked key leaves the active list, so the first page is read
	// again until it lists nothing new (bounded).
	for range 20 {
		body, _ := json.Marshal(map[string]any{
			"filters":    map[string]any{"username": name, "status": []string{"active"}, "includeEphemeral": true},
			"pagination": map[string]any{"limit": 100, "offset": 0},
		})
		status, data, err := keycloakDo(ctx, keycloakHTTPClient, http.MethodPost, search, "application/json", body, token)
		if err != nil || status != http.StatusOK {
			out.problem = fmt.Sprintf("listing its keys failed (HTTP %d%s)", status, errSuffixText(err))
			return out
		}
		var list struct {
			Object  string `json:"object"`
			HasMore bool   `json:"has_more"`
			Data    *[]struct {
				ID       string `json:"id"`
				Username string `json:"username"`
				Status   string `json:"status"`
			} `json:"data"`
		}
		if err := json.Unmarshal(data, &list); err != nil || list.Object != "list" || list.Data == nil {
			out.problem = "the key list is not the list maas-api answers"
			return out
		}
		var todo []string
		for _, k := range *list.Data {
			if k.ID == "" || k.Username != name {
				out.problem = "the key list names a key that is not this test user's; nothing more was revoked"
				return out
			}
			if !revoked[k.ID] {
				todo = append(todo, k.ID)
			}
		}
		if listOnly {
			count := fmt.Sprint(len(*list.Data))
			if list.HasMore || len(*list.Data) >= 100 {
				count = "at least " + count
			}
			out.problem = fmt.Sprintf("%s active key(s) listed, none revoked: %s can also be an OpenShift user's name, and MaaS owns keys by name only, so check whose they are and revoke them by hand", count, name)
			return out
		}
		if len(todo) == 0 {
			if len(*list.Data) > 0 {
				out.problem = "keys revoked in this run are still listed as active"
			}
			return out
		}
		for _, id := range todo {
			target, _ := keycloakHTTPS(host, "/maas-api/v1/api-keys/"+url.PathEscape(id))
			status, _, err := keycloakDo(ctx, keycloakHTTPClient, http.MethodDelete, target, "", nil, token)
			if err != nil || (status != http.StatusOK && status != http.StatusNoContent) {
				out.problem = fmt.Sprintf("revoking key %s failed (HTTP %d%s)", kube.TruncateText(id, 64), status, errSuffixText(err))
				return out
			}
			revoked[id] = true
			out.revoked++
		}
	}
	out.problem = "more keys than this tool revokes in one run"
	return out
}

// keycloakProbe is what the MaaS gateway answered a test user's token on
// the strict-auth route GET /maas-api/v1/api-keys/config (a read: no key
// is ever made): "rejected" (401, the gateway authenticated nothing),
// "accepted" (200, or 403: authenticated, then refused), or "unknown" with
// why (no answer, or another status).
type keycloakProbe struct{ state, why string }

func keycloakGatewayProbe(ctx context.Context, host, token string) keycloakProbe {
	target, err := keycloakHTTPS(host, "/maas-api/v1/api-keys/config")
	if err != nil {
		return keycloakProbe{"unknown", err.Error()}
	}
	status, _, err := keycloakDo(ctx, keycloakHTTPClient, http.MethodGet, target, "", nil, token)
	switch {
	case err != nil:
		return keycloakProbe{"unknown", "the MaaS gateway did not answer" + errSuffixText(err)}
	case status == http.StatusUnauthorized:
		return keycloakProbe{"rejected", ""}
	case status == http.StatusOK || status == http.StatusForbidden:
		return keycloakProbe{"accepted", fmt.Sprintf("HTTP %d", status)}
	}
	return keycloakProbe{"unknown", fmt.Sprintf("the MaaS gateway answered HTTP %d", status)}
}

func errSuffixText(err error) string {
	if err == nil {
		return ""
	}
	return ": " + kube.TruncateText(err.Error(), 200)
}

// keycloakKeyCommands are the manual key commands for users in maas-api's
// namespace (MaaSInfraNamespace), or why there are none: the namespace
// cannot be read, or is not a DNS-1123 label (it goes into a command).
// Only the test users' names, current or legacy, are written.
func keycloakKeyCommands(c *kube.Client, users []string) (string, string) {
	infra, err := MaaSInfraNamespace(c)
	switch {
	case err != nil:
		return "", "maas-api's namespace cannot be read (" + kube.FactReadProblem(err) + ")"
	case !dnsLabel.MatchString(infra):
		return "", "MaaS reports no usable namespace for maas-api (status.infraNamespace)"
	}
	var names []string
	for _, u := range users {
		if _, ok := keycloakUser(u); ok || keycloakIsLegacyName(u) {
			names = append(names, u)
		}
	}
	return KeycloakAdminKeyCommands(infra, names), ""
}

// KeycloakAdminKeyCommands list and revoke test users' MaaS API keys by
// hand, for when Clean up could not verify their revocation, without
// crossing the MaaS gateway (where a project editor can attach a route and
// read what is sent): a port-forward to the maas-api Service in infra
// (MaaSInfraNamespace: the tenant's status.infraNamespace,
// redhat-ai-gateway-infra on RHOAI 3.7) and requests on localhost. maas-api
// takes the caller from the identity headers its gateway's AuthPolicy sets
// (rhoai-3.7-ea.1 maas-api/internal/token/handler.go ExtractUserInfo; it
// checks no bearer token), so the requests carry the test user's own
// identity: search lists only that user's keys and DELETE lets the owner
// revoke them. No token is sent anywhere.
func KeycloakAdminKeyCommands(infra string, users []string) string {
	var b strings.Builder
	b.WriteString("# Without the MaaS gateway: a port-forward to maas-api, which takes the caller from these headers (no token is sent)\n")
	b.WriteString("NS=" + infra + "\n")
	b.WriteString("PORT=$(oc get svc maas-api -n \"$NS\" -o jsonpath='{.spec.ports[0].port}')\n")
	b.WriteString("SCHEME=http; [ \"$(oc get svc maas-api -n \"$NS\" -o jsonpath='{.spec.ports[0].name}')\" = https ] && SCHEME=https\n")
	b.WriteString("oc port-forward -n \"$NS\" svc/maas-api 18443:\"$PORT\" >/dev/null & PF=$!; sleep 2\n")
	b.WriteString("# The search answers up to 100 keys a page: while it answers \"has_more\":true, repeat it with \"offset\" raised by 100\n")
	for _, u := range users {
		hdr := "-H 'X-MaaS-Username: " + u + "' -H 'X-MaaS-Group: [\"system:authenticated\",\"" + keycloakUsersGroup + "\"]'"
		b.WriteString("# " + u + ": list its active keys, then revoke only keys you can attribute to the test user (made after the realm was connected)\n")
		if keycloakIsLegacyName(u) {
			b.WriteString("# Caution: this lists every key owned by the name " + u + ", also an OpenShift user's of that name\n")
		} else {
			b.WriteString("# Caution: this lists every key owned by the name " + u + "; no OpenShift user has it only while OpenShift signs users in with its own OAuth server\n")
		}
		b.WriteString("curl -sk " + hdr + " -H 'Content-Type: application/json' \\\n  -d '{\"filters\":{\"username\":\"" + u + "\",\"status\":[\"active\"],\"includeEphemeral\":true},\"pagination\":{\"limit\":100,\"offset\":0}}' \"$SCHEME://localhost:18443/v1/api-keys/search\"\n")
		b.WriteString("curl -sk " + hdr + " -X DELETE \"$SCHEME://localhost:18443/v1/api-keys/<id>\"\n")
	}
	b.WriteString("kill $PF")
	return b.String()
}
