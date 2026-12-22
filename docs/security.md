# Security

To report a vulnerability, follow [SECURITY.md](../SECURITY.md). Don't open a
public issue.

## Model

| Property | How |
|---|---|
| **Every proxied request is authenticated** | `jwt_authn` requires a valid core token (issuer, audience, signature from core's JWKS), read from the `Authorization` header only (browsers' `auth` cookie is copied into it by `dh_pre`); never from the URL. The only exceptions are CORS preflights (answered by the proxy, never forwarded) and `/auth` (answered by the proxy itself). |
| **Only platform services are reachable** | The host filter accepts `s-<name>` services in the platform namespace, and explicit `whitelistedHosts`. No other namespace, no external host, no malformed host or port. |
| **Credentials never reach workloads** | `dh_post`, the last filter before the upstream, removes `Authorization` and the `auth` cookie pair. |
| **Identity can't be spoofed** | Client copies of `x-dh-*` identity and internal headers are removed at entry. `x-dh-user` and `x-dh-expires` are set only from the verified token. |
| **Forwarded headers come from the proxy** | `X-Forwarded-Host`, `X-Forwarded-Proto` and `X-Forwarded-Port` are always set by `dh_pre` from the routing target or the request's host, with the public endpoint's scheme and port. The one client value kept is a loopback origin (`http://localhost`, `127.0.0.1` or `[::1]`, any port) declared in `X-Proxy-Host` mode (`X-Proxy-Forwarded-Host`, else `X-Forwarded-Host`), which only points at the client's own machine. `Forwarded` and `X-Forwarded-Prefix` are removed. |
| **Fail closed** | Any error in the Lua filters answers `500` instead of forwarding the request. |
| **Tunnels only as designed** | CONNECT is not proxied, and `X-Proxy-Method` accepts only GET, HEAD, POST, PUT, PATCH and DELETE. TCP tunnels ([tunnel-protocol.md](tunnel-protocol.md)) are off by default (`tunnel.enabled`) and exist only on `tunnel.<proxyEndpoint>`: a token in the `Authorization` header (the login cookie is never accepted there), no `Origin` (no browsers), DigitalHub services only (`s-<name>`; `whitelistedHosts` don't apply). `dh_pre` checks the target; the gateway, reachable only from Envoy, trusts that decision and parses the target with the same grammar before it connects. A session ends when its token expires. The gateway listens on `127.0.0.1` only and only connects to targets: it has no listen, bind or reverse mode. |
| **Login only on purpose** | `/auth` accepts only POST. Browser requests must come from an allowed origin. The token is never read from the URL, and is checked before it goes into the cookie. |

## Design limitations

These are properties of the current design. Operators should know them.

- **No per-user authorization.** Any user with a valid core token can reach any DigitalHub service in the namespace, including other users' services. With tunnels enabled, that covers every TCP port of those services, not only their HTTP ports. Per-user authorization decided by core is the planned next step.
- **The login cookie holds a full core token.** It is `HttpOnly` and never forwarded to workloads, but it is valid against core's API until it expires. A proxy-only token issued through core's token exchange is the planned direction.
- **CONNECT gets no response.** A CONNECT request is never proxied, but on Envoy 1.40 the client receives no answer instead of `405`. Cosmetic.
- **To confirm on the first deployment:**
  - `x-dh-user` reads the token payload from Envoy's `jwt_authn` metadata. That is unit-tested but not yet confirmed on a live deployment; if the location were wrong, the header would simply be missing.
- **`Host` header.** The proxy sets both `:authority` and `host` to the upstream. This is by design. The host the client asked for is in `X-Forwarded-Host`.
