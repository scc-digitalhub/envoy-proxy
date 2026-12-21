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

Two virtual hosts on `listener_0`:

| Virtual host | Domains | Routes |
|---|---|---|
| `proxy_endpoint` | `<proxy host>`, `<proxy host>:*` | `path: /auth` (exact; the only route with request buffering), then the default route |
| `workloads` | `*` | the default route |

The **default route** goes to `dynamic_forward_proxy_cluster`, has WebSocket
upgrades enabled, buffering disabled, and the CORS policy. There is no CONNECT
route. Its timeouts suit streamed responses and WebSockets:

- `timeout` (`timeouts.request`, default `0s`): total time from the end of the request to the end of the response; `0s` means no limit;
- `idle_timeout` (`timeouts.idle`, default `300s`): a stream with no data in either direction for this long is closed.

The `/auth` route has a fixed 15s timeout; `dh_pre` always answers it itself.

`<proxy host>` is `proxyEndpoint` without its port, if it has one.

## Filter chain

```
buffer → dh_pre → cors → jwt_authn → dynamic_forward_proxy → dh_post → router
```

| Filter | Role |
|---|---|
| `buffer` | Buffers the request body, up to `buffer.maxRequestBytes`, on the `/auth` route only. Disabled everywhere else. |
| `dh_pre` (Lua) | Routing decision, `/auth`, host filter, entry stripping of spoofed headers. Answers directly when it rejects a request. |
| `cors` | Answers **every** CORS preflight itself (`forward_not_matching_preflights: false`). Allow headers are sent only for allowed origins. Adds CORS headers to proxied responses. |
| `jwt_authn` | Validates the core token (provider `dhcore`: issuer, audience, JWKS from core). Stores the payload in dynamic metadata (`jwt_payload`). |
| `dynamic_forward_proxy` | Resolves the (rewritten) `:authority` through DNS. |
| `dh_post` (Lua) | Strips credentials and internal headers and sets `x-dh-user` (see [dh_post](#dh_post)). |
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
`Authorization` first. The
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
3. **Method override.** `X-Proxy-Method` must be GET, HEAD, POST, PUT, PATCH or DELETE, otherwise `400`. OPTIONS, CONNECT and TRACE can't be smuggled in.
4. **Cookie to header.** Without `Authorization`, the `auth` cookie value (exact name) becomes `Authorization: Bearer <value>`.
5. **CORS preflight** (`OPTIONS` with `Origin` and `Access-Control-Request-Method`) → left to the `cors` filter, which answers it. Any other `OPTIONS` continues like a normal request.
6. **`/auth` on the proxy host** → the [login endpoint](#auth).
7. **Routing**, first match wins:
   - `X-Proxy-URL` (`http://` URLs only): target = URL host, path = URL path.
   - `X-Proxy-Host`: target = header value. `X-Proxy-Port` is appended when the host has no port; it must be a valid port.
   - Subdomain: `Host` = `<label>.<proxy host>`, with a single label. `<label>` is `<svc>` or `<svc>--<port>`.
   - Native: the `Host` itself is the target.

   The target must pass the [host filter](#host-filter), otherwise `403 Forbidden upstream host`. On success, `:authority` and `host` are set to the target and `:scheme` to `http` (and `:path` in URL mode).
8. **Method override** applied (`:method`).
9. **Control headers removed**: `x-proxy-url`, `x-proxy-host`, `x-proxy-port`, `x-proxy-method`, `x-proxy-forwarded-host`.
10. **Forwarded headers**: they describe the public origin of the service, as the client reaches it.
    - Removed: `forwarded`, `x-forwarded-prefix`.
    - Set, replacing any value received, to the first origin that applies:
      1. **Loopback origin** (`X-Proxy-Host` mode only): a local client, such as a CLI port-forward, declares where the user is browsing, in `x-proxy-forwarded-host` and `x-forwarded-host` (same value, `<host>[:<port>]`). `x-proxy-forwarded-host` decides when present: front ends leave it alone, while they may overwrite `x-forwarded-host`. Without it, `x-forwarded-host` is evaluated. Kept only if the host is `localhost`, `127.0.0.1` or `[::1]`, with an optional valid port. The scheme is always `http` (a local forward serves plain http; `x-forwarded-proto` is not read), and the port defaults to 80.
      2. **Service subdomain** (`X-Proxy-Host` and `X-Proxy-URL` modes): `<svc>--<port>.<proxyEndpoint>`, as in the `/auth` redirect (`<svc>` is the target's first DNS label, the port defaults to 80), with `publicScheme` and the endpoint's port.
      3. **Received host** (subdomain and native modes): the host part of `:authority`. On the proxy host and its subdomains, the port is the one in `proxyEndpoint`, if it has one (none otherwise), whatever port the request carried. On any other host (native mode), the port is kept if it is a valid port. The scheme is `publicScheme`.

      `x-forwarded-host` is the origin's host (with its port, when explicit), `x-forwarded-proto` its scheme, and `x-forwarded-port` its port (the default port of the scheme when none is explicit: 443 or 80).

    The values workloads receive always come from `dh_pre`. Envoy sets `x-forwarded-proto` on arrival when it is missing, and `dh_pre` replaces it; it adds no `x-forwarded-host` (the host rewrite happens in Lua, not in a route's `host_rewrite`). The lists are in `chart/files/dh_headers.lua` (`forwarded`, `forwarded_strip`).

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
`envoy-or-gateway`.

## dh_post

Last filter before the router, after `jwt_authn`:

1. Remove the credential, proxy-control and internal headers (`chart/files/dh_headers.lua`).
2. In `cookie`, remove only the `auth=…` pair. If there is no such pair, the header is left byte-for-byte untouched. If nothing else is left, the header is removed.
3. Set `x-dh-user` from the verified JWT payload: `preferred_username`, else `sub`; strings only. Without a verified payload, `x-dh-user` is removed.

Any error → `500 proxy error`.

## Status codes produced by the proxy

| Status | When |
|---|---|
| 200 | CORS preflight (answered by the `cors` filter); `/ready` on the health port |
| 303 | `/auth` success |
| 400 | Invalid `X-Proxy-Method`; `/auth` without a target, with an empty URL host, an invalid token or port; invalid `X-Proxy-Port` |
| 401 | Missing or invalid core token (`jwt_authn`) |
| 403 | Target rejected by the host filter; `/auth` from a disallowed `Origin` |
| 405 | CONNECT; `/auth` with a method other than POST |
| 500 | Internal error in `dh_pre` or `dh_post` (fail closed): body `proxy error` |
| 503 / 504 | Upstream unreachable / no complete response within `timeouts.request` (when set); see `x-503-origin` |
| 408 | No data for `timeouts.idle` before the upstream answered. After it answered, an idle stream or WebSocket is closed instead. |

## Access log

One entry per request on stdout: method, path, final `:authority` (the
upstream), `user` (`x-dh-user`), upstream cluster and host, response code,
Envoy response flags and the upstream failure reason. Tokens and cookies are
never logged.
