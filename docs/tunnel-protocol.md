# TCP tunnel protocol (`dh-tcp.v1`)

A TCP tunnel carries one TCP connection between a user's machine and a
DigitalHub service (SSH, databases, any TCP port) through the proxy's public
HTTPS endpoint.

A tunnel is a standard WebSocket connection (RFC 6455). The TCP byte stream
travels in binary frames, in both directions. Because it is plain WebSocket:

- it passes every front end that passes WebSockets (Gateway API, Ingress controllers), and outbound proxies that inspect WebSocket traffic;
- any WebSocket library implements it, on both sides;
- pings keep an idle session open, and a close code tells the client why a session ended.

## Access policy

- **Bearer token only.** The request must carry a valid DigitalHub core token in the `Authorization` header. The `auth` login cookie is not accepted for tunnels: a request without the header is answered `401`, with or without the cookie.
- **Not for browsers.** A request carrying an `Origin` header is refused. Tunnel clients are command-line tools and never send one.
- **DigitalHub services only.** The target must be a DigitalHub service (`s-<name>`, optionally `.<namespace>` with the platform's namespace), on any port. Extra hosts allowed for HTTP (`whitelistedHosts`) are not reachable through tunnels. Per-user authorization will apply to tunnels as it will to HTTP.
- **Off by default.** Tunnels are enabled per deployment (`tunnel.enabled`).
- **Session lifetime.** A tunnel ends when the token it was opened with expires. The session length is therefore decided by DigitalHub core, through the token lifetime.

## Opening a tunnel

The client opens one WebSocket connection per TCP connection, to the host
`tunnel.<proxyEndpoint>`, with the scheme and port of the proxy endpoint
itself: `wss` where the proxy is served over HTTPS, `ws` on local setups
(`publicScheme: http`, port in `proxyEndpoint`).

```http
GET /v1/tcp?target=<host>:<port> HTTP/1.1
Host: tunnel.<proxyEndpoint>
Connection: Upgrade
Upgrade: websocket
Sec-WebSocket-Version: 13
Sec-WebSocket-Key: <16 random bytes, base64>
Sec-WebSocket-Protocol: dh-tcp.v1
Authorization: Bearer <core access token>
User-Agent: dhcli/<version>
```

| Part | Rule |
|---|---|
| Query | Exactly one parameter, `target`, appearing once. Any other parameter, or a repeated `target`, is refused (400). |
| `target` | `<host>:<port>`, percent-encoded by the client. The `:` may be sent as is or as `%3A`. The value is percent-decoded once, and `+` stands for itself (it is not a space). After decoding it must match exactly, with nothing before, after or in between, and nothing is normalised (no lower-casing, no trimming): `host` is `s-` followed by lowercase letters, digits and `-`, at most 63 characters, not ending in `-`, optionally followed by `.<namespace>` (the platform's namespace); `port` is 1 to 5 decimal digits with no leading zero, from 1 to 65535. At most 255 characters in total. A client usually takes the host from the run (`status.service.url`) and the port from the user. |
| `Sec-WebSocket-Protocol` | Required: the offered list must include `dh-tcp.v1`, which names the protocol and version. Names the proxy doesn't know are ignored. |
| `Authorization` | Required: `Bearer <token>`. |
| `Origin` | Must be absent. |
| HTTP version | HTTP/1.1. WebSocket libraries do this by default. |
| Extensions | Don't offer `permessage-deflate`; the proxy doesn't accept it. The stream is usually encrypted or already compressed. |

## Success

```http
HTTP/1.1 101 Switching Protocols
Connection: Upgrade
Upgrade: websocket
Sec-WebSocket-Accept: <as in RFC 6455>
Sec-WebSocket-Protocol: dh-tcp.v1
```

- This is a complete, standard WebSocket handshake.
- The client checks that the response selects `dh-tcp.v1`, and closes the connection otherwise: the answer didn't come from a tunnel endpoint.
- A `101` means the proxy is already connected to the target. A refused or unreachable target fails before the upgrade, never after it.

## Errors before the upgrade

Ordinary HTTP responses, with a short plain-text body meant to be shown to the
user. Any status other than `101` means no tunnel was opened.

| Status | Meaning | Client action |
|---|---|---|
| 400 | Missing, repeated or malformed `target`, other query parameters, port outside 1–65535, not a WebSocket upgrade, `dh-tcp.v1` not offered | Show the message |
| 401 | No `Authorization` header (the login cookie is not accepted), or an invalid or expired token | Get a current token as described in [Tokens](#tokens), retry once, then ask the user to log in again |
| 403 | Target not allowed; an `Origin` header was sent; later also no access to the service | Show the message |
| 404 | Unknown path | Wrong proxy URL or protocol version |
| 500 | Internal error in the proxy | Retry later, or report |
| 503 | See the reasons below | Depends on the reason |
| 504 | No answer in time from the proxy chain | Retry, or report |

A `503` answered by the tunnel endpoint names its reason in the
`X-DH-Tunnel-Error` response header. The values are stable; the body stays
free text.

| `X-DH-Tunnel-Error` | Meaning | Client action |
|---|---|---|
| `disabled` | Tunnels are not enabled on this deployment | Show the message; don't retry |
| `capacity` | The proxy has no capacity for another tunnel | Retry later |
| `draining` | This proxy instance is shutting down | Retry after a short delay (about a second): another instance accepts the tunnel |
| `target-unreachable` | Connection refused, nothing listening, or connect timeout | Show the message: the service may not be running, or the port is wrong |
| (absent) | The response came from somewhere else on the path (front end, proxy) | Retry later, or report |

The body may come from any component on the path, and not always as plain
text. Before showing it, the client keeps at most 1024 bytes and removes
control and non-printable characters.

## Data

- **Binary messages carry the stream.** The payload of each binary message is appended to the TCP stream, in order. Message boundaries mean nothing: either side splits the stream wherever it likes, and a receiver must not rely on where a message starts or ends.
- **At most 32 KiB per message** (32768 bytes of payload), in both directions. A sender splits its data into messages of at most that size; a larger message closes the session with `1009`. Don't rely on a library's or a copy function's default buffer size to stay under the limit: read into a buffer of at most 32 KiB and send each read as one message.
- **One frame per message.** A sender sends each message as a single frame. A receiver also accepts a message split over several frames (a component on the path may split one); the size limit applies to the whole message.
- **An empty binary message is allowed and ignored.** It adds nothing to the stream.
- **Text messages are not used.** One closes the session with `1003`. They are reserved for control messages in a later version (for example session renewal and half-close).
- **Nothing before the `101`.** The client sends its first byte only after the handshake has completed.

## Limits

| Item | Limit |
|---|---|
| Message payload | 32768 bytes, both directions (`1009` when exceeded) |
| Control frames | As in RFC 6455: ping and pong payloads at most 125 bytes, a close reason at most 123 bytes |
| `target` | One parameter, at most 255 characters after decoding, grammar as above |
| Compression | None |
| Buffering | The tunnel gateway forwards one message at a time per direction and buffers nothing beyond it; the proxy and the front end hold their own bounded connection buffers. A slow reader slows the sender through TCP flow control, for as long as it lasts (see [Keepalive](#keepalive)) |
| Sessions | One TCP connection per tunnel. Each proxy instance has a total limit; over it, a new tunnel gets `503` before the upgrade |

## Keepalive

Both sides send a WebSocket ping every 20 seconds. Any frame received (data,
ping or pong) shows that the other side is there.

- **Lost connection.** A side that is reading the tunnel and receives nothing for 40 seconds treats the connection as lost and closes it.
- **Flow control is not a failure.** While a side is delivering data to its own TCP connection, it is not reading the tunnel, and the 40 seconds don't run. An application that stops reading for a while (a paused pager, a stopped process) slows the session down; it doesn't end it. The 40 seconds start again when reading resumes.
- **Pings are answered as in RFC 6455**, as soon as the side can send. A pong can be late: while outgoing data is waiting on flow control, a ping or a pong waits behind it. Neither side waits for a pong, and a late or missing pong never ends a session.
- **A side blocked sending** relies on TCP (keepalive on its connection) to notice a peer that is gone.

Pings count as traffic for every idle timer on the path (front end, proxy,
NAT), so a session with no application data stays open: an idle SSH shell or
an idle pooled database connection is not cut. Applications need no keepalive
settings of their own.

## End of the session

Either side ends the session with a WebSocket close frame. Before sending
it, a side sends everything it has read from its own TCP connection; the
receiver delivers that data, answers with its own close frame, then closes
its TCP connection. The side that sent the first close frame waits at most 5
seconds for the answer, then closes the connection.

| Code | Sent by | Meaning |
|---|---|---|
| 1000 | either | Normal end: the target (or the local application) closed its connection |
| 1001 | proxy | The proxy instance is restarting or draining. A new tunnel can be opened at once; if it gets `503` with `X-DH-Tunnel-Error: draining`, retry after a short delay |
| 1003 | either | A text message was received |
| 1009 | either | A message exceeded the size limit |
| 1011 | proxy | Internal error in the proxy |
| 4001 | proxy | The token the tunnel was opened with has expired |
| 4002 | proxy | The connection to the target failed mid-session (reset, or lost): the service dropped it or stopped |

A connection that drops without a close frame (code `1006` in most libraries)
is a network failure somewhere on the path.

The client tells the user why the session ended, from the code: for `4001`,
"session ended: token expired"; for `4002`, "the service closed the
connection"; for `1001`, "proxy restarted, reconnect".
Read the code from the receiving side: some libraries report a `1000` or
`1001` close as a plain end of stream, so use an API that exposes the code.

**Proxy upgrades end open sessions.** Every restart of a proxy instance, for
an upgrade or a configuration change, closes its tunnels with `1001` within a
few seconds. Until the instance stops, a new tunnel sent to it gets `503` with
`X-DH-Tunnel-Error: draining`; retried after a short delay, it reaches another
instance.

**Half-close is not supported.** When either TCP side closes, the whole
session ends, and data still travelling in the other direction is discarded.
A client that sends a request, closes its sending side and then waits for the
answer (`echo … | nc`) gets no answer through a tunnel. Protocols that keep
the connection open until both sides are done, such as SSH and the database
protocols, are not affected.

**An open session can't be resumed or renewed.** When it ends, the TCP
connection it carried is gone: an SSH login drops, a database client
reconnects. The next connection opens a new tunnel with a fresh token.

## Tokens

Core refresh tokens are single use: each refresh replaces the stored refresh
token. Refreshes are therefore kept rare, and never run concurrently.

- **Use the stored token.** Before each new tunnel, take the stored token. Refresh it only if it has expired or expires soon (a client setting, 5 minutes by default). Don't refresh to make a session longer.
- **Tell the user when the session ends.** The client reads the expiry from the token and prints it when a tunnel opens ("session ends at 17:42"), with a warning when little time is left.
- **Refresh under a lock.** Several tunnels may open at the same moment, from one client process (a local forward accepting several connections) or from several (SSH starts one `ProxyCommand` per connection). A refresh is done this way:
  1. take the lock;
  2. read the stored token again;
  3. refresh only if it is still the token the process started with; otherwise another process has refreshed it already: use that one;
  4. save the new tokens atomically (write a temporary file, then rename it) before releasing the lock.

  The lock is best effort. A client that can't take it in reasonable time (another holder stuck, a read-only directory) may refresh without it, and one that can't save the new tokens may keep them for its own run. The cost is at most a new login: another process may be left holding a refresh token that was already used.
- **After a `401`**, follow the same steps, then retry once. If the retry fails too, ask the user to log in again.
- **Long-running forwards.** A local forward opens a new tunnel, with the token current at that moment, for each new local connection, so the forward itself outlives any single token. One open session (one SSH login) ends when its token expires.

## Client behaviour (`dhcli`)

TCP forwarding is a mode of `dhcli port-forward`. Without `--tcp`, the command
stays the HTTP forward it is today.

| Command | Behaviour |
|---|---|
| `dhcli port-forward <run> --tcp <port> [--local-port N]` | Listen on `127.0.0.1:N` and `[::1]:N`. For each accepted local connection, open a tunnel to `<port>` of the run's service and copy bytes both ways; when either side closes, close both. An error before the upgrade closes the local connection and prints the proxy's message. |
| `dhcli port-forward <run> --tcp <port> --stdio` | One tunnel connected to stdin/stdout, for SSH's `ProxyCommand`, e.g. `ProxyCommand dhcli port-forward <run> -p <project> --tcp %p --stdio` in a `Host` block of `~/.ssh/config`. Logs go to stderr only. |

Planned, not in the client yet: `dhcli config --ssh`, writing one
`Host *.<environment>` block for the selected environment, so that
`ssh user@<run>.<environment>` reaches the run's port 22 without a block per
run, with `<run>.<environment>` accepted as the run argument.

- **Loopback only by default.** Listening on any other address requires `--allow-remote-bind` and prints a warning: a tunnel listening on a shared interface would let other machines reach the service with the user's identity.
- **Outbound proxies.** Honour `HTTPS_PROXY` / `NO_PROXY`: reach the tunnel host through the outbound proxy with `CONNECT`, then TLS inside it.
- **One connection per tunnel.** Each TCP connection uses its own WebSocket connection. This suits SSH sessions and database pools.
- **No forwarding back to the user's machine.** The client offers no remote or agent forwarding. An SSH `Host` block for tunnels should turn SSH's own off (`ForwardAgent no`, `ClearAllForwardings yes`); the planned `config --ssh` writes them.

## Client sketch (Go)

With `github.com/gorilla/websocket` (v1.5.3). `pump` is the part after the
handshake: the copy in both directions, the keepalive and the end of the
session.

```go
const (
	maxMessage   = 32 * 1024 // protocol limit, both directions
	pingInterval = 20 * time.Second
	lostAfter    = 40 * time.Second
	closeWait    = 5 * time.Second // for the answer to a close frame
)

// liveness records the frames received. The peer is lost when nothing arrives
// for lostAfter while this side is reading the tunnel; the time spent
// delivering to the local connection doesn't count.
type liveness struct {
	last   atomic.Int64 // UnixNano of the last frame received
	paused atomic.Bool  // delivering to the local connection, not reading
}

func (l *liveness) seen()   { l.last.Store(time.Now().UnixNano()) }
func (l *liveness) pause()  { l.paused.Store(true) }
func (l *liveness) resume() { l.seen(); l.paused.Store(false) }
func (l *liveness) lost() bool {
	return !l.paused.Load() && time.Since(time.Unix(0, l.last.Load())) > lostAfter
}

// printable makes a response body safe to show on a terminal, on one line.
func printable(b []byte) string {
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, string(b))
}

// tunnel carries local over one tunnel and returns why the session ended.
// scheme is "wss", or "ws" where the proxy is served over plain HTTP.
func tunnel(ctx context.Context, scheme, proxyEndpoint, target, token string, local net.Conn) error {
	defer local.Close()

	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment, // HTTPS_PROXY / NO_PROXY
		HandshakeTimeout: 30 * time.Second,
		Subprotocols:     []string{"dh-tcp.v1"},
		WriteBufferSize:  maxMessage, // a message of up to maxMessage goes out as one frame
		// EnableCompression stays false: no permessage-deflate.
	}
	u := scheme + "://tunnel." + proxyEndpoint + "/v1/tcp?target=" + url.QueryEscape(target)
	ws, resp, err := dialer.DialContext(ctx, u, http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		if resp != nil { // not a 101: status, reason (503 only) and message
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			return fmt.Errorf("%s %s: %s", resp.Status,
				resp.Header.Get("X-DH-Tunnel-Error"), printable(body)) // act on them as in the tables above
		}
		return err
	}
	defer ws.Close()
	if ws.Subprotocol() != "dh-tcp.v1" {
		return errors.New("not a tunnel endpoint")
	}
	return pump(ctx, ws, local)
}

// pump copies bytes both ways until the session ends, and returns why.
func pump(ctx context.Context, ws *websocket.Conn, local net.Conn) error {
	ctx, cancel := context.WithCancel(ctx) // ends with the session: stops the helpers below
	defer cancel()
	go func() { <-ctx.Done(); ws.Close() }() // unblocks the read loop

	var alive liveness
	var lost atomic.Bool        // nothing received for lostAfter
	var localClosed atomic.Bool // the local application ended the session
	alive.seen()
	ws.SetReadLimit(maxMessage) // a larger message: the library closes with 1009

	// Any frame shows the proxy is there. A ping is answered by the control
	// goroutine below, not here: this handler runs in the read loop and must
	// not wait. Only the latest ping needs an answer.
	pongs := make(chan string, 1)
	ws.SetPingHandler(func(data string) error {
		alive.seen()
		select {
		case <-pongs:
		default:
		}
		pongs <- data
		return nil
	})
	ws.SetPongHandler(func(string) error { alive.seen(); return nil })

	// Control frames: a ping every pingInterval, and the pongs. They are
	// written without a deadline: while outgoing data waits on flow control,
	// a ping or a pong waits behind it and goes out late.
	go func() {
		t := time.NewTicker(pingInterval)
		defer t.Stop()
		for {
			typ, data := websocket.PingMessage, ""
			select {
			case <-ctx.Done():
				return
			case data = <-pongs:
				typ = websocket.PongMessage
			case <-t.C:
			}
			if ws.WriteControl(typ, []byte(data), time.Time{}) != nil {
				cancel()
				return
			}
		}
	}()

	// Lost connection: nothing received for lostAfter while reading.
	go func() {
		t := time.NewTicker(lostAfter / 4)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if alive.lost() {
					lost.Store(true)
					cancel()
					return
				}
			}
		}
	}()

	// Local → tunnel: each read (at most maxMessage bytes) becomes one binary message.
	go func() {
		buf := make([]byte, maxMessage)
		for {
			n, rerr := local.Read(buf)
			if n > 0 {
				if ws.WriteMessage(websocket.BinaryMessage, buf[:n]) != nil {
					cancel()
					return
				}
			}
			if rerr != nil { // the local application closed: normal end
				localClosed.Store(true)
				sendClose(ws, websocket.CloseNormalClosure, "")
				select { // the read loop ends when the proxy answers the close
				case <-ctx.Done():
				case <-time.After(closeWait):
					cancel()
				}
				return
			}
		}
	}()

	// Tunnel → local, with a fixed buffer.
	end := func(err error) error {
		var ce *websocket.CloseError
		switch {
		case localClosed.Load():
			return nil
		case lost.Load():
			return errors.New("connection lost")
		case errors.Is(err, websocket.ErrReadLimit):
			return errors.New("protocol error: message over the size limit")
		case !errors.As(err, &ce): // no close frame: network failure or local cancel
			return err
		}
		switch ce.Code {
		case websocket.CloseNormalClosure:
			return nil
		case websocket.CloseGoingAway:
			return errors.New("proxy restarted, reconnect")
		case 4001:
			return errors.New("session ended: token expired")
		case 4002:
			return errors.New("the service closed the connection")
		default:
			return fmt.Errorf("tunnel closed: %w", err)
		}
	}
	buf := make([]byte, maxMessage)
	for {
		// The library reassembles a message sent in several frames; an empty
		// message yields no bytes.
		typ, r, err := ws.NextReader()
		if err != nil {
			return end(err)
		}
		alive.seen()
		if typ != websocket.BinaryMessage {
			sendClose(ws, websocket.CloseUnsupportedData, "text message")
			return errors.New("protocol error: text message")
		}
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				alive.pause() // a slow local application is not a lost connection
				_, werr := local.Write(buf[:n])
				alive.resume()
				if werr != nil { // the local application is gone
					sendClose(ws, websocket.CloseNormalClosure, "")
					return fmt.Errorf("session ended: %w", werr)
				}
			}
			if rerr == io.EOF {
				break // end of this message
			}
			if rerr != nil {
				return end(rerr)
			}
		}
	}
}

// sendClose sends a close frame, waiting at most closeWait for the data in front of it.
func sendClose(ws *websocket.Conn, code int, reason string) {
	ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(closeWait))
}
```

## Proxy side (summary)

- The request goes through the same filters as HTTP traffic: the token is verified, the target passes the host filter, and credentials are removed. A token whose expiry has passed is always answered `401`.
- The proxy then hands the upgrade to its **tunnel gateway**, a small service running next to it and reachable only from it. The gateway receives the user name and the token's expiry, never the token. It checks the target again, connects to it, and copies bytes between the WebSocket and the TCP connection.
- The target receives only the raw bytes: no HTTP request, no headers, no token.
- The gateway closes a session when the token's expiry is reached (`4001`), and closes its sessions cleanly when the proxy instance stops (`1001`).
- Each tunnel produces one access-log line when it closes: user, target, bytes in each direction, duration and the close code.
- There is no per-user limit on concurrent tunnels; the gateway's overall limit applies, and a tunnel over it is refused before the upgrade (`503`).

## Versioning

`dh-tcp.v1` is the version in `Sec-WebSocket-Protocol` and in the path
(`/v1/tcp`). A compatible extension gets a new subprotocol name on the same
path: a client offers the versions it speaks, and the proxy selects one (a
`dh-tcp.v1` proxy ignores the names it doesn't know and selects `dh-tcp.v1`). An
incompatible change gets a new path, and the proxy keeps serving the previous
version for a transition period.
