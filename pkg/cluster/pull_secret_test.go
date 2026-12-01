package cluster

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/registry"
)

func pullSecretBody(t *testing.T, auths map[string]any) string {
	t.Helper()
	cfg, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/dockerconfigjson",
		"metadata": map[string]any{"name": "additional-pull-secret", "namespace": "kube-system", "uid": "uid-pull-secret", "resourceVersion": "1"},
		"data":     map[string]string{".dockerconfigjson": base64.StdEncoding.EncodeToString(cfg)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestSelectQuayAuth_PrefersMostSpecificDeterministically(t *testing.T) {
	cases := []struct {
		name     string
		auths    map[string]any
		wantAuth string
	}{
		{
			name: "quay.io/rhoai beats generic quay.io",
			auths: map[string]any{
				"quay.io":       map[string]any{"auth": exampleAuth("generic:x")},
				"quay.io/rhoai": map[string]any{"auth": exampleAuth("rhoai:y")},
				"docker.io":     map[string]any{"auth": exampleAuth("docker:z")},
			},
			wantAuth: exampleAuth("rhoai:y"),
		},
		{
			name: "scheme and trailing slash are normalized",
			auths: map[string]any{
				"quay.io":                map[string]any{"auth": exampleAuth("generic:x")},
				"https://quay.io/rhoai/": map[string]any{"auth": exampleAuth("rhoai:y")},
			},
			wantAuth: exampleAuth("rhoai:y"),
		},
		{
			name: "repository-scoped entry beats generic quay.io",
			auths: map[string]any{
				"quay.io":                          map[string]any{"auth": exampleAuth("generic:x")},
				"quay.io/rhoai/rhoai-fbc-fragment": map[string]any{"auth": exampleAuth("repo:z")},
			},
			wantAuth: exampleAuth("repo:z"),
		},
		{
			name: "generic quay.io is used when nothing more specific exists",
			auths: map[string]any{
				"quay.io": map[string]any{"auth": exampleAuth("generic:x")},
			},
			wantAuth: exampleAuth("generic:x"),
		},
		{
			name: "username and password entries are accepted",
			auths: map[string]any{
				"quay.io/rhoai": map[string]any{"username": "robot", "password": "secret"},
			},
			wantAuth: base64.StdEncoding.EncodeToString([]byte("robot:secret")),
		},
		{
			name: "empty specific entry falls back to generic quay.io",
			auths: map[string]any{
				"quay.io":       map[string]any{"auth": exampleAuth("generic:x")},
				"quay.io/rhoai": map[string]any{"auth": ""},
			},
			wantAuth: exampleAuth("generic:x"),
		},
		{
			name: "similarly named repositories do not match",
			auths: map[string]any{
				"quay.io/rhoai-dev": map[string]any{"auth": exampleAuth("dev:w")},
			},
			wantAuth: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Map iteration order is random; repeat to prove determinism.
			for i := range 200 {
				if auth := registry.SelectQuayAuth(tc.auths); auth != tc.wantAuth {
					t.Fatalf("iteration %d: got %q, want %q", i, auth, tc.wantAuth)
				}
			}
		})
	}
}

func TestGetQuayAuthAndStatusUseSameCredential(t *testing.T) {
	body := pullSecretBody(t, map[string]any{
		"quay.io":       map[string]any{"auth": exampleAuth("generic:x")},
		"quay.io/rhoai": map[string]any{"auth": exampleAuth("rhoai:y")},
	})
	client, cleanup := newMockClient(map[string]mockResponse{
		"/api/v1/namespaces/kube-system/secrets/additional-pull-secret": {body: body},
	})
	defer cleanup()

	var verified []string
	defer registry.SetVerifyQuayCredentialsForTest(func(auth string) error { verified = append(verified, auth); return nil })()

	for range 50 {
		if got := registry.QuayAuth(client); got != exampleAuth("rhoai:y") {
			t.Fatalf("getQuayAuth = %q, want the quay.io/rhoai credential", got)
		}
	}
	ps, err := registry.PullSecret(client)
	if err != nil || !ps.Valid {
		t.Fatalf("getPullSecret = %+v, %v", ps, err)
	}
	if len(verified) != 1 || verified[0] != exampleAuth("rhoai:y") {
		t.Fatalf("status verified %v, want the quay.io/rhoai credential", verified)
	}
}

func TestGetPullSecret_GenericQuayLoginIsUsable(t *testing.T) {
	body := pullSecretBody(t, map[string]any{
		"quay.io": map[string]any{"auth": exampleAuth("generic:x")},
	})
	client, cleanup := newMockClient(map[string]mockResponse{
		"/api/v1/namespaces/kube-system/secrets/additional-pull-secret": {body: body},
	})
	defer cleanup()
	ps, err := registry.PullSecret(client)
	if err != nil || !ps.Exists || !ps.Valid {
		t.Fatalf("getPullSecret = %+v, %v; a quay.io login also grants quay.io/rhoai pulls", ps, err)
	}
}

func TestGetPullSecret_DistinguishesOutageFromRejection(t *testing.T) {
	body := pullSecretBody(t, map[string]any{
		"quay.io/rhoai": map[string]any{"auth": exampleAuth("rhoai:y")},
	})
	client, cleanup := newMockClient(map[string]mockResponse{
		"/api/v1/namespaces/kube-system/secrets/additional-pull-secret": {body: body},
	})
	defer cleanup()
	defer registry.SetVerifyQuayCredentialsForTest(func(string) error { return &registry.QuayAuthError{StatusCode: 401, Body: "unauthorized"} })()
	ps, _ := registry.PullSecret(client)
	if ps.Valid || !strings.HasPrefix(ps.Detail, "Credentials rejected by Quay") {
		t.Fatalf("401 should be a rejection, got %+v", ps)
	}

	registry.SetVerifyQuayCredentialsForTest(func(string) error { return errors.New("dial tcp: i/o timeout") })
	ps, _ = registry.PullSecret(client)
	if ps.Valid || !strings.HasPrefix(ps.Detail, "Could not verify credentials with Quay") {
		t.Fatalf("network failure should not be reported as a rejection, got %+v", ps)
	}
}

func TestVerifyQuayCredentialsCached_CachesOnlyDefinitiveAnswers(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	defer registry.SetHTTPClientForTest(&http.Client{Transport: dscSampleTransport(func(r *http.Request) (*http.Response, error) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Basic ")
		mu.Lock()
		calls[auth]++
		mu.Unlock()
		switch auth {
		case "good":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"token":"t"}`)), Header: http.Header{}}, nil
		case "bad":
			return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(`unauthorized`)), Header: http.Header{}}, nil
		default:
			return nil, errors.New("connection refused")
		}
	})})()
	registry.ResetQuayCredentialCacheForTest()

	for range 3 {
		if err := registry.VerifyQuayCredentialsCached("good"); err != nil {
			t.Fatalf("good credentials: %v", err)
		}
		if err := registry.VerifyQuayCredentialsCached("bad"); !registry.IsCredentialRejection(err) {
			t.Fatalf("bad credentials: want rejection, got %v", err)
		}
		if err := registry.VerifyQuayCredentialsCached("down"); err == nil || registry.IsCredentialRejection(err) {
			t.Fatalf("outage: want non-rejection error, got %v", err)
		}
	}
	if calls["good"] != 1 || calls["bad"] != 1 {
		t.Fatalf("definitive answers should be cached, calls = %v", calls)
	}
	if calls["down"] != 3 {
		t.Fatalf("transient failures must not be cached, calls = %v", calls)
	}
}

// pullSecretServer serves the pull secret and records the payload written to it.
func pullSecretServer(t *testing.T, existing string) (*Client, func() []map[string]any) {
	t.Helper()
	f := newFakePullSecret(t, existing)
	return f.client(), f.accepted
}

// fakePullSecret is kube-system/additional-pull-secret as the API server
// keeps it: a GET answers it with its uid and resourceVersion; a POST
// creates it (409 when it exists); a server-side apply that carries
// metadata.uid never creates (409 when the Secret is gone), is refused with
// 409 when metadata.resourceVersion is not the current one (checked first,
// so also for a Secret replaced under the name) and with 422 when only the
// uid is another object's (immutable). afterRead, when set,
// runs after each GET: another writer acting between the tool's read and
// its write.
type fakePullSecret struct {
	t         *testing.T
	mu        sync.Mutex
	obj       map[string]any // nil: absent
	rv, seq   int
	writes    []map[string]any // the writes the server took
	afterRead func(f *fakePullSecret)
}

func newFakePullSecret(t *testing.T, existing string) *fakePullSecret {
	f := &fakePullSecret{t: t}
	if existing != "" {
		if err := json.Unmarshal([]byte(existing), &f.obj); err != nil {
			t.Fatal(err)
		}
		f.stamp(false)
	}
	return f
}

// stamp gives the stored Secret a new resourceVersion, and a new uid when
// it was made now.
func (f *fakePullSecret) stamp(created bool) {
	meta, _ := f.obj["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		f.obj["metadata"] = meta
	}
	if uid, _ := meta["uid"].(string); created || uid == "" {
		f.seq++
		meta["uid"] = fmt.Sprintf("uid-pull-secret-%d", f.seq)
	}
	f.rv++
	meta["resourceVersion"] = fmt.Sprint(f.rv)
}

// setAuths is another writer saving the Secret with these logins: a new
// Secret (a new uid) when none exists.
func (f *fakePullSecret) setAuths(auths map[string]any) {
	var obj map[string]any
	_ = json.Unmarshal([]byte(pullSecretBody(f.t, auths)), &obj)
	created := f.obj == nil
	if !created {
		obj["metadata"] = f.obj["metadata"]
	}
	f.obj = obj
	f.stamp(created)
}

func (f *fakePullSecret) stored() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.obj
}

func (f *fakePullSecret) accepted() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.writes...)
}

func (f *fakePullSecret) client() *Client {
	srv := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	f.t.Cleanup(srv.Close)
	return newTestClient(testClientOptions{BaseURL: srv.URL, Token: "t", HTTPClient: srv.Client(), Ctx: context.Background()})
}

func (f *fakePullSecret) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	status := func(code int, reason, msg string) {
		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, `{"kind":"Status","status":"Failure","reason":%q,"message":%q,"code":%d}`, reason, msg, code)
	}
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/secrets/additional-pull-secret"):
		if f.obj == nil {
			status(http.StatusNotFound, "NotFound", "not found")
			return
		}
		writeJSON(w, f.obj)
		if f.afterRead != nil {
			f.afterRead(f)
		}
	case strings.Contains(r.URL.Path, "/namespaces/kube-system/secrets"):
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("decode write: %v", err)
		}
		meta, _ := body["metadata"].(map[string]any)
		uid, _ := meta["uid"].(string)
		rv, _ := meta["resourceVersion"].(string)
		var cur map[string]any
		if f.obj != nil {
			cur, _ = f.obj["metadata"].(map[string]any)
		}
		switch {
		case r.Method == http.MethodPost && f.obj != nil:
			status(http.StatusConflict, "AlreadyExists", `secrets "additional-pull-secret" already exists`)
			return
		case r.Method == http.MethodPatch && f.obj == nil && uid != "":
			status(http.StatusConflict, "Conflict", "Precondition failed: UID in precondition does not match")
			return
		case r.Method == http.MethodPatch && f.obj != nil && rv != "" && rv != cur["resourceVersion"]:
			// The API server compares the resourceVersion before it
			// validates the update (apiserver registry/generic/registry/
			// store.go, Store.Update: the OptimisticLockErrorMsg conflict
			// comes before rest.BeforeUpdate), so a replacement, whose
			// resourceVersion is always newer, is a 409 too.
			status(http.StatusConflict, "Conflict", "the object has been modified; please apply your changes to the latest version and try again")
			return
		case r.Method == http.MethodPatch && f.obj != nil && uid != "" && uid != cur["uid"]:
			status(http.StatusUnprocessableEntity, "Invalid", "metadata.uid: Invalid value: field is immutable")
			return
		}
		f.writes = append(f.writes, body)
		created := f.obj == nil
		stored := map[string]any{}
		for k, v := range body {
			if k != "metadata" {
				stored[k] = v
			}
		}
		if !created {
			stored["metadata"] = cur
		}
		f.obj = stored
		f.stamp(created)
		writeJSON(w, f.obj)
	default:
		_, _ = io.WriteString(w, `{}`)
	}
}

func writtenAuths(t *testing.T, obj map[string]any) map[string]any {
	t.Helper()
	data, _ := obj["data"].(map[string]any)
	raw, err := base64.StdEncoding.DecodeString(data[".dockerconfigjson"].(string))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg["auths"].(map[string]any)
}

func TestCreatePullSecret_PreservesOtherRegistries(t *testing.T) {
	existing := pullSecretBody(t, map[string]any{
		"registry.example.com":   map[string]any{"auth": exampleAuth("example:x")},
		"quay.io":                map[string]any{"auth": exampleAuth("generic:x")},
		"https://quay.io/rhoai/": map[string]any{"auth": exampleAuth("old:pass")},
	})
	client, writes := pullSecretServer(t, existing)

	result, err := CreatePullSecret(client, "bmV3OnBhc3M=")
	if err != nil || !result.Success {
		t.Fatalf("CreatePullSecret = %+v, %v", result, err)
	}
	w := writes()
	if len(w) != 1 {
		t.Fatalf("expected one write, got %d", len(w))
	}
	auths := writtenAuths(t, w[0])
	if got := registry.AuthFromEntry(auths["registry.example.com"]); got != exampleAuth("example:x") {
		t.Errorf("unrelated registry credential lost: %v", auths)
	}
	if got := registry.AuthFromEntry(auths["quay.io"]); got != exampleAuth("generic:x") {
		t.Errorf("generic quay.io credential lost: %v", auths)
	}
	if _, ok := auths["https://quay.io/rhoai/"]; ok {
		t.Errorf("old equivalent quay.io/rhoai key should be replaced: %v", auths)
	}
	if auth := registry.SelectQuayAuth(auths); auth != "bmV3OnBhc3M=" {
		t.Errorf("new credential not selected: %q", auth)
	}
}

func TestCreatePullSecret_CreatesWhenMissing(t *testing.T) {
	client, writes := pullSecretServer(t, "")
	result, err := CreatePullSecret(client, "bmV3OnBhc3M=")
	if err != nil || !result.Success {
		t.Fatalf("CreatePullSecret = %+v, %v", result, err)
	}
	w := writes()
	if len(w) != 1 {
		t.Fatalf("expected one write, got %d", len(w))
	}
	auths := writtenAuths(t, w[0])
	if len(auths) != 1 || registry.AuthFromEntry(auths["quay.io/rhoai"]) != "bmV3OnBhc3M=" {
		t.Fatalf("unexpected auths: %v", auths)
	}
}

func TestCreatePullSecret_RequiresUserAndPassword(t *testing.T) {
	client, writes := pullSecretServer(t, "")
	for _, auth := range []string{"Og==", "dXNlcjo=", "OnBhc3M="} { // ":", "user:", ":pass"
		result, err := CreatePullSecret(client, auth)
		if err != nil {
			t.Fatal(err)
		}
		if result.Success || !strings.Contains(result.Message, "username:password") {
			t.Errorf("%s: expected validation failure, got %+v", auth, result)
		}
	}
	if len(writes()) != 0 {
		t.Fatal("invalid credentials must not be written")
	}
}

// Saving the pull secret merges the new credential into the Secret it read.
// A change another writer made after that read (an administrator fixing
// another registry's login), the Secret deleted meanwhile, or replaced by
// another one of that name, is never written over with the stale copy, nor
// made again: the write fails, the Secret is left as that writer left it,
// and the message says so without showing a credential.
func TestCreatePullSecret_WritesOnlyOverTheSecretItRead(t *testing.T) {
	other := exampleAuth("someone:other-registry-secret")
	fixed := exampleAuth("someone:fixed-registry-secret")
	for _, tc := range []struct {
		name      string
		meanwhile func(f *fakePullSecret)
		check     func(t *testing.T, stored map[string]any)
	}{
		{"changed", func(f *fakePullSecret) {
			f.setAuths(map[string]any{"registry.example.com": map[string]any{"auth": fixed}})
		}, func(t *testing.T, stored map[string]any) {
			if auths := writtenAuths(t, stored); len(auths) != 1 || registry.AuthFromEntry(auths["registry.example.com"]) != fixed {
				t.Fatalf("the other writer's change was written over: %v", auths)
			}
		}},
		{"deleted", func(f *fakePullSecret) { f.obj = nil }, func(t *testing.T, stored map[string]any) {
			if stored != nil {
				t.Fatalf("the deleted Secret was made again: %v", stored)
			}
		}},
		{"replaced", func(f *fakePullSecret) {
			f.obj = nil
			f.setAuths(map[string]any{"registry.example.com": map[string]any{"auth": fixed}})
		}, func(t *testing.T, stored map[string]any) {
			if auths := writtenAuths(t, stored); len(auths) != 1 || registry.AuthFromEntry(auths["registry.example.com"]) != fixed {
				t.Fatalf("the replacement was written over: %v", auths)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakePullSecret(t, pullSecretBody(t, map[string]any{"registry.example.com": map[string]any{"auth": other}}))
			f.afterRead = func(f *fakePullSecret) {
				f.afterRead = nil
				tc.meanwhile(f)
			}
			res, err := CreatePullSecret(f.client(), "bmV3OnBhc3M=")
			if err != nil || res.Success || res.ErrorCode != "conflict" {
				t.Fatalf("got %+v, %v", res, err)
			}
			if len(f.accepted()) != 0 {
				t.Fatalf("a write was taken: %v", f.accepted())
			}
			tc.check(t, f.stored())
			out := res.Message + "\n" + strings.Join(res.Logs, "\n")
			for _, secret := range []string{"bmV3OnBhc3M=", "new:pass", other, fixed} {
				if strings.Contains(out, secret) {
					t.Errorf("the message shows %q:\n%s", secret, out)
				}
			}
		})
	}
	t.Run("the message names a change made meanwhile", func(t *testing.T) {
		f := newFakePullSecret(t, pullSecretBody(t, map[string]any{"registry.example.com": map[string]any{"auth": other}}))
		f.afterRead = func(f *fakePullSecret) {
			f.afterRead = nil
			f.setAuths(map[string]any{"registry.example.com": map[string]any{"auth": fixed}})
		}
		res, _ := CreatePullSecret(f.client(), "bmV3OnBhc3M=")
		if res == nil || res.ErrorCode != "conflict" || !strings.Contains(res.Message, "was changed or deleted after it was read") {
			t.Fatalf("got %+v", res)
		}
	})
}
