package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCupBoolean(t *testing.T) {
	updates, err := cupUpdate(strings.NewReader(`{"images":{"a:1":false,"b:1":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !updates["a:1"].Available || updates["b:1"].Available {
		t.Fatal(updates)
	}
}
func TestCupStructured(t *testing.T) {
	updates, err := cupUpdate(strings.NewReader(`{"images":{"a:1":{"update_available":true,"latest_version":"2"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !updates["a:1"].Available || updates["a:1"].Target != "2" {
		t.Fatal(updates)
	}
}
func TestCupMalformed(t *testing.T) {
	for _, s := range []string{`{}`, `{"images":{"x":123}}`, `bad`} {
		if _, err := cupUpdate(strings.NewReader(s)); err == nil {
			t.Fatalf("accepted %s", s)
		}
	}
}
func TestImageRepository(t *testing.T) {
	cases := map[string]string{"nginx:1": "nginx", "ghcr.io/a/b:1": "ghcr.io/a/b", "registry:5000/app:2": "registry:5000/app", "app@sha256:abc": "app"}
	for input, expected := range cases {
		if actual := repository(input); actual != expected {
			t.Fatalf("%s: %s", input, actual)
		}
	}
}
func TestPatchImage(t *testing.T) {
	source := "name: sample\nservices:\n  api:\n    image: 'ghcr.io/foo/api:1'\n    environment:\n      URL: example\n  db:\n    image: postgres:15\n"
	got, err := patchImage(source, "api", "ghcr.io/foo/api:1", "ghcr.io/foo/api:2")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "image: 'ghcr.io/foo/api:2'") || !strings.Contains(got, "image: postgres:15") {
		t.Fatal(got)
	}
	if _, err = patchImage(source, "api", "bad", "good"); err == nil {
		t.Fatal("expected mismatched tag rejection")
	}
}
func TestComposeProjects(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yml"), []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := command
	defer func() { command = old }()
	command = func(_ string, args ...string) ([]byte, error) {
		if len(args) < 4 || args[0] != "docker" {
			t.Fatalf("args %v", args)
		}
		return []byte(`{"name":"a","services":{"app":{"image":"image:1"}}}`), nil
	}
	cfg.ProjectsDir = root
	ps, err := projects()
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || ps[0].Services[0].Image != "image:1" {
		t.Fatal(ps)
	}
}
func TestStateRoundtrip(t *testing.T) {
	cfg.StateDir = t.TempDir()
	s := State{Held: map[string]bool{"kept": true}}
	if err := writeJSON(statePath(), s); err != nil {
		t.Fatal(err)
	}
	got, err := loadState()
	if err != nil || !got.Held["kept"] {
		t.Fatalf("%v %v", got, err)
	}
	b, err := os.ReadFile(statePath())
	if err != nil {
		t.Fatal(err)
	}
	var decoded State
	if err = json.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
}
func TestDefaultEnvOverrides(t *testing.T) {
	t.Setenv("WHALE_CONFIG", filepath.Join(t.TempDir(), "no-config.json"))
	t.Setenv("WHALE_PROJECTS_DIR", "/tmp/special-projects")
	if err := loadConfig(); err != nil {
		t.Fatal(err)
	}
	if cfg.ProjectsDir != "/tmp/special-projects" {
		t.Fatal(cfg.ProjectsDir)
	}
}