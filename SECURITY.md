# Security policy

The DigitalHub proxy is deployed in production in front of user workloads.
Please help us keep those deployments safe by reporting vulnerabilities
privately.

## Reporting a vulnerability

**Don't report security issues in public**: no GitHub issues, pull requests,
discussions, chats, mailing lists or social media.

Instead, email the maintainers at **[digitalhub@fbk.eu](mailto:digitalhub@fbk.eu)**
with the subject `[SECURITY] envoy-proxy: <short summary>`.

If you need an encrypted channel, send a first email without technical
details and ask for one.

### What to include

Copy this template into your email and fill in what you can:

```text
Subject: [SECURITY] envoy-proxy: <one-line summary>

Summary
  <what the issue is, in two or three sentences>

Affected component
  <Lua filter dh_pre / dh_post, Envoy config, Helm chart (manifests, values), other>

Affected version
  <commit SHA or date of your checkout; Envoy image (the chart's `image` value)>

Deployment details
  <k8s.expose (ingress / gateway / none), publicScheme, and any non-default
   value in your envs/<env>.yaml that matters; redact real hostnames if you prefer>

Steps to reproduce
  <minimal requests, e.g. curl commands, in order>
  <replace every token, cookie and secret with a placeholder such as <TOKEN>>

Observed behaviour
  <what happens>

Expected behaviour
  <what should happen>

Impact
  <who can exploit it (anonymous user, any authenticated user, a workload, ...)
   and what they gain (reach a service, read credentials, act as another user, ...)>

Suggested fix or mitigation (optional)
  <if you have one>

Disclosure
  <do you plan to publish? any deadline? how would you like to be credited?>

Contact
  <how we can reach you>
```

**Never send real credentials**: no tokens, cookies or secrets from any
deployment. Placeholders are enough.

## What happens next

1. We acknowledge your report and may ask follow-up questions.
2. We confirm the issue and assess its impact on existing deployments.
3. We develop and release a fix privately, and tell operators how to upgrade.
4. We agree with you on when and how the issue is disclosed, and credit you if you wish.

Please keep the issue confidential until the fix is released and disclosure is agreed.

## Scope

**In scope:** this repository: the Envoy configuration templates, the Lua
filters, the Kubernetes manifest templates and the rendering.

**Report elsewhere:**
- **DigitalHub core, console or CLI:** same address, naming the component.
- **Envoy itself:** to the Envoy project, following its security policy.
- **Your own infrastructure** (gateways, ingress controllers, cluster configuration): to whoever operates it.

## Guidelines for testing

- Test only against deployments you own, or that you are explicitly authorized to test.
- Don't access, modify or delete other people's data. If you reach any, stop and include that in your report.
- Don't run denial-of-service tests, and don't degrade a shared deployment.
