// Package luatest unit-tests the Envoy Lua filters outside Envoy, with
// gopher-lua (Lua 5.1). It loads the plain Lua sources from chart/files/ with the
// test config (test/lua/dh_config.lua): no rendering needed. Envoy's own
// runtime (LuaJIT) is covered by `make validate`, which loads the rendered
// config.
package luatest

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

const repoRoot = "../.."

// newState loads dh_pre.lua and the Envoy mock.
func newState(t *testing.T) *lua.LState {
	t.Helper()
	return loadLua(t, "chart/files/dh_pre.lua")
}

// loadLua returns a Lua state with the given filter and the Envoy mock loaded.
// require finds the test config (test/lua/dh_config.lua) and the filters'
// own modules (chart/files/), as LUA_PATH does in the pod.
func loadLua(t *testing.T, filter string) *lua.LState {
	t.Helper()
	L := lua.NewState()
	t.Cleanup(L.Close)
	path := filepath.Join(repoRoot, "test/lua/?.lua") + ";" + filepath.Join(repoRoot, "chart/files/?.lua")
	L.SetField(L.GetGlobal("package"), "path", lua.LString(path))
	for _, f := range []string{filter, "test/lua/mock_envoy.lua"} {
		if err := L.DoFile(filepath.Join(repoRoot, f)); err != nil {
			t.Fatalf("load %s: %v", f, err)
		}
	}
	return L
}

// setCfg overrides one DH.CFG field.
func setCfg(t *testing.T, L *lua.LState, key string, value lua.LValue) {
	t.Helper()
	cfg := L.GetField(L.GetGlobal("DH"), "CFG").(*lua.LTable)
	L.SetField(cfg, key, value)
}

// call invokes DH.<fn>(args...) in protected mode and returns its first result.
func call(L *lua.LState, fn string, args ...lua.LValue) (lua.LValue, error) {
	f := L.GetField(L.GetGlobal("DH"), fn)
	if f == lua.LNil {
		return nil, fmt.Errorf("DH.%s not defined", fn)
	}
	if err := L.CallByParam(lua.P{Fn: f, NRet: 1, Protect: true}, args...); err != nil {
		return nil, err
	}
	ret := L.Get(-1)
	L.Pop(1)
	return ret, nil
}

func cfg(L *lua.LState) lua.LValue { return L.GetField(L.GetGlobal("DH"), "CFG") }

// request builds the plain req table decide() takes.
func request(L *lua.LState, headers map[string]string, body *string) *lua.LTable {
	req := L.NewTable()
	h := L.NewTable()
	for k, v := range headers {
		L.SetField(h, k, lua.LString(v))
	}
	L.SetField(req, "headers", h)
	if body != nil {
		L.SetField(req, "body", lua.LString(*body))
	}
	return req
}

// Action is decide()'s result, converted to Go.
type Action struct {
	Ops     [][]string // {kind, name[, value]}
	Respond *Response
}

type Response struct {
	Headers map[string]string
	Body    string
}

func decide(t *testing.T, L *lua.LState, headers map[string]string, body *string) (Action, error) {
	t.Helper()
	ret, err := call(L, "decide", request(L, headers, body), cfg(L))
	if err != nil {
		return Action{}, err
	}
	m, ok := toGo(ret).(map[string]any)
	if !ok {
		t.Fatalf("decide returned %v", ret)
	}
	var a Action
	for _, o := range asList(m["ops"]) {
		var op []string
		for _, x := range asList(o) {
			op = append(op, x.(string))
		}
		a.Ops = append(a.Ops, op)
	}
	if r, ok := m["respond"].(map[string]any); ok {
		a.Respond = &Response{Headers: map[string]string{}, Body: r["body"].(string)}
		for k, v := range r["headers"].(map[string]any) {
			a.Respond.Headers[k] = v.(string)
		}
	}
	return a, nil
}

func mustDecide(t *testing.T, L *lua.LState, headers map[string]string, body *string) Action {
	t.Helper()
	a, err := decide(t, L, headers, body)
	if err != nil {
		t.Fatalf("decide raised: %v", err)
	}
	return a
}

// Snapshot is a mock handle after a filter ran.
type Snapshot struct {
	Headers   map[string]string
	Responded *Response
	InfoLogs  []string
	ErrLogs   []string
	BodyReads int
}

