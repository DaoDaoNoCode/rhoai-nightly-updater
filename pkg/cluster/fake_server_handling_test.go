package cluster

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
)

// A fake handles a request its client gave up in the middle of to the end
// before the client's call returns: the failure a hook injects for it, or
// its write, never lands while the test already reads or changes the fake
// (the hard reset tests that stop the run inside a request:
// stoppedAfterCreate).
func TestFakeFinishesARequestItsClientGaveUpBeforeTheCallReturns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var handled atomic.Bool
	srv := newFakeServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(fakeRequestHeader) != "" {
			t.Error("the handler sees the fake's own request header")
		}
		// The hook stops the operation; the handler goes on once the
		// server sees the client leave, after its call gave up.
		cancel()
		<-r.Context().Done()
		handled.Store(true)
	}))
	t.Cleanup(srv.Close)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, srv.URL+"/api/v1/namespaces/ns/configmaps/cm", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("the request was answered")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if !handled.Load() {
		t.Fatal("the call returned while the fake still handled the request")
	}
}
