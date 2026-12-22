-- dh_pre.lua: request routing and host filter (first Lua filter in the chain).
--
-- Plain Lua, loaded by Envoy as is. Environment settings come from the
-- dh_config module (rendered per environment by the Helm chart) and the
-- handled-headers list from dh_headers; both are found through LUA_PATH, set
-- in the Deployment. They are read once per Envoy worker when the filter
-- loads, never per request. An invalid config raises, and Envoy refuses to
-- start.
--
-- Structure:
--   DH.configure(config, headers)
--                         builds DH.CFG from those two modules and checks it.
--   DH.decide(req, cfg)   pure routing logic over a plain request table; returns
--                         an action (ordered header ops and/or a direct response).
--                         No Envoy calls: unit-tested outside Envoy (test/lua).
--   envoy_on_request      thin Envoy wrapper. FAILS CLOSED: any error answers
--                         500 "proxy error" and the request never goes upstream.

DH = {}

local function config_error(key, what)
    error("dh_config: " .. key .. " must be " .. what, 0)
end

-- Builds the filter settings from the environment config (dh_config) and the
-- handled-headers list (dh_headers). Raises on any invalid value.
function DH.configure(config, headers)
    local function str(key)
        local v = config[key]
        if type(v) ~= "string" or v == "" then
            config_error(key, "a non-empty string")
        end
        return v
    end
    local function list(key)
        local v = config[key]
        if type(v) ~= "table" then
            config_error(key, "a list of strings")
        end
        for _, e in ipairs(v) do
            if type(e) ~= "string" or e == "" then
                config_error(key, "a list of non-empty strings")
            end
        end
        return v
    end
    local function concat(...)
        local out = {}
        for _, l in ipairs({ ... }) do
            for _, e in ipairs(l) do
                table.insert(out, e)
            end
        end
        return out
    end

    local scheme = str("public_scheme")
    if scheme ~= "http" and scheme ~= "https" then
        config_error("public_scheme", "http or https")
    end
    if type(config.debug) ~= "boolean" then
        config_error("debug", "true or false")
    end
    if type(config.tunnel_enabled) ~= "boolean" then
        config_error("tunnel_enabled", "true or false")
    end
    if type(config.target_namespace) ~= "string" then
        config_error("target_namespace", "a string (empty: bare hosts are left to the pod's DNS)")
    end
    local endpoint = str("proxy_endpoint")

    return {
        local_domain = str("local_domain"),
        -- Public endpoint as given (may include :port; used in redirects) and its host part
        -- (used to match requests and as the cookie Domain).
        proxy_endpoint = endpoint,
        proxy_host = (string.gsub(endpoint, ":%d+$", "")),
        -- Public port: the endpoint's explicit port (nil if none), and the
        -- scheme's default port (used when there is no explicit one).
        endpoint_port = string.match(endpoint, ":(%d+)$"),
        scheme_port = scheme == "https" and "443" or "80",
        -- Forwarded headers removed before upstream (dh_pre sets the others).
        forwarded_strip = headers.forwarded_strip,
        -- CORS origins allowed on the /auth direct response (same lists as the cors filter).
        cors_exact_origins = list("cors_exact_origins"),
        cors_origin_prefixes = list("cors_origin_prefixes"),
        -- Client copies of internal and identity headers, stripped at entry.
        strip_on_entry = concat(headers.identity, headers.internal),
        auth_cookie = headers.auth_cookie,
        -- Extra allowed upstream hosts (exact name, optionally .<local_domain>).
        whitelisted_hosts = list("whitelisted_hosts"),
        -- Namespace appended to bare target hosts before resolution ("": none).
        target_namespace = config.target_namespace,
        -- TCP tunnels: the tunnel host (tunnel.<proxy host>), answered by the
        -- tunnel branch whether tunnels are enabled or not.
        tunnel_enabled = config.tunnel_enabled,
        tunnel_host = str("tunnel_host"),
        -- Scheme of the public URL: the /auth redirect, and the auth cookie
        -- attributes (https: Secure; SameSite=None, http: SameSite=Lax).
        public_scheme = scheme,
        debug = config.debug,
        -- Test-only behaviour (x-dh-test-panic). Rendered configs never set it;
        -- only the unit tests' config does.
        test_hooks = config.test_hooks == true,
    }
end