// runRequest runs envoy_on_request on a mock handle.
func runRequest(t *testing.T, L *lua.LState, headers map[string]string, body *string) Snapshot {
	t.Helper()
	h := L.NewTable()
	for k, v := range headers {
		L.SetField(h, k, lua.LString(v))
	}
	var b lua.LValue = lua.LNil
	if body != nil {
		b = lua.LString(*body)
	}
	mock := L.GetGlobal("MockEnvoy")
	if err := L.CallByParam(lua.P{Fn: L.GetField(mock, "request"), NRet: 1, Protect: true}, h, b); err != nil {
		t.Fatal(err)
	}
	handle := L.Get(-1)
	L.Pop(1)
	if err := L.CallByParam(lua.P{Fn: L.GetGlobal("envoy_on_request"), NRet: 0, Protect: true}, handle); err != nil {
		t.Fatalf("envoy_on_request raised (must never happen, it must fail closed): %v", err)
	}
	return snapshot(t, L, handle)
}

// runResponse runs envoy_on_response and returns the resulting headers.
func runResponse(t *testing.T, L *lua.LState, headers map[string]string) map[string]string {
	t.Helper()
	h := L.NewTable()
	for k, v := range headers {
		L.SetField(h, k, lua.LString(v))
	}
	mock := L.GetGlobal("MockEnvoy")
	if err := L.CallByParam(lua.P{Fn: L.GetField(mock, "response"), NRet: 1, Protect: true}, h); err != nil {
		t.Fatal(err)
	}
	handle := L.Get(-1)
	L.Pop(1)
	if err := L.CallByParam(lua.P{Fn: L.GetGlobal("envoy_on_response"), NRet: 0, Protect: true}, handle); err != nil {
		t.Fatal(err)
	}
	return snapshot(t, L, handle).Headers
}

func snapshot(t *testing.T, L *lua.LState, handle lua.LValue) Snapshot {
	t.Helper()
	mock := L.GetGlobal("MockEnvoy")
	if err := L.CallByParam(lua.P{Fn: L.GetField(mock, "snapshot"), NRet: 1, Protect: true}, handle); err != nil {
		t.Fatal(err)
	}
	m := toGo(L.Get(-1)).(map[string]any)
	L.Pop(1)
	s := Snapshot{Headers: map[string]string{}}
	if n, ok := m["body_reads"].(float64); ok {
		s.BodyReads = int(n)
	}
	if hs, ok := m["headers"].(map[string]any); ok {
		for k, v := range hs {
			s.Headers[k] = v.(string)
		}
	}
	if r, ok := m["responded"].(map[string]any); ok {
		s.Responded = &Response{Headers: map[string]string{}}
		if b, ok := r["body"].(string); ok {
			s.Responded.Body = b
		}
		for k, v := range r["headers"].(map[string]any) {
			s.Responded.Headers[k] = v.(string)
		}
	}
	for _, l := range asList(m["info_logs"]) {
		s.InfoLogs = append(s.InfoLogs, l.(string))
	}
	for _, l := range asList(m["err_logs"]) {
		s.ErrLogs = append(s.ErrLogs, l.(string))
	}
	return s
}

// toGo converts a Lua value to Go: tables become []any (sequence) or
// map[string]any; an empty table becomes an empty map.
func toGo(v lua.LValue) any {
	switch x := v.(type) {
	case *lua.LTable:
		if n := x.MaxN(); n > 0 {
			l := make([]any, 0, n)
			for i := 1; i <= n; i++ {
				l = append(l, toGo(x.RawGetInt(i)))
			}
			return l
		}
		m := map[string]any{}
		x.ForEach(func(k, val lua.LValue) { m[k.String()] = toGo(val) })
		return m
	case lua.LString:
		return string(x)
	case lua.LNumber:
		return float64(x)
	case lua.LBool:
		return bool(x)
	default:
		return nil
	}
}

func asList(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	default:
		return nil // nil or empty table
	}
}

// with returns base plus overrides; an override value of "-" deletes the key.
func with(base map[string]string, kv ...string) map[string]string {
	m := map[string]string{}
	for k, v := range base {
		m[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == "-" {
			delete(m, kv[i])
		} else {
			m[kv[i]] = kv[i+1]
		}
	}
	return m
}

func fmtOps(ops [][]string) string {
	var lines []string
	for _, o := range ops {
		lines = append(lines, strings.Join(o, " "))
	}
	return strings.Join(lines, "\n")
}

func sortedKeys(m map[string]string) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}
