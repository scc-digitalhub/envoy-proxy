-- dh_post.lua: last filter before the router, after jwt_authn.
--
-- Plain Lua, loaded by Envoy as is; the header lists come from the dh_headers
-- module (found through LUA_PATH), read once when the filter loads.
--
-- Guarantees user credentials never reach workloads and sets identity:
--   * removes credential, proxy-control and internal headers (dh_headers.lua);
--   * removes only the auth cookie pair from `cookie`, keeping the user's others;
--   * sets x-dh-user and x-dh-expires from the verified JWT payload (each
--     removed if the payload doesn't provide it).
-- Nothing else is touched. FAILS CLOSED: any error answers 500.

local HEADERS = require("dh_headers")

DHPOST = {}

local function concat(...)
    local out = {}
    for _, l in ipairs({ ... }) do
        for _, e in ipairs(l) do
            table.insert(out, e)
        end
    end
    return out
end

DHPOST.CFG = {
    strip = concat(HEADERS.proxy_control, HEADERS.credentials, HEADERS.internal),
    auth_cookie = HEADERS.auth_cookie,
    jwt_metadata_ns = "envoy.filters.http.jwt_authn",
    jwt_payload_key = "jwt_payload",
}

-- Removes the <name>=... pair(s) from a cookie header (pairs separated by ";").
-- Returns changed, value: value is nil if nothing is left. If there is no such
-- pair, changed is false and the header must be left untouched.
function DHPOST.strip_cookie(value, name)
    local kept, changed = {}, false
    for pair in string.gmatch(value, "[^;]+") do
        local trimmed = string.match(pair, "^%s*(.-)%s*$")
        local k = string.match(trimmed, "^([^=%s]+)%s*=")
        if k == name then
            changed = true
        elseif trimmed ~= "" then
            table.insert(kept, trimmed)
        end
    end
    if not changed then
        return false, value
    end
    if #kept == 0 then
        return true, nil
    end
    return true, table.concat(kept, "; ")
end

-- The verified JWT payload stored by jwt_authn, or nil.
function DHPOST.payload(stream_info, cfg)
    local md = stream_info:dynamicMetadata():get(cfg.jwt_metadata_ns)
    return md and md[cfg.jwt_payload_key]
end

-- The authenticated user: preferred_username, else sub.
function DHPOST.user(payload)
    if payload == nil then
        return nil
    end
    for _, claim in ipairs({ "preferred_username", "sub" }) do
        local v = payload[claim]
        if type(v) == "string" and v ~= "" then
            return v
        end
    end
    return nil
end

-- The token's exp as a decimal integer (Unix seconds), or nil. jwt_authn
-- stores numbers as floating point: only a whole number in (0, 2^53) is
-- accepted, and it is formatted with %d (tostring may print an exponent).
function DHPOST.expires(payload)
    local exp = payload and payload.exp
    if type(exp) ~= "number" or exp ~= exp or exp <= 0 or exp >= 2 ^ 53 or exp ~= math.floor(exp) then
        return nil
    end
    return string.format("%d", exp)
end

function DHPOST.apply(handle, cfg)
    local headers = handle:headers()
    for _, name in ipairs(cfg.strip) do
        headers:remove(name)
    end

    local cookie = headers:get("cookie")
    if cookie ~= nil then
        local changed, rest = DHPOST.strip_cookie(cookie, cfg.auth_cookie)
        if changed and rest == nil then
            headers:remove("cookie")
        elseif changed then
            headers:replace("cookie", rest)
        end
    end

    local payload = DHPOST.payload(handle:streamInfo(), cfg)
    local identity = {
        { "x-dh-user", DHPOST.user(payload) },
        { "x-dh-expires", DHPOST.expires(payload) },
    }
    for _, h in ipairs(identity) do
        if h[2] ~= nil then
            headers:replace(h[1], h[2])
        else
            headers:remove(h[1])
        end
    end
end

function envoy_on_request(handle)
    local ok, err = pcall(DHPOST.apply, handle, DHPOST.CFG)
    if not ok then
        -- Log the error only: never headers, cookies or tokens.
        handle:logErr("dh_post: rejecting request after internal error: " .. tostring(err))
        handle:respond({ [":status"] = "500" }, "proxy error")
    end
end