DH.CFG = DH.configure(require("dh_config"), require("dh_headers"))

-- Request headers decide() may read. build_request extracts exactly these;
-- reading any other header from decide() is an error (caught by the tests).
DH.REQUEST_HEADERS = {
    ":method", ":path", ":authority",
    "authorization", "cookie", "origin", "content-type", "content-length",
    "access-control-request-method", "upgrade", "sec-websocket-protocol",
    "x-proxy-url", "x-proxy-host", "x-proxy-port", "x-proxy-method",
    "x-proxy-forwarded-host",
    "x-dh-test-panic",
    "x-forwarded-host",
}

-- Methods x-proxy-method may set.
DH.OVERRIDE_METHODS = { GET = true, HEAD = true, POST = true, PUT = true, PATCH = true, DELETE = true }

local KNOWN_HEADERS = {}
for _, name in ipairs(DH.REQUEST_HEADERS) do
    KNOWN_HEADERS[name] = true
end

local function hdr(req, name)
    if not KNOWN_HEADERS[name] then
        error("dh_pre: header not in DH.REQUEST_HEADERS: " .. name)
    end
    return req.headers[name]
end

-- Builds the plain request table from Envoy's header map.
function DH.build_request(headers)
    local req = { headers = {} }
    for _, name in ipairs(DH.REQUEST_HEADERS) do
        req.headers[name] = headers:get(name)
    end
    return req
end

-- Cookie value by exact name (pairs separated by ";").
function DH.get_cookie(cookie_header, name)
    if cookie_header == nil then
        return nil
    end
    for pair in string.gmatch(cookie_header, "[^;]+") do
        local k, v = string.match(pair, "^%s*([^=%s]+)%s*=%s*(.-)%s*$")
        if k == name and v ~= "" then
            return v
        end
    end
    return nil
end

-- True if p is a TCP port number: digits only, 1-65535.
function DH.valid_port(p)
    if p == nil or not string.match(p, "^%d+$") then
        return false
    end
    local n = tonumber(p)
    return n >= 1 and n <= 65535
end

-- Syntactic host filter: <base>[.<local_domain>][:<port>] where <base> is a
-- service name s-<name> (DNS label, max 63, as core generates them) or an
-- exact cfg.whitelisted_hosts entry. Purely syntactic: there is no per-user
-- authorization yet (docs/security.md).
function DH.is_allowed_host(host, cfg)
    if host == nil then
        return false
    end

    -- optional port: must be a valid port number
    local hostname, port = string.match(host, "^([^:]+)(.*)$")
    if hostname == nil or (port ~= "" and not DH.valid_port(string.match(port, "^:(.*)$"))) then
        return false
    end

    -- split into base label and domain suffix (if any); a suffix must be local_domain
    local base, suffix = string.match(hostname, "^([^.]+)%.(.+)$")
    if base == nil then
        base = hostname
    elseif suffix ~= cfg.local_domain then
        return false
    end

    -- whitelist: exact name, after the suffix check
    for _, v in ipairs(cfg.whitelisted_hosts) do
        if v == base then
            return true
        end
    end

    return DH.is_service_name(base)
end

-- True if base is a DigitalHub service name: s- followed by lowercase
-- letters, digits and -, at most 63 characters, not ending in -.
function DH.is_service_name(base)
    return #base <= 63 and string.match(base, "^s%-[a-z0-9%-]+$") ~= nil and string.sub(base, -1) ~= "-"
end

-- The address to resolve for a routed target (<host>[:<port>]) whose host is
-- bare (no "."): <host>.<target_namespace>:<port>, port 80 by default. nil
-- when target_namespace is empty or the host is qualified: the dynamic forward
-- proxy then resolves the target itself. Host and :authority stay as they are.
function DH.qualified_target(target, cfg)
    if cfg.target_namespace == "" then
        return nil
    end
    local host, port = string.match(target, "^([^:]+):?(.*)$")
    if host == nil or string.find(host, ".", 1, true) then
        return nil
    end
    if port == "" then
        port = "80"
    end
    return host .. "." .. cfg.target_namespace .. ":" .. port
end

-- --- Tunnel targets (docs/tunnel-protocol.md, Opening a tunnel) ---
-- The same algorithm as ParseTunnelQuery in internal/hostpolicy (Go), step by
-- step: both run test/vectors/targets.json.

