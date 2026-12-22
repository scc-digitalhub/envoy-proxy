package luatest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

// Test config (test/lua/dh_config.lua): proxy_endpoint=proxy.test, local_domain=test-ns,
// CORS exact http://console.test, prefix http://localhost:<port>, test_hooks=true.

var base = map[string]string{
	":method":       "GET",
	":path":         "/",
	":scheme":       "http",
	"authorization": "Bearer tok",
}

var removes = [][]string{
	{"remove", "x-proxy-url"},
	{"remove", "x-proxy-host"},
	{"remove", "x-proxy-port"},
	{"remove", "x-proxy-method"},
	{"remove", "x-proxy-forwarded-host"},
}

// forwarded: the ops that end every routed request, for public host and port.
func forwarded(host, port string) [][]string {
	return [][]string{
		{"remove", "forwarded"},
		{"remove", "x-forwarded-prefix"},
		{"replace", "x-forwarded-host", host},
		{"replace", "x-forwarded-proto", "https"},
		{"replace", "x-forwarded-port", port},
	}
}

// rewrite: the ops for a request received on the public host from (test
// endpoint: no explicit port, so 443) and routed to authority.
func rewrite(from, authority string, extra ...[]string) [][]string {
	ops := [][]string{
		{"replace", ":authority", authority},
		{"replace", "host", authority},
		{"replace", ":scheme", "http"},
	}
	ops = append(ops, extra...)
	ops = append(ops, removes...)
	return append(ops, forwarded(from, "443")...)
}

// native: the ops for a request routed to its own Host (public host and port).
func native(host, port string) [][]string {
	return append(append([][]string{}, removes...), forwarded(host, port)...)
}

func wantOps(t *testing.T, a Action, want [][]string) {
	t.Helper()
	if a.Respond != nil {
		t.Fatalf("unexpected direct response %+v", *a.Respond)
	}
	if !reflect.DeepEqual(a.Ops, want) {
		t.Fatalf("ops:\n%s\nwant:\n%s", fmtOps(a.Ops), fmtOps(want))
	}
}

func wantRespond(t *testing.T, a Action, status string) *Response {
	t.Helper()
	if a.Respond == nil {
		t.Fatalf("no direct response, ops:\n%s", fmtOps(a.Ops))
	}
	if got := a.Respond.Headers[":status"]; got != status {
		t.Fatalf("status = %s, want %s (body %q)", got, status, a.Respond.Body)
	}
	return a.Respond
}

func want403(t *testing.T, a Action) {
	t.Helper()
	r := wantRespond(t, a, "403")
	if r.Body != "Forbidden upstream host" {
		t.Errorf("body = %q", r.Body)
	}
}

// --- routing modes ---

func TestSubdomainMode(t *testing.T) {
	L := newState(t)
	wantOps(t, mustDecide(t, L, with(base, ":authority", "s-echo-http.proxy.test"), nil), rewrite("s-echo-http.proxy.test", "s-echo-http"))
	wantOps(t, mustDecide(t, L, with(base, ":authority", "s-echo-http--8080.proxy.test"), nil), rewrite("s-echo-http--8080.proxy.test", "s-echo-http:8080"))
	wantOps(t, mustDecide(t, L, with(base, ":authority", "s-echo-http.proxy.test:443"), nil), rewrite("s-echo-http.proxy.test", "s-echo-http"))
	want403(t, mustDecide(t, L, with(base, ":authority", "forbidden.proxy.test"), nil))
	want403(t, mustDecide(t, L, with(base, ":authority", "forbidden--22.proxy.test"), nil))
}

func TestExplicitHostMode(t *testing.T) {
	L := newState(t)
	h := with(base, ":authority", "proxy.test", "x-proxy-host", "s-echo-http:8080")
	wantOps(t, mustDecide(t, L, h, nil), rewrite("s-echo-http--8080.proxy.test", "s-echo-http:8080"))
	want403(t, mustDecide(t, L, with(h, "x-proxy-host", "forbidden"), nil))
	// x-proxy-port applies when the host has no port.
	a := mustDecide(t, L, with(h, "x-proxy-host", "s-echo-http", "x-proxy-port", "9000"), nil)
	wantOps(t, a, rewrite("s-echo-http--9000.proxy.test", "s-echo-http:9000"))
}

func TestFullURLMode(t *testing.T) {
	L := newState(t)
	h := with(base, ":authority", "proxy.test", "x-proxy-url", "http://s-echo-http/x?y=1")
	wantOps(t, mustDecide(t, L, h, nil), rewrite("s-echo-http--80.proxy.test", "s-echo-http", []string{"replace", ":path", "/x?y=1"}))

	h2 := with(h, "x-proxy-url", "http://s-echo-http:8080")
	wantOps(t, mustDecide(t, L, h2, nil), rewrite("s-echo-http--8080.proxy.test", "s-echo-http:8080", []string{"replace", ":path", "/"}))

	// Only http:// URLs are understood.
	want403(t, mustDecide(t, L, with(h, "x-proxy-url", "https://s-echo-http/"), nil))
	want403(t, mustDecide(t, L, with(h, "x-proxy-url", "http://forbidden/"), nil))

	// x-proxy-url wins over x-proxy-host.
	h3 := with(h, "x-proxy-host", "forbidden")
	wantOps(t, mustDecide(t, L, h3, nil), rewrite("s-echo-http--80.proxy.test", "s-echo-http", []string{"replace", ":path", "/x?y=1"}))
}

