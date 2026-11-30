# DigitalHub proxy

The Envoy-based proxy that gives DigitalHub users authenticated access to the
services their runs start (Kubernetes Services named `s-<name>`):

- in the browser, as `https://<service>[--<port>].<proxy_endpoint>/`, after a
  login handshake on `https://<proxy_endpoint>/auth` (used by the console and
  `dhcli proxy`);
- through the proxy endpoint itself, with `X-Proxy-Host` / `X-Proxy-URL`
  headers (console HTTP client, `dhcli port-forward`).

Every request needs a valid DigitalHub core token (header, or the `auth`
cookie set by `/auth`). The proxy strips the token and cookie before
forwarding, so workloads never see user credentials; they receive the user
name in `x-dh-user`.

Everything deployed (Envoy config, Lua filters, Kubernetes manifests) is
**rendered from templates** with one values file per environment. You
configure an environment, render it, and apply or ship the output.

## Requirements

### To build

| Tool | Needed for | Required |
|---|---|---|
| `make` | all targets | yes |
| Go 1.26+ | `make render` runs [gomplate](https://docs.gomplate.ca) v4.3.3 with `go run` (pinned, downloaded on first use; needs access to `proxy.golang.org` or your `GOPROXY`); `make check` | yes |
| Docker | `make validate`: runs the pinned Envoy image to validate the rendered config | optional |
| `kubectl` (built-in kustomize) | `make manifests`, and applying | for deploying |

### At runtime

| Dependency | What the proxy expects |
|---|---|
| Kubernetes ≥ 1.30 | The Deployment uses the native `preStop.sleep` action. |
| Namespace `k8s.namespace` | Must exist, and must be the namespace where DigitalHub runs workloads: the proxy resolves services as `s-<name>` and `s-<name>.<local_domain>` through cluster DNS. |
| Exposure (`k8s.expose`) | One of:<ul><li>`ingress`: an Ingress controller with class `k8s.ingress.class_name` (e.g. ingress-nginx);</li><li>`gateway`: an existing Gateway API `Gateway` (`k8s.gateway`; in DigitalHub dev, Envoy Gateway `atlas-gateway`);</li><li>`none`: only the Service is created, and you expose it yourself.</li></ul>Whatever sits in front must terminate TLS for `<proxy_endpoint>` **and** `*.<proxy_endpoint>` (wildcard DNS record and certificate) and pass WebSocket upgrades. The proxy listens on plain HTTP behind it. |
| DigitalHub core | Reachable in-cluster at `core.host:core.port`, serving its JWKS at `jwt.jwks_path`. `jwt.issuer` must equal core's `DH_ENDPOINT`, and `jwt.audience` core's `DH_NAME`. |
| Container image | `envoyproxy/envoy`, pinned by digest in [envoy/IMAGE](envoy/IMAGE) (Docker Hub, or a mirror if you change the file). |
| Clients | Console: `REACT_APP_DHCORE_PROXY=https://<proxy_endpoint>`, and its origin listed in `cors.exact_origins`. Core: `DHCORE_PROXY` set to the same URL (core hands it to `dhcli` as `dhcore_proxy`). |

Cluster resources per replica: see `k8s.resources` (dev: requests 250m CPU /
128Mi, limits 1 CPU / 512Mi).

## Configure an environment

1. Copy the template:

   ```sh
   cp envs/template.yaml envs/<env>.yaml
   ```

2. Personalize `envs/<env>.yaml`:
   - **Replace every `CHANGE_ME`** (the values in the first table below). `make render` refuses a file that still contains one.
   - Review the optional values.
   - Keep every key. Rendering fails on a missing key; some lists may be empty, as noted below.

`envs/` holds only `template.yaml` and `test.yaml` (used by the test suite). Your
environment files are ignored by git: keep them with your deployment config.

### Values

**Set for each environment** (`CHANGE_ME` in the template). The examples are the DigitalHub dev values:

| Key | Meaning | Example |
|---|---|---|
| `proxy_endpoint` | Public host of the proxy, with `:port` if users reach it on a non-default port (e.g. `proxy.localtest.me:8080`). Workloads are served on `*.<host>`. | `proxy.dev.atlas.fbk.eu` |
| `local_domain` | Namespace where workloads run (DNS suffix of `s-<name>.<local_domain>`). | `dev-platform` |
| `cors.exact_origins` | Browser origins allowed to call the proxy with credentials: the **console origin**. `/auth` rejects browser requests from any other origin. | `[https://core.dev.atlas.fbk.eu]` |
| `jwt.issuer` | Core's token issuer (`DH_ENDPOINT`). | `https://core.dev.atlas.fbk.eu` |
| `jwt.audience` | Core's token audience (`DH_NAME`). | `dev-platform` |
| `core.host` | Core's in-cluster Service, used to fetch the JWKS (`core.port` defaults to `8080`). | `dev-platform-core` |
| `k8s.namespace` | Namespace to deploy into (normally the same as `local_domain`). | `dev-platform` |
| `k8s.expose` | How the proxy is exposed: `ingress`, `gateway` or `none`. **Delete the template section you don't use** (`ingress` or `gateway`): its `CHANGE_ME`s would block rendering. | `gateway` |
| `k8s.ingress.class_name` | With `expose: ingress`: the IngressClass. | `nginx` |
| `k8s.gateway.name`, `k8s.gateway.namespace` | With `expose: gateway`: the existing Gateway the HTTPRoute attaches to. | `atlas-gateway`, `envoy-gateway-system` |

**Optional or tunable:**

| Key | Meaning | Default |
|---|---|---|
| `public_scheme` | `https`, or `http` for local setups without TLS. Sets the `/auth` redirect and the cookie attributes: `https` → `Secure; SameSite=None`; `http` → `SameSite=Lax`, so the console and the proxy must then share a site (e.g. `console.localtest.me` and `*.proxy.localtest.me`). | `https` |
| `cors.prefix_origins` | Origin prefixes followed by a port. Keep `"http://localhost:"` if users run `dhcli proxy` (its login page runs on localhost) or a local console. May be `[]`. | `["http://localhost:"]` |
| `whitelisted_hosts` | Extra upstream hosts besides `s-<name>` services: exact names, reachable bare or as `<name>.<local_domain>`. May be `[]`. | `[]` |
| `route_timeout` | Upstream response timeout for proxied requests (`0s` disables). | `15s` |
| `k8s.replicas` | Number of proxy pods (2+ recommended). | `2` |
| `k8s.resources` | CPU/memory requests and limits per pod. | requests 250m / 128Mi, limits 1000m / 512Mi |
| `k8s.ingress.tls_secret` | With `expose: ingress`: Secret with a certificate for `<proxy_endpoint>` and `*.<proxy_endpoint>`; `""` if TLS is terminated in front of the ingress controller. | `""` |
| `k8s.ingress.annotations` | With `expose: ingress`: passed through as-is. For ingress-nginx, raise `nginx.ingress.kubernetes.io/proxy-read-timeout` and `proxy-send-timeout` (default 60s) for long-lived WebSockets. | `{}` |
| `debug` | Per-request debug logs from the Lua filters. | `false` |

**Keep as is** unless you know why:

| Key | Meaning | Value |
|---|---|---|
| `listen_port` | Envoy listener, container and Service port. | `8080` |
| `health.port`, `health.path` | Health endpoint used by the probes (Envoy's standard health check). | `8081`, `/ready` |
| `config_dir` | Where the config is mounted in the container. | `/etc/envoy` |
| `jwt.jwks_path` | Core's JWKS path. | `/auth/jwks` |
| `buffer.max_request_bytes` | Maximum body size of a `/auth` request. | `131072` |
| `k8s.name` | Name of the Deployment, Service, PDB, Ingress/HTTPRoute, and prefix of the ConfigMap. | `platform-proxy` |
| `k8s.max_unavailable` | PodDisruptionBudget. | `1` |
| `k8s.drain_seconds`, `k8s.termination_grace_seconds` | Shutdown: keep serving while the pod leaves the load balancers; grace must be greater than drain. | `30`, `45` |
| `test_hooks` | Test-only behaviour. **Must be `false`** outside `envs/test.yaml` (a test enforces it). | `false` |

The Envoy image is shared by all environments: [envoy/IMAGE](envoy/IMAGE)
(`tag@sha256:digest`; the tests reject an unpinned image).

## Build

```sh
make render ENVS=<env>   # render one environment into build/<env>/
make render              # render every environment in envs/ (except the template)
make check               # render every env + Go vet + tests (no Docker or kubectl)
make validate            # optional: validate the Envoy config with the pinned Envoy image (Docker)
make manifests           # optional: kustomize build into build/<env>/manifests.yaml (kubectl)
```

Run `make check` before shipping: it renders your environment together with
`envs/test.yaml`, which the tests use.

`build/<env>/` contains:

| File | What it is |
|---|---|
| `envoy.yaml`, `dh_pre.lua`, `dh_post.lua` | Envoy config and Lua filters (go into the ConfigMap) |
| `deploy.yaml`, `service.yaml`, `pdb.yaml` | Kubernetes manifests |
| `ingress.yaml` or `httproute.yaml` | With `expose: ingress` or `gateway` |
| `kustomization.yaml` | Sets the namespace and generates the ConfigMap `<k8s.name>-config` from the three config files |
| `manifests.yaml` | After `make manifests`: everything above as one file |

`build/` is not committed: it is always regenerated from the templates and values.

## Deploy

Either apply the kustomization directly:

```sh
kubectl apply -k build/<env>
```

or ship `build/<env>/` (or `build/<env>/manifests.yaml`) to your CD.

- **Config changes roll the pods by themselves.** The ConfigMap keeps a fixed name; the Deployment carries a `checksum/config` annotation computed from the rendered config.
- **Probes:** readiness and liveness on `health.port` / `health.path`.
- **Quick check after deploy:**

  ```sh
  curl -si -X POST https://<proxy_endpoint>/auth \
    -H 'Origin: <console origin>' -H 'X-Proxy-Host: s-test-test'
  ```

  It should answer `303` with `location: https://s-test-test--80.<proxy_endpoint>/` and `access-control-allow-origin`.

### Upgrading from the hand-written config

For the first deploy of the rendered config over the old `platform-proxy`:

- **HTTPRoute renamed** (with `expose: gateway`). It is now `<k8s.name>` (`platform-proxy`); delete the old `dev-proxy-httproute` after the rollout. With `expose: ingress`, delete the old HTTPRoute as well.
- **Same ConfigMap name** (`platform-proxy-config`), now with three files. The namespace is now set explicitly.
- **Reachable hosts.** Only `s-<name>` services and `whitelisted_hosts` are reachable. Add any other in-namespace service users need (e.g. `kubeai`, `trino`) to `whitelisted_hosts`.
- **Clients.** The console and `dhcli` need no change. Applications behind the proxy receive the user name in `x-dh-user` and never the user's credentials (see [docs/design.md](docs/design.md#what-workloads-see)).

## Local environment (kind, minikube)

The proxy runs the same way on a local cluster. With `public_scheme: http` and
the port in `proxy_endpoint`, the whole browser flow works over a plain
port-forward: no TLS, no ingress controller.

1. Copy the template to `envs/local.yaml` (`cp envs/template.yaml envs/local.yaml`) and set:

   ```yaml
   proxy_endpoint: proxy.localtest.me:8080   # *.localtest.me resolves to 127.0.0.1
   public_scheme: http
   local_domain: <namespace where core and workloads run>
   cors:
     exact_origins: [<console origin, e.g. http://console.localtest.me:3000>]
     prefix_origins: ["http://localhost:"]
   jwt:
     issuer: <core's DH_ENDPOINT>
     audience: <core's DH_NAME>
     jwks_path: /auth/jwks
   core:
     host: <core's Service name>
     port: <its port>
   k8s:
     namespace: <same as local_domain>
     replicas: 1
     expose: none                            # Service only: reach it with a port-forward
   ```

   Delete the `ingress` and `gateway` sections. With an ingress controller on
   port 80, use `proxy_endpoint: proxy.localtest.me`, `expose: ingress`, and
   keep the `ingress` section instead. On minikube, a host like
   `proxy.<minikube ip>.nip.io` resolves to the cluster.

2. Render, apply, and reach the proxy:

   ```sh
   make render ENVS=local
   kubectl apply -k build/local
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
- **Keep `test_hooks: false`.** `make check` renders every file in `envs/`, including yours, and a test checks it.

## Repository

| Path | Contents |
|---|---|
| `envs/` | `template.yaml` (copy it for a new environment) and `test.yaml` (test suite) |
| `envoy/` | Envoy config and Lua filter templates, `headers.yaml` (headers the proxy strips), `IMAGE` |
| `k8s/proxy/` | Kubernetes manifest templates (proxy only: no gateways or ingress controllers, no cluster infrastructure) |
| `test/` | Lua unit tests (run with gopher-lua) and checks on the rendered output |
| [docs/](docs/README.md) | Design, request processing, implementation choices, security |
| [AGENTS.md](AGENTS.md) | Rules for contributors (and coding agents) |

## Contributing and security

- How to contribute: [CONTRIBUTING.md](CONTRIBUTING.md).
- **To report a vulnerability, don't open an issue.** Follow [SECURITY.md](SECURITY.md).
