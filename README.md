# DigitalHub proxy

The Envoy-based proxy that gives DigitalHub users authenticated access to the
services their runs start (Kubernetes Services named `s-<name>`):

- in the browser, as `https://<service>[--<port>].<proxyEndpoint>/`, after a
  login handshake on `https://<proxyEndpoint>/auth` (used by the console and
  `dhcli proxy`);
- through the proxy endpoint itself, with `X-Proxy-Host` / `X-Proxy-URL`
  headers (console HTTP client, `dhcli port-forward`).

Every request needs a valid DigitalHub core token (header, or the `auth`
cookie set by `/auth`). The proxy strips the token and cookie before
forwarding, so workloads never see user credentials; they receive the user
name in `x-dh-user`.

The proxy ships as a **Helm chart** ([chart/](chart/)). Helm renders the Envoy
config, the Lua filters' settings and the Kubernetes manifests from the
chart's defaults and one values file per environment. The Lua filters
themselves are plain Lua, deployed unchanged. You configure an environment,
then install the chart, or render it and ship the manifests.

## Requirements

### To build

| Tool | Needed for | Required |
|---|---|---|
| Helm ≥ 4.3 | installing, `make render`, `make lint`, `make check` | yes |
| `make`, Go 1.26+ | `make render` (unpacks the rendered config), `make check`; `make test` (the Lua unit tests) needs only Go | for checks |
| Docker | `make validate`: runs the pinned Envoy image to validate the rendered config | optional |
| `kubectl` | applying rendered manifests | for deploying without Helm |

### At runtime

| Dependency | What the proxy expects |
|---|---|
| Kubernetes ≥ 1.30 | The Deployment uses the native `preStop.sleep` action. |
| Namespace | The release namespace (`helm -n`, or `kubectl apply -n`) must exist. It is normally the namespace where DigitalHub runs workloads, `localDomain`: the proxy resolves services as `s-<name>` and `s-<name>.<localDomain>` through cluster DNS. |
| Exposure (`k8s.expose`) | One of:<ul><li>`ingress`: an Ingress controller with class `k8s.ingress.className` (e.g. ingress-nginx);</li><li>`gateway`: an existing Gateway API `Gateway` (`k8s.gateway`; in DigitalHub dev, Envoy Gateway `atlas-gateway`);</li><li>`none`: only the Service is created, and you expose it yourself.</li></ul>Whatever sits in front must terminate TLS for `<proxyEndpoint>` **and** `*.<proxyEndpoint>` (wildcard DNS record and certificate), pass WebSocket upgrades, not buffer responses, and keep its timeouts at least as long as the proxy's (`timeouts`; see [WebSockets and streaming](#websockets-and-streaming)). With `tunnel.enabled`, tunnels use `tunnel.<proxyEndpoint>` (covered by the wildcard) and need idle timeouts longer than 20s, the ping interval. The proxy listens on plain HTTP behind it. |
| DigitalHub core | Reachable in-cluster at `core.host:core.port`, serving its JWKS at `jwt.jwksPath`. `jwt.issuer` must equal core's `DH_ENDPOINT`, and `jwt.audience` core's `DH_NAME`. |
| Container image | `envoyproxy/envoy`, pinned by digest in `image` ([chart/values.yaml](chart/values.yaml); Docker Hub, or a mirror if you override it, still pinned by digest). With `tunnel.enabled`, also the tunnel gateway, `ghcr.io/scc-digitalhub/tunnel-gateway` (`tunnel.image`). |
| Clients | Console: `REACT_APP_DHCORE_PROXY=https://<proxyEndpoint>`, and its origin listed in `cors.exactOrigins`. Core: `DHCORE_PROXY` set to the same URL (core hands it to `dhcli` as `dhcore_proxy`). |

Cluster resources per replica: see `k8s.resources` (default: requests 250m CPU /
128Mi, limits 1 CPU / 512Mi).

## Configure an environment

1. Copy the example:

   ```sh
   cp envs/example.yaml envs/<env>.yaml
   ```

2. Personalize `envs/<env>.yaml`:
   - **Replace every `CHANGE_ME`** (the values in the first table below).
   - Keep only the `ingress` or `gateway` section that matches `k8s.expose`.
   - Add any optional value you want to change. Everything else keeps the chart's default ([chart/values.yaml](chart/values.yaml), where every value is documented).

