# TCP tunnel protocol (`dh-tcp.v1`)

> **Status: draft.** The proxy side is not implemented yet. This document
> specifies the protocol clients (`dhcli`) implement, so it can be reviewed
> before work starts.

A TCP tunnel carries one raw TCP connection between a user's machine and a
DigitalHub service (SSH, databases, any TCP port) through the proxy's public
HTTPS endpoint. The client opens an HTTP/1.1 upgrade request; after the
proxy's `101` response, the connection carries the TCP stream as raw bytes, in
both directions.

The upgrade looks like a WebSocket handshake, so it passes every front end
that passes WebSockets (Gateway API, Ingress controllers). After the `101`,
the bytes are the TCP stream itself, not WebSocket frames.

## Access policy

- **Bearer token only.** The request must carry a valid DigitalHub core token in `Authorization`. The `auth` login cookie alone is not accepted for tunnels.
- **Same targets as HTTP.** Any authenticated user can open a tunnel to any DigitalHub service the host filter accepts (`s-<name>`, optionally `.<namespace>`, or a `whitelistedHosts` entry), on any port. Per-user authorization will apply to tunnels as it will to HTTP.
- **Off by default.** Tunnels are enabled per deployment (`tunnel.enabled`).
- **Session lifetime.** A tunnel ends when the token it was opened with expires. The session length is therefore decided by DigitalHub core, through the token lifetime.

## Opening a tunnel

The client opens one TLS connection to `tunnel.<proxyEndpoint>:443` per TCP
connection. It must negotiate **HTTP/1.1** (ALPN `http/1.1` only): HTTP/2 has
no upgrade mechanism.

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
| `target` | `<host>:<port>`, URL-encoded. `host`: `s-<name>` or `s-<name>.<namespace>` (or a `whitelistedHosts` entry). `port`: 1–65535, required. A client usually takes the host from the run (`status.service.url`) and the port from the user. |
| `Upgrade`, `Connection`, `Sec-WebSocket-*` | Required, so front ends treat the request as a WebSocket upgrade. The key is random; the proxy doesn't check it. `Sec-WebSocket-Protocol: dh-tcp.v1` names the protocol and version. |
| `Authorization` | Required: `Bearer <token>`. |
| Body | None. No `Content-Length`. |

## Success

```http
HTTP/1.1 101 Switching Protocols
Connection: upgrade
Upgrade: websocket
```

- Check the status only. **Don't require or validate `Sec-WebSocket-Accept`**: the proxy may not send it. A standard WebSocket client library therefore doesn't fit; write the request and read the response directly (see the sketch below).
- After the blank line that ends the response headers, the connection is the TCP stream to `<host>:<port>`: bytes the client writes reach the target unchanged, and the target's bytes come back unchanged. No framing, no encoding.
- A `101` means the proxy is already connected to the target. A refused or unreachable target fails before the upgrade, never after it.
- If the client reads the response through a buffered reader, bytes buffered past the response headers belong to the stream: keep reading from that reader.

## Errors before the upgrade

Ordinary HTTP responses, with a short plain-text body meant to be shown to the
user. Any status other than `101` means no tunnel was opened: close the
connection.

| Status | Meaning | Client action |
|---|---|---|
| 400 | Missing or malformed `target`, port outside 1–65535, not a GET upgrade | Show the message |
| 401 | Missing, invalid or expired token | Refresh the token, retry once, then ask the user to log in again |
| 403 | Target not allowed, or no bearer token (cookie only); later also no access to the service | Show the message |
| 404 | Unknown path | Wrong proxy URL or protocol version |
| 503 | Tunnels disabled, or the target is unreachable (connection refused, nothing listening, connect timeout) | Show the message. `x-503-origin` distinguishes the proxy from the target |
| 504 | No answer in time from the proxy chain | Retry, or report |

## During the session

There are no protocol messages after the upgrade: no pings, no close codes.
Either side ends the session by closing its connection.

A tunnel closes when:

1. the target closes its connection;
2. the client closes;
3. no data flows in either direction for the tunnel's idle timeout (default 300s);
4. the token the tunnel was opened with expires;
5. a proxy instance restarts or drains.