func TestNativeMode(t *testing.T) {
	L := newState(t)
	wantOps(t, mustDecide(t, L, with(base, ":authority", "s-echo-http.test-ns:8080"), nil), native("s-echo-http.test-ns:8080", "8080"))
	wantOps(t, mustDecide(t, L, with(base, ":authority", "s-echo-http"), nil), native("s-echo-http", "443"))
	want403(t, mustDecide(t, L, with(base, ":authority", "example.com"), nil))
	want403(t, mustDecide(t, L, with(base, ":authority", "proxy.test"), nil))
}

// A local client may declare a loopback origin (always http), in x-proxy-host
// mode only: in x-proxy-forwarded-host, which wins when present, or in
// x-forwarded-host. Any other declared origin is replaced by the service's
// subdomain; x-forwarded-proto is never read.
func TestForwardedLoopbackOrigin(t *testing.T) {
	L := newState(t)
	h := with(base, ":authority", "proxy.test", "x-proxy-host", "s-echo-http:8080")
	svc := []string{"s-echo-http--8080.proxy.test", "https", "443"}
	local := []string{"localhost:5000", "http", "5000"}
	tests := []struct {
		name    string
		headers map[string]string
		want    []string // x-forwarded-host, -proto, -port
	}{
		{"localhost", with(h, "x-forwarded-host", "localhost:5000", "x-forwarded-proto", "http"), local},
		{"ipv4", with(h, "x-forwarded-host", "127.0.0.1:5000", "x-forwarded-proto", "http"), []string{"127.0.0.1:5000", "http", "5000"}},
		{"ipv6", with(h, "x-forwarded-host", "[::1]:5000", "x-forwarded-proto", "http"), []string{"[::1]:5000", "http", "5000"}},
		{"no port", with(h, "x-forwarded-host", "localhost", "x-forwarded-proto", "http"), []string{"localhost", "http", "80"}},
		{"none declared", h, svc},
		{"proto https ignored", with(h, "x-forwarded-host", "localhost:5000", "x-forwarded-proto", "https"), local},
		{"no proto", with(h, "x-forwarded-host", "localhost:5000"), local},
		{"own header", with(h, "x-proxy-forwarded-host", "localhost:5000"), local},
		{"own header wins", with(h, "x-proxy-forwarded-host", "127.0.0.1:6000", "x-forwarded-host", "localhost:5000"),
			[]string{"127.0.0.1:6000", "http", "6000"}},
		{"own header behind a front end", with(h, "x-proxy-forwarded-host", "localhost:5000",
			"x-forwarded-host", "proxy.test", "x-forwarded-proto", "https"), local},
		{"own header decides when invalid", with(h, "x-proxy-forwarded-host", "example.com", "x-forwarded-host", "localhost:5000"), svc},
		{"own header in url mode", with(base, ":authority", "proxy.test", "x-proxy-url", "http://s-echo-http:8080/",
			"x-proxy-forwarded-host", "localhost:5000"), svc},
		{"other host", with(h, "x-forwarded-host", "example.com", "x-forwarded-proto", "http"), svc},
		{"loopback prefix", with(h, "x-forwarded-host", "localhost.example.com:80", "x-forwarded-proto", "http"), svc},
		{"invalid port", with(h, "x-forwarded-host", "localhost:99999", "x-forwarded-proto", "http"), svc},
		{"empty port", with(h, "x-forwarded-host", "localhost:", "x-forwarded-proto", "http"), svc},
		{"url mode", with(base, ":authority", "proxy.test", "x-proxy-url", "http://s-echo-http:8080/",
			"x-forwarded-host", "localhost:5000", "x-forwarded-proto", "http"), svc},
		{"subdomain mode", with(base, ":authority", "s-echo-http--8080.proxy.test",
			"x-forwarded-host", "localhost:5000", "x-forwarded-proto", "http"), svc},
		{"native mode", with(base, ":authority", "s-echo-http.test-ns:8080",
			"x-forwarded-host", "localhost:5000", "x-forwarded-proto", "http"), []string{"s-echo-http.test-ns:8080", "https", "8080"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := mustDecide(t, L, tt.headers, nil).Ops
			want := [][]string{
				{"replace", "x-forwarded-host", tt.want[0]},
				{"replace", "x-forwarded-proto", tt.want[1]},
				{"replace", "x-forwarded-port", tt.want[2]},
			}
			if len(ops) < 3 || !reflect.DeepEqual(ops[len(ops)-3:], want) {
				t.Fatalf("ops:\n%s\nwant last:\n%s", fmtOps(ops), fmtOps(want))
			}
		})
	}
}

func TestMethodOverride(t *testing.T) {
	L := newState(t)
	a := mustDecide(t, L, with(base, ":authority", "s-echo-http.proxy.test", "x-proxy-method", "PUT"), nil)
	wantOps(t, a, rewrite("s-echo-http.proxy.test", "s-echo-http", []string{"replace", ":method", "PUT"}))
}

