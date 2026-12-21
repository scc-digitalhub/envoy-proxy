-- dh_headers.lua: the headers the proxy handles (docs/request-processing.md).
-- Single list for both Lua filters (dh_pre, dh_post), loaded with require.
-- The proxy strips ONLY these headers (plus the auth cookie pair); everything
-- else, including unknown x-dh-* headers, passes through untouched.

return {
    -- Login credential: used at the edge, stripped before upstream by dh_post.
    credentials = { "authorization" },

    -- Cookie carrying the login token; only this pair is removed from `cookie`.
    auth_cookie = "auth",

    -- Proxy control headers: consumed by dh_pre, stripped before upstream by dh_post.
    -- x-proxy-forwarded-host: the loopback origin a local client declares
    -- (x-proxy-host mode); it takes priority over x-forwarded-host.
    proxy_control = { "x-proxy-url", "x-proxy-host", "x-proxy-port", "x-proxy-method", "x-proxy-forwarded-host" },

    -- Internal headers: reserved for the proxy's own use (only the test hook is
    -- used today). Client copies stripped by dh_pre at entry; stripped before
    -- upstream by dh_post.
    internal = { "x-dh-target", "x-dh-protocol", "x-dh-auth-source", "x-dh-tunnel-target", "x-dh-test-panic" },

    -- Identity headers: client copies stripped by dh_pre at entry; set by the
    -- proxy and forwarded to workloads. x-dh-user is set by dh_post from the
    -- verified JWT; x-dh-project and x-dh-run are reserved for per-user
    -- authorization.
    identity = { "x-dh-user", "x-dh-project", "x-dh-run" },

    -- Forwarded headers: set by dh_pre on every routed request (the public
    -- host, scheme and port the client asked for), replacing any value received.
    forwarded = { "x-forwarded-host", "x-forwarded-proto", "x-forwarded-port" },

    -- Other forwarded headers that describe the public URL: removed by dh_pre
    -- on every routed request, so only the ones above describe it.
    forwarded_strip = { "forwarded", "x-forwarded-prefix" },
}
