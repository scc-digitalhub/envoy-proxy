-- Minimal stand-in for Envoy's Lua stream handles, used by the unit tests
-- (test/lua/*_test.go, run with gopher-lua). Only the calls our filters use.

MockEnvoy = {}

-- Header map: name -> list of values (Envoy header names are lowercase).
function MockEnvoy.header_map(init)
    local m = { data = {} }
    for name, value in pairs(init or {}) do
        m.data[name] = { value }
    end
    function m:get(name)
        local v = self.data[name]
        if v == nil then
            return nil
        end
        return v[1]
    end
    function m:add(name, value)
        if self.data[name] == nil then
            self.data[name] = {}
        end
        table.insert(self.data[name], value)
    end
    function m:replace(name, value)
        self.data[name] = { value }
    end
    function m:remove(name)
        self.data[name] = nil
    end
    return m
end

-- Request handle. body: request body string, or nil for no body.
-- dynamic_metadata: { [namespace] = table } returned by streamInfo():dynamicMetadata():get().
function MockEnvoy.request(init_headers, body, dynamic_metadata)
    local h = {
        hdrs = MockEnvoy.header_map(init_headers),
        info_logs = {},
        err_logs = {},
        responded = nil,
        body_reads = 0,
    }
    function h:headers()
        return self.hdrs
    end
    function h:streamInfo()
        local md = {}
        function md:get(namespace)
            return (dynamic_metadata or {})[namespace]
        end
        local info = {}
        function info:dynamicMetadata()
            return md
        end
        return info
    end
    function h:body()
        self.body_reads = self.body_reads + 1
        if body == nil then
            return nil
        end
        local buf = {}
        function buf:length()
            return #body
        end
        function buf:getBytes(index, length)
            return string.sub(body, index + 1, index + length)
        end
        return buf
    end
    function h:respond(headers, resp_body)
        if self.responded ~= nil then
            error("respond called twice")
        end
        self.responded = { headers = headers, body = resp_body }
    end
    function h:logInfo(msg)
        table.insert(self.info_logs, msg)
    end
    function h:logErr(msg)
        table.insert(self.err_logs, msg)
    end
    return h
end

-- Response handle.
function MockEnvoy.response(init_headers)
    local h = { hdrs = MockEnvoy.header_map(init_headers) }
    function h:headers()
        return self.hdrs
    end
    return h
end

-- Plain snapshot of a handle, for inspection from Go.
function MockEnvoy.snapshot(h)
    local headers = {}
    for name, values in pairs(h.hdrs.data) do
        headers[name] = table.concat(values, ",")
    end
    return {
        headers = headers,
        responded = h.responded,
        info_logs = h.info_logs,
        err_logs = h.err_logs,
        body_reads = h.body_reads,
    }
end
