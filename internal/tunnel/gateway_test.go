package tunnel

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The tests play Envoy: they send the identity headers the proxy's filters
// set, and dial the gateway directly. Targets are local TCP listeners; every
// target host resolves to 127.0.0.1.

func testConfig() Config {
	c := DefaultConfig()
	c.LocalDomain = "test-ns"
	c.MaxConnections = 10
	c.PingInterval = 50 * time.Millisecond
	c.LostAfter = 300 * time.Millisecond
	c.DialTimeout = time.Second
	c.DrainTimeout = 2 * time.Second
	return c
}

type harness struct {
	t      *testing.T
	g      *Gateway
	srv    *httptest.Server
	mu     sync.Mutex
	dialed []string // addresses the gateway asked for
}

func start(t *testing.T, cfg Config) *harness {
	t.Helper()
	g, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, g: g}
	g.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		h.mu.Lock()
		h.dialed = append(h.dialed, addr)
		h.mu.Unlock()
		_, port, _ := net.SplitHostPort(addr)
		var d net.Dialer
		return d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}
	h.srv = httptest.NewServer(g)
	t.Cleanup(h.srv.Close)
	return h
}

// target starts a local TCP listener; handle runs for each connection.
func target(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); handle(c) }()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

func echo(c net.Conn) { io.Copy(c, c) }

// identity returns the headers the proxy sets, with exp seconds to go.
func identityHeaders(exp time.Duration) http.Header {
	return http.Header{
		"X-Dh-User":    {"tester"},
		"X-Dh-Expires": {strconv.FormatInt(time.Now().Add(exp).Unix(), 10)},
	}
}

func (h *harness) dial(query string, header http.Header, protocols ...string) (*websocket.Conn, *http.Response, error) {
	if protocols == nil {
		protocols = []string{Subprotocol}
	}
	d := websocket.Dialer{Subprotocols: protocols, WriteBufferSize: MaxMessage}
	u := "ws" + strings.TrimPrefix(h.srv.URL, "http") + "/v1/tcp?" + query
	return d.Dial(u, header)
}

func (h *harness) open(port string) *websocket.Conn {
	h.t.Helper()
	ws, resp, err := h.dial("target=s-echo:"+port, identityHeaders(time.Hour))
	if err != nil {
		h.t.Fatalf("dial: %v (%v)", err, resp)
	}
	h.t.Cleanup(func() { ws.Close() })
	return ws
}

// readAll reads binary messages until the session ends; it returns the bytes
// and the close code (-1 without a close frame).
func readAll(ws *websocket.Conn) ([]byte, int) {
	var buf bytes.Buffer
	for {
		_, r, err := ws.NextReader()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) {
				return buf.Bytes(), ce.Code
			}
			return buf.Bytes(), -1
		}
		io.Copy(&buf, r)
	}
}

func TestRefusals(t *testing.T) {
	h := start(t, testConfig())
	port := target(t, echo)
	closed := func() string { // a port with nothing listening
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		_, p, _ := net.SplitHostPort(ln.Addr().String())
		ln.Close()
		return p
	}()
	without := func(name string) http.Header { hd := identityHeaders(time.Hour); hd.Del(name); return hd }
	with := func(name, value string) http.Header { hd := identityHeaders(time.Hour); hd.Set(name, value); return hd }

	tests := []struct {
		name      string
		query     string
		header    http.Header
		protocols []string
		status    int
		reason    string
	}{
		{"no user", "target=s-echo:" + port, without("X-Dh-User"), nil, 500, ""},
		{"no expiry", "target=s-echo:" + port, without("X-Dh-Expires"), nil, 500, ""},
		{"invalid expiry", "target=s-echo:" + port, with("X-Dh-Expires", "1e9"), nil, 500, ""},
		{"expired", "target=s-echo:" + port, identityHeaders(-time.Second), nil, 401, ""},
		{"no subprotocol", "target=s-echo:" + port, identityHeaders(time.Hour), []string{}, 400, ""},
		{"unknown subprotocol only", "target=s-echo:" + port, identityHeaders(time.Hour), []string{"dh-tcp.v2"}, 400, ""},
		{"malformed target", "target=s-echo:022", identityHeaders(time.Hour), nil, 400, ""},
		{"two targets", "target=s-echo:" + port + "&target=s-echo:" + port, identityHeaders(time.Hour), nil, 400, ""},
		{"target not allowed", "target=kubeai:" + port, identityHeaders(time.Hour), nil, 403, ""},
		{"nothing listening", "target=s-echo:" + closed, identityHeaders(time.Hour), nil, 503, "target-unreachable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws, resp, err := h.dial(tt.query, tt.header, tt.protocols...)
			if err == nil {
				ws.Close()
				t.Fatal("upgraded, want a refusal")
			}
			if resp == nil || resp.StatusCode != tt.status || resp.Header.Get(ErrorHeader) != tt.reason {
				t.Fatalf("got %v, want %d with %s %q", resp, tt.status, ErrorHeader, tt.reason)
			}
		})
	}

	// Plain requests: not an upgrade, other paths, health.
	get := func(path string, header http.Header) int {
		req, _ := http.NewRequest(http.MethodGet, h.srv.URL+path, nil)
		req.Header = header
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if s := get("/v1/tcp?target=s-echo:"+port, identityHeaders(time.Hour)); s != 400 {
		t.Errorf("not an upgrade: %d, want 400", s)
	}
	if s := get("/other", nil); s != 404 {
		t.Errorf("/other: %d, want 404", s)
	}
	if s := get("/healthz", nil); s != 200 {
		t.Errorf("/healthz: %d, want 200", s)
	}
	if n := h.g.Active(); n != 0 {
		t.Errorf("%d slots held after refusals", n)
	}
}

