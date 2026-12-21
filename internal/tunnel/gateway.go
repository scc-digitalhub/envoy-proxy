package tunnel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"github.com/scc-digitalhub/envoy-proxy/internal/hostpolicy"
)

const (
	// Subprotocol is the protocol and version the gateway speaks.
	Subprotocol = "dh-tcp.v1"
	// MaxMessage is the largest message payload, in both directions.
	MaxMessage = 32 * 1024

	// Close codes of the protocol, besides the standard ones.
	CloseTokenExpired = 4001
	CloseTargetFailed = 4002

	// ErrorHeader names the reason of a 503 answered by the gateway.
	ErrorHeader = "X-DH-Tunnel-Error"

	// Identity headers set by the proxy's filters (dh_post).
	userHeader    = "X-Dh-User"
	expiresHeader = "X-Dh-Expires"

	// closeWait bounds the wait for the peer's answer to a close frame.
	closeWait = 5 * time.Second
	// maxUser bounds the user name taken from x-dh-user.
	maxUser = 256
)

// Gateway serves /v1/tcp and /healthz. It is an http.Handler.
type Gateway struct {
	cfg      Config
	policy   hostpolicy.Policy
	upgrader websocket.Upgrader
	log      *slog.Logger
	// dial connects to a target; tests replace it.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)

	mu       sync.Mutex
	active   int // sessions, plus requests holding a slot while dialing
	sessions map[*session]struct{}
	draining bool
}

// New returns a gateway for a valid configuration.
func New(cfg Config, log *slog.Logger) (*Gateway, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: cfg.DialTimeout, KeepAlive: 30 * time.Second} // keepalive notices a dead target
	return &Gateway{
		cfg:    cfg,
		dial:   dialer.DialContext,
		policy: hostpolicy.Policy{LocalDomain: cfg.LocalDomain},
		upgrader: websocket.Upgrader{
			Subprotocols:    []string{Subprotocol},
			ReadBufferSize:  4096,
			WriteBufferSize: MaxMessage, // a message goes out as one frame
			// EnableCompression stays false. CheckOrigin stays nil: the
			// default refuses an Origin that doesn't match the host (the
			// proxy already refuses any Origin).
		},
		log:      log,
		sessions: make(map[*session]struct{}),
	}, nil
}

// ServeHTTP routes the gateway's two endpoints; anything else is 404.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
		// Liveness only: 200 while the process answers, draining included.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	case r.URL.Path == "/v1/tcp" && r.Method == http.MethodGet:
		g.tunnel(w, r)
	default:
		http.NotFound(w, r)
	}
}

// refuse answers a request before the upgrade with a plain-text message, and
// the reason header for the 503s that have one.
func refuse(w http.ResponseWriter, status int, reason, msg string) {
	if reason != "" {
		w.Header().Set(ErrorHeader, reason)
	}
	http.Error(w, msg, status)
}

