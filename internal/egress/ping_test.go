package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestHTTPProbeFallsBackWhenProfileHasNoProbeSurface: an upgraded daemon can
// start before its list is rebuilt. A 404 for the probe group means "old
// profile", not "dead node", so the controller delay endpoint must answer.
func TestHTTPProbeFallsBackWhenProfileHasNoProbeSurface(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/proxies/probe" && r.Method == http.MethodPut:
			http.Error(w, `{"message":"Resource not found"}`, http.StatusNotFound)
		case r.URL.Path == "/proxies/node/delay":
			_, _ = w.Write([]byte(`{"delay":42}`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
		}
	}))
	defer controller.Close()

	rot, err := NewRotator(RotatorConfig{Controller: controller.URL, Group: "egress", ProbeURL: DefaultURL, ProbeCount: 1})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	p := Ping{Mode: PingHTTPGet, URL: DefaultURL, Timeout: time.Second, Proxy: "http://127.0.0.1:1", Group: "probe"}
	delay, err := rot.measure(context.Background(), "node", p)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	if delay != 42 {
		t.Fatalf("delay = %d, want 42 from the fallback", delay)
	}
}

// bufferedTestConn keeps bytes the CONNECT reader already pulled off the
// socket; the TLS server on the other side must see them as part of the stream.
type bufferedTestConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedTestConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// fakeConnectProxy accepts one CONNECT and hands the tunnel to serve.
func fakeConnectProxy(t *testing.T, serve func(net.Conn, *bufio.Reader)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if req.Method != http.MethodConnect {
			return
		}
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		serve(conn, br)
	}()
	return "http://" + ln.Addr().String()
}

// TestPingClientTunnelsWithConnect — the probe must use the proxy transport's
// own CONNECT tunnel rather than net/http's proxy path, which loses the TLS
// client identity (the same trap that made provider traffic leave without the
// admitted hello).
func TestPingClientTunnelsWithConnect(t *testing.T) {
	proxy := fakeConnectProxy(t, func(conn net.Conn, br *bufio.Reader) {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		// The request inside the tunnel is origin-form, not an absolute proxy URI.
		if req.Method != http.MethodGet || req.URL.String() != "/probe" {
			t.Errorf("tunnelled request = %s %s, want GET /probe", req.Method, req.URL.String())
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	})
	client, err := pingClient(Ping{
		Mode:    PingHTTPGet,
		URL:     "http://example.test/probe",
		Timeout: 2 * time.Second,
		Proxy:   proxy,
		Group:   "probe",
	})
	if err != nil {
		t.Fatalf("pingClient: %v", err)
	}
	resp, err := client.Get("http://example.test/probe")
	if err != nil {
		t.Fatalf("probe request through CONNECT: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

// TestPingClientPresentsBunClientHello — the probe needs the same TLS hello as
// the live transport. A Go crypto/tls hello is refused by the free lane and by
// nodes that only pass the old plain-client probe, so the probe would approve
// exits that the next provider request cannot use. The handshake is not
// completed: the server records the ClientHello and aborts, which is enough to
// assert the wire shape.
func TestPingClientPresentsBunClientHello(t *testing.T) {
	type observed struct {
		alpn    []string
		ciphers int
		exts    int
		curves  []tls.CurveID
	}
	hello := make(chan observed, 1)
	proxy := fakeConnectProxy(t, func(conn net.Conn, br *bufio.Reader) {
		srv := tls.Server(&bufferedTestConn{Conn: conn, r: br}, &tls.Config{
			GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
				hello <- observed{
					alpn:    append([]string(nil), chi.SupportedProtos...),
					ciphers: len(chi.CipherSuites),
					exts:    len(chi.Extensions),
					curves:  append([]tls.CurveID(nil), chi.SupportedCurves...),
				}
				return nil, fmt.Errorf("stop after hello")
			},
		})
		_ = srv.Handshake()
	})
	client, err := pingClient(Ping{
		Mode:    PingHTTPGet,
		URL:     "https://example.test/probe",
		Timeout: 2 * time.Second,
		Proxy:   proxy,
		Group:   "probe",
	})
	if err != nil {
		t.Fatalf("pingClient: %v", err)
	}
	_, _ = client.Get("https://example.test/probe")

	var got observed
	select {
	case got = <-hello:
	case <-time.After(3 * time.Second):
		t.Fatal("the TLS ClientHello was not observed")
	}
	if len(got.alpn) != 1 || got.alpn[0] != "http/1.1" {
		t.Fatalf("ALPN = %v, want [http/1.1]", got.alpn)
	}
	if got.ciphers != 17 {
		t.Fatalf("cipher suites = %d, want 17", got.ciphers)
	}
	// BoringPaddingStyle omits the padding extension when the hello already
	// fits its target block, so the wire carries 14 or 15 extensions.
	if got.exts < 14 || got.exts > 15 {
		t.Fatalf("extensions = %d, want 14 or 15", got.exts)
	}
	wantCurves := []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}
	if len(got.curves) != len(wantCurves) {
		t.Fatalf("curves = %v, want %v", got.curves, wantCurves)
	}
	for i := range wantCurves {
		if got.curves[i] != wantCurves[i] {
			t.Fatalf("curves = %v, want %v", got.curves, wantCurves)
		}
	}
}
