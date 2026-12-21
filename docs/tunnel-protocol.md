# TCP tunnel protocol (`dh-tcp.v1`)

> **Status: draft.** The proxy side is not implemented yet. This document
> specifies the protocol clients (`dhcli`) implement, so it can be reviewed
> before work starts.

A TCP tunnel carries one TCP connection between a user's machine and a
DigitalHub service (SSH, databases, any TCP port) through the proxy's public
HTTPS endpoint.

A tunnel is a standard WebSocket connection (RFC 6455). The TCP byte stream
travels in binary frames, in both directions. Because it is plain WebSocket:

- it passes every front end that passes WebSockets (Gateway API, Ingress controllers), and outbound proxies that inspect WebSocket traffic;
- any WebSocket library implements it, on both sides;
- pings keep an idle session open, and a close code tells the client why a session ended.

## Access policy

- **Bearer token only.** The request must carry a valid DigitalHub core token in the `Authorization` header. The `auth` login cookie is not accepted for tunnels.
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
| `target` | `<host>:<port>`, URL-encoded by the client. After decoding it must match exactly, with nothing before, after or in between: `host` is `s-` followed by lowercase letters, digits and `-`, at most 63 characters, not ending in `-`, optionally followed by `.<namespace>` (the platform's namespace); `port` is decimal, 1–65535. At most 255 characters in total. A client usually takes the host from the run (`status.service.url`) and the port from the user. |
| `Sec-WebSocket-Protocol` | Required: `dh-tcp.v1` names the protocol and version. |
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
| 400 | Missing, repeated or malformed `target`, other query parameters, port outside 1–65535, not a WebSocket upgrade, missing or unknown subprotocol | Show the message |
| 401 | Missing, invalid or expired token | Refresh the token, retry once, then ask the user to log in again |
| 403 | Target not allowed; no `Authorization` header (cookie only); an `Origin` header was sent; later also no access to the service | Show the message |
| 404 | Unknown path | Wrong proxy URL or protocol version |
| 503 | Tunnels disabled, the proxy has no capacity for another tunnel, or the target is unreachable (connection refused, nothing listening, connect timeout) | Show the message |
| 504 | No answer in time from the proxy chain | Retry, or report |

## Data

- **Binary messages carry the stream.** The payload of each binary message is appended to the TCP stream, in order. Message boundaries mean nothing: either side splits the stream wherever it likes, and a receiver must not rely on where a message starts or ends.
- **At most 32 KiB per message** (32768 bytes of payload), in both directions. A sender splits its data into messages of at most that size; a larger message closes the session with `1009`. Don't rely on a library's or a copy function's default buffer size to stay under the limit: read into a buffer of at most 32 KiB and send each read as one message.
- **Text messages are not used.** One closes the session with `1003`. They are reserved for control messages in a later version.
- **Nothing before the `101`.** The client sends its first byte only after the handshake has completed.

## Limits

| Item | Limit |
|---|---|
| Message payload | 32768 bytes, both directions (`1009` when exceeded) |
| Control frames | As in RFC 6455: ping and pong payloads at most 125 bytes, a close reason at most 123 bytes |
| `target` | One parameter, at most 255 characters after decoding, grammar as above |
| Compression | None |
| Buffering | The proxy forwards one message at a time per direction and buffers nothing beyond it: a slow reader slows the sender through TCP flow control, nothing queues up |
| Sessions | One TCP connection per tunnel. Each proxy instance has a total limit; over it, a new tunnel gets `503` before the upgrade |

## Keepalive

Both sides send a WebSocket ping every 20 seconds and answer the other side's
pings (libraries answer on their own). A side that gets no pong within 40
seconds treats the connection as lost and closes it.

Pings count as traffic for every idle timer on the path (front end, proxy,
NAT), so a session with no application data stays open: an idle SSH shell or
an idle pooled database connection is not cut. Applications need no keepalive
settings of their own.

## End of the session

Either side ends the session with a WebSocket close frame. Data received
before the close is delivered first.

| Code | Sent by | Meaning |
|---|---|---|
| 1000 | either | Normal end: the target (or the local application) closed its connection |
| 1001 | proxy | The proxy instance is restarting or draining. A new tunnel can be opened at once |
| 1003 | either | A text message was received |
| 1009 | either | A message exceeded the size limit |
| 1011 | proxy | Internal error, or the connection to the target failed mid-session |
| 4001 | proxy | The token the tunnel was opened with has expired |

A connection that drops without a close frame (code `1006` in most libraries)
is a network failure somewhere on the path.

The client tells the user why the session ended, from the code: for `4001`,
"session ended: token expired"; for `1001`, "proxy restarted, reconnect".
Read the code from the receiving side: some libraries report a `1000` or
`1001` close as a plain end of stream, so use an API that exposes the code.

**Half-close is not supported.** When either TCP side closes, the whole
session ends. SSH and database clients don't rely on half-close.

**An open session can't be resumed or renewed.** When it ends, the TCP
connection it carried is gone: an SSH login drops, a database client
reconnects. The next connection opens a new tunnel with a fresh token.

## Tokens

- Get a valid token before each new tunnel (refreshing it if needed).
- If the token expires soon (for example within 5 minutes), refresh it first, so a new session isn't cut short.
- A long-running local forward opens a new tunnel, with a fresh token, for each new local connection, so the forward itself outlives any single token. One open session (one SSH login) ends when its token expires.
- Several client processes may start at the same moment (SSH opens one `ProxyCommand` per connection). They must not refresh the stored token concurrently: take a lock around refreshing and saving it, and re-read the stored token after taking the lock.

## Client behaviour (`dhcli`)

TCP forwarding is a mode of `dhcli port-forward`. Without `--tcp`, the command
stays the HTTP forward it is today.

| Command | Behaviour |
|---|---|
| `dhcli port-forward <run> --tcp <port> [--local-port N]` | Listen on `127.0.0.1:N` and `[::1]:N`. For each accepted local connection, open a tunnel to `<port>` of the run's service and copy bytes both ways; when either side closes, close both. An error before the upgrade closes the local connection and prints the proxy's message. |
| `dhcli port-forward <run> --tcp <port> --stdio` | One tunnel connected to stdin/stdout, for SSH `ProxyCommand`. Logs go to stderr only. |
| `dhcli ssh-config <run>` | Prints an SSH `Host` block: `ProxyCommand dhcli port-forward <run> --tcp 22 --stdio`, `ForwardAgent no`, `ClearAllForwardings yes`, `ExitOnForwardFailure yes`. |

- **Loopback only by default.** Listening on any other address requires `--allow-remote-bind` and prints a warning: a tunnel listening on a shared interface would let other machines reach the service with the user's identity.
- **Outbound proxies.** Honour `HTTPS_PROXY` / `NO_PROXY`: reach the tunnel host through the outbound proxy with `CONNECT`, then TLS inside it.
- **One connection per tunnel.** Each TCP connection uses its own WebSocket connection. This suits SSH sessions and database pools.

## Client sketch (Go)

With `github.com/coder/websocket`. It uses the message API rather than
`websocket.NetConn`, to see close codes and message types and to control
message sizes.

```go
const maxMessage = 32 * 1024 // protocol limit, both directions

// tunnel carries local over one tunnel and returns why the session ended.
func tunnel(ctx context.Context, proxyEndpoint, target, token string, local net.Conn) error {
	ctx, cancel := context.WithCancel(ctx) // ends with the session: stops the helpers below
	defer cancel()
	defer local.Close()

	u := "wss://tunnel." + proxyEndpoint + "/v1/tcp?target=" + url.QueryEscape(target)
	ws, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		Subprotocols:    []string{"dh-tcp.v1"},
		HTTPHeader:      http.Header{"Authorization": {"Bearer " + token}},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if resp != nil && resp.Body != nil { // not a 101: the body is the proxy's message
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			return fmt.Errorf("%s: %s", resp.Status, msg) // map 401/403/503 as in the table above
		}
		return err
	}
	defer ws.CloseNow()
	if ws.Subprotocol() != "dh-tcp.v1" {
		ws.Close(websocket.StatusPolicyViolation, "unexpected subprotocol")
		return errors.New("not a tunnel endpoint")
	}
	ws.SetReadLimit(maxMessage)

	// Keepalive: a ping every 20s, 40s for the pong; stops when the session ends.
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, 40*time.Second)
				err := ws.Ping(pctx)
				pcancel()
				if err != nil {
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
				if werr := ws.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
					cancel()
					return
				}
			}
			if rerr != nil { // the local application closed: normal end
				ws.Close(websocket.StatusNormalClosure, "")
				return
			}
		}
	}()

	// Tunnel → local. This loop also keeps a read in progress, which pings need.
	for {
		typ, r, err := ws.Reader(ctx)
		if err != nil {
			switch websocket.CloseStatus(err) {
			case websocket.StatusNormalClosure:
				return nil
			case websocket.StatusGoingAway:
				return errors.New("proxy restarted, reconnect")
			case 4001:
				return errors.New("session ended: token expired")
			case -1: // no close frame: network failure or local cancel
				return err
			default:
				return fmt.Errorf("tunnel closed: %w", err)
			}
		}
		if typ != websocket.MessageBinary {
			ws.Close(websocket.StatusUnsupportedData, "text message")
			return errors.New("protocol error: text message")
		}
		// r yields at most maxMessage bytes: a larger message fails the read,
		// and the library closes the session with 1009.
		if _, err := io.Copy(local, r); err != nil {
			ws.Close(websocket.StatusNormalClosure, "") // no-op if already closed
			return fmt.Errorf("session ended: %w", err) // local application gone, or a message over the limit
		}
	}
}
```

## Proxy side (summary)

- The request goes through the same filters as HTTP traffic: the token is verified, the target passes the host filter, and credentials are removed.
- The proxy then hands the upgrade to its **tunnel gateway**, a small service running next to it and reachable only from it. The gateway receives the user name and the token's expiry, never the token. It checks the target again, connects to it, and copies bytes between the WebSocket and the TCP connection.
- The target receives only the raw bytes: no HTTP request, no headers, no token.
- The gateway closes a session when the token's expiry is reached (`4001`), and closes its sessions cleanly when the proxy instance stops (`1001`).
- Each tunnel produces one access-log line when it closes: user, target, bytes in each direction, duration and the close code.
- There is no per-user limit on concurrent tunnels; the gateway's overall limit applies, and a tunnel over it is refused before the upgrade (`503`).

## Versioning

`dh-tcp.v1` is the version in `Sec-WebSocket-Protocol` and in the path
(`/v1/tcp`). A compatible extension gets a new subprotocol name on the same
path: a client offers the versions it speaks, and the proxy selects one. An
incompatible change gets a new path, and the proxy keeps serving the previous
version for a transition period.
