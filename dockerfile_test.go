package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseDockerfileStages(t *testing.T) {
	input := `# dockerfile
FROM --platform=${BUILDPLATFORM} golang:1.26 AS build
FROM build AS package
COPY --from=build /foo /bar
COPY --from=ghcr.io/katbyte/embyfin-mcp:v0.10.2 /foo /bar
COPY --from ghcr.io/katbyte/embyfin-mcp:v0.10.2 /foo /bar
FROM scratch
COPY --from=0 /src /dest
FROM python:3.11-slim
`
	deps := parseDockerfile(input)
	if len(deps) != 4 {
		t.Fatalf("want 4 dependencies, got %#v", deps)
	}
	for i, want := range []string{"golang:1.26", "ghcr.io/katbyte/embyfin-mcp:v0.10.2", "ghcr.io/katbyte/embyfin-mcp:v0.10.2", "python:3.11-slim"} {
		if deps[i].Image != want {
			t.Fatalf("dep %d = %#v", i, deps[i])
		}
	}
	patch, err := patchDockerfile(input, deps, map[string]Update{
		"golang:1.26":                         {Target: "1.27"},
		"ghcr.io/katbyte/embyfin-mcp:v0.10.2": {Target: "v0.11.0"},
		"python:3.11-slim":                    {Target: "3.14-slim"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"FROM --platform=${BUILDPLATFORM} golang:1.27 AS build", "COPY --from=build /foo /bar", "COPY --from=ghcr.io/katbyte/embyfin-mcp:v0.11.0", "COPY --from ghcr.io/katbyte/embyfin-mcp:v0.11.0", "FROM python:3.14-slim"} {
		if !strings.Contains(patch, want) {
			t.Fatalf("missing %q in %s", want, patch)
		}
	}
}
func TestVersionTagSelection(t *testing.T) {
	cases := []struct {
		Current string
		Tags    []string
		Want    string
		Kind    string
	}{
		{"1.26", []string{"1.26", "1.26.9", "1.27", "2.0", "2.0-rc1"}, "2.0", "major"},
		{"3.11-slim", []string{"3.14", "3.13-slim", "3.14.1-slim", "3.14-slim-bullseye"}, "3.14.1-slim", "minor"},
		{"v0.10.2", []string{"0.12.0", "v0.11.0", "v0.10.3"}, "v0.11.0", "minor"},
		{"latest", []string{"1.2.0"}, "", ""},
		{"1.27", []string{"1.26.3", "1.27"}, "", ""},
	}
	for _, tc := range cases {
		got, kind := latestCompatibleTag(tc.Current, tc.Tags)
		if got != tc.Want || kind != tc.Kind {
			t.Errorf("%s got %s (%s), want %s (%s)", tc.Current, got, kind, tc.Want, tc.Kind)
		}
	}
}
func TestComposeDockerfileBuildContextAndSafety(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "app"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "app", "Dockerfile.custom")
	if err := os.WriteFile(path, []byte("FROM python:3.11-slim\n"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"context": "app", "dockerfile": "Dockerfile.custom"})
	resolved, err := composeDockerfile(root, raw)
	if err != nil || resolved != path {
		t.Fatalf("%q %v", resolved, err)
	}
	other, _ := json.Marshal(map[string]string{"context": "..", "dockerfile": "Dockerfile"})
	if _, err = composeDockerfile(root, other); err == nil {
		t.Fatal("should not read Dockerfile outside project")
	}
}
func TestBuildUpgradeDryRunDoesNotBuild(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "zimi-mcp")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "compose.yml"), []byte("services:\n  app:\n    build: .\n    image: local:zimi\n"), 0600)
	_ = os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM python:3.11-slim\n"), 0600)
	oldCmd, oldStdout, oldCfg := command, stdout, cfg
	defer func() { command, stdout, cfg = oldCmd, oldStdout, oldCfg }()
	command = func(_ string, args ...string) ([]byte, error) {
		if args[0] != "docker" || args[1] != "compose" || args[2] != "-f" || args[4] != "config" {
			t.Fatalf("unexpected command %v", args)
		}
		return []byte(`{"name":"zimi-mcp","services":{"app":{"image":"local:zimi","build":{"context":"` + dir + `","dockerfile":"Dockerfile"}}}}`), nil
	}
	cfg = Config{ProjectsDir: root, StateDir: filepath.Join(root, "state")}
	_ = writeJSON(cachePath(), Cache{Updates: map[string]Update{}, BuildUpdates: map[string]Update{"python:3.11-slim": {Image: "python:3.11-slim", Available: true, Target: "3.12-slim", Type: "minor"}}})
	var output strings.Builder
	stdout = &output
	if err := upgrade([]string{"zimi-mcp", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Build upgrade zimi-mcp/app [FROM]: 3.11-slim -> 3.12-slim") {
		t.Fatal(output.String())
	}
	b, _ := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	if !strings.Contains(string(b), "3.11-slim") {
		t.Fatal("dry run changed Dockerfile")
	}
}