Helm checks the result against the chart's schema
([chart/values.schema.json](chart/values.schema.json)): a missing required
value, an invalid value (host, origin, scheme, port…) or an unknown key (a
typo) stops rendering with a message naming it.

`envs/` holds only `example.yaml` and `test.yaml` (used by the test suite).
Your environment files are ignored by git: keep them with your deployment
config.

### Values

**Set for each environment** (`CHANGE_ME` in the example). The examples are the DigitalHub dev values:

| Key | Meaning | Example |
|---|---|---|
| `proxyEndpoint` | Public host of the proxy, with `:port` if users reach it on a non-default port (e.g. `proxy.localtest.me:8080`). Workloads are served on `*.<host>`. | `proxy.dev.atlas.fbk.eu` |
| `localDomain` | Namespace where workloads run (DNS suffix of `s-<name>.<localDomain>`). | `dev-platform` |
| `cors.exactOrigins` | Browser origins allowed to call the proxy with credentials: the **console origin**. `/auth` rejects browser requests from any other origin. | `[https://core.dev.atlas.fbk.eu]` |
| `jwt.issuer` | Core's token issuer (`DH_ENDPOINT`). | `https://core.dev.atlas.fbk.eu` |
| `jwt.audience` | Core's token audience (`DH_NAME`). | `dev-platform` |
| `core.host` | Core's in-cluster Service, used to fetch the JWKS (`core.port` defaults to `8080`). | `dev-platform-core` |
| `k8s.expose` | How the proxy is exposed: `ingress`, `gateway` or `none`. | `gateway` |
| `k8s.ingress.className` | With `expose: ingress`: the IngressClass. | `nginx` |
| `k8s.gateway.name`, `k8s.gateway.namespace` | With `expose: gateway`: the existing Gateway the HTTPRoute attaches to. | `atlas-gateway`, `envoy-gateway-system` |

**Optional or tunable:**

| Key | Meaning | Default |
|---|---|---|
| `publicScheme` | `https`, or `http` for local setups without TLS. Sets the `/auth` redirect and the cookie attributes: `https` → `Secure; SameSite=None`; `http` → `SameSite=Lax`, so the console and the proxy must then share a site (e.g. `console.localtest.me` and `*.proxy.localtest.me`). | `https` |
| `cors.prefixOrigins` | Origin prefixes followed by a port. Keep `"http://localhost:"` if users run `dhcli proxy` (its login page runs on localhost) or a local console. May be `[]`. | `["http://localhost:"]` |
| `whitelistedHosts` | Extra upstream hosts besides `s-<name>` services: exact names, reachable bare or as `<name>.<localDomain>`. May be `[]`. | `[]` |
| `targetNamespace` | Namespace appended to bare target hosts (no `.`) before they are resolved, for HTTP and tunnels; workloads still receive the bare name in `Host`. Empty: bare hosts are resolved in the proxy's own namespace. Usually equal to `localDomain` when set. | `""` |
| `tunnel.enabled` | TCP tunnels on `tunnel.<proxyEndpoint>` ([docs/tunnel-protocol.md](docs/tunnel-protocol.md)), served by the tunnel gateway sidecar: any user with a valid token reaches any `s-<name>` service on any port ([docs/security.md](docs/security.md)). Off: that host answers `503`, and the pod runs Envoy only. | `false` |
| `tunnel.maxConnections` | Most open tunnels per pod; more are refused with `503` (`capacity`). About 150 KiB each: size `tunnel.resources` with it. | `1000` |
| `tunnel.resources` | CPU/memory of the gateway container. | requests 50m / 64Mi, limits 500m / 256Mi |
| `timeouts.request` | Total time for a response, from the end of the request (`0s`: no limit). Applies to streamed responses too: a non-zero value cuts longer streams. | `0s` |
| `timeouts.idle` | A request, stream or WebSocket with no data in either direction for this long is closed. Raise it for WebSockets that stay quiet without pings. | `300s` |
| `k8s.replicas` | Number of proxy pods (2+ recommended). | `2` |
| `k8s.resources` | CPU/memory requests and limits per pod (a standard `resources` block). | requests 250m / 128Mi, limits 1000m / 512Mi |
| `k8s.ingress.tlsSecret` | With `expose: ingress`: Secret with a certificate for `<proxyEndpoint>` and `*.<proxyEndpoint>`; `""` if TLS is terminated in front of the ingress controller. | `""` |
| `k8s.ingress.annotations` | With `expose: ingress`: passed through as-is. For ingress-nginx, raise `nginx.ingress.kubernetes.io/proxy-read-timeout` and `proxy-send-timeout` (default 60s) to at least `timeouts.idle`, for WebSockets and streams. | `{}` |
| `debug` | Per-request debug logs from the Lua filters. | `false` |

