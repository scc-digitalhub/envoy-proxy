package luatest

import (
	"os"
	"path/filepath"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// dh_post strips credentials and internal headers before upstream, keeps
// everything else, and sets x-dh-user only from the verified JWT payload.
func TestDhPost(t *testing.T) {
	L := lua.NewState()
	t.Cleanup(L.Close)
	for _, f := range []string{"build/test/dh_post.lua", "test/lua/mock_envoy.lua"} {
		src, err := os.ReadFile(filepath.Join(repoRoot, f))
		if err != nil {
			t.Fatalf("%v (run `make render` first)", err)
		}
		if err := L.DoString(string(src)); err != nil {
			t.Fatalf("load %s: %v", f, err)
		}
	}

	run := func(headers map[string]string, payload map[string]string) Snapshot {
		t.Helper()
		h := L.NewTable()
		for k, v := range headers {
			L.SetField(h, k, lua.LString(v))
		}
		var md lua.LValue = lua.LNil
		if payload != nil {
			p := L.NewTable()
			for k, v := range payload {
				L.SetField(p, k, lua.LString(v))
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
		"x-dh-something": "kept",
		"x-custom":       "kept",
	}, map[string]string{"preferred_username": "alice", "sub": "123"})
	want := map[string]string{
		"cookie":         "a=1; oauth=keep",
		"x-dh-user":      "alice",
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
	s = run(map[string]string{}, map[string]string{"sub": "123"})
	if s.Headers["x-dh-user"] != "123" {
		t.Errorf("x-dh-user = %q, want sub", s.Headers["x-dh-user"])
	}
}
