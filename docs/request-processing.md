# Request processing

This is what the proxy does with a request, step by step. Names in `code` are
the ones used in `chart/files/envoy.yaml.tmpl`, `chart/files/dh_pre.lua` and
`chart/files/dh_post.lua`.

## Listeners and routes

| Listener | Port | Purpose |
|---|---|---|
| `listener_0` | `listenPort` (8080) | All proxy traffic, plain HTTP behind the front end |
| `health` | `health.port` (8081) | Envoy's standard `health_check` filter on `health.path` (`/ready`); other paths 404. Used by the Kubernetes probes. |
| admin | 127.0.0.1:9901 | Envoy admin, reachable only from inside the pod |

Virtual hosts on `listener_0`:

| Virtual host | Domains | Routes |
|---|---|---|
| `tunnel` (only with `tunnel.enabled`) | `tunnel.<proxy host>`, `tunnel.<proxy host>:*` | `path: /v1/tcp` to the tunnel gateway, then a catch-all (see [Tunnel host](#tunnel-host)) |
| `proxy_endpoint` | `<proxy host>`, `<proxy host>:*` | `path: /auth` (exact; the only route with request buffering), then the default route |
| `workloads` | `*` | the default route |

The **default route** goes to `dynamic_forward_proxy_cluster`, has WebSocket
upgrades enabled, buffering disabled, and the CORS policy. There is no CONNECT
route. Its timeouts suit streamed responses and WebSockets:

- `timeout` (`timeouts.request`, default `0s`): total time from the end of the request to the end of the response; `0s` means no limit;
- `idle_timeout` (`timeouts.idle`, default `300s`): a stream with no data in either direction for this long is closed.

The `/auth` route has a fixed 15s timeout; `dh_pre` always answers it itself.

`<proxy host>` is `proxyEndpoint` without its port, if it has one.

### Tunnel host

TCP tunnels ([tunnel-protocol.md](tunnel-protocol.md)) use the host
`tunnel.<proxy host>`. With `tunnel.enabled`, its virtual host has two routes,
both with WebSocket upgrades enabled, buffering disabled and no CORS policy:

- `path: /v1/tcp` → cluster `tunnel_gateway`, the gateway sidecar on `127.0.0.1:<tunnel.port>` (HTTP/1.1). `timeout: 0s`: a session ends at the token's expiry, closed by the gateway. `idle_timeout`: `timeouts.idle`; the gateway's pings (every 20s) keep it from firing.
- any other path: `dh_pre` answers `404` before anything is forwarded. The route still allows upgrades, because Envoy refuses an upgrade on a route without them (an empty `403`) before any filter runs. As a backstop it rewrites the path to `/not-found`, which the gateway answers with `404`: Envoy forwards no other path of the gateway.

Without `tunnel.enabled` there is no such virtual host: the host falls into
`workloads`, and `dh_pre` answers it with `503`.

## Filter chain

```
buffer → dh_pre → cors → jwt_authn → set_filter_state → dynamic_forward_proxy → dh_post → router
```

| Filter | Role |
|---|---|
| `buffer` | Buffers the request body, up to `buffer.maxRequestBytes`, on the `/auth` route only. Disabled everywhere else. |
| `dh_pre` (Lua) | Routing decision, `/auth`, host filter, entry stripping of spoofed headers. Answers directly when it rejects a request. |
| `cors` | Answers **every** CORS preflight itself (`forward_not_matching_preflights: false`). Allow headers are sent only for allowed origins. Adds CORS headers to proxied responses. |
| `jwt_authn` | Validates the core token (provider `dhcore`: issuer, audience, JWKS from core). Stores the payload in dynamic metadata (`jwt_payload`). |
| `set_filter_state` | Copies `x-dh-target`, when `dh_pre` set it, into the filter state `envoy.upstream.dynamic_host` (see [Bare hosts](#bare-hosts)). Nothing otherwise (`skip_if_empty`). |
| `dynamic_forward_proxy` | Resolves the (rewritten) `:authority` through DNS, or the filter state's `host:port` when set (`allow_dynamic_host_from_filter_state`). Does nothing on the tunnel routes (static cluster). |
| `dh_post` (Lua) | Strips credentials and internal headers and sets `x-dh-user` and `x-dh-expires` (see [dh_post](#dh_post)). |
| `router` | Forwards upstream. |

### Token requirement (`jwt_authn` rules)

Evaluated in order:

| Match | Token |
|---|---|
| `OPTIONS` with `Origin` and `Access-Control-Request-Method` (a CORS preflight) | not required. The `cors` filter answers it; it never goes upstream. |
| `path: /auth` on the proxy host (with or without port) | not required. `dh_pre` answers it directly. |
| CONNECT | required (defence in depth: `dh_pre` already answers 405) |
| everything else | required |

The token comes from the `Authorization: Bearer` header, and only from there
(the provider's `from_headers`; no query parameter or other location).
Browsers have only the `auth` cookie, so `dh_pre` copies it into
`Authorization` first, except on the tunnel host, which accepts only the
header. The
`Authorization` header (forwarded or not, see `jwt_authn` `forward: false`)
never reaches the upstream: `dh_post` removes it anyway.

## dh_pre

`dh_pre` is a pure function, `DH.decide(req, cfg)`, wrapped by
`envoy_on_request`.

### Settings (`DH.configure`)

When Envoy loads the filter (once per worker, never per request), `dh_pre`
loads two modules with `require`, found through `LUA_PATH` in the config
directory:

- `dh_config`: the environment's settings, rendered by Helm from the values (data only);
- `dh_headers`: the headers the proxy handles.

`DH.configure` checks them and builds `DH.CFG`. It derives the proxy host from
the endpoint (`proxyEndpoint`). If a value is missing or invalid, it raises an error, and
Envoy refuses to start.

### Wrapper (`envoy_on_request`)

1. Build a plain request table from the headers `decide` may read (`DH.REQUEST_HEADERS`).
2. Remove client-supplied copies of the proxy's internal and identity headers (`strip_on_entry`, from `chart/files/dh_headers.lua`), so a client can never spoof `x-dh-user` and the like.
3. If the request is a form POST to `/auth`, read the body.
4. Run `decide`, and apply its header operations, or send its direct response.

Everything except the two calls that suspend the script (`body()`,
`respond()`) runs under `pcall`. Any error → `500 proxy error`, logged without
headers.

### decide

In order:

1. **Test hook.** Only with `test_hooks = true`, which only the unit tests' config sets (rendered configs never do): `x-dh-test-panic` raises an error.
2. **CONNECT** → `405 CONNECT not supported`.
3. **Tunnel host** (`tunnel.<proxy host>`, any port) → the [tunnel checks](#tunnel-checks), and nothing below. In particular the `auth` cookie is never copied into `Authorization` on this host.
4. **Method override.** `X-Proxy-Method` must be GET, HEAD, POST, PUT, PATCH or DELETE, otherwise `400`. OPTIONS, CONNECT and TRACE can't be smuggled in.
5. **Cookie to header.** Without `Authorization`, the `auth` cookie value (exact name) becomes `Authorization: Bearer <value>`.
6. **CORS preflight** (`OPTIONS` with `Origin` and `Access-Control-Request-Method`) → left to the `cors` filter, which answers it. Any other `OPTIONS` continues like a normal request.
7. **`/auth` on the proxy host** → the [login endpoint](#auth).
8. **Routing**, first match wins:
   - `X-Proxy-URL` (`http://` URLs only): target = URL host, path = URL path.
   - `X-Proxy-Host`: target = header value. `X-Proxy-Port` is appended when the host has no port; it must be a valid port.
   - Subdomain: `Host` = `<label>.<proxy host>`, with a single label. `<label>` is `<svc>` or `<svc>--<port>`.
   - Native: the `Host` itself is the target.

   The target must pass the [host filter](#host-filter), otherwise `403 Forbidden upstream host`. On success, `:authority` and `host` are set to the target and `:scheme` to `http` (and `:path` in URL mode).
9. **Bare host**: with `targetNamespace` set, a target whose host has no `.` gets `x-dh-target` (see [Bare hosts](#bare-hosts)).
10. **Method override** applied (`:method`).
11. **Control headers removed**: `x-proxy-url`, `x-proxy-host`, `x-proxy-port`, `x-proxy-method`, `x-proxy-forwarded-host`.
12. **Forwarded headers**: they describe the public origin of the service, as the client reaches it.
    - Removed: `forwarded`, `x-forwarded-prefix`.
    - Set, replacing any value received, to the first origin that applies:
      1. **Loopback origin** (`X-Proxy-Host` mode only): a local client, such as a CLI port-forward, declares where the user is browsing, in `x-proxy-forwarded-host` and `x-forwarded-host` (same value, `<host>[:<port>]`). `x-proxy-forwarded-host` decides when present: front ends leave it alone, while they may overwrite `x-forwarded-host`. Without it, `x-forwarded-host` is evaluated. Kept only if the host is `localhost`, `127.0.0.1` or `[::1]`, with an optional valid port. The scheme is always `http` (a local forward serves plain http; `x-forwarded-proto` is not read), and the port defaults to 80.
      2. **Service subdomain** (`X-Proxy-Host` and `X-Proxy-URL` modes): `<svc>--<port>.<proxyEndpoint>`, as in the `/auth` redirect (`<svc>` is the target's first DNS label, the port defaults to 80), with `publicScheme` and the endpoint's port.
      3. **Received host** (subdomain and native modes): the host part of `:authority`. On the proxy host and its subdomains, the port is the one in `proxyEndpoint`, if it has one (none otherwise), whatever port the request carried. On any other host (native mode), the port is kept if it is a valid port. The scheme is `publicScheme`.

      `x-forwarded-host` is the origin's host (with its port, when explicit), `x-forwarded-proto` its scheme, and `x-forwarded-port` its port (the default port of the scheme when none is explicit: 443 or 80).

    The values workloads receive always come from `dh_pre`. Envoy sets `x-forwarded-proto` on arrival when it is missing, and `dh_pre` replaces it; it adds no `x-forwarded-host` (the host rewrite happens in Lua, not in a route's `host_rewrite`). The lists are in `chart/files/dh_headers.lua` (`forwarded`, `forwarded_strip`).

### Tunnel checks

On the tunnel host, `dh_pre` checks, in order:

1. `tunnel.enabled` → otherwise `503 tunnels disabled`, with `x-dh-tunnel-error: disabled`. Nothing else is checked.
2. An `Authorization` header, as received → otherwise `401 bearer token required`, with or without the `auth` cookie. Whether the token is valid is `jwt_authn`'s check, after `dh_pre`.
3. No `Origin` header → otherwise `403 Origin not allowed`: tunnel clients are not browsers.
4. Path `/v1/tcp` → otherwise `404 not found`.
5. `GET` with `Upgrade: websocket` (case-insensitive) → otherwise `400 not a WebSocket upgrade`.
6. `Sec-WebSocket-Protocol` lists `dh-tcp.v1` (other names are ignored) → otherwise `400 dh-tcp.v1 not offered`.
7. The query is a valid [tunnel target](#tunnel-target) → otherwise `400 malformed target` or `403 target not allowed`.

A request that passes goes on unchanged: no header is added, removed or
rewritten. `jwt_authn` then requires a valid token, `dh_post` sets the identity
headers, and the gateway reads the target from the URL and connects to it.
The gateway trusts the proxy's decision on which hosts may be reached: it
checks only the target's syntax (`400 malformed target`).

### Tunnel target

`DH.parse_tunnel_query` parses the raw query string by hand. The gateway
(`internal/hostpolicy`) parses it with the same steps 1–3, so it dials exactly
the target `dh_pre` checked; both run `test/vectors/targets.json`. Step 4 is
`dh_pre`'s only:

1. The query is exactly `target=<value>`: one parameter, appearing once, with nothing else.
2. `<value>` is percent-decoded once: `%XX` with two hex digits, `+` stays `+`; any other `%` is refused. At most 255 characters after decoding.
3. It must be `<host>:<port>`, with nothing normalised: `host` is labels of ASCII letters, digits and `-` (1–63 each) separated by single dots; `port` is 1–5 digits with no leading zero, 1–65535. Otherwise `400`.
4. `host` must be a service name, `s-<name>` (as in the host filter), optionally followed by `.<localDomain>`. `whitelistedHosts` don't apply to tunnels. Otherwise `403`.

`DH.urldecode`, used for `/auth` forms, is not used here: it turns `+` into a
space and leaves a malformed escape as it is.

### Bare hosts

The proxy runs in the namespace of the workloads, so a bare host (`s-<name>`,
no `.`) is normally resolved there by the pod's DNS. With `targetNamespace`
set, bare hosts are resolved in that namespace instead, for HTTP and tunnels:

- HTTP: `dh_pre` sets `x-dh-target: <host>.<targetNamespace>:<port>` (the port always explicit, 80 by default). The `set_filter_state` filter copies it into `envoy.upstream.dynamic_host`, and the dynamic forward proxy resolves and connects to that address. `:authority` and `host` keep the bare name, so the workload sees the same `Host` as before. `x-dh-target` is an internal header: client copies are stripped at entry, and `dh_post` removes it before upstream.
- Tunnels: the gateway (`TARGET_NAMESPACE`) qualifies a bare target the same way before it connects.

Qualified hosts (`s-<name>.<localDomain>`) are left as they are.

### Host filter

`DH.is_allowed_host(host, cfg)` accepts `<base>[.<localDomain>][:<port>]`:

- **port**, if present: digits, 1–65535;
- **suffix**, if present: exactly `localDomain`, so no other namespace and no external host;
- **base**: an exact `whitelistedHosts` entry, or a DigitalHub service name: `s-` followed by lowercase letters, digits and `-`, at most 63 characters, not ending in `-`.

It is purely syntactic: it says "this looks like a platform service", not
"this user may use it".

### /auth

Reached with any path `/auth` (query string allowed) on the proxy host:

1. **POST only**, otherwise `405` with `Allow: POST`.
2. **Origin**: if `Origin` is present, it must be an allowed CORS origin, otherwise `403 Origin not allowed`. Requests without `Origin` (CLI tools) pass.
3. **Target**, with precedence headers > query string > form body:
   - `x-proxy-url` (`http://` added if missing), or
   - `x-proxy-host` (+ `x-proxy-port`).

   None → `400 Missing x-proxy-host or x-proxy-url`. An empty URL host → `400 Invalid x-proxy-url`.
4. **Token**: from the form field `authorization`, otherwise from `Authorization` (which may come from an existing cookie). **Never from the query string**. Only token characters (`A–Z a–z 0–9 - . _ ~ + / =`), otherwise `400 Invalid token`. A `Bearer ` prefix is optional.
5. **Port**: from the target, then `x-proxy-port`, then 80. Must be 1–65535, otherwise `400 Invalid x-proxy-port` (it ends up in the redirect host).
6. **Host filter** on the target → `403`.
7. **Response** `303 See Other`:
   - `Location: <publicScheme>://<svc>--<port>.<proxyEndpoint><path>`. `<svc>` is the first DNS label of the target; `proxyEndpoint` keeps its port, if any.
   - With a token: `Set-Cookie: auth=<token>; Domain=.<proxy host>; Path=/; HttpOnly` plus `Secure; SameSite=None` (https) or `SameSite=Lax` (http).
   - For an allowed `Origin`: `Access-Control-Allow-Origin`, `-Allow-Credentials: true`, `Vary: Origin`. A direct Lua response doesn't pass through the `cors` filter, so `dh_pre` adds these itself, from the same origin lists.

### Response filter

`envoy_on_response` adds `x-served-by: envoy-proxy` to every response. On a
503 it adds `x-503-origin`: `upstream` if the upstream answered, otherwise
`envoy-or-gateway`. It changes nothing else: `x-dh-tunnel-error` and the
body pass through. On the tunnel host the gateway's 503s are marked
`envoy-or-gateway` too, because Envoy doesn't add
`x-envoy-upstream-service-time` to an upgrade request's response:
`x-dh-tunnel-error` is the signal there.

## dh_post

Last filter before the router, after `jwt_authn`:

1. Remove the credential, proxy-control and internal headers (`chart/files/dh_headers.lua`).
2. In `cookie`, remove only the `auth=…` pair. If there is no such pair, the header is left byte-for-byte untouched. If nothing else is left, the header is removed.
3. Set `x-dh-user` from the verified JWT payload: `preferred_username`, else `sub`; strings only.
4. Set `x-dh-expires` from the payload's `exp`: Unix seconds as a decimal integer, only for a whole number between 0 and 2^53 (`jwt_authn` stores numbers as floating point).

Each identity header is removed when the payload doesn't provide it, or when
there is no verified payload. The tunnel gateway requires both.

Any error → `500 proxy error`.

## Status codes produced by the proxy

| Status | When |
|---|---|
| 200 | CORS preflight (answered by the `cors` filter); `/ready` on the health port |
| 303 | `/auth` success |
| 400 | Invalid `X-Proxy-Method`; `/auth` without a target, with an empty URL host, an invalid token or port; invalid `X-Proxy-Port`; tunnel host: not a WebSocket upgrade, `dh-tcp.v1` not offered, malformed target |
| 401 | Missing or invalid core token (`jwt_authn`); tunnel host: no `Authorization` header (`dh_pre`) |
| 403 | Target rejected by the host filter; `/auth` from a disallowed `Origin`; tunnel host: `Origin` present, target not allowed |
| 404 | Tunnel host: a path other than `/v1/tcp` |
| 405 | CONNECT; `/auth` with a method other than POST |
| 500 | Internal error in `dh_pre` or `dh_post` (fail closed): body `proxy error` |
| 503 / 504 | Upstream unreachable / no complete response within `timeouts.request` (when set); see `x-503-origin` |
| 503 with `x-dh-tunnel-error` | Tunnel host: `disabled` (`dh_pre`); `capacity`, `draining`, `target-unreachable` (the gateway) |
| 408 | No data for `timeouts.idle` before the upstream answered. After it answered, an idle stream or WebSocket is closed instead. |

## Access log

One entry per request on stdout: method, path, final `:authority` (the
upstream), `user` (`x-dh-user`), upstream cluster and host, response code,
Envoy response flags and the upstream failure reason. Tokens and cookies are
never logged.
