package hostpolicy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const vectorsDir = "../../test/vectors"

type vectorConfig struct {
	LocalDomain      string   `json:"local_domain"`
	WhitelistedHosts []string `json:"whitelisted_hosts"`
}

func (c vectorConfig) policy() Policy {
	return Policy{LocalDomain: c.LocalDomain, WhitelistedHosts: c.WhitelistedHosts}
}

func readVectors(t *testing.T, name string, out any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(vectorsDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// The HTTP host filter: the same vectors as the Lua tests (DH.is_allowed_host).
func TestAllowedHostVectors(t *testing.T) {
	var hv struct {
		Config  vectorConfig
		Vectors []struct {
			Host    string
			Allowed bool
		}
	}
	readVectors(t, "hosts.json", &hv)
	p := hv.Config.policy()
	for _, v := range hv.Vectors {
		if got := p.Allowed(v.Host); got != v.Allowed {
			t.Errorf("Allowed(%q) = %v, want %v", v.Host, got, v.Allowed)
		}
	}
}

// Tunnel targets: the same vectors as the Lua tunnel branch.
func TestTunnelTargetVectors(t *testing.T) {
	var tv struct {
		Config  vectorConfig
		Vectors []struct {
			Query  string
			Result string
			Host   string
			Port   int
		}
	}
	readVectors(t, "targets.json", &tv)
	p := tv.Config.policy()
	for _, v := range tv.Vectors {
		got, err := p.ParseTunnelQuery(v.Query)
		switch v.Result {
		case "ok":
			if err != nil || got.Host != v.Host || got.Port != v.Port {
				t.Errorf("%q: got %+v, %v; want %s:%d", v.Query, got, err, v.Host, v.Port)
			}
		case "400":
			if !errors.Is(err, ErrMalformed) {
				t.Errorf("%q: got %+v, %v; want ErrMalformed", v.Query, got, err)
			}
		case "403":
			if !errors.Is(err, ErrForbidden) {
				t.Errorf("%q: got %+v, %v; want ErrForbidden", v.Query, got, err)
			}
		default:
			t.Fatalf("%q: unknown result %q", v.Query, v.Result)
		}
	}
}

// A bare host is qualified with the target namespace when one is set.
func TestDialAddress(t *testing.T) {
	tests := []struct {
		target    Target
		namespace string
		want      string
	}{
		{Target{"s-echo", 22}, "", "s-echo:22"},
		{Target{"s-echo", 22}, "digitalhub", "s-echo.digitalhub:22"},
		{Target{"s-echo.digitalhub", 22}, "digitalhub", "s-echo.digitalhub:22"},
		{Target{"s-echo.digitalhub", 5432}, "", "s-echo.digitalhub:5432"},
	}
	for _, tt := range tests {
		if got := tt.target.DialAddress(tt.namespace); got != tt.want {
			t.Errorf("%+v.DialAddress(%q) = %q, want %q", tt.target, tt.namespace, got, tt.want)
		}
	}
}
