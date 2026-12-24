package main

import (
	"os"
	"regexp"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The binary says the version of hub-module.yaml, the one place a release changes it (L1: Vault's banner said a
// constant its releases never changed, and this module had one too); a build that sets main.version says that one.
func TestTheVersionIsTheManifests(t *testing.T) {
	data, err := os.ReadFile("../../hub-module.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Version string `yaml:"version"`
	}
	if err := yaml.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	got := moduleVersion()
	if got != m.Version || !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(got) {
		t.Fatalf("the binary says %q, hub-module.yaml %q", got, m.Version)
	}

	old := version
	t.Cleanup(func() { version = old })
	version = "9.8.7"
	if got := moduleVersion(); got != "9.8.7" {
		t.Fatalf("with -X main.version=9.8.7 the binary says %q", got)
	}
}