local MAX_TARGET = 255 -- characters, after percent-decoding
local MAX_LABEL = 63

-- Percent-decodes s once: %XX with two hex digits; "+" stays "+". Returns nil
-- for a "%" not followed by two hex digits. (DH.urldecode, for forms, differs.)
function DH.percent_decode_strict(s)
    if not string.find(s, "%", 1, true) then
        return s
    end
    local out, i, n = {}, 1, #s
    while i <= n do
        local c = string.sub(s, i, i)
        if c == "%" then
            local hex = string.sub(s, i + 1, i + 2)
            if not string.match(hex, "^[0-9A-Fa-f][0-9A-Fa-f]$") then
                return nil
            end
            table.insert(out, string.char(tonumber(hex, 16)))
            i = i + 3
        else
            table.insert(out, c)
            i = i + 1
        end
    end
    return table.concat(out)
end

-- True if host is one or more labels of ASCII letters, digits and -, each
-- 1-63 characters, separated by single dots.
local function tunnel_host_syntax(host)
    if host == "" or string.find(host, "^%.") or string.find(host, "%.$") or string.find(host, "..", 1, true) then
        return false
    end
    for label in string.gmatch(host, "[^.]+") do
        if #label > MAX_LABEL or not string.match(label, "^[A-Za-z0-9%-]+$") then
            return false
        end
    end
    return true
end

-- A tunnel port: 1 to 5 digits, no leading zero, 1-65535. Returns the number or nil.
local function tunnel_port(p)
    if not string.match(p, "^[1-9][0-9]?[0-9]?[0-9]?[0-9]?$") then
        return nil
    end
    local n = tonumber(p)
    if n > 65535 then
        return nil
    end
    return n
end

-- Parses the raw query of a tunnel request. It must be exactly
-- target=<value>; the value is percent-decoded once, at most 255 characters,
-- and <host>:<port> with nothing normalised. The host must then be a service
-- name, optionally .<local_domain>; whitelisted hosts are not tunnel targets.
-- Returns host, port; or nil, "400" (malformed) or nil, "403" (not allowed).
function DH.parse_tunnel_query(query, cfg)
    if string.sub(query, 1, 7) ~= "target=" then
        return nil, "400"
    end
    local value = string.sub(query, 8)
    -- Bound the work before decoding: each decoded byte takes at most 3.
    if value == "" or #value > 3 * MAX_TARGET or string.find(value, "[&;]") then
        return nil, "400"
    end
    local decoded = DH.percent_decode_strict(value)
    if decoded == nil or #decoded > MAX_TARGET then
        return nil, "400"
    end
    local host, port = string.match(decoded, "^([^:]*):(.*)$")
    if host == nil or not tunnel_host_syntax(host) then
        return nil, "400"
    end
    local n = tunnel_port(port)
    if n == nil then
        return nil, "400"
    end
    local base, suffix = string.match(host, "^([^.]+)%.(.+)$")
    if base == nil then
        base = host
    elseif suffix ~= cfg.local_domain then
        return nil, "403"
    end
    if not DH.is_service_name(base) then
        return nil, "403"
    end
    return host, n
end

-- True if a comma-separated header value has token (spaces and tabs around
-- elements ignored; case-insensitive if ci). A nil value has nothing.
function DH.list_has(value, token, ci)
    if value == nil then
        return false
    end
    if ci then
        value, token = string.lower(value), string.lower(token)
    end
    for e in string.gmatch(value, "[^,]+") do
        if string.match(e, "^[ \t]*(.-)[ \t]*$") == token then
            return true
        end
    end
    return false
end

-- URL-decode a percent-encoded string ("+" is a space).
function DH.urldecode(s)
    s = string.gsub(s, "+", " ")
    s = string.gsub(s, "%%(%x%x)", function(h)
        return string.char(tonumber(h, 16))
    end)
    return s
end

-- Parse application/x-www-form-urlencoded key=value pairs.
function DH.parse_kvs(s)
    local t = {}
    if s == nil then
        return t
    end
    for k, v in string.gmatch(s, "([^&=]+)=([^&]*)") do
        t[DH.urldecode(k)] = DH.urldecode(v)
    end
    return t
end