// tunnel handles GET /v1/tcp, in the order of the plan (P2.8): every failure
// before the upgrade is a plain HTTP answer.
func (g *Gateway) tunnel(w http.ResponseWriter, r *http.Request) {
	if g.isDraining() {
		refuse(w, http.StatusServiceUnavailable, "draining", "this proxy instance is shutting down")
		return
	}

	// Identity, set by the proxy's filters. Missing or invalid means they
	// didn't run: fail closed.
	user, exp, ok := identity(r)
	if !ok {
		g.log.Error("tunnel refused: identity headers missing or invalid")
		refuse(w, http.StatusInternalServerError, "", "proxy error")
		return
	}
	if !exp.After(time.Now()) {
		refuse(w, http.StatusUnauthorized, "", "token expired")
		return
	}

	if !websocket.IsWebSocketUpgrade(r) {
		refuse(w, http.StatusBadRequest, "", "not a WebSocket upgrade")
		return
	}
	if !offers(r, Subprotocol) {
		refuse(w, http.StatusBadRequest, "", Subprotocol+" not offered")
		return
	}

	target, err := g.policy.ParseTunnelQuery(r.URL.RawQuery)
	switch {
	case errors.Is(err, hostpolicy.ErrMalformed):
		refuse(w, http.StatusBadRequest, "", "malformed target")
		return
	case err != nil:
		refuse(w, http.StatusForbidden, "", "target not allowed")
		return
	}

	switch err := g.acquire(); {
	case errors.Is(err, errDraining):
		refuse(w, http.StatusServiceUnavailable, "draining", "this proxy instance is shutting down")
		return
	case err != nil:
		refuse(w, http.StatusServiceUnavailable, "capacity", "no capacity for another tunnel, retry later")
		return
	}
	handedOver := false
	defer func() {
		if !handedOver {
			g.release()
		}
	}()

	// A 101 means the target is connected: dial first.
	conn, err := g.dial(r.Context(), "tcp", target.DialAddress(g.cfg.TargetNamespace))
	if err != nil {
		g.log.Info("tunnel refused", "user", user, "target", target.String(), "reason", dialFailure(err))
		refuse(w, http.StatusServiceUnavailable, "target-unreachable",
			fmt.Sprintf("target %s unreachable: %s", target, dialFailure(err)))
		return
	}

	ws, err := g.upgrader.Upgrade(w, r, nil) // on failure it has answered the request
	if err != nil {
		conn.Close()
		return
	}
	handedOver = true
	s := newSession(g, ws, conn, user, target.String(), exp)
	s.run()
}

// identity reads x-dh-user and x-dh-expires (Unix seconds, digits only).
func identity(r *http.Request) (string, time.Time, bool) {
	user := r.Header.Get(userHeader)
	raw := r.Header.Get(expiresHeader)
	if user == "" || len(user) > maxUser || raw == "" || len(raw) > 18 {
		return "", time.Time{}, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return "", time.Time{}, false
		}
	}
	secs, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return "", time.Time{}, false
	}
	return user, time.Unix(secs, 0), true
}

// offers reports whether the client offers the subprotocol; names the
// gateway doesn't know are ignored.
func offers(r *http.Request, name string) bool {
	for _, p := range websocket.Subprotocols(r) {
		if p == name {
			return true
		}
	}
	return false
}

// dialFailure names the class of a dial error, nothing else.
func dialFailure(err error) string {
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.As(err, &dnsErr):
		return "not found"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	default:
		return "unreachable"
	}
}

var (
	errDraining = errors.New("draining")
	errCapacity = errors.New("capacity")
)

// acquire takes a session slot.
func (g *Gateway) acquire() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draining {
		return errDraining
	}
	if g.active >= g.cfg.MaxConnections {
		return errCapacity
	}
	g.active++
	return nil
}

func (g *Gateway) release() {
	g.mu.Lock()
	g.active--
	g.mu.Unlock()
}

func (g *Gateway) isDraining() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.draining
}

func (g *Gateway) register(s *session) {
	g.mu.Lock()
	g.sessions[s] = struct{}{}
	draining := g.draining
	g.mu.Unlock()
	if draining { // started while the drain was beginning
		go s.finish(websocket.CloseGoingAway, "proxy shutting down")
	}
}

// unregister forgets a session and releases its slot.
func (g *Gateway) unregister(s *session) {
	g.mu.Lock()
	delete(g.sessions, s)
	g.active--
	g.mu.Unlock()
}

// Drain stops accepting tunnels (new ones get 503 draining), closes every
// session with 1001, and waits until they are gone or ctx is done.
func (g *Gateway) Drain(ctx context.Context) {
	g.mu.Lock()
	g.draining = true
	open := make([]*session, 0, len(g.sessions))
	for s := range g.sessions {
		open = append(open, s)
	}
	g.mu.Unlock()
	for _, s := range open {
		go s.finish(websocket.CloseGoingAway, "proxy shutting down")
	}
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for g.Active() > 0 {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Active returns the number of sessions, including those being set up.
func (g *Gateway) Active() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}
