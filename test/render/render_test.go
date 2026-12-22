// Package rendertest checks the output of `make render` (build/<env>/):
// manifests.yaml (`helm template` with envs/<env>.yaml) and config/ (the
// ConfigMap's files). Everything deployed must come from the chart and the
// values, with no hardcoded environment values. Run `make render` first
// (`make check` does it).
package rendertest

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const repoRoot = "../.."

// Files in the ConfigMap; the plain Lua filters are copied from chart/files/.
var (
	configFiles = []string{"envoy.yaml", "dh_config.lua", "dh_headers.lua", "dh_pre.lua", "dh_post.lua"}
	plainLua    = []string{"dh_headers.lua", "dh_pre.lua", "dh_post.lua"}
)

func envNames(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(repoRoot, "envs", "*.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no envs found: %v", err)
	}
	var envs []string
	for _, p := range paths {
		if env := strings.TrimSuffix(filepath.Base(p), ".yaml"); env != "example" {
			envs = append(envs, env)
		}
	}
	return envs
}

func read(t *testing.T, path ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{repoRoot}, path...)...))
	if err != nil {
		t.Fatalf("%v (run `make render` first)", err)
	}
	return b
}

// objects returns the rendered objects of an env by kind (one of each).
func objects(t *testing.T, env string) map[string]*yaml.Node {
	t.Helper()
	dec := yaml.NewDecoder(bytes.NewReader(read(t, "build", env, "manifests.yaml")))
	out := map[string]*yaml.Node{}
	for {
		var n yaml.Node
		if err := dec.Decode(&n); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("%s: invalid YAML: %v", env, err)
		}
		var head struct {
			Kind     string
			Metadata struct{ Namespace string }
		}
		if err := n.Decode(&head); err != nil {
			t.Fatal(err)
		}
		if head.Kind == "" {
			continue
		}
		if out[head.Kind] != nil {
			t.Errorf("%s: more than one %s", env, head.Kind)
		}
		// Resources go to the release namespace (helm -n, or kubectl apply -n).
		if head.Metadata.Namespace != "" {
			t.Errorf("%s: %s sets namespace %q", env, head.Kind, head.Metadata.Namespace)
		}
		out[head.Kind] = &n
	}
	return out
}

func decode(t *testing.T, objs map[string]*yaml.Node, kind string, out any) {
	t.Helper()
	n := objs[kind]
	if n == nil {
		t.Fatalf("no %s rendered", kind)
	}
	if err := n.Decode(out); err != nil {
		t.Fatal(err)
	}
}

func TestAllEnvsRendered(t *testing.T) {
	for _, env := range envNames(t) {
		objs := objects(t, env)
		for _, kind := range []string{"ConfigMap", "Deployment", "Service", "PodDisruptionBudget"} {
			if objs[kind] == nil {
				t.Errorf("%s: no %s", env, kind)
			}
		}
		for _, name := range configFiles {
			read(t, "build", env, "config", name)
		}
		// The Lua filters are deployed exactly as they are in the repository.
		for _, name := range plainLua {
			if !bytes.Equal(read(t, "build", env, "config", name), read(t, "chart", "files", name)) {
				t.Errorf("%s: config/%s differs from chart/files/%s", env, name, name)
			}
		}
	}
}

// No environment value may be hardcoded in the chart: the test env render
// must not contain the values of the original hand-written dev config.
func TestNoHardcodedEnvValues(t *testing.T) {
	content := string(read(t, "build", "test", "manifests.yaml"))
	for _, needle := range []string{"atlas.fbk.eu", "atlas-gateway", "dev-platform", "dev-"} {
		if strings.Contains(content, needle) {
			t.Errorf("test render contains dev value %q", needle)
		}
	}
}

// Test-only hooks (x-dh-test-panic) can't be enabled by any environment: the
// rendered config never sets test_hooks (only the unit tests' config does).
func TestTestHooksNeverRendered(t *testing.T) {
	for _, env := range envNames(t) {
		if strings.Contains(string(read(t, "build", env, "config", "dh_config.lua")), "test_hooks") {
			t.Errorf("%s: dh_config.lua sets test_hooks", env)
		}
	}
}