func TestCookieInjection(t *testing.T) {
	L := newState(t)
	h := with(base, ":authority", "s-echo-http.proxy.test", "authorization", "-")

	a := mustDecide(t, L, with(h, "cookie", "a=1; auth=tok2"), nil)
	wantOps(t, a, append([][]string{{"add", "authorization", "Bearer tok2"}}, rewrite("s-echo-http.proxy.test", "s-echo-http")...))

	// An Authorization header wins over the cookie.
	a = mustDecide(t, L, with(h, "authorization", "Bearer hdr", "cookie", "auth=tok2"), nil)
	wantOps(t, a, rewrite("s-echo-http.proxy.test", "s-echo-http"))

	// No cookie, no header: nothing injected (jwt_authn will answer 401).
	wantOps(t, mustDecide(t, L, h, nil), rewrite("s-echo-http.proxy.test", "s-echo-http"))

	// the cookie name is matched exactly.
	a = mustDecide(t, L, with(h, "cookie", "oauth=junk; auth=tok"), nil)
	if got := a.Ops[0]; !reflect.DeepEqual(got, []string{"add", "authorization", "Bearer tok"}) {
		t.Errorf("first op %v", got)
	}
}

func TestOptions(t *testing.T) {
	L := newState(t)
	pre := with(base, ":method", "OPTIONS", ":authority", "proxy.test", "authorization", "-",
		"origin", "http://console.test", "access-control-request-method", "POST")
	// Every preflight is left to the cors filter, which terminates it (no routing, no host filter).
	wantOps(t, mustDecide(t, L, pre, nil), nil)
	wantOps(t, mustDecide(t, L, with(pre, "origin", "https://evil.test"), nil), nil)
	// Any other OPTIONS is routed and host-filtered like every request.
	want403(t, mustDecide(t, L, with(pre, "origin", "-"), nil))
	want403(t, mustDecide(t, L, with(pre, "access-control-request-method", "-"), nil))
	want403(t, mustDecide(t, L, with(pre, ":authority", "dev-platform-core.test-ns:8080", "origin", "-"), nil))
	wantOps(t, mustDecide(t, L, with(pre, ":authority", "s-echo-http.proxy.test", "origin", "-"), nil), rewrite("s-echo-http.proxy.test", "s-echo-http"))
	// x-proxy-method can't turn a request into OPTIONS (or anything but plain methods).
	for _, m := range []string{"OPTIONS", "connect", "TRACE", "FOO"} {
		r := wantRespond(t, mustDecide(t, L, with(base, ":authority", "s-echo-http.proxy.test", "x-proxy-method", m), nil), "400")
		if r.Body != "Invalid x-proxy-method" {
			t.Errorf("%s: body %q", m, r.Body)
		}
	}
}

// --- /auth ---

func authReq(kv ...string) map[string]string {
	return with(map[string]string{
		":method":    "POST",
		":path":      "/auth",
		":scheme":    "http",
		":authority": "proxy.test",
	}, kv...)
}