The client can't tell these apart on the wire. It can explain the likely
cause itself: if the token's `exp` has passed, report "session ended: token
expired".

**Half-close is not supported.** Treat a close in either direction as the end
of the session. SSH and database clients don't rely on half-close.

**Keepalive is the application's job.** Raw TCP gives the proxy nothing to
ping with, so idle sessions end at the idle timeout:

- SSH: `ServerAliveInterval 20` (set by `dhcli ssh-config`);
- databases: the driver's keepalive or connection-pool settings.

## Tokens

- Get a valid token before each new tunnel (refreshing it if needed).
- If the token expires soon (for example within 5 minutes), refresh it first, so a new session isn't cut short.
- A long-running local forward opens a new tunnel, with a fresh token, for each new local connection, so the forward itself outlives any single token. One open session (one SSH login) ends when its token expires.

## Client behaviour (`dhcli`)

| Command | Behaviour |
|---|---|
| `dhcli tunnel <run> <port> [--local-port N]` | Listen on `127.0.0.1:N` and `[::1]:N`. For each accepted local connection, open a tunnel and copy bytes both ways; when either side closes, close both. An error before the upgrade closes the local connection and prints the proxy's message. |
| `dhcli tunnel --stdio <run> <port>` | One tunnel connected to stdin/stdout, for SSH `ProxyCommand`. Logs go to stderr only. |
| `dhcli ssh-config <run>` | Prints an SSH `Host` block: `ProxyCommand dhcli tunnel --stdio <run> 22`, `ServerAliveInterval 20`, `ForwardAgent no`, `ClearAllForwardings yes`, `ExitOnForwardFailure yes`. |

- **Loopback only by default.** Listening on any other address requires `--allow-remote-bind` and prints a warning: a tunnel listening on a shared interface would let other machines reach the service with the user's identity.
- **Outbound proxies.** Honour `HTTPS_PROXY` / `NO_PROXY`: reach `tunnel.<proxyEndpoint>:443` through the outbound proxy with `CONNECT`, then TLS inside it. Outbound proxies that intercept TLS and inspect WebSocket traffic may close tunnels right after the upgrade; report that case clearly.
- **One connection per tunnel.** Each TCP connection uses its own TLS connection and request. This suits SSH sessions and database pools.

## Client sketch (Go)

```go
conn, err := tls.Dial("tcp", proxyHost+":443", &tls.Config{
	ServerName: proxyHost,
	NextProtos: []string{"http/1.1"},
})
if err != nil {
	return err
}
req, _ := http.NewRequest("GET", "https://"+proxyHost+"/v1/tcp?target="+url.QueryEscape(target), nil)
req.Header.Set("Connection", "Upgrade")
req.Header.Set("Upgrade", "websocket")
req.Header.Set("Sec-WebSocket-Version", "13")
req.Header.Set("Sec-WebSocket-Key", randomKey()) // base64 of 16 random bytes
req.Header.Set("Sec-WebSocket-Protocol", "dh-tcp.v1")
req.Header.Set("Authorization", "Bearer "+token)
if err := req.Write(conn); err != nil {
	return err
}

br := bufio.NewReader(conn)
resp, err := http.ReadResponse(br, req)
if err != nil {
	return err
}
if resp.StatusCode != http.StatusSwitchingProtocols {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("%s: %s", resp.Status, msg) // map 401/403/503 as in the table above
}

// The tunnel is open: br may already hold the first bytes from the target.
go func() { io.Copy(local, br); local.Close() }()
io.Copy(conn, local)
conn.Close()
```

## Proxy side (summary)

- The request goes through the same filters as HTTP traffic: the token is verified, the target passes the host filter, and credentials are removed before anything reaches the target.
- The target receives only the raw bytes: no HTTP request, no headers, no token.
- Each tunnel produces one access-log line when it closes: user, target, bytes in each direction, duration and how it ended.
- There is no per-user limit on concurrent tunnels; the proxy's overall connection limits apply.

## Versioning

`dh-tcp.v1` is the version in `Sec-WebSocket-Protocol` and in the path
(`/v1/tcp`). An incompatible change gets a new version and a new path, and the
proxy keeps serving the previous version for a transition period.