// 2 MiB each way at the same time, byte-exact; a bare host is qualified with
// the target namespace; the first known subprotocol offered is selected.
func TestEchoAndQualification(t *testing.T) {
	cfg := testConfig()
	cfg.TargetNamespace = "workloads"
	h := start(t, cfg)
	port := target(t, echo)
	ws, resp, err := h.dial("target=s-echo%3A"+port, identityHeaders(time.Hour), "dh-tcp.v2", Subprotocol)
	if err != nil {
		t.Fatalf("dial: %v (%v)", err, resp)
	}
	defer ws.Close()
	if ws.Subprotocol() != Subprotocol {
		t.Fatalf("subprotocol %q", ws.Subprotocol())
	}
	if want := "s-echo.workloads:" + port; len(h.dialed) != 1 || h.dialed[0] != want {
		t.Fatalf("dialed %v, want %s", h.dialed, want)
	}

	data := make([]byte, 2<<20)
	rand.Read(data)
	go func() {
		for off := 0; off < len(data); off += MaxMessage {
			end := min(off+MaxMessage, len(data))
			if err := ws.WriteMessage(websocket.BinaryMessage, data[off:end]); err != nil {
				return
			}
		}
	}()
	var got bytes.Buffer
	for got.Len() < len(data) {
		_, r, err := ws.NextReader()
		if err != nil {
			t.Fatalf("after %d bytes: %v", got.Len(), err)
		}
		io.Copy(&got, r)
	}
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatal("echoed bytes differ")
	}
}

func TestCloseCodes(t *testing.T) {
	t.Run("target closes: data first, then 1000", func(t *testing.T) {
		h := start(t, testConfig())
		ws := h.open(target(t, func(c net.Conn) { c.Write([]byte("bye")) }))
		if data, code := readAll(ws); string(data) != "bye" || code != websocket.CloseNormalClosure {
			t.Fatalf("got %q, %d", data, code)
		}
	})
	t.Run("target resets: 4002", func(t *testing.T) {
		h := start(t, testConfig())
		ws := h.open(target(t, func(c net.Conn) {
			time.Sleep(50 * time.Millisecond)
			c.(*net.TCPConn).SetLinger(0) // close with RST
		}))
		if _, code := readAll(ws); code != CloseTargetFailed {
			t.Fatalf("close %d, want 4002", code)
		}
	})
	t.Run("token expires: 4001", func(t *testing.T) {
		h := start(t, testConfig())
		port := target(t, echo)
		ws, resp, err := h.dial("target=s-echo:"+port, identityHeaders(time.Second))
		if err != nil {
			t.Fatalf("dial: %v (%v)", err, resp)
		}
		defer ws.Close()
		ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, code := readAll(ws); code != CloseTokenExpired {
			t.Fatalf("close %d, want 4001", code)
		}
	})
	t.Run("client closes: target sees EOF", func(t *testing.T) {
		h := start(t, testConfig())
		eof := make(chan struct{})
		ws := h.open(target(t, func(c net.Conn) { io.Copy(io.Discard, c); close(eof) }))
		ws.WriteMessage(websocket.BinaryMessage, []byte("hello"))
		ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		select {
		case <-eof:
		case <-time.After(2 * time.Second):
			t.Fatal("target connection still open")
		}
	})
}