-- True if t only has token characters (JWT/base64url and similar): it is
-- written into Set-Cookie, so ";" or spaces would inject attributes.
function DH.valid_token(t)
    return string.match(t, "^[%w%-%._~%+/=]+$") ~= nil
end

-- Accept "Bearer <token>" or a bare token.
function DH.extract_bearer(val)
    if val == nil or val == "" then
        return nil
    end
    return string.match(val, "^[Bb]earer%s+(.+)$") or val
end

-- True if origin may receive CORS headers on the /auth response: an exact
-- origin, or a prefix origin followed by a port digit ("http://localhost:" +
-- "3000"), matching the original "^http://localhost:%d" pattern.
function DH.cors_allowed(origin, cfg)
    for _, o in ipairs(cfg.cors_exact_origins) do
        if origin == o then
            return true
        end
    end
    for _, p in ipairs(cfg.cors_origin_prefixes) do
        if string.sub(origin, 1, #p) == p and string.match(string.sub(origin, #p + 1, #p + 1), "^%d$") then
            return true
        end
    end
    return false
end

-- Public origins, for the forwarded headers. Each returns host, scheme, port:
-- host carries the port only when it is explicit.

-- The origin a request was received on, from its :authority. On the proxy
-- host and its subdomains the port is the public endpoint's (none in the host
-- if the endpoint has none). On any other host the port is kept if it is a
-- valid port. The port defaults to the public scheme's.
function DH.request_origin(authority, cfg)
    local host, port = string.match(authority, "^([^:]+):?(.*)$")
    local suffix = "." .. cfg.proxy_host
    if host == cfg.proxy_host or (#host > #suffix and string.sub(host, -#suffix) == suffix) then
        port = cfg.endpoint_port
    elseif not DH.valid_port(port) then
        port = nil
    end
    if port == nil then
        return host, cfg.public_scheme, cfg.scheme_port
    end
    return host .. ":" .. port, cfg.public_scheme, port
end

-- The public origin of a service target (<host>[:<port>]): its subdomain
-- <svc>--<port>.<proxyEndpoint>, as in the /auth redirect. <svc> is the
-- target's first DNS label; the port defaults to 80.
function DH.service_origin(target, cfg)
    local base = string.match(target, "^([^.:]+)")
    local port = string.match(target, ":(%d+)$") or "80"
    return base .. "--" .. port .. "." .. cfg.proxy_endpoint, cfg.public_scheme,
        cfg.endpoint_port or cfg.scheme_port
end

-- Loopback hosts a local client (e.g. a CLI port-forward) may declare.
local LOOPBACK_HOSTS = { ["localhost"] = true, ["127.0.0.1"] = true, ["[::1]"] = true }

-- The loopback origin a local client declares, from one header value: a
-- loopback host with an optional valid port. A local forward serves plain
-- http, so the scheme is always http. Returns nil for anything else.
function DH.loopback_origin(value)
    if value == nil then
        return nil
    end
    local host, port = string.match(value, "^(.-):(%d+)$")
    if host == nil then
        host = value
    end
    if not LOOPBACK_HOSTS[host] or (port ~= nil and not DH.valid_port(port)) then
        return nil
    end
    return value, "http", port or "80"
end

local function is_form_with_body(req)
    local ct = hdr(req, "content-type")
    local content_length = tonumber(hdr(req, "content-length") or "0") or 0
    return ct ~= nil and string.find(ct, "application/x-www-form-urlencoded", 1, true) ~= nil and
               content_length > 0
end

local function is_auth_endpoint(authority, path, cfg)
    local authority_host = string.match(authority, "^([^:]+)")
    local req_path = string.match(path, "^([^?]+)")
    return authority_host == cfg.proxy_host and req_path == "/auth"
end

-- True if decide() needs the request body: a form POST to /auth.
-- The wrapper reads the body (a yielding call) only in that case.
function DH.wants_body(req, cfg)
    if hdr(req, ":method") == "OPTIONS" then
        return false
    end
    local authority, path = hdr(req, ":authority"), hdr(req, ":path")
    if authority == nil or path == nil then
        return false
    end
    return is_auth_endpoint(authority, path, cfg) and is_form_with_body(req)
end

-- Tunnel host (docs/tunnel-protocol.md). Checks, in order: tunnels enabled
-- (503 with x-dh-tunnel-error: disabled), an Authorization header as received
-- (401: the auth cookie is never accepted here), no Origin (403), path
-- /v1/tcp (404 otherwise), a GET WebSocket upgrade
-- (400), dh-tcp.v1 offered (400), the target (400 or 403). A request that
-- passes goes on unchanged: the gateway reads the target from the URL, parses
-- it with the same grammar and trusts this decision on the host.
function DH.decide_tunnel(req, cfg, action, respond)
    if not cfg.tunnel_enabled then
        return respond("503", { ["x-dh-tunnel-error"] = "disabled" }, "tunnels disabled")
    end
    if hdr(req, "authorization") == nil then
        return respond("401", nil, "bearer token required")
    end
    if hdr(req, "origin") ~= nil then
        return respond("403", nil, "Origin not allowed")
    end
    -- A request without :path raises here: the wrapper answers 500.
    local path, query = string.match(hdr(req, ":path"), "^([^?]*)%??(.*)$")
    if path ~= "/v1/tcp" then
        return respond("404", nil, "not found")
    end
    if hdr(req, ":method") ~= "GET" or not DH.list_has(hdr(req, "upgrade"), "websocket", true) then
        return respond("400", nil, "not a WebSocket upgrade")
    end
    if not DH.list_has(hdr(req, "sec-websocket-protocol"), "dh-tcp.v1", false) then
        return respond("400", nil, "dh-tcp.v1 not offered")
    end
    local host, err = DH.parse_tunnel_query(query, cfg)
    if host == nil then
        if err == "403" then
            return respond("403", nil, "target not allowed")
        end
        return respond("400", nil, "malformed target")
    end
    return action
end

-- The routing decision. Returns an action:
--   ops      ordered header operations: { "add"|"replace"|"remove", name, value }
--   respond  nil, or { headers = {...}, body = "..." } to answer directly
--   logs     debug messages (emitted only when cfg.debug)
-- Raises on malformed input (e.g. no :path); the wrapper turns that into 500.
function DH.decide(req, cfg)
    local action = { ops = {}, logs = {} }
    local function op(kind, name, value)
        table.insert(action.ops, { kind, name, value })
    end
    local function log(msg)
        table.insert(action.logs, msg)
    end
    local function respond(status, headers, body)
        local h = headers or {}
        h[":status"] = status
        action.respond = { headers = h, body = body or "" }
        return action
    end
    local function allowed(host)
        log("is allowed host: " .. (host or "nil"))
        return DH.is_allowed_host(host, cfg)
    end

    if cfg.test_hooks and hdr(req, "x-dh-test-panic") ~= nil then
        error("test panic (x-dh-test-panic)")
    end

    -- CONNECT is not supported (no route, no authorization path for it).
    if hdr(req, ":method") == "CONNECT" then
        return respond("405", nil, "CONNECT not supported")
    end

    -- Tunnel host: before any other logic, and never with the auth cookie
    -- copied into Authorization.
    local authority = hdr(req, ":authority")
    if authority ~= nil and string.match(authority, "^([^:]+)") == cfg.tunnel_host then
        log("process tunnel request")
        return DH.decide_tunnel(req, cfg, action, respond)
    end

    -- Method override: only plain request methods. OPTIONS would skip the JWT
    -- check (it runs after this filter), CONNECT/TRACE are never proxied.
    local override = hdr(req, "x-proxy-method")
    if override ~= nil and not DH.OVERRIDE_METHODS[string.upper(override)] then
        return respond("400", nil, "Invalid x-proxy-method")
    end

    local proxy_url = hdr(req, "x-proxy-url")
    local proxy_host = hdr(req, "x-proxy-host")
    local proxy_port = hdr(req, "x-proxy-port")
    local proxy_method = override and string.upper(override)
    local proxy_authorization = hdr(req, "authorization")
    local proxy_origin = hdr(req, "origin")

    -- Re-inject auth cookie as Authorization bearer if no Authorization header present
    if proxy_authorization == nil then
        local auth_cookie = DH.get_cookie(hdr(req, "cookie"), cfg.auth_cookie)
        if auth_cookie ~= nil then
            op("add", "authorization", "Bearer " .. auth_cookie)
            proxy_authorization = "Bearer " .. auth_cookie
        end
    end

    -- CORS preflight (Origin + Access-Control-Request-Method): always terminated
    -- by the cors filter (forward_not_matching_preflights: false), allowed origin
    -- or not; never routed upstream. Any other OPTIONS is routed and
    -- host-filtered like every request, and needs a token (jwt_authn rules).
    if hdr(req, ":method") == "OPTIONS" and hdr(req, "access-control-request-method") ~= nil and proxy_origin ~= nil then
        return action
    end

    -- Auth endpoint: validates target, sets auth cookie, redirects to target subdomain.
    -- A request without :path raises here: the wrapper answers 500.
    local authority_host = string.match(authority, "^([^:]+)")
    local path = hdr(req, ":path")
    local req_path = string.match(path, "^([^?]+)")

    if authority_host == cfg.proxy_host and req_path == "/auth" then
        log("process /auth request")

        -- POST only, and a browser request (Origin present)
        -- must come from an allowed origin. Every client uses POST: the console
        -- (fetch with headers, or a form) and dhcli proxy (form from localhost).
        if hdr(req, ":method") ~= "POST" then
            return respond("405", { ["allow"] = "POST" }, "Method not allowed")
        end
        if proxy_origin ~= nil and not DH.cors_allowed(proxy_origin, cfg) then
            return respond("403", nil, "Origin not allowed")
        end

        -- 1. Query string params
        local qp = DH.parse_kvs(string.match(path, "%?(.+)$"))

        -- 2. Form body params (POST application/x-www-form-urlencoded)
        local fp = {}
        if is_form_with_body(req) and req.body ~= nil then
            fp = DH.parse_kvs(req.body)
        end

        -- Resolve: request headers > query params > form body
        local eff_proxy_url = proxy_url or qp["x-proxy-url"] or fp["x-proxy-url"]
        local eff_proxy_host = proxy_host or qp["x-proxy-host"] or fp["x-proxy-host"]
        local eff_proxy_port = proxy_port or qp["x-proxy-port"] or fp["x-proxy-port"]

        -- The token comes from the form body or the Authorization header, never
        -- from the query string. The form wins over proxy_authorization,
        -- which may have been re-injected from the existing auth cookie.
        local bearer_token = DH.extract_bearer(fp["authorization"]) or DH.extract_bearer(proxy_authorization)

        local target_host = nil
        local redirect_path = "/"

        if eff_proxy_url ~= nil then
            -- URL must be http://<host>[:port][/<path>]; http:// is added if missing
            if not string.match(eff_proxy_url, "^http://") then
                eff_proxy_url = "http://" .. eff_proxy_url
            end
            target_host = string.match(eff_proxy_url, "^http://([^/]+)")
            redirect_path = string.match(eff_proxy_url, "^http://[^/]+(/.*)$") or "/"
        elseif eff_proxy_host ~= nil then
            target_host = eff_proxy_host
        else
            return respond("400", nil, "Missing x-proxy-host or x-proxy-url")
        end
        if target_host == nil or target_host == "" then
            return respond("400", nil, "Invalid x-proxy-url")
        end
        if bearer_token ~= nil and not DH.valid_token(bearer_token) then
            return respond("400", nil, "Invalid token")
        end

        -- Use base label only (no dots, no port) for the subdomain redirect
        local base_host = string.match(target_host, "^([^.:]+)")
        -- Port from the host (e.g. "hostname:8080"), then x-proxy-port, then 80.
        -- It ends up in the redirect host: anything but a port number is rejected.
        local url_port = string.match(target_host, ":([^:]*)$")
        local target_port = url_port or eff_proxy_port or "80"
        if not DH.valid_port(target_port) then
            return respond("400", nil, "Invalid x-proxy-port")
        end

        log("target_host: " .. (target_host or "nil") .. ", redirect_path: " .. (redirect_path or "nil") ..
                ", redirect_port: " .. (target_port or "nil"))

        if not allowed(target_host) then
            return respond("403", nil, "Forbidden upstream host")
        end

        local redirect_url = cfg.public_scheme .. "://" .. base_host .. "--" .. target_port .. "." .. cfg.proxy_endpoint ..
                                 redirect_path
        log("redirect_url: " .. redirect_url)

        local resp_headers = {
            ["location"] = redirect_url
        }
        if bearer_token ~= nil then
            -- Over plain http a Secure cookie is dropped by browsers, and SameSite=None
            -- requires Secure: http mode uses Lax (console and proxy must share a site).
            local attrs = "; Path=/; Secure; HttpOnly; SameSite=None"
            if cfg.public_scheme == "http" then
                attrs = "; Path=/; HttpOnly; SameSite=Lax"
            end
            resp_headers["set-cookie"] = cfg.auth_cookie .. "=" .. bearer_token .. "; Domain=." .. cfg.proxy_host .. attrs
        end

        -- CORS: a direct response bypasses the CORS filter, so the headers are
        -- added here for the SPA to accept the response (origin checked above).
        if proxy_origin ~= nil then
            resp_headers["access-control-allow-origin"] = proxy_origin
            resp_headers["access-control-allow-credentials"] = "true"
            resp_headers["vary"] = "Origin"
        end

        return respond("303", resp_headers, "")
    end

    -- Explicit target modes set the target (and whether a loopback origin
    -- may be declared) for the forwarded headers. Every mode sets the routed
    -- target (<host>[:<port>]), for the bare-host qualification.
    local fwd_target, fwd_loopback = nil, false
    local route_target

    if proxy_url ~= nil then
        -- Browser mode: full URL
        log("process full URL request: " .. proxy_url)

        local upstream_host = string.match(proxy_url, "^http://([^/]+)")

        if not allowed(upstream_host) then
            return respond("403", nil, "Forbidden upstream host")
        end

        local upstream_path = string.match(proxy_url, "^http://[^/]+(/.*)$") or "/"

        op("replace", ":authority", upstream_host)
        op("replace", "host", upstream_host)
        op("replace", ":scheme", "http")
        op("replace", ":path", upstream_path)
        fwd_target = upstream_host
        route_target = upstream_host
    elseif proxy_host ~= nil then
        -- Browser mode: explicit host override; x-proxy-port applies when the host has no port.
        log("process explicit host request: " .. proxy_host)

        if not allowed(proxy_host) then
            return respond("403", nil, "Forbidden upstream host")
        end

        local upstream = proxy_host
        if proxy_port ~= nil and not string.find(proxy_host, ":", 1, true) then
            if not DH.valid_port(proxy_port) then
                return respond("400", nil, "Invalid x-proxy-port")
            end
            upstream = proxy_host .. ":" .. proxy_port
        end

        op("replace", ":authority", upstream)
        op("replace", "host", upstream)
        op("replace", ":scheme", "http")
        fwd_target = upstream
        fwd_loopback = true
        route_target = upstream
    else
        -- Native forward proxy mode
        log("process native forward proxy")

        -- Subdomain proxy: <backend-host>[--<port>].<proxy_host> (single label only)
        --   myservice.proxy...      -> myservice:80
        --   myservice--8080.proxy... -> myservice:8080
        local backend_label = nil
        local suffix = "." .. cfg.proxy_host
        if #authority_host > #suffix and string.sub(authority_host, -#suffix) == suffix then
            local label = string.sub(authority_host, 1, #authority_host - #suffix)
            if not string.find(label, ".", 1, true) then
                backend_label = label
            end
        end

        if backend_label ~= nil then
            local backend_host, backend_port = string.match(backend_label, "^(.+)%-%-(%d+)$")
            if backend_host == nil then
                backend_host = backend_label
            end
            local upstream = backend_port ~= nil and (backend_host .. ":" .. backend_port) or backend_host

            if not allowed(backend_host) then
                return respond("403", nil, "Forbidden upstream host")
            end
            op("replace", ":authority", upstream)
            op("replace", "host", upstream)
            op("replace", ":scheme", "http")
            route_target = upstream
        else
            if not allowed(authority) then
                return respond("403", nil, "Forbidden upstream host")
            end
            route_target = authority
        end
    end

    -- Bare target host with targetNamespace set: the address to resolve, for
    -- the set_filter_state filter (envoy.upstream.dynamic_host). Host and
    -- :authority keep the bare name.
    local qualified = DH.qualified_target(route_target, cfg)
    if qualified ~= nil then
        op("replace", "x-dh-target", qualified)
    end

    -- Optional method override
    if proxy_method ~= nil then
        op("replace", ":method", proxy_method)
    end

    -- Remove the proxy control headers (dh_post strips them again before upstream)
    op("remove", "x-proxy-url")
    op("remove", "x-proxy-host")
    op("remove", "x-proxy-port")
    op("remove", "x-proxy-method")
    op("remove", "x-proxy-forwarded-host")

    -- Forwarded headers: the public origin of the service as the client
    -- reaches it, so workloads can build their public URLs:
    --   explicit target: a loopback origin declared by a local client
    --                    (x-proxy-host only), else the service's subdomain;
    --   otherwise:       the host the request was received on.
    -- The client declares its loopback origin in x-proxy-forwarded-host, which
    -- front ends leave alone; when that header is present it alone decides,
    -- otherwise x-forwarded-host is evaluated (front ends may overwrite it).
    -- Always set by the proxy, replacing any value received; the other
    -- forwarded headers are removed.
    local fwd_host, fwd_proto, fwd_port
    if fwd_loopback then
        local declared = hdr(req, "x-proxy-forwarded-host") or hdr(req, "x-forwarded-host")
        fwd_host, fwd_proto, fwd_port = DH.loopback_origin(declared)
    end
    if fwd_host == nil and fwd_target ~= nil then
        fwd_host, fwd_proto, fwd_port = DH.service_origin(fwd_target, cfg)
    elseif fwd_host == nil then
        fwd_host, fwd_proto, fwd_port = DH.request_origin(authority, cfg)
    end
    for _, name in ipairs(cfg.forwarded_strip) do
        op("remove", name)
    end
    op("replace", "x-forwarded-host", fwd_host)
    op("replace", "x-forwarded-proto", fwd_proto)
    op("replace", "x-forwarded-port", fwd_port)

    return action
end

-- Applies an action's header ops (and debug logs) to the Envoy request.
function DH.apply(handle, headers, action, cfg)
    for _, o in ipairs(action.ops) do
        local kind, name, value = o[1], o[2], o[3]
        if kind == "add" then
            headers:add(name, value)
        elseif kind == "replace" then
            headers:replace(name, value)
        elseif kind == "remove" then
            headers:remove(name)
        else
            error("dh_pre: unknown header op " .. tostring(kind))
        end
    end
    if cfg.debug then
        for _, msg in ipairs(action.logs) do
            handle:logInfo(msg)
        end
    end
end

local function fail_closed(handle, err)
    -- Log the error only: never headers, cookies or tokens.
    handle:logErr("dh_pre: rejecting request after internal error: " .. tostring(err))
    handle:respond({ [":status"] = "500" }, "proxy error")
end

-- Envoy entry point. Everything that can fail runs under pcall; only the
-- yielding calls (body, respond) stay outside it, as Envoy requires.
function envoy_on_request(handle)
    local cfg = DH.CFG
    local headers = handle:headers()

    local ok, req = pcall(DH.build_request, headers)
    if not ok then
        return fail_closed(handle, req)
    end

    -- Client copies of internal/identity headers never get past this point.
    local ok_s, err_s = pcall(function()
        for _, name in ipairs(cfg.strip_on_entry) do
            headers:remove(name)
        end
    end)
    if not ok_s then
        return fail_closed(handle, err_s)
    end

    local ok_wb, wants = pcall(DH.wants_body, req, cfg)
    if not ok_wb then
        return fail_closed(handle, wants)
    end
    if wants then
        local body = handle:body() -- yields
        if body ~= nil then
            local ok_b, bytes = pcall(function()
                return body:getBytes(0, body:length())
            end)
            if not ok_b then
                return fail_closed(handle, bytes)
            end
            req.body = bytes
        end
    end

    local ok_d, action = pcall(DH.decide, req, cfg)
    if not ok_d then
        return fail_closed(handle, action)
    end

    local ok_a, err = pcall(DH.apply, handle, headers, action, cfg)
    if not ok_a then
        return fail_closed(handle, err)
    end

    if action.respond ~= nil then
        handle:respond(action.respond.headers, action.respond.body) -- yields
    end
end

function envoy_on_response(response_handle)
    local headers = response_handle:headers()
    local status = headers:get(":status")

    headers:add("x-served-by", "envoy-proxy")

    if status == "503" then
        local upstream_time = headers:get("x-envoy-upstream-service-time")

        if upstream_time == nil then
            headers:add("x-503-origin", "envoy-or-gateway")
        else
            headers:add("x-503-origin", "upstream")
        end
    end
end
