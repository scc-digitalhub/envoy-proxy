# Security

To report a vulnerability, follow [SECURITY.md](../SECURITY.md). Don't open a
public issue.

## Model

| Property | How |
|---|---|
| **Every proxied request is authenticated** | `jwt_authn` requires a valid core token (issuer, audience, signature from core's JWKS). The only exceptions are CORS preflights (answered by the proxy, never forwarded) and `/auth` (answered by the proxy itself). |
| **Only platform services are reachable** | The host filter accepts `s-<name>` services in the platform namespace, and explicit `whitelisted_hosts`. No other namespace, no external host, no malformed host or port. |
| **Credentials never reach workloads** | `dh_post`, the last filter before the upstream, removes `Authorization` and the `auth` cookie pair. |
| **Identity can't be spoofed** | Client copies of `x-dh-*` identity and internal headers are removed at entry. `x-dh-user` is set only from the verified token. |
| **Fail closed** | Any error in the Lua filters answers `500` instead of forwarding the request. |
| **No tunnels** | CONNECT is not proxied, and `X-Proxy-Method` accepts only GET, HEAD, POST, PUT, PATCH and DELETE. |
| **Login only on purpose** | `/auth` accepts only POST. Browser requests must come from an allowed origin. The token is never read from the URL, and is checked before it goes into the cookie. |

## Design limitations

These are properties of the current design. Operators should know them.

- **No per-user authorization.** Any user with a valid core token can reach any DigitalHub service in the namespace, including other users' services. Per-user authorization decided by core is the planned next step.
- **The login cookie holds a full core token.** It is `HttpOnly` and never forwarded to workloads, but it is valid against core's API until it expires. A proxy-only token issued through core's token exchange is the planned direction.
- **CONNECT gets no response.** A CONNECT request is never proxied, but on Envoy 1.40 the client receives no answer instead of `405`. Cosmetic.
- **To confirm on the first deployment:**
  - `x-dh-user` reads the token payload from Envoy's `jwt_authn` metadata. That is unit-tested but not yet confirmed on a live deployment; if the location were wrong, the header would simply be missing.
  - Long-idle WebSockets are subject to Envoy's default stream idle timeout (5 minutes). Applications that ping (JupyterLab, marimo) are unaffected.
- **`Host` header.** The proxy sets both `:authority` and `host` to the upstream. This is by design.
