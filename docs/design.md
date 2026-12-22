# Design

## Purpose

DigitalHub runs user workloads (model servers, notebooks such as JupyterLab or
marimo, apps, databases) as Kubernetes Services in the platform namespace.
Core names them `s-<taskkind>-<runId>` for default services, and
`s-<project>-<function>-<svc>` for named ones. These services are not exposed
individually.

The proxy gives users access to them:

- **through one public endpoint** (`<proxyEndpoint>`, with its wildcard `*.<proxyEndpoint>`);
- **authenticated** with the user's DigitalHub core token;
- **routed** to the right service and port;
- **without leaking credentials**: the token and the login cookie are removed before a request reaches a workload. Workloads receive the user name instead.

The proxy deliberately knows nothing about projects, runs or sharing. It
checks that the caller has a valid core token and that the target looks like a
DigitalHub service. Per-user authorization ("may this user reach this run?")
is not implemented yet (see [Not yet](#not-yet)).

## Use cases

| Use case | Client | How it reaches the proxy |
|---|---|---|
| Open a service in the browser, embedded in the console | Console (`embed`) | The console first calls `POST /auth` (`authorize`), which sets the login cookie. The iframe then loads `https://<svc>--<port>.<proxyEndpoint>/…`, and the cookie authenticates it. |
| Open a service in a new tab | Console (`openNew`), `dhcli proxy` | A form `POST /auth` with the token and the service URL. The proxy sets the cookie and redirects (303) the browser to the service subdomain. |
| Call a service API from the console | Console HTTP client | `fetch` to `<proxyEndpoint>` with `X-Proxy-Host: <svc>:<port>` and `Authorization: Bearer <token>`. |
| Forward a service to the user's machine | `dhcli port-forward` | A local reverse proxy that sends every request to `<proxyEndpoint>` with `X-Proxy-Host` and the bearer token. It may declare its local origin (`X-Proxy-Forwarded-Host` and `X-Forwarded-Host`, both `localhost:<port>`) so the workload builds URLs that work on the user's machine (`http://localhost:<port>`). |
| WebSockets (notebook kernels, terminals, live apps) | Browser, through any of the above | Upgraded on the same routes. Open as long as data flows. |
| Streamed responses (Server-Sent Events, chunked, LLM completion APIs) | Any HTTP client | Passed through unbuffered, with no total time limit by default. |
| TCP to a service (SSH, databases, any port) | `dhcli port-forward --tcp` | A WebSocket tunnel to `tunnel.<proxyEndpoint>` ([tunnel-protocol.md](tunnel-protocol.md)), with the bearer token. Off by default (`tunnel.enabled`). |
| In-cluster style names | Any HTTP client | `Host: <svc>.<localDomain>[:port]` ("native" mode), when the front end routes those hostnames. |
| Local / self-contained platform | Developers on kind or minikube | The same deployment, with `publicScheme: http` and the port in `proxyEndpoint`. Works without TLS or an ingress controller. |

## Architecture

```
 browser / console / dhcli
          │  HTTPS
          ▼
 front end (Ingress controller, Gateway, or your own)   terminates TLS for
          │  HTTP                                        <proxyEndpoint> and *.<proxyEndpoint>
          ▼
 ┌──────────────────────── platform-proxy pod ─────────────────────────────┐
 │ Envoy: buffer → dh_pre (Lua) → cors → jwt_authn → set_filter_state      │
 │        → dynamic_forward_proxy → dh_post (Lua) → router                 │
 │                   │ JWKS                     │ tunnels (127.0.0.1)      │
 │                   │                          ▼                          │
 │                   │                 tunnel gateway (sidecar)            │
 └───────────────────┼──────────────────────────┼──────────────┼───────────┘
                     ▼                          ▼ TCP          ▼ HTTP / WebSocket
              DigitalHub core                s-<name>[.<localDomain>]:<port>
```

- **Envoy**, statically configured, runs in the same namespace as the workloads, so their Service names resolve directly.
- **`dh_pre`** (Lua) decides where a request goes: which routing mode, which target, whether the target is allowed. It also implements the `/auth` login endpoint.
- **`jwt_authn`** (Envoy built-in) validates the core token against core's JWKS.
- **`dynamic_forward_proxy`** (Envoy built-in) resolves the target through cluster DNS and connects to it.
- **`dh_post`** (Lua) removes credentials and internal headers just before the request leaves, and sets `x-dh-user` and `x-dh-expires`.
- **The tunnel gateway** (Go sidecar, with `tunnel.enabled`) carries TCP tunnels: Envoy passes it the authenticated WebSocket, and it connects to the target and copies bytes both ways, until the token expires.
- **`cors`** (Envoy built-in) answers CORS preflights for the console.

The proxy ships as a Helm chart. Helm renders the Envoy config, the Lua
filters' settings and the Kubernetes manifests from the chart's defaults and
one values file per environment. The Lua filters themselves are plain Lua,
deployed unchanged (see [implementation.md](implementation.md)).

## Main concepts

### Routing modes

A request names its target in one of four ways, tried in this order:

| Mode | Request | Upstream |
|---|---|---|
| Full URL | `X-Proxy-URL: http://<svc>[:port]/path` | `<svc>[:port]`, with the path from the URL |
| Explicit host | `X-Proxy-Host: <svc>[:port]` (+ optional `X-Proxy-Port`) | `<svc>[:port]` |
| Subdomain | `Host: <svc>[--<port>].<proxyEndpoint>` | `<svc>[:port]` |
| Native | `Host: <svc>[.<localDomain>][:port]` | as given |

Whatever the mode, the target must pass the **host filter**: a DigitalHub
service name `s-<name>` (optionally `.<localDomain>`), or an entry of the
configurable `whitelistedHosts`. See
[request-processing.md](request-processing.md#host-filter).

### Login: `/auth` and the `auth` cookie

Browsers can't add an `Authorization` header to iframe or page loads. So the
proxy turns the token into a cookie once:

```mermaid
sequenceDiagram
    participant B as Browser (console)
    participant P as Proxy /auth
    participant S as Proxy, service subdomain
    participant W as Workload
    B->>P: POST /auth (token + target), Origin: console
    P-->>B: 303 Location: https://<svc>--<port>.<proxyEndpoint>/<path><br/>Set-Cookie: auth=<token>; Domain=.<proxyEndpoint>
    B->>S: GET https://<svc>--<port>.<proxyEndpoint>/<path> (Cookie: auth=…)
    S->>S: cookie → Authorization, token validated, cookie and token removed
    S->>W: GET /<path> (x-dh-user: <user>)
```

The cookie is scoped to `.<proxyEndpoint>`, so one login covers every service
subdomain. It is `HttpOnly`, and:

- with `publicScheme: https`: `Secure; SameSite=None`, which works for the console on another site;
- with `publicScheme: http` (local setups): `SameSite=Lax`, so the console must be on the same site.

### What workloads see

A request reaching a workload has:

- **removed:** `Authorization`, the `auth` cookie pair (other cookies are untouched), the proxy control headers (`x-proxy-*`) and the proxy's internal headers;
- **added:** `x-dh-user`, the authenticated user name, and `x-dh-expires`, when the user's token expires (Unix seconds);
- **set by the proxy:** `X-Forwarded-Host`, `X-Forwarded-Proto` and `X-Forwarded-Port`, the public origin of the service as the client reaches it: `https://<svc>--<port>.<proxyEndpoint>` for browsers and the console (also when the console calls a service with `X-Proxy-Host`), the host the request was received on in native mode, and `http://localhost:<port>` when a local client such as a CLI port-forward declares that loopback origin. Any other value received is replaced, and `Forwarded` and `X-Forwarded-Prefix` are removed, so workloads build their public URLs from these three only;
- **rewritten:** `Host` / `:authority` set to the upstream (`<svc>[:port]`), and the method if the client asked for an override (`X-Proxy-Method`).

The exact list of headers the proxy handles lives in one file,
`chart/files/dh_headers.lua`. Every other header passes through untouched.

### Fail closed

Any error in the proxy's own logic (a Lua error, a malformed request, a
missing identity field) produces `500 proxy error`, never a request forwarded
without its checks.

## Not yet

The proxy currently authenticates users but does not authorize them per
service: any user with a valid core token can reach any DigitalHub service in
the namespace, and with tunnels enabled any of its TCP ports. The planned
evolution, in order:

1. **Per-user authorization decided by core:** the proxy asks core, with the user's token, whether the user may reach the target, and caches the answer.
2. **Proxy-only tokens:** core exchanges the user's token (RFC 8693) for a short-lived token valid only at the proxy. The login cookie then no longer holds a full core token.

These are design directions, not commitments in this repository.
