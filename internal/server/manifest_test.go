package server_test

import (
	"os"
	"testing"

	"go.yaml.in/yaml/v3"
)

type manifestTool struct {
	Name        string `yaml:"name"`
	Title       string `yaml:"title"`
	Description string `yaml:"description"`
	Access      string `yaml:"access"`
}

// manifestTools reads the tools of hub-module.yaml; the whole manifest is decoded strictly against the fields this
// module uses, the hub's browser-work fields included (workers, tunnel, requests).
func manifestTools(t *testing.T) []manifestTool {
	t.Helper()
	raw, err := os.ReadFile("../../hub-module.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Contract    int            `yaml:"contract"`
		ID          string         `yaml:"id"`
		Name        string         `yaml:"name"`
		Description string         `yaml:"description"`
		Version     string         `yaml:"version"`
		HTTP        map[string]any `yaml:"http"`
		Tools       []manifestTool `yaml:"tools"`
		PersonDel   bool           `yaml:"person_delete"`
		Notify      []string       `yaml:"notify"`
		Tab         map[string]any `yaml:"tab"`
		Storage     map[string]any `yaml:"storage"`
		Requests    bool           `yaml:"requests"`
		Usage       bool           `yaml:"usage"`
		Workers     map[string]struct {
			Command []string       `yaml:"command"`
			Max     int            `yaml:"max"`
			Limits  map[string]any `yaml:"limits"`
			Shm     string         `yaml:"shm"`
			Tmpfs   string         `yaml:"tmpfs"`
		} `yaml:"workers"`
		Tunnel struct {
			KillSwitch bool `yaml:"kill_switch"`
		} `yaml:"tunnel"`
		Limits map[string]any `yaml:"limits"`
	}
	dec := yaml.NewDecoder(bytesReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("hub-module.yaml: %v", err)
	}
	if m.ID != "browser" || !m.PersonDel || !m.Requests || !m.Usage || !m.Tunnel.KillSwitch ||
		len(m.Notify) != 1 || m.Notify[0] != "alert" || m.Storage["volume"] != true {
		t.Fatalf("manifest: %+v", m)
	}
	wk, ok := m.Workers["browser"]
	if !ok || len(wk.Command) != 1 || wk.Command[0] != "/app/worker" || wk.Max < 1 || wk.Max > 16 {
		t.Fatalf("workers: %+v", m.Workers)
	}
	return m.Tools
}
