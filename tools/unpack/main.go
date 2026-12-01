// Command unpack writes the data of the ConfigMap in rendered manifests
// (`helm template` output) to a directory, one file per key: the Envoy config
// and the Lua filters exactly as the pod sees them, for `make validate` and
// the tests. It does no rendering.
//
//	go run ./tools/unpack <manifests.yaml> <dir>
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: unpack <manifests.yaml> <dir>")
		os.Exit(2)
	}
	if err := unpack(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "unpack:", err)
		os.Exit(1)
	}
}

func unpack(manifests, dir string) error {
	f, err := os.Open(manifests)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	found := 0
	dec := yaml.NewDecoder(f)
	for {
		var doc struct {
			Kind string
			Data map[string]string
		}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return fmt.Errorf("%s: %w", manifests, err)
		}
		if doc.Kind != "ConfigMap" {
			continue
		}
		found++
		for name, content := range doc.Data {
			if name != filepath.Base(name) {
				return fmt.Errorf("unexpected ConfigMap key %q", name)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				return err
			}
		}
	}
	if found != 1 {
		return fmt.Errorf("%s: want exactly one ConfigMap, found %d", manifests, found)
	}
	return nil
}