func formReq(body string, kv ...string) (map[string]string, *string) {
	h := authReq(append([]string{
		"content-type", "application/x-www-form-urlencoded",
		"content-length", itoa(len(body)),
	}, kv...)...)
	return h, &body
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestAuthForm(t *testing.T) {
	L := newState(t)
	// dhcli proxy / console openNew: form fields authorization + x-proxy-url.
	h, body := formReq("authorization=Bearer+tok&x-proxy-url=http%3A%2F%2Fs-echo-http%2Fapp%3Fa%3D1", "origin", "http://console.test")
	r := wantRespond(t, mustDecide(t, L, h, body), "303")
	want := map[string]string{
		":status":                          "303",
		"location":                         "https://s-echo-http--80.proxy.test/app?a=1",
		"set-cookie":                       "auth=tok; Domain=.proxy.test; Path=/; Secure; HttpOnly; SameSite=None",
		"access-control-allow-origin":      "http://console.test",
		"access-control-allow-credentials": "true",
		"vary":                             "Origin",
	}
	if !reflect.DeepEqual(r.Headers, want) {
		t.Errorf("headers:\n%v\nwant:\n%v", r.Headers, want)
	}
}

func TestAuthHeaders(t *testing.T) {
	L := newState(t)
	// console authorize(): headers X-Proxy-Host (service url host:port) + Authorization, no body.
	h := authReq("x-proxy-host", "s-echo-http.test-ns:8080", "authorization", "Bearer tok")
	r := wantRespond(t, mustDecide(t, L, h, nil), "303")
	if r.Headers["location"] != "https://s-echo-http--8080.proxy.test/" {
		t.Errorf("location = %q", r.Headers["location"])
	}
	if !strings.HasPrefix(r.Headers["set-cookie"], "auth=tok;") {
		t.Errorf("set-cookie = %q", r.Headers["set-cookie"])
	}
}

// a bare host:port target (no namespace) redirects to <host>--<port>.
func TestAuthBareHostPort(t *testing.T) {
	L := newState(t)
	for _, h := range []map[string]string{
		authReq("x-proxy-host", "s-echo-http:8080"),
		authReq("x-proxy-url", "http://s-echo-http:8080/"),
	} {
		r := wantRespond(t, mustDecide(t, L, h, nil), "303")
		if got := r.Headers["location"]; got != "https://s-echo-http--8080.proxy.test/" {
			t.Errorf("location = %q", got)
		}
	}
}

func TestAuthQuery(t *testing.T) {
	L := newState(t)
	// Target from the query string; a token in the query is ignored.
	h := authReq(":path", "/auth?x-proxy-host=s-echo-http&x-proxy-port=9000&authorization=qtok")
	r := wantRespond(t, mustDecide(t, L, h, nil), "303")
	if r.Headers["location"] != "https://s-echo-http--9000.proxy.test/" {
		t.Errorf("location = %q (x-proxy-port honoured by /auth)", r.Headers["location"])
	}
	if _, ok := r.Headers["set-cookie"]; ok {
		t.Errorf("token taken from the query string: %q", r.Headers["set-cookie"])
	}

	// A form token overrides the one re-injected from an existing cookie.
	hf, body := formReq("authorization=new&x-proxy-host=s-echo-http", "cookie", "auth=old")
	r = wantRespond(t, mustDecide(t, L, hf, body), "303")
	if !strings.HasPrefix(r.Headers["set-cookie"], "auth=new;") {
		t.Errorf("set-cookie = %q, want the explicit token", r.Headers["set-cookie"])
	}

	// only POST.
	for _, m := range []string{"GET", "HEAD", "PUT"} {
		r = wantRespond(t, mustDecide(t, L, with(h, ":method", m), nil), "405")
		if r.Headers["allow"] != "POST" {
			t.Errorf("%s: allow = %q", m, r.Headers["allow"])
		}
	}
}

func TestAuthPrecedence(t *testing.T) {
	L := newState(t)
	// headers > query > form for the target.
	h, body := formReq("x-proxy-host=s-form-host", ":path", "/auth?x-proxy-host=s-query-host", "x-proxy-host", "s-header-host")
	r := wantRespond(t, mustDecide(t, L, h, body), "303")
	if !strings.HasPrefix(r.Headers["location"], "https://s-header-host--80.") {
		t.Errorf("location = %q", r.Headers["location"])
	}
	h, body = formReq("x-proxy-host=s-form-host", ":path", "/auth?x-proxy-host=s-query-host")
	r = wantRespond(t, mustDecide(t, L, h, body), "303")
	if !strings.HasPrefix(r.Headers["location"], "https://s-query-host--80.") {
		t.Errorf("location = %q", r.Headers["location"])
	}
}

func TestAuthErrors(t *testing.T) {
	L := newState(t)
	r := wantRespond(t, mustDecide(t, L, authReq(), nil), "400")
	if r.Body != "Missing x-proxy-host or x-proxy-url" {
		t.Errorf("body = %q", r.Body)
	}
	want403(t, mustDecide(t, L, authReq("x-proxy-host", "forbidden"), nil))
	want403(t, mustDecide(t, L, authReq("x-proxy-url", "http://kubeai-x.example.com/"), nil))

	// Form declared but no body arrived: same as no target.
	h, _ := formReq("x-proxy-host=s-echo-http")
	wantRespond(t, mustDecide(t, L, h, nil), "400")
}

// The port ends up in the redirect host: anything but a port number must be rejected.
func TestAuthRejectsInvalidPorts(t *testing.T) {
	L := newState(t)
	bad := []string{"1.evil.com/", "80.evil.com", "80/x", "0", "65536", "-1", " 80"}
	for _, port := range bad {
		for name, h := range map[string]map[string]string{
			"header": authReq("x-proxy-host", "s-echo-http", "x-proxy-port", port),
			"query":  authReq(":path", "/auth?x-proxy-host=s-echo-http&x-proxy-port="+strings.ReplaceAll(port, " ", "+")),
			"host":   authReq("x-proxy-host", "s-echo-http:"+port),
			"url":    authReq("x-proxy-url", "http://s-echo-http:"+port+"/app"),
		} {
			if name == "url" && strings.Contains(port, "/") {
				continue // "http://host:80/x" is a valid URL: port 80, path /x
			}
			a := mustDecide(t, L, h, nil)
			if a.Respond == nil || a.Respond.Headers[":status"] == "303" {
				t.Errorf("port %q via %s: not rejected (%+v)", port, name, a.Respond)
			}
		}
	}
	// Form body too.
	h, body := formReq("x-proxy-host=s-echo-http&x-proxy-port=1.evil.com%2F")
	if r := mustDecide(t, L, h, body).Respond; r == nil || r.Headers[":status"] != "400" {
		t.Errorf("form: not rejected (%+v)", r)
	}
}

func TestAuthNoTokenNoCookie(t *testing.T) {
	L := newState(t)
	r := wantRespond(t, mustDecide(t, L, authReq("x-proxy-host", "s-echo-http"), nil), "303")
	if _, ok := r.Headers["set-cookie"]; ok {
		t.Errorf("cookie set without a token: %q", r.Headers["set-cookie"])
	}
}

func TestAuthCORS(t *testing.T) {
	L := newState(t)
	cases := map[string]bool{
		"http://console.test":    true,
		"http://localhost:3000":  true,
		"http://localhost:abc":   false,
		"https://evil.test":      false,
		"http://console.test.ev": false,
	}
	// a request from a disallowed origin is rejected outright.
	for origin, ok := range cases {
		a := mustDecide(t, L, authReq("x-proxy-host", "s-echo-http", "origin", origin), nil)
		if !ok {
			wantRespond(t, a, "403")
			continue
		}
		r := wantRespond(t, a, "303")
		if got := r.Headers["access-control-allow-origin"]; got != origin {
			t.Errorf("origin %s: allow-origin = %q", origin, got)
		}
	}
}

func TestAuthEndpointMatching(t *testing.T) {
	L := newState(t)
	// Port on the authority is ignored.
	wantRespond(t, mustDecide(t, L, authReq(":authority", "proxy.test:443", "x-proxy-host", "s-echo-http"), nil), "303")
	// the redirect uses public_scheme, whatever the request :scheme.
	r := wantRespond(t, mustDecide(t, L, authReq(":scheme", "http", "x-proxy-host", "s-echo-http"), nil), "303")
	if !strings.HasPrefix(r.Headers["location"], "https://") {
		t.Errorf("location = %q", r.Headers["location"])
	}
	// /auth on a workload host is plain routing, not the auth endpoint.
	a := mustDecide(t, L, with(base, ":authority", "s-echo-http.proxy.test", ":path", "/auth"), nil)
	wantOps(t, a, rewrite("s-echo-http.proxy.test", "s-echo-http"))
	// /authx on the proxy host is not the auth endpoint either.
	want403(t, mustDecide(t, L, authReq(":path", "/authx", "x-proxy-url", "-"), nil))
}

func TestWantsBody(t *testing.T) {
	L := newState(t)
	h, body := formReq("x-proxy-host=s-echo-http")
	cases := []struct {
		name    string
		headers map[string]string
		want    bool
	}{
		{"form post to /auth", h, true},
		{"/auth with query", with(h, ":path", "/auth?a=b"), true},
		{"no content-length", with(h, "content-length", "-"), false},
		{"zero length", with(h, "content-length", "0"), false},
		{"json", with(h, "content-type", "application/json"), false},
		{"workload host", with(h, ":authority", "s-echo-http.proxy.test"), false},
		{"other path", with(h, ":path", "/other"), false},
		{"options", with(h, ":method", "OPTIONS"), false},
		{"no path (CONNECT)", with(h, ":path", "-"), false},
	}
	for _, c := range cases {
		got, err := call(L, "wants_body", request(L, c.headers, body), cfg(L))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if bool(lua.LVAsBool(got)) != c.want {
			t.Errorf("%s: wants_body = %v, want %v", c.name, got, c.want)
		}
	}
}

// --- errors (decide raises; the wrapper turns this into 500) ---

func TestDecideRaises(t *testing.T) {
	L := newState(t)
	cases := map[string]map[string]string{
		"no :path":        with(base, ":authority", "s-echo-http.proxy.test", ":path", "-"),
		"no :authority":   with(base, ":authority", "-"),
		"test panic hook": with(base, ":authority", "s-echo-http.proxy.test", "x-dh-test-panic", "1"),
	}
	for name, h := range cases {
		if _, err := decide(t, L, h, nil); err == nil {
			t.Errorf("%s: decide did not raise", name)
		}
	}
	// The hook is inert when test_hooks is off.
	setCfg(t, L, "test_hooks", lua.LFalse)
	if _, err := decide(t, L, with(base, ":authority", "s-echo-http.proxy.test", "x-dh-test-panic", "1"), nil); err != nil {
		t.Errorf("hook fired with test_hooks=false: %v", err)
	}
}

// --- helpers ---

func TestURLDecodeAndParse(t *testing.T) {
	L := newState(t)
	got, err := call(L, "urldecode", lua.LString("a+b%20c%2Fd"))
	if err != nil || got.String() != "a b c/d" {
		t.Errorf("urldecode = %v, %v", got, err)
	}
	kv, err := call(L, "parse_kvs", lua.LString("a=1&b=x%3Dy&c=&=skip&d"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"a": "1", "b": "x=y", "c": ""}
	if m := toGo(kv); !reflect.DeepEqual(m, want) {
		t.Errorf("parse_kvs = %v, want %v", m, want)
	}
}

func TestExtractBearer(t *testing.T) {
	L := newState(t)
	cases := map[string]string{"Bearer abc": "abc", "bearer abc": "abc", "abc": "abc", "Bearer  a b": "a b"}
	for in, want := range cases {
		got, err := call(L, "extract_bearer", lua.LString(in))
		if err != nil || got.String() != want {
			t.Errorf("extract_bearer(%q) = %v, %v; want %q", in, got, err, want)
		}
	}
	if got, _ := call(L, "extract_bearer", lua.LString("")); got != lua.LNil {
		t.Errorf("extract_bearer(\"\") = %v", got)
	}
}

// --- host filter vectors (test/vectors/hosts.json) ---

type hostVectors struct {
	Config struct {
		LocalDomain      string   `json:"local_domain"`
		WhitelistedHosts []string `json:"whitelisted_hosts"`
	} `json:"config"`
	Vectors []struct {
		Host    string `json:"host"`
		Allowed bool   `json:"allowed"`
	} `json:"vectors"`
}

func TestHostVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot, "test/vectors/hosts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hv hostVectors
	if err := json.Unmarshal(raw, &hv); err != nil {
		t.Fatal(err)
	}
	L := newState(t)
	c := L.NewTable()
	L.SetField(c, "local_domain", lua.LString(hv.Config.LocalDomain))
	wl := L.NewTable()
	for _, h := range hv.Config.WhitelistedHosts {
		wl.Append(lua.LString(h))
	}
	L.SetField(c, "whitelisted_hosts", wl)

	for _, v := range hv.Vectors {
		got, err := call(L, "is_allowed_host", lua.LString(v.Host), c)
		if err != nil {
			t.Errorf("%q: raised %v", v.Host, err)
			continue
		}
		if bool(lua.LVAsBool(got)) != v.Allowed {
			t.Errorf("is_allowed_host(%q) = %v, want %v", v.Host, got, v.Allowed)
		}
	}
	if got, _ := call(L, "is_allowed_host", lua.LNil, c); lua.LVAsBool(got) {
		t.Error("is_allowed_host(nil) = true")
	}
}

// --- the Envoy wrapper (envoy_on_request), on a mock handle ---

func TestWrapperRoutes(t *testing.T) {
	L := newState(t)
	s := runRequest(t, L, with(base, ":authority", "s-echo-http--8080.proxy.test", "x-proxy-method", "PATCH"), nil)
	if s.Responded != nil {
		t.Fatalf("responded %+v", *s.Responded)
	}
	for k, want := range map[string]string{":authority": "s-echo-http:8080", "host": "s-echo-http:8080", ":scheme": "http", ":method": "PATCH"} {
		if s.Headers[k] != want {
			t.Errorf("%s = %q, want %q", k, s.Headers[k], want)
		}
	}
	if _, ok := s.Headers["x-proxy-method"]; ok {
		t.Error("x-proxy-method not removed")
	}
	if s.BodyReads != 0 || len(s.InfoLogs) != 0 || len(s.ErrLogs) != 0 {
		t.Errorf("body reads %d, info logs %v, err logs %v", s.BodyReads, s.InfoLogs, s.ErrLogs)
	}
}

func TestWrapperAuthReadsBody(t *testing.T) {
	L := newState(t)
	h, body := formReq("authorization=tok&x-proxy-host=s-echo-http")
	s := runRequest(t, L, h, body)
	if s.BodyReads != 1 {
		t.Errorf("body reads = %d", s.BodyReads)
	}
	if s.Responded == nil || s.Responded.Headers[":status"] != "303" || !strings.HasPrefix(s.Responded.Headers["set-cookie"], "auth=tok;") {
		t.Fatalf("responded %+v", s.Responded)
	}
}

func TestWrapperDirectResponse(t *testing.T) {
	L := newState(t)
	s := runRequest(t, L, with(base, ":authority", "forbidden.proxy.test"), nil)
	if s.Responded == nil || s.Responded.Headers[":status"] != "403" {
		t.Fatalf("responded %+v", s.Responded)
	}
	if s.Headers[":authority"] != "forbidden.proxy.test" {
		t.Errorf("headers mutated on a rejected request: %v", s.Headers)
	}
}

// any error fails closed with 500 and never reaches the upstream.
func TestWrapperFailsClosed(t *testing.T) {
	L := newState(t)
	cases := map[string]map[string]string{
		"no :path":        with(base, ":authority", "s-echo-http.proxy.test", ":path", "-", "authorization", "Bearer secret-token"),
		"test panic hook": with(base, ":authority", "s-echo-http.proxy.test", "authorization", "Bearer secret-token", "x-dh-test-panic", "1"),
	}
	for name, h := range cases {
		s := runRequest(t, L, h, nil)
		if s.Responded == nil || s.Responded.Headers[":status"] != "500" || s.Responded.Body != "proxy error" {
			t.Errorf("%s: responded %+v, want 500 proxy error", name, s.Responded)
			continue
		}
		if s.Headers[":authority"] != h[":authority"] {
			t.Errorf("%s: headers mutated before failing: %v", name, s.Headers)
		}
		if len(s.ErrLogs) != 1 {
			t.Errorf("%s: err logs %v", name, s.ErrLogs)
		}
		for _, l := range s.ErrLogs {
			if strings.Contains(l, "secret-token") {
				t.Errorf("%s: error log leaks the token: %q", name, l)
			}
		}
	}
}

func TestWrapperDebugLogs(t *testing.T) {
	L := newState(t)
	h := with(base, ":authority", "s-echo-http.proxy.test")
	if s := runRequest(t, L, h, nil); len(s.InfoLogs) != 0 {
		t.Errorf("debug off: info logs %v", s.InfoLogs)
	}
	setCfg(t, L, "debug", lua.LTrue)
	if s := runRequest(t, L, h, nil); len(s.InfoLogs) == 0 {
		t.Error("debug on: no info logs")
	}
}

func TestBuildRequestExtractsDeclaredHeaders(t *testing.T) {
	L := newState(t)
	names := L.GetField(L.GetGlobal("DH"), "REQUEST_HEADERS").(*lua.LTable)
	headers := map[string]string{"x-unrelated": "1"}
	for i := 1; i <= names.MaxN(); i++ {
		headers[names.RawGetInt(i).String()] = "v"
	}
	mock := L.GetGlobal("MockEnvoy")
	hm := L.NewTable()
	for k, v := range headers {
		L.SetField(hm, k, lua.LString(v))
	}
	if err := L.CallByParam(lua.P{Fn: L.GetField(mock, "header_map"), NRet: 1, Protect: true}, hm); err != nil {
		t.Fatal(err)
	}
	m := L.Get(-1)
	L.Pop(1)
	req, err := call(L, "build_request", m)
	if err != nil {
		t.Fatal(err)
	}
	got := toGo(L.GetField(req, "headers")).(map[string]any)
	if len(got) != names.MaxN() {
		t.Errorf("extracted %d headers, want %d: %v", len(got), names.MaxN(), sortedKeysAny(got))
	}
	if _, ok := got["x-unrelated"]; ok {
		t.Error("extracted an undeclared header")
	}
}

func sortedKeysAny(m map[string]any) []string {
	s := map[string]string{}
	for k := range m {
		s[k] = ""
	}
	return sortedKeys(s)
}

// --- envoy_on_response ---

func TestOnResponse(t *testing.T) {
	L := newState(t)
	h := runResponse(t, L, map[string]string{":status": "200"})
	if h["x-served-by"] != "envoy-proxy" || h["x-503-origin"] != "" {
		t.Errorf("200: %v", h)
	}
	if h := runResponse(t, L, map[string]string{":status": "503"}); h["x-503-origin"] != "envoy-or-gateway" {
		t.Errorf("503 local: %v", h)
	}
	if h := runResponse(t, L, map[string]string{":status": "503", "x-envoy-upstream-service-time": "3"}); h["x-503-origin"] != "upstream" {
		t.Errorf("503 upstream: %v", h)
	}
}

// DH.configure checks the environment config at load time: anything invalid
// raises, so Envoy refuses to start instead of running with bad settings.
func TestConfigure(t *testing.T) {
	L := newState(t)
	valid := `{ proxy_endpoint = "proxy.test:8080", public_scheme = "http", local_domain = "ns",
		cors_exact_origins = {}, cors_origin_prefixes = { "http://localhost:" }, whitelisted_hosts = {}, debug = false,
		target_namespace = "", tunnel_enabled = false, tunnel_host = "tunnel.proxy.test" }`
	configure := func(override string) (*lua.LTable, error) {
		src := "local c = " + valid + "\n" + override + "\nreturn DH.configure(c, require('dh_headers'))"
		if err := L.DoString(src); err != nil {
			return nil, err
		}
		ret := L.Get(-1)
		L.Pop(1)
		return ret.(*lua.LTable), nil
	}

	cfg, err := configure("")
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if got := L.GetField(cfg, "proxy_host").String(); got != "proxy.test" {
		t.Errorf("proxy_host = %q, want the endpoint without its port", got)
	}
	if L.GetField(cfg, "test_hooks") != lua.LFalse {
		t.Error("test_hooks must default to false")
	}

	for name, override := range map[string]string{
		"scheme ftp":             `c.public_scheme = "ftp"`,
		"empty endpoint":         `c.proxy_endpoint = ""`,
		"missing local_domain":   `c.local_domain = nil`,
		"origins not a list":     `c.cors_exact_origins = "http://console.test"`,
		"empty origin":           `c.cors_origin_prefixes = { "" }`,
		"missing whitelist":      `c.whitelisted_hosts = nil`,
		"debug not a boolean":    `c.debug = "false"`,
		"tunnel flag missing":    `c.tunnel_enabled = nil`,
		"no tunnel host":         `c.tunnel_host = ""`,
		"namespace not a string": `c.target_namespace = false`,
	} {
		if _, err := configure(override); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// --- tunnel host (docs/tunnel-protocol.md) ---

var tunnelReq = map[string]string{
	":method":                "GET",
	":path":                  "/v1/tcp?target=s-echo:22",
	":authority":             "tunnel.proxy.test",
	"authorization":          "Bearer tok",
	"upgrade":                "websocket",
	"sec-websocket-protocol": "dh-tcp.v1",
}

// The tunnel branch: a request that passes goes on unchanged (no header ops);
// every refusal is a direct response.
func TestTunnel(t *testing.T) {
	L := newState(t)
	for _, tt := range []struct {
		name    string
		headers map[string]string
		status  string // "": passes
		body    string
	}{
		{"valid", tunnelReq, "", ""},
		{"port in host", with(tunnelReq, ":authority", "tunnel.proxy.test:8443"), "", ""},
		{"several protocols, upgrade in any case", with(tunnelReq, "upgrade", "WebSocket", "sec-websocket-protocol", "dh-tcp.v2, dh-tcp.v1"), "", ""},
		{"encoded colon", with(tunnelReq, ":path", "/v1/tcp?target=s-echo%3A22"), "", ""},
		{"x-proxy-host ignored", with(tunnelReq, "x-proxy-host", "s-other"), "", ""},
		{"cookie only", with(tunnelReq, "authorization", "-", "cookie", "auth=tok"), "401", "bearer token required"},
		{"origin", with(tunnelReq, "origin", "http://console.test"), "403", "Origin not allowed"},
		{"other path", with(tunnelReq, ":path", "/v2/tcp?target=s-echo:22"), "404", "not found"},
		{"POST", with(tunnelReq, ":method", "POST"), "400", "not a WebSocket upgrade"},
		{"no upgrade", with(tunnelReq, "upgrade", "-"), "400", "not a WebSocket upgrade"},
		{"no protocol", with(tunnelReq, "sec-websocket-protocol", "-"), "400", "dh-tcp.v1 not offered"},
		{"other protocol", with(tunnelReq, "sec-websocket-protocol", "dh-tcp.v1x"), "400", "dh-tcp.v1 not offered"},
		{"no query", with(tunnelReq, ":path", "/v1/tcp"), "400", "malformed target"},
		{"leading zero", with(tunnelReq, ":path", "/v1/tcp?target=s-echo:022"), "400", "malformed target"},
		{"whitelisted host", with(tunnelReq, ":path", "/v1/tcp?target=kubeai:80"), "403", "target not allowed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := mustDecide(t, L, tt.headers, nil)
			if tt.status == "" {
				wantOps(t, a, nil)
				return
			}
			r := wantRespond(t, a, tt.status)
			if r.Body != tt.body || r.Headers["x-dh-tunnel-error"] != "" {
				t.Errorf("body %q, headers %v", r.Body, r.Headers)
			}
			if len(a.Ops) != 0 {
				t.Errorf("ops on a refused request:\n%s", fmtOps(a.Ops))
			}
		})
	}

	// Disabled: 503 with its reason, before anything else is checked.
	setCfg(t, L, "tunnel_enabled", lua.LFalse)
	r := wantRespond(t, mustDecide(t, L, with(tunnelReq, "authorization", "-"), nil), "503")
	if r.Body != "tunnels disabled" || r.Headers["x-dh-tunnel-error"] != "disabled" {
		t.Errorf("disabled: body %q, headers %v", r.Body, r.Headers)
	}
	setCfg(t, L, "tunnel_enabled", lua.LTrue)

	// Through the wrapper: identity copies from the client are stripped, the rest is left alone.
	s := runRequest(t, L, with(tunnelReq, "x-dh-user", "admin", "x-dh-expires", "99999999999"), nil)
	if s.Responded != nil {
		t.Fatalf("responded %+v", *s.Responded)
	}
	if !reflect.DeepEqual(s.Headers, tunnelReq) {
		t.Errorf("headers = %v, want %v", s.Headers, tunnelReq)
	}
}

// Tunnel targets: the same vectors as the Go gateway (internal/hostpolicy).
func TestTargetVectors(t *testing.T) {
	var tv struct {
		Config struct {
			LocalDomain      string   `json:"local_domain"`
			WhitelistedHosts []string `json:"whitelisted_hosts"`
		} `json:"config"`
		Vectors []struct {
			Query  string `json:"query"`
			Result string `json:"result"`
			Host   string `json:"host"`
			Port   int    `json:"port"`
		} `json:"vectors"`
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, "test/vectors/targets.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &tv); err != nil {
		t.Fatal(err)
	}
	L := newState(t)
	c := L.NewTable()
	L.SetField(c, "local_domain", lua.LString(tv.Config.LocalDomain))
	wl := L.NewTable()
	for _, h := range tv.Config.WhitelistedHosts {
		wl.Append(lua.LString(h))
	}
	L.SetField(c, "whitelisted_hosts", wl)

	parse := L.GetField(L.GetGlobal("DH"), "parse_tunnel_query")
	for _, v := range tv.Vectors {
		if err := L.CallByParam(lua.P{Fn: parse, NRet: 2, Protect: true}, lua.LString(v.Query), c); err != nil {
			t.Errorf("%q: raised %v", v.Query, err)
			continue
		}
		host, second := L.Get(-2), L.Get(-1)
		L.Pop(2)
		var got string
		if host == lua.LNil {
			got = second.String()
		} else {
			got = "ok " + host.String() + ":" + second.String()
		}
		want := v.Result
		if want == "ok" {
			want = "ok " + v.Host + ":" + itoa(v.Port)
		}
		if got != want {
			t.Errorf("%q: got %s, want %s", v.Query, got, want)
		}
	}
}

// With targetNamespace set, a bare target gets x-dh-target (port explicit);
// Host stays bare, and qualified targets are left alone.
func TestTargetNamespace(t *testing.T) {
	L := newState(t)
	setCfg(t, L, "target_namespace", lua.LString("workloads"))
	target := func(addr string) []string { return []string{"replace", "x-dh-target", addr} }

	wantOps(t, mustDecide(t, L, with(base, ":authority", "s-echo-http.proxy.test"), nil),
		rewrite("s-echo-http.proxy.test", "s-echo-http", target("s-echo-http.workloads:80")))
	wantOps(t, mustDecide(t, L, with(base, ":authority", "s-echo-http--8080.proxy.test"), nil),
		rewrite("s-echo-http--8080.proxy.test", "s-echo-http:8080", target("s-echo-http.workloads:8080")))
	wantOps(t, mustDecide(t, L, with(base, ":authority", "proxy.test", "x-proxy-host", "kubeai"), nil),
		rewrite("kubeai--80.proxy.test", "kubeai", target("kubeai.workloads:80")))
	wantOps(t, mustDecide(t, L, with(base, ":authority", "s-echo-http"), nil),
		append([][]string{target("s-echo-http.workloads:80")}, native("s-echo-http", "443")...))
	wantOps(t, mustDecide(t, L, with(base, ":authority", "s-echo-http.test-ns:8080"), nil),
		native("s-echo-http.test-ns:8080", "8080"))
}