func TestImagePinned(t *testing.T) {
	var values struct{ Image string }
	if err := yaml.Unmarshal(read(t, "chart", "values.yaml"), &values); err != nil {
		t.Fatal(err)
	}
	pinned := regexp.MustCompile(`^[^\s@]+:[^\s@]+@sha256:[a-f0-9]{64}$`)
	if !pinned.MatchString(values.Image) {
		t.Fatalf("chart/values.yaml image must be pinned as tag@sha256:digest, got %q", values.Image)
	}
	for _, env := range envNames(t) {
		var deploy struct {
			Spec struct {
				Template struct {
					Spec struct{ Containers []struct{ Image string } }
				}
			}
		}
		decode(t, objects(t, env), "Deployment", &deploy)
		if img := deploy.Spec.Template.Spec.Containers[0].Image; !pinned.MatchString(img) {
			t.Errorf("%s: unpinned image %q", env, img)
		}
	}
}

func TestManifests(t *testing.T) {
	objs := objects(t, "test")

	var deploy struct {
		Metadata struct{ Name string }
		Spec     struct {
			Replicas int
			Template struct {
				Metadata struct{ Annotations map[string]string }
				Spec     struct {
					Containers []struct {
						Name            string
						Image           string
						ImagePullPolicy string `yaml:"imagePullPolicy"`
						Args            []string
						Env             []struct{ Name, Value string }
						Ports           []struct {
							ContainerPort int `yaml:"containerPort"`
						}
						VolumeMounts []struct {
							MountPath string `yaml:"mountPath"`
						} `yaml:"volumeMounts"`
						LivenessProbe struct {
							Exec struct{ Command []string }
						} `yaml:"livenessProbe"`
					}
					Volumes []struct {
						ConfigMap struct{ Name string } `yaml:"configMap"`
					}
				}
			}
		}
	}
	decode(t, objs, "Deployment", &deploy)
	containers := deploy.Spec.Template.Spec.Containers
	// Envoy first: make validate reads the first container's image.
	if len(containers) != 2 || containers[0].Name != "envoy" || containers[1].Name != "tunnel-gateway" {
		t.Fatalf("containers = %+v, want envoy and tunnel-gateway (tunnels enabled in the test env)", containers)
	}
	c := containers[0]
	if deploy.Metadata.Name != "platform-proxy" || deploy.Spec.Replicas != 1 {
		t.Errorf("deploy name/replicas = %s/%d", deploy.Metadata.Name, deploy.Spec.Replicas)
	}
	if c.Ports[0].ContainerPort != 8080 {
		t.Errorf("containerPort = %d", c.Ports[0].ContainerPort)
	}
	if !reflect.DeepEqual(c.Args, []string{"-c", "/etc/envoy/envoy.yaml"}) || c.VolumeMounts[0].MountPath != "/etc/envoy" {
		t.Errorf("args = %v, mount = %v", c.Args, c.VolumeMounts)
	}
	if len(c.Env) != 1 || c.Env[0].Name != "LUA_PATH" || c.Env[0].Value != "/etc/envoy/?.lua;;" {
		t.Errorf("env = %+v, want LUA_PATH for the config dir", c.Env)
	}
	// The gateway: settings from the values; STOP_AFTER is Envoy's drain window.
	gw := containers[1]
	env := map[string]string{}
	for _, e := range gw.Env {
		env[e.Name] = e.Value
	}
	wantEnv := map[string]string{
		"LISTEN_PORT": "8082", "LOCAL_DOMAIN": "test-ns", "TARGET_NAMESPACE": "", "MAX_CONNECTIONS": "1000",
		"PING_INTERVAL": "20s", "LOST_AFTER": "40s", "DIAL_TIMEOUT": "5s", "DRAIN_TIMEOUT": "10s", "STOP_AFTER": "30s",
	}
	if !reflect.DeepEqual(env, wantEnv) {
		t.Errorf("gateway env = %v, want %v", env, wantEnv)
	}
	if gw.Image != "ghcr.io/scc-digitalhub/tunnel-gateway:latest" || gw.ImagePullPolicy != "" ||
		!reflect.DeepEqual(gw.LivenessProbe.Exec.Command, []string{"/tunnel-gateway", "healthcheck"}) || len(gw.Ports) != 0 {
		t.Errorf("gateway image %q, pull policy %q, probe %v, ports %v", gw.Image, gw.ImagePullPolicy, gw.LivenessProbe.Exec.Command, gw.Ports)
	}

	if got := deploy.Spec.Template.Spec.Volumes[0].ConfigMap.Name; got != "platform-proxy-config" {
		t.Errorf("configMap = %q", got)
	}
	// A hash of the ConfigMap, so a config change rolls the pods.
	if got := deploy.Spec.Template.Metadata.Annotations["checksum/config"]; !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(got) {
		t.Errorf("checksum/config = %q, want a sha256", got)
	}

	var cm struct {
		Metadata struct{ Name string }
		Data     map[string]string
	}
	decode(t, objs, "ConfigMap", &cm)
	var keys []string
	for k := range cm.Data {
		keys = append(keys, k)
	}
	if cm.Metadata.Name != "platform-proxy-config" || len(keys) != len(configFiles) {
		t.Errorf("configMap %s keys = %v, want %v", cm.Metadata.Name, keys, configFiles)
	}

	// The test env exposes the proxy with an Ingress.
	if objs["HTTPRoute"] != nil {
		t.Error("HTTPRoute rendered with expose: ingress")
	}
	type backend struct {
		Service struct {
			Name string
			Port struct{ Name string }
		}
	}
	var ing struct {
		Metadata struct{ Annotations map[string]string }
		Spec     struct {
			IngressClassName string `yaml:"ingressClassName"`
			TLS              []struct {
				Hosts      []string
				SecretName string `yaml:"secretName"`
			}
			Rules []struct {
				Host string
				HTTP struct {
					Paths []struct{ Backend backend }
				}
			}
		}
	}
	decode(t, objs, "Ingress", &ing)
	var hosts []string
	for _, r := range ing.Spec.Rules {
		hosts = append(hosts, r.Host)
		if b := r.HTTP.Paths[0].Backend.Service; b.Name != "platform-proxy" || b.Port.Name != "http" {
			t.Errorf("%s: backend = %+v", r.Host, b)
		}
	}
	if want := []string{"proxy.test", "*.proxy.test", "*.test-ns"}; !reflect.DeepEqual(hosts, want) {
		t.Errorf("ingress hosts = %v, want %v", hosts, want)
	}
	if ing.Spec.IngressClassName != "test-class" || len(ing.Spec.TLS) != 1 || ing.Spec.TLS[0].SecretName != "test-tls" ||
		!reflect.DeepEqual(ing.Spec.TLS[0].Hosts, []string{"proxy.test", "*.proxy.test"}) {
		t.Errorf("ingress class/tls = %q %+v", ing.Spec.IngressClassName, ing.Spec.TLS)
	}
	if ing.Metadata.Annotations["nginx.ingress.kubernetes.io/proxy-read-timeout"] != "3600" {
		t.Errorf("annotations = %v", ing.Metadata.Annotations)
	}

	var svc struct {
		Spec struct {
			Ports []struct {
				Name       string
				Port       int
				TargetPort string `yaml:"targetPort"`
			}
		}
	}
	decode(t, objs, "Service", &svc)
	if p := svc.Spec.Ports[0]; p.Port != 8080 || p.TargetPort != "http" {
		t.Errorf("service ports = %+v", p)
	}
}

