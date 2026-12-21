# DigitalHub proxy: documentation

The DigitalHub proxy is the single entry point through which users reach the
services their DigitalHub runs start. It is an Envoy instance with two small
Lua filters. It authenticates every request with the user's DigitalHub core
token, routes it to the right in-cluster service, and makes sure the user's
credentials never reach that service.

| Document | Read it for |
|---|---|
| [design.md](design.md) | What the proxy is for, the use cases, the architecture and the main concepts. Start here. |
| [request-processing.md](request-processing.md) | Exactly what happens to a request: filter chain, routing modes, `/auth`, host filter, header handling, status codes. |
| [implementation.md](implementation.md) | Implementation choices and why: Envoy + Lua, the Helm chart, deployment model, releases, testing. |
| [tunnel-protocol.md](tunnel-protocol.md) | **Draft.** The TCP tunnel protocol (`dh-tcp.v1`, TCP over WebSocket) clients implement: handshake, errors, data and keepalive, close codes, client behaviour. |
| [security.md](security.md) | Security model, guarantees and known limitations. To report a vulnerability, see [SECURITY.md](../SECURITY.md). |

Operators: how to configure, build and deploy an environment is in the
[repository README](../README.md).
