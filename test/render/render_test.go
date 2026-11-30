// Package rendertest checks the output of `make render` (build/<env>/):
// everything deployed must be rendered from templates + envs/<env>.yaml,
// with no hardcoded environment values. Run `make render` first
// (`make check` does it).
package rendertest

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const repoRoot = "../.."

// Files every env renders, flat in build/<env>/ (plus ingress.yaml or
// httproute.yaml, depending on k8s.expose).
var rendered = []string{"envoy.yaml", "dh_pre.lua", "dh_post.lua", "deploy.yaml", "service.yaml", "pdb.yaml", "kustomization.yaml"}

func envNames(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(repoRoot, "envs", "*.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no envs found: %v", err)
	}
	var envs []string
	for _, p := range paths {
		if env := strings.TrimSuffix(filepath.Base(p), ".yaml"); env != "template" {
			envs = append(envs, env)
		}
	}
	return envs
}

func read(t *testing.T, env, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot, "build", env, name))
	if err != nil {
		t.Fatalf("%v (run `make render` first)", err)
	}
	return b
}

func unmarshal(t *testing.T, b []byte, out any) {
	t.Helper()
	if err := yaml.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
}

func TestAllEnvsRendered(t *testing.T) {
	for _, env := range envNames(t) {
		for _, name := range rendered {
			b := read(t, env, name)
			if strings.HasSuffix(name, ".yaml") {
				var doc any
				if err := yaml.Unmarshal(b, &doc); err != nil {
					t.Errorf("%s/%s: invalid YAML: %v", env, name, err)
				}
			}
		}
	}
}

// No environment value may be hardcoded in any template: the test env render
// must not contain the values of the original hand-written dev config.
func TestNoHardcodedEnvValues(t *testing.T) {
	for _, name := range rendered {
		content := string(read(t, "test", name))
		for _, needle := range []string{"atlas.fbk.eu", "atlas-gateway", "dev-platform", "dev-"} {
			if strings.Contains(content, needle) {
				t.Errorf("test/%s contains dev value %q", name, needle)
			}
		}
	}
}

// Test-only hooks (x-dh-test-panic) must never be enabled outside the test env.
func TestTestHooksOnlyInTestEnv(t *testing.T) {
	for _, env := range envNames(t) {
		lua := string(read(t, env, "dh_pre.lua"))
		on := strings.Contains(lua, "test_hooks = true,")
		if !on && !strings.Contains(lua, "test_hooks = false,") {
			t.Fatalf("%s: test_hooks not rendered", env)
		}
		if on != (env == "test") {
			t.Errorf("env %s: test_hooks = %v", env, on)
		}
	}
}