func TestEnvoyConfig(t *testing.T) {
	cfg := string(read(t, "build", "test", "config", "envoy.yaml"))
	for _, want := range []string{
		"port_value: 8080 }",
		`filename: "/etc/envoy/dh_pre.lua"`,
		`issuer: "http://fake-core:8080"`,
		`audiences: ["test-platform"]`,
		"from_headers:\n                  - name: \"Authorization\"\n                    value_prefix: \"Bearer \"",
		`uri: "http://fake-core:8080/auth/jwks"`,
		`regex: "^proxy\\.test(:[0-9]+)?$"`,
		`- prefix: "http://localhost:"`,
		`- exact: "http://console.test"`,
		// Tunnels (enabled in the test env): the vhost and the sidecar cluster.
		`domains: ["tunnel.proxy.test", "tunnel.proxy.test:*"]`,
		"cluster: tunnel_gateway",
		"address: 127.0.0.1\n                port_value: 8082",
		// Bare-host qualification: x-dh-target into the dynamic forward proxy.
		`inline_string: "%REQ(x-dh-target)%"`,
		"allow_dynamic_host_from_filter_state: true",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("envoy.yaml missing %q", want)
		}
	}
	lua := string(read(t, "build", "test", "config", "dh_config.lua"))
	for _, want := range []string{
		`proxy_endpoint = "proxy.test",`,
		`local_domain = "test-ns",`,
		`cors_exact_origins = {"http://console.test"},`,
		`cors_origin_prefixes = {"http://localhost:"},`,
		`debug = false,`,
		`target_namespace = "",`,
		`tunnel_enabled = true,`,
		`tunnel_host = "tunnel.proxy.test",`,
	} {
		if !strings.Contains(lua, want) {
			t.Errorf("dh_config.lua missing %q", want)
		}
	}
}
