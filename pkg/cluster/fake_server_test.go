package cluster

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"syscall"
)

// The shared fake API servers (newResourceFake, newFakeAPI, newMockClient,
// ...) are real net/http servers and clients that talk over an in-memory
// connection (net.Pipe) instead of TLS on a loopback socket. Under -race a
// TLS handshake per fake and loopback socket I/O were most of the package's
// test time. Only the bytes on the wire change: requests and responses go
// through net/http's own client and server code, with streaming, request
// contexts, timeouts, redirects and keep-alive as before.
//
// newFakeServer replaces httptest.NewTLSServer and newFakePlainServer
// httptest.NewServer. Each fake gets a host of its own, never reused
// (https://api-<n>.fake.test or http://...), so URL-keyed caches cannot
// mix two fakes, and srv.Client() (or any client built on its Transport)
// dials it in memory. For an https URL the transport's DialTLSContext
// returns the plain in-memory connection: "The returned net.Conn is
// assumed to already be past the TLS handshake" (net/http Transport,
// DialTLSContext; the transport has no proxy), so the request is plain
// HTTP/1.1 under an https URL.
// The handler sees r.TLS == nil; no handler in this package reads it.
// Other hosts are dialed for real, as before. A closed fake refuses new
// connections (ECONNREFUSED), as a closed loopback server does.
//
// The servers a single test starts itself keep httptest, among them the
// tests of TLS itself (client_transport_test.go) and those whose production
// code builds its own transport (authz_test.go: the in-cluster config).
// CLUSTER_FAKES_LOOPBACK=1 puts every fake back on httptest.NewTLSServer /
// NewServer (TLS and loopback sockets), to compare the two.
func newFakeServer(h http.Handler) *httptest.Server { return startFakeServer(h, "https") }

// newFakePlainServer is newFakeServer with an http:// URL, for the fakes
// that were httptest.NewServer.
func newFakePlainServer(h http.Handler) *httptest.Server { return startFakeServer(h, "http") }

var fakeNet = struct {
	sync.Mutex
	next  int
	hosts map[string]*pipeListener
}{hosts: map[string]*pipeListener{}}

func startFakeServer(h http.Handler, scheme string) *httptest.Server {
	reqs := &fakeHandling{state: map[string]*fakeHandled{}}
	h = reqs.handler(h)
	if os.Getenv("CLUSTER_FAKES_LOOPBACK") == "1" {
		var srv *httptest.Server
		if scheme == "https" {
			srv = httptest.NewTLSServer(h)
		} else {
			srv = httptest.NewServer(h)
		}
		srv.Client().Transport = &fakeTransport{base: srv.Client().Transport, reqs: reqs}
		return srv
	}
	fakeNet.Lock()
	fakeNet.next++
	host := fmt.Sprintf("api-%d.fake.test", fakeNet.next)
	port := "443"
	if scheme == "http" {
		port = "80"
	}
	li := &pipeListener{addr: fakeAddr(net.JoinHostPort(host, port)), conns: make(chan net.Conn), done: make(chan struct{})}
	fakeNet.hosts[host] = li
	fakeNet.Unlock()

	// httptest.NewUnstartedServer with this listener instead of a loopback one.
	srv := &httptest.Server{Listener: li, Config: &http.Server{Handler: h}}
	srv.Start()
	srv.URL = scheme + "://" + host
	tr := srv.Client().Transport.(*http.Transport)
	tr.DialContext = dialFake
	tr.DialTLSContext = dialFake
	srv.Client().Transport = &fakeTransport{base: tr, reqs: reqs}
	return srv
}

// A request whose client gives up (its context ends) while the fake handles
// it, as when a test's hook stops the operation in the middle of a request,
// would otherwise go on in the server's goroutine after the client's call
// returned: its writes (or the failure a hook injected for it) would land
// at some later moment, while the test already reads or changes the fake.
// So the transport of srv.Client() tags each request (fakeRequestHeader)
// and, when a request fails, waits until the fake has finished handling
// it; a request the fake had not started handling then is never handled
// (as if the connection closed before the server read it). When the
// client's call returns, the fake is done with that request either way.
const fakeRequestHeader = "X-Cluster-Fake-Request"

type fakeHandling struct {
	mu    sync.Mutex
	next  uint64
	state map[string]*fakeHandled
}

type fakeHandled struct {
	started, dropped bool
	done             chan struct{} // closed when the handler returned
}

// handler serves h, marking each tagged request started while it runs.
func (q *fakeHandling) handler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(fakeRequestHeader)
		if id == "" {
			h.ServeHTTP(w, r)
			return
		}
		r.Header.Del(fakeRequestHeader)
		q.mu.Lock()
		req := q.state[id]
		if req != nil && req.dropped {
			delete(q.state, id)
			q.mu.Unlock()
			// The client gave up before the handling started.
			return
		}
		if req == nil || req.started {
			// The transport sent it again (an idempotent request whose
			// first connection broke): the first handling is the one the
			// client waits for.
			q.mu.Unlock()
			h.ServeHTTP(w, r)
			return
		}
		req.started = true
		q.mu.Unlock()
		defer func() {
			q.mu.Lock()
			delete(q.state, id)
			q.mu.Unlock()
			close(req.done)
		}()
		h.ServeHTTP(w, r)
	})
}

// fakeTransport is the transport of a fake's srv.Client() (see
// fakeRequestHeader).
type fakeTransport struct {
	base http.RoundTripper
	reqs *fakeHandling
}

func (t *fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	q := t.reqs
	q.mu.Lock()
	q.next++
	id := strconv.FormatUint(q.next, 10)
	req := &fakeHandled{done: make(chan struct{})}
	q.state[id] = req
	q.mu.Unlock()
	r = r.Clone(r.Context())
	r.Header.Set(fakeRequestHeader, id)
	resp, err := t.base.RoundTrip(r)
	q.mu.Lock()
	if err == nil {
		// Answered: the handler wrote its status; whatever it still
		// streams, the client reads.
		if !req.started {
			delete(q.state, id)
		}
		q.mu.Unlock()
		return resp, nil
	}
	if !req.started {
		req.dropped = true
		q.mu.Unlock()
		return nil, err
	}
	q.mu.Unlock()
	<-req.done
	return nil, err
}

// CloseIdleConnections lets httptest.Server.Close close the base
// transport's idle connections.
func (t *fakeTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// dialFake connects to the fake of the address's host, or dials the
// network for any other host.
func dialFake(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	fakeNet.Lock()
	li := fakeNet.hosts[host]
	fakeNet.Unlock()
	if li == nil {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	return li.dial(ctx, network, addr)
}

// pipeListener hands one end of a net.Pipe to the server per dial.
type pipeListener struct {
	addr  fakeAddr
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	refused := &net.OpError{Op: "dial", Net: network, Addr: fakeAddr(addr), Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	select {
	case <-l.done:
		return nil, refused
	default:
	}
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
	case <-ctx.Done():
		client.Close()
		server.Close()
		return nil, &net.OpError{Op: "dial", Net: network, Addr: fakeAddr(addr), Err: ctx.Err()}
	}
	client.Close()
	server.Close()
	return nil, refused
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return l.addr }

type fakeAddr string

func (fakeAddr) Network() string  { return "tcp" }
func (a fakeAddr) String() string { return string(a) }