func TestMessages(t *testing.T) {
	h := start(t, testConfig())
	port := target(t, echo)

	t.Run("32768 bytes pass, 32769 close 1009", func(t *testing.T) {
		ws := h.open(port)
		if err := ws.WriteMessage(websocket.BinaryMessage, make([]byte, MaxMessage)); err != nil {
			t.Fatal(err)
		}
		var got int
		for got < MaxMessage {
			_, r, err := ws.NextReader()
			if err != nil {
				t.Fatalf("after %d bytes: %v", got, err)
			}
			n, _ := io.Copy(io.Discard, r)
			got += int(n)
		}
		ws.WriteMessage(websocket.BinaryMessage, make([]byte, MaxMessage+1))
		if _, code := readAll(ws); code != websocket.CloseMessageTooBig {
			t.Fatalf("close %d, want 1009", code)
		}
	})
	t.Run("text message: 1003", func(t *testing.T) {
		ws := h.open(port)
		ws.WriteMessage(websocket.TextMessage, []byte("hi"))
		if _, code := readAll(ws); code != websocket.CloseUnsupportedData {
			t.Fatalf("close %d, want 1003", code)
		}
	})
	t.Run("empty message ignored, fragmented message delivered", func(t *testing.T) {
		d := websocket.Dialer{Subprotocols: []string{Subprotocol}, WriteBufferSize: 1024} // 5000 bytes: several frames
		u := "ws" + strings.TrimPrefix(h.srv.URL, "http") + "/v1/tcp?target=s-echo:" + port
		ws, _, err := d.Dial(u, identityHeaders(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		ws.WriteMessage(websocket.BinaryMessage, nil)
		w, _ := ws.NextWriter(websocket.BinaryMessage)
		want := bytes.Repeat([]byte("0123456789"), 500)
		w.Write(want)
		w.Close()
		var got bytes.Buffer
		for got.Len() < len(want) {
			_, r, err := ws.NextReader()
			if err != nil {
				t.Fatalf("after %d bytes: %v", got.Len(), err)
			}
			io.Copy(&got, r)
		}
		if !bytes.Equal(got.Bytes(), want) {
			t.Fatalf("got %d bytes, want the 5000 sent", got.Len())
		}
	})
}

func TestKeepalive(t *testing.T) {
	h := start(t, testConfig())

	t.Run("ping answered, pings received", func(t *testing.T) {
		ws := h.open(target(t, echo))
		pong, ping := make(chan string, 1), make(chan struct{}, 1)
		ws.SetPongHandler(func(d string) error { pong <- d; return nil })
		ws.SetPingHandler(func(string) error {
			select {
			case ping <- struct{}{}:
			default:
			}
			return nil
		})
		go readAll(ws)
		ws.WriteControl(websocket.PingMessage, []byte("hi"), time.Now().Add(time.Second))
		for _, ch := range []struct {
			name string
			ok   func() bool
		}{
			{"pong", func() bool {
				select {
				case d := <-pong:
					return d == "hi"
				case <-time.After(time.Second):
					return false
				}
			}},
			{"ping", func() bool {
				select {
				case <-ping:
					return true
				case <-time.After(time.Second):
					return false
				}
			}},
		} {
			if !ch.ok() {
				t.Errorf("no %s", ch.name)
			}
		}
	})

	t.Run("silent client: lost, target closed", func(t *testing.T) {
		eof := make(chan struct{})
		h.open(target(t, func(c net.Conn) { io.Copy(io.Discard, c); close(eof) })) // never read, never sent to
		select {
		case <-eof:
		case <-time.After(3 * time.Second):
			t.Fatal("session still open")
		}
	})

	t.Run("client not reading but pinging: session stays open", func(t *testing.T) {
		const size = 8 << 20 // more than the socket buffers hold
		ws := h.open(target(t, func(c net.Conn) { c.Write(make([]byte, size)) }))
		stop := make(chan struct{})
		go func() { // the client's control frames keep flowing while its reader is stalled
			t := time.NewTicker(50 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
				}
			}
		}()
		time.Sleep(4 * testConfig().LostAfter) // stalled well past LostAfter
		close(stop)
		data, code := readAll(ws)
		if len(data) != size || code != websocket.CloseNormalClosure {
			t.Fatalf("got %d bytes, close %d; want %d, 1000", len(data), code, size)
		}
	})
}

func TestCapacityAndDrain(t *testing.T) {
	cfg := testConfig()
	cfg.MaxConnections = 1
	h := start(t, cfg)
	port := target(t, echo)
	ws := h.open(port)

	_, resp, err := h.dial("target=s-echo:"+port, identityHeaders(time.Hour))
	if err == nil || resp.StatusCode != 503 || resp.Header.Get(ErrorHeader) != "capacity" {
		t.Fatalf("second tunnel: %v, %v; want 503 capacity", err, resp)
	}

	drained := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), cfg.DrainTimeout)
		defer cancel()
		h.g.Drain(ctx)
		close(drained)
	}()
	if _, code := readAll(ws); code != websocket.CloseGoingAway {
		t.Fatalf("open session closed %d, want 1001", code)
	}
	<-drained
	if n := h.g.Active(); n != 0 {
		t.Fatalf("%d sessions after the drain", n)
	}
	_, resp, err = h.dial("target=s-echo:"+port, identityHeaders(time.Hour))
	if err == nil || resp.StatusCode != 503 || resp.Header.Get(ErrorHeader) != "draining" {
		t.Fatalf("tunnel while draining: %v, %v; want 503 draining", err, resp)
	}
}