**Keep as is** unless you know why:

| Key | Meaning | Value |
|---|---|---|
| `image` | Envoy image, `tag@sha256:digest` (the schema rejects an unpinned image). | the chart's pinned Envoy |
| `listenPort` | Envoy listener, container and Service port. | `8080` |
| `tunnel.image` | Tunnel gateway image. `:latest` in the repository; a published chart names the image built for its release, pinned by digest. | see [chart/values.yaml](chart/values.yaml) |
| `tunnel.imagePullPolicy` | Empty for Kubernetes' default; `IfNotPresent` for a local image (`make image`, then `kind load`). | `""` |
| `tunnel.port` | Port of the tunnel gateway sidecar, on `127.0.0.1` inside the pod. | `8082` |
| `tunnel.pingInterval`, `tunnel.lostAfter` | Tunnel keepalive: a ping every `pingInterval`; a client silent for `lostAfter` is gone. `lostAfter` must be longer. | `20s`, `40s` |
| `tunnel.dialTimeout` | Time to connect to a target before `503` (`target-unreachable`). | `5s` |
| `tunnel.drainSeconds` | On shutdown, time for open tunnels' close handshakes (close `1001`). Keep it below `k8s.drainSeconds`. | `10` |
| `health.port`, `health.path` | Health endpoint used by the probes (Envoy's standard health check). | `8081`, `/ready` |
| `configDir` | Where the config and Lua filters are mounted in the container. | `/etc/envoy` |
| `jwt.jwksPath` | Core's JWKS path. | `/auth/jwks` |
| `buffer.maxRequestBytes` | Maximum body size of a `/auth` request. | `131072` |
| `k8s.name` | Name of the Deployment, Service, PDB, Ingress/HTTPRoute, and prefix of the ConfigMap. | `platform-proxy` |
| `k8s.maxUnavailable` | PodDisruptionBudget. | `1` |
| `k8s.drainSeconds`, `k8s.terminationGraceSeconds` | Shutdown: keep serving while the pod leaves the load balancers; grace must be greater than drain. | `30`, `45` |

## WebSockets and streaming

Workloads can use WebSockets (notebook kernels, terminals, live apps) and
streamed responses (Server-Sent Events, chunked responses, LLM completion
APIs with `stream: true`) through every routing mode.

- **No buffering.** Responses go to the client as the workload writes them.
- **No total limit by default.** A response or WebSocket lasts as long as data keeps flowing (`timeouts.request: 0s`).
- **Idle limit.** A stream with no data in either direction for `timeouts.idle` (300s) is closed. Applications that ping (JupyterLab, marimo) or stream steadily are unaffected.
- **The front end must not be shorter.**
  - With `expose: gateway`, the HTTPRoute carries `timeouts.request` (Gateway API v1.2 or later). The Gateway's own idle timeouts are part of its configuration, outside this chart.
  - With `expose: ingress`, set the controller's timeouts with `k8s.ingress.annotations` (for ingress-nginx, `proxy-read-timeout` and `proxy-send-timeout`).
- **gRPC** is not supported: it needs HTTP/2 from the front end to the proxy, which is configured outside this chart.

## Deploy

Each release publishes the chart to GitHub Container Registry as an OCI
artifact, `oci://ghcr.io/scc-digitalhub/charts/digitalhub-proxy`
(versions and notes in the repository's
[Releases](https://github.com/scc-digitalhub/envoy-proxy/releases)). Install
it with Helm, directly or from your CD (Argo CD and Flux take the same OCI
chart and a values file):

```sh
helm upgrade --install platform-proxy oci://ghcr.io/scc-digitalhub/charts/digitalhub-proxy \
  --version <version> -n <namespace> -f envs/<env>.yaml
```

- **Pin `--version`.** A published version never changes. Pre-releases (`0.2.0-beta.1`) are installed only when named (or with `--devel`).
- **Values:** `helm show values oci://ghcr.io/scc-digitalhub/charts/digitalhub-proxy --version <version>` prints every value with its default. Each release also carries `example.yaml`, the required values.
- **Upgrading:** read the release notes. A change that needs action from operators (a renamed or removed value) is called out there.

From a checkout of this repository (development, or an unreleased commit),
install the chart directory instead:

```sh
helm upgrade --install platform-proxy chart -n <namespace> -f envs/<env>.yaml
```

Or render plain manifests and apply or ship them:

```sh
make render ENVS=<env>
kubectl apply -n <namespace> -f build/<env>/manifests.yaml
```

- **Resources go to the release namespace.** The manifests set no namespace: it comes from `-n`.
- **Config changes roll the pods by themselves.** The ConfigMap keeps a fixed name; the Deployment carries a `checksum/config` annotation computed from it.
- **Probes:** readiness and liveness on `health.port` / `health.path`. An invalid Lua config stops Envoy at startup, so such a pod never becomes ready.
- **Tunnel logs:** with `tunnel.enabled`, the `tunnel-gateway` container (`kubectl logs <pod> -c tunnel-gateway`) writes JSON lines to stdout:
  - `tunnel closed`, one per tunnel when it ends: `user` (as in `x-dh-user`: the token's `preferred_username`, else `sub`), `target`, `bytes_up` (client to target), `bytes_down`, `duration`, `close_code` and `close_reason` (the codes in [docs/tunnel-protocol.md](docs/tunnel-protocol.md));
  - `tunnel refused` when the target can't be reached: `user`, `target`, `reason` (`not found`, `connection refused`, `timeout`, `unreachable`);
  - start, drain and stop of the gateway.

  Requests refused earlier (`dh_pre`, `jwt_authn`) never reach the gateway. No line carries a token or payload bytes.
- **Quick check after deploy:**

  ```sh
  curl -si -X POST https://<proxyEndpoint>/auth \
    -H 'Origin: <console origin>' -H 'X-Proxy-Host: s-test-test'
  ```

  It should answer `303` with `location: https://s-test-test--80.<proxyEndpoint>/` and `access-control-allow-origin`.

### Upgrading from the hand-written config

For the first deploy of the chart over the old `platform-proxy`:

- **HTTPRoute renamed** (with `expose: gateway`). It is now `<k8s.name>` (`platform-proxy`); delete the old `dev-proxy-httproute` after the rollout. With `expose: ingress`, delete the old HTTPRoute as well.
- **Same ConfigMap name** (`platform-proxy-config`), now with five files.
- **Existing objects.** `helm install` refuses to take over objects it didn't create (the old Deployment, Service and ConfigMap). Delete them first, or apply the rendered manifests with `kubectl apply`.
- **Reachable hosts.** Only `s-<name>` services and `whitelistedHosts` are reachable. Add any other in-namespace service users need (e.g. `kubeai`, `trino`) to `whitelistedHosts`.
- **Clients.** The console and `dhcli` need no change. Applications behind the proxy receive the user name in `x-dh-user` and never the user's credentials (see [docs/design.md](docs/design.md#what-workloads-see)).

## Build and check

```sh
make render ENVS=<env>   # render one environment into build/<env>/
make render              # render every environment in envs/ (except the example)
make lint                # helm lint --strict with every environment's values
make test                # Lua unit tests only (Go only: no Helm, no render)
make check               # lint + render every env + go vet + all tests (no Docker or kubectl)
make validate            # optional: validate the rendered Envoy config with the env's Envoy image (Docker)
make image               # optional: build the tunnel gateway image for the local architecture (Docker)
```

Run `make check` before shipping: it checks your environment together with
`envs/test.yaml`, which the tests use.

`build/<env>/` contains:

| Path | What it is |
|---|---|
| `manifests.yaml` | Everything to apply (`helm template` output): ConfigMap, Deployment, Service, PDB, and the Ingress or HTTPRoute |
| `config/` | The ConfigMap's files as the pod sees them, for review and `make validate`: `envoy.yaml` and `dh_config.lua` (rendered from your values), `dh_pre.lua`, `dh_post.lua`, `dh_headers.lua` (unchanged) |

`build/` is not committed: it is always regenerated from the chart and values.

## Local environment (kind, minikube)

The proxy runs the same way on a local cluster. With `publicScheme: http` and
the port in `proxyEndpoint`, the whole browser flow works over a plain
port-forward: no TLS, no ingress controller.

1. Create `envs/local.yaml`:

   ```yaml
   proxyEndpoint: proxy.localtest.me:8080   # *.localtest.me resolves to 127.0.0.1
   publicScheme: http
   localDomain: <namespace where core and workloads run>
   cors:
     exactOrigins: [<console origin, e.g. http://console.localtest.me:3000>]
   jwt:
     issuer: <core's DH_ENDPOINT>
     audience: <core's DH_NAME>
   core:
     host: <core's Service name>
     port: <its port, if not 8080>
   k8s:
     replicas: 1
     expose: none                           # Service only: reach it with a port-forward
   ```

   With an ingress controller on port 80, use `proxyEndpoint: proxy.localtest.me`,
   `expose: ingress` and `ingress.className`. On minikube, a host like
   `proxy.<minikube ip>.nip.io` resolves to the cluster.

2. Install, and reach the proxy:

   ```sh
   helm upgrade --install platform-proxy chart -n <namespace> -f envs/local.yaml
   kubectl -n <namespace> port-forward deploy/platform-proxy 8080:8080 8081:8081
   ```

3. Try it:

   ```sh
   curl localhost:8081/ready                       # health: 200
   curl -si -X POST localhost:8080/auth \
     -H 'Host: proxy.localtest.me:8080' -H 'X-Proxy-Host: s-x-y'
                                                   # 303 to http://s-x-y--80.proxy.localtest.me:8080/
   curl -si http://s-<service>.proxy.localtest.me:8080/ \
     -H "Authorization: Bearer $TOKEN"             # a running workload
   ```

   `$TOKEN` is a core access token, e.g. `dhcore_access_token` from
   `.dhcore.ini` after `dhcli login` against your local core.

Things to know:

- **DigitalHub core.** Without core running in the cluster, the proxy can't fetch the JWKS, so every request that needs a token gets `401`. `/auth`, CORS preflights, the host filter (`403`) and health still work.
- **Same site in http mode.** The `auth` cookie is `SameSite=Lax`.
  - It works when the console runs on the same site as the proxy (e.g. `console.localtest.me` and `*.proxy.localtest.me`): embedded views, new tabs and `fetch` all carry it.
  - A console on `localhost` is another site. There, new tabs (`openNew`) still work, embedded views don't.
- **Platform wiring is outside this repo.** Core (`DHCORE_PROXY`) and the console (`REACT_APP_DHCORE_PROXY`) must point to the same `http://proxy.localtest.me:8080`.

## Repository

| Path | Contents |
|---|---|
| `chart/` | The Helm chart: `values.yaml` (every value, documented), `values.schema.json`, `templates/` (manifests), `files/` (Envoy config template, the Lua filters as plain Lua, `dh_headers.lua` with the headers the proxy handles, and `dh_config.lua.tmpl`, the template of their settings) |
| `envs/` | `example.yaml` (copy it for a new environment) and `test.yaml` (test suite) |
| `test/` | Lua unit tests (run with gopher-lua) and checks on the rendered output |
| `tools/unpack` | Writes the rendered ConfigMap's files to `build/<env>/config/` (used by `make render`) |
| `internal/hostpolicy` | Host filter and tunnel target parsing in Go (for the tunnel gateway) |
| `internal/tunnel`, `cmd/tunnel-gateway` | The tunnel gateway (a sidecar with `tunnel.enabled`) and its image (`make image`; published by the release) |
| `.github/workflows/` | CI (`make check`, `make validate` on every pull request) and the release, published by a `v<version>` tag |
| [docs/](docs/README.md) | Design, request processing, implementation choices, security |
| [AGENTS.md](AGENTS.md) | Rules for contributors (and coding agents) |

## Contributing and security

- How to contribute: [CONTRIBUTING.md](CONTRIBUTING.md).
- **To report a vulnerability, don't open an issue.** Follow [SECURITY.md](SECURITY.md).