func TestImagePinned(t *testing.T) {
	img, err := os.ReadFile(filepath.Join(repoRoot, "envoy/IMAGE"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(img))
	if !strings.Contains(want, "@sha256:") {
		t.Fatalf("envoy/IMAGE must be pinned as tag@sha256:digest, got %q", want)
	}
	for _, env := range envNames(t) {
		if !strings.Contains(string(read(t, env, "deploy.yaml")), "image: "+want+"\n") {
			t.Errorf("%s: deploy.yaml does not use %s", env, want)
		}
	}
}

func TestManifests(t *testing.T) {
	var deploy struct {
		Metadata struct{ Name string }
		Spec     struct {
			Replicas int
			Template struct {
				Metadata struct{ Annotations map[string]string }
				Spec     struct {
					Containers []struct {
						Args  []string
						Ports []struct {
							ContainerPort int `yaml:"containerPort"`
						}
						VolumeMounts []struct {
							MountPath string `yaml:"mountPath"`
						} `yaml:"volumeMounts"`
					}
					Volumes []struct {
						ConfigMap struct{ Name string } `yaml:"configMap"`
					}
				}
			}
		}
	}
	unmarshal(t, read(t, "test", "deploy.yaml"), &deploy)
	c := deploy.Spec.Template.Spec.Containers[0]
	if deploy.Metadata.Name != "platform-proxy" || deploy.Spec.Replicas != 1 {
		t.Errorf("deploy name/replicas = %s/%d", deploy.Metadata.Name, deploy.Spec.Replicas)
	}
	if c.Ports[0].ContainerPort != 8080 {
		t.Errorf("containerPort = %d", c.Ports[0].ContainerPort)
	}
	if !reflect.DeepEqual(c.Args, []string{"-c", "/etc/envoy/envoy.yaml"}) || c.VolumeMounts[0].MountPath != "/etc/envoy" {
		t.Errorf("args = %v, mount = %v", c.Args, c.VolumeMounts)
	}
	if got := deploy.Spec.Template.Spec.Volumes[0].ConfigMap.Name; got != "platform-proxy-config" {
		t.Errorf("configMap = %q", got)
	}
	// The checksum is the sha256 of the rendered config, so a config change rolls the pods.
	sum := sha256.Sum256([]byte(string(read(t, "test", "envoy.yaml")) + string(read(t, "test", "dh_pre.lua")) + string(read(t, "test", "dh_post.lua"))))
	if got := deploy.Spec.Template.Metadata.Annotations["checksum/config"]; got != hex.EncodeToString(sum[:]) {
		t.Errorf("checksum/config = %q, want sha256 of envoy.yaml+dh_pre.lua+dh_post.lua", got)
	}

	// The test env exposes the proxy with an Ingress.
	type backend struct {
		Service struct {
			Name string
			Port struct{ Number int }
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
	unmarshal(t, read(t, "test", "ingress.yaml"), &ing)
	var hosts []string
	for _, r := range ing.Spec.Rules {
		hosts = append(hosts, r.Host)
		if b := r.HTTP.Paths[0].Backend.Service; b.Name != "platform-proxy" || b.Port.Number != 8080 {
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
				Port       int
				TargetPort int `yaml:"targetPort"`
			}
		}
	}
	unmarshal(t, read(t, "test", "service.yaml"), &svc)
	if p := svc.Spec.Ports[0]; p.Port != 8080 || p.TargetPort != 8080 {
		t.Errorf("service ports = %+v", p)
	}
}

func TestKustomization(t *testing.T) {
	var k struct {
		Kind             string
		Namespace        string
		Resources        []string
		GeneratorOptions struct {
			DisableNameSuffixHash bool `yaml:"disableNameSuffixHash"`
		} `yaml:"generatorOptions"`
		ConfigMapGenerator []struct {
			Name  string
			Files []string
		} `yaml:"configMapGenerator"`
	}
	unmarshal(t, read(t, "test", "kustomization.yaml"), &k)
	if k.Kind != "Kustomization" || k.Namespace != "test-ns" {
		t.Errorf("kind/namespace = %s/%s", k.Kind, k.Namespace)
	}
	for _, r := range k.Resources {
		read(t, "test", r) // every resource is rendered
	}
	if want := []string{"deploy.yaml", "service.yaml", "pdb.yaml", "ingress.yaml"}; !reflect.DeepEqual(k.Resources, want) {
		t.Errorf("resources = %v", k.Resources)
	}
	if !k.GeneratorOptions.DisableNameSuffixHash {
		t.Error("ConfigMap name must not get a hash suffix")
	}
	if len(k.ConfigMapGenerator) != 1 || k.ConfigMapGenerator[0].Name != "platform-proxy-config" ||
		!reflect.DeepEqual(k.ConfigMapGenerator[0].Files, []string{"envoy.yaml", "dh_pre.lua", "dh_post.lua"}) {
		t.Errorf("configMapGenerator = %+v", k.ConfigMapGenerator)
	}
}

func TestEnvoyConfig(t *testing.T) {
	cfg := string(read(t, "test", "envoy.yaml"))
	for _, want := range []string{
		"port_value: 8080 }",
		`filename: "/etc/envoy/dh_pre.lua"`,
		`issuer: "http://fake-core:8080"`,
		`audiences: ["test-platform"]`,
		`uri: "http://fake-core:8080/auth/jwks"`,
		`regex: "^proxy\\.test(:[0-9]+)?$"`,
		`- prefix: "http://localhost:"`,
		`- exact: "http://console.test"`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("envoy.yaml missing %q", want)
		}
	}
	lua := string(read(t, "test", "dh_pre.lua"))
	for _, want := range []string{
		`proxy_endpoint = "proxy.test",`,
		`local_domain = "test-ns",`,
		`cors_exact_origins = {"http://console.test"},`,
		`cors_origin_prefixes = {"http://localhost:"},`,
		`debug = false,`,
	} {
		if !strings.Contains(lua, want) {
			t.Errorf("dh_pre.lua missing %q", want)
		}
	}
}
