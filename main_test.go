package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCupBoolean(t *testing.T) {
	updates, err := cupUpdate(strings.NewReader(`{"images":{"a:1":true,"b:1":false}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !updates["a:1"].Available || updates["b:1"].Available {
		t.Fatal(updates)
	}
}
func TestCupStructured(t *testing.T) {
	updates, err := cupUpdate(strings.NewReader(`{"images":[{"reference":"ghcr.io/a/b:1.0","result":{"has_update":true,"info":{"type":"version","new_tag":"1.1","version_update_type":"minor"}}},{"reference":"postgres:15","result":{"has_update":false,"info":{}}},{"reference":"unknown:1","result":{"has_update":null,"info":{}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !updates["ghcr.io/a/b:1.0"].Available || updates["ghcr.io/a/b:1.0"].Target != "1.1" || updates["postgres:15"].Available || updates["unknown:1"].Available {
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

func TestValidTag(t *testing.T) {
	for _, tag := range []string{"1.2.3", "v1.2.3", "1.0-rc.1", "stable"} {
		if !validTag(tag) {
			t.Fatal(tag)
		}
	}
	for _, tag := range []string{"", "@sha256:a", "x/y", ":evil", "bad tag"} {
		if validTag(tag) {
			t.Fatal(tag)
		}
	}
}
func TestCupUnknown(t *testing.T) {
	updates, err := cupUpdate(strings.NewReader(`{"images":[{"reference":"unknown:1","result":{"has_update":null,"info":{}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !updates["unknown:1"].Unknown {
		t.Fatal(updates)
	}
}

func TestUpgradeDryRunWithTrailingFlag(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "kept")
	if err := os.MkdirAll(projectDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "compose.yml"), []byte("services:\n  app:\n    image: ghcr.io/example/app:1.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oldCommand, oldOutput, oldConfig := command, stdout, cfg
	defer func() { command, stdout, cfg = oldCommand, oldOutput, oldConfig }()
	command = func(_ string, args ...string) ([]byte, error) {
		return []byte(`{"name":"kept","services":{"app":{"image":"ghcr.io/example/app:1.0"}}}`), nil
	}
	cfg = Config{ProjectsDir: root, StateDir: filepath.Join(root, "state")}
	if err := writeJSON(cachePath(), Cache{Updates: map[string]Update{"ghcr.io/example/app:1.0": {Image: "ghcr.io/example/app:1.0", Available: true, Target: "1.1", Type: "minor"}}}); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	stdout = &output
	if err := upgrade([]string{"kept", "--dry-run", "--verbose"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "ghcr.io/example/app:1.0 -> ghcr.io/example/app:1.1") {
		t.Fatal(output.String())
	}
	if b, _ := os.ReadFile(filepath.Join(projectDir, "compose.yml")); strings.Contains(string(b), "1.1") {
		t.Fatal("dry-run changed compose")
	}
}
func TestCupRejectsRemoteAgent(t *testing.T) {
	_, err := cupUpdate(strings.NewReader(`{"images":[{"reference":"postgres:15","server":"remote1","result":{"has_update":true,"info":{"type":"version","new_tag":"16"}}}]}`))
	if err == nil {
		t.Fatal("accepted remote agent result")
	}
}
func TestPatchImageIgnoresNestedKeys(t *testing.T) {
	source := "services:\n  app:\n    environment:\n      image: not-an-image\n    image: ghcr.io/example/app:1\n"
	out, err := patchImage(source, "app", "ghcr.io/example/app:1", "ghcr.io/example/app:2")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "image: not-an-image") || !strings.Contains(out, "image: ghcr.io/example/app:2") {
		t.Fatal(out)
	}
}

func TestCupMandarineFixture(t *testing.T) {
	f, e := os.Open("testdata/cup-3.6.json")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	u, e := cupUpdate(f)
	if e != nil {
		t.Fatal(e)
	}
	if len(u) != 30 || u["dangahagan/shelf:0.116.0"].Target != "0.127.4" || u["lscr.io/linuxserver/ombi:4.53.10"].Type != "digest" || !u["example-local:0.2-dev"].Unknown {
		t.Fatal(u)
	}
}

func TestUpdateCountsShared(t *testing.T) {
	ps := []Project{{Name: "a", Services: []Service{{Image: "x:1"}}}, {Name: "b", Services: []Service{{Image: "x:1"}, {Image: "y:1", Local: true}}}}
	n, p, i := updateCounts(ps, State{}, map[string]Update{"x:1": {Available: true}, "y:1": {Available: true}})
	if n != 2 || p != 2 || i != 1 {
		t.Fatal(n, p, i)
	}
}
func TestLocalImageConfig(t *testing.T) {
	old := cfg
	defer func() { cfg = old }()
	cfg.LocalImages = []string{"bambus-auth", "example:1"}
	if !localImage("bambus-auth:0.2-dev") || !localImage("example:1") || localImage("example:2") {
		t.Fatal("local matching")
	}
}

func TestCleanupReadablePreview(t *testing.T) {
	var out strings.Builder
	printCleanupImages(&out, []cleanupImage{
		{ID: "sha256:1234567890123456", RepoTags: []string{"repo:v1", "repo:old"}, Size: 1500000000},
		{ID: "sha256:abcdef1234567890", Size: 500000000},
	})
	for _, want := range []string{"repo:old, repo:v1", "<dangling>", "123456789012", "2 unused images", "2.00 GB", "shared layers"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %s", want, out.String())
		}
	}
}
