package luatest

import (
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// dh_post strips credentials and internal headers before upstream, keeps
// everything else, and sets x-dh-user and x-dh-expires only from the verified
// JWT payload.
func TestDhPost(t *testing.T) {
	L := loadLua(t, "chart/files/dh_post.lua")

	// payload values: string or float64 (jwt_authn stores numbers as floating point).
	run := func(headers map[string]string, payload map[string]any) Snapshot {
		t.Helper()
		h := L.NewTable()
		for k, v := range headers {
			L.SetField(h, k, lua.LString(v))
		}
		var md lua.LValue = lua.LNil
		if payload != nil {
			p := L.NewTable()
			for k, v := range payload {
				switch x := v.(type) {
				case string:
					L.SetField(p, k, lua.LString(x))
				case float64:
					L.SetField(p, k, lua.LNumber(x))
				}
			}
			ns := L.NewTable()
			L.SetField(ns, "jwt_payload", p)
			mdt := L.NewTable()
			L.SetField(mdt, "envoy.filters.http.jwt_authn", ns)
			md = mdt
		}
		mock := L.GetGlobal("MockEnvoy")
		if err := L.CallByParam(lua.P{Fn: L.GetField(mock, "request"), NRet: 1, Protect: true}, h, lua.LNil, md); err != nil {
			t.Fatal(err)
		}
		handle := L.Get(-1)
		L.Pop(1)
		if err := L.CallByParam(lua.P{Fn: L.GetGlobal("envoy_on_request"), NRet: 0, Protect: true}, handle); err != nil {
			t.Fatalf("envoy_on_request raised: %v", err)
		}
		s := snapshot(t, L, handle)
		if s.Responded != nil {
			t.Fatalf("dh_post responded %+v", *s.Responded)
		}
		return s
	}

	// Credentials, auth cookie, proxy-control and internal headers go; the rest stays.
	s := run(map[string]string{
		"authorization":  "Bearer secret",
		"cookie":         "a=1; auth=secret; oauth=keep",
		"x-proxy-host":   "s-echo-http",
		"x-proxy-port":   "8080",
		"x-dh-target":    "forbidden:80",
		"x-dh-user":      "admin",
		"x-dh-expires":   "99999999999",
		"x-dh-something": "kept",
		"x-custom":       "kept",
	}, map[string]any{"preferred_username": "alice", "sub": "123", "exp": 1.7e9})
	want := map[string]string{
		"cookie":         "a=1; oauth=keep",
		"x-dh-user":      "alice",
		"x-dh-expires":   "1700000000",
		"x-dh-something": "kept",
		"x-custom":       "kept",
	}
	if len(s.Headers) != len(want) {
		t.Errorf("headers = %v, want %v", s.Headers, want)
	}
	for k, v := range want {
		if s.Headers[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, s.Headers[k], v, s.Headers)
		}
	}

	// Only the auth cookie: the header goes. No payload: no x-dh-user, even if the client sent one.
	s = run(map[string]string{"cookie": "auth=secret", "x-dh-user": "admin"}, nil)
	if _, ok := s.Headers["cookie"]; ok {
		t.Errorf("cookie kept: %q", s.Headers["cookie"])
	}
	if _, ok := s.Headers["x-dh-user"]; ok {
		t.Errorf("x-dh-user without a verified payload: %q", s.Headers["x-dh-user"])
	}

	// No preferred_username: sub.
	s = run(map[string]string{}, map[string]any{"sub": "123"})
	if s.Headers["x-dh-user"] != "123" {
		t.Errorf("x-dh-user = %q, want sub", s.Headers["x-dh-user"])
	}

	// x-dh-expires only for a whole number in (0, 2^53); otherwise removed.
	for _, exp := range []any{"1700000000", 1.5, 0.0, -1.0, 9007199254740992.0, nil} {
		s = run(map[string]string{"x-dh-expires": "99999999999"}, map[string]any{"sub": "123", "exp": exp})
		if v, ok := s.Headers["x-dh-expires"]; ok {
			t.Errorf("exp %v: x-dh-expires = %q, want none", exp, v)
		}
	}
}
