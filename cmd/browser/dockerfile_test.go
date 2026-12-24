package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// instructions are a Dockerfile's lines without comments and blank lines.
func instructions(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the repo's own Dockerfiles
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(string(raw), "\n") {
		if s := strings.TrimSpace(l); s != "" && !strings.HasPrefix(s, "#") {
			out = append(out, strings.TrimRight(l, " \t"))
		}
	}
	return out
}

var reWorkerStage = regexp.MustCompile(`^FROM engine-([a-z]+) AS worker$`)

// TestDockerfiles: the hub builds Dockerfile, whose every FROM names its image literally (the hub's deployer refuses
// one through a variable). Dockerfile.patchright, the Chrome/Patchright variant for comparisons on a developer's
// machine, is the same file with the worker stage on engine-patchright: no other instruction differs.
func TestDockerfiles(t *testing.T) {
	root, variant := instructions(t, "../../Dockerfile"), instructions(t, "../../Dockerfile.patchright")
	for name, lines := range map[string][]string{"Dockerfile": root, "Dockerfile.patchright": variant} {
		for _, l := range lines {
			f := strings.Fields(l)
			if len(f) < 2 || !strings.EqualFold(f[0], "FROM") {
				continue
			}
			i := slices.IndexFunc(f[1:], func(w string) bool { return !strings.HasPrefix(w, "--") })
			if i >= 0 && strings.Contains(f[1+i], "$") {
				t.Errorf("%s: %q names its image through a variable", name, l)
			}
		}
	}
	i := slices.IndexFunc(root, reWorkerStage.MatchString)
	if i < 0 {
		t.Fatal("Dockerfile has no worker stage on an engine stage")
	}
	want := slices.Clone(root)
	want[i] = "FROM engine-patchright AS worker"
	if !slices.Equal(want, variant) {
		for j := range max(len(want), len(variant)) {
			var w, v string
			if j < len(want) {
				w = want[j]
			}
			if j < len(variant) {
				v = variant[j]
			}
			if w != v {
				t.Fatalf("Dockerfile.patchright drifted from Dockerfile at instruction line %d:\n want %q\n have %q",
					j+1, w, v)
			}
		}
	}
	t.Logf("Dockerfile ships engine-%s; Dockerfile.patchright differs only in its worker stage",
		reWorkerStage.FindStringSubmatch(root[i])[1])
}
