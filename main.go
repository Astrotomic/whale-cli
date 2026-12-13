package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

var version = "dev"

type Config struct {
	ProjectsDir string   `json:"projects_dir"`
	CupURL      string   `json:"cup_url"`
	StateDir    string   `json:"state_dir"`
	LocalImages []string `json:"local_images"`
}
type Service struct {
	Name         string            `json:"name"`
	Image        string            `json:"image"`
	Local        bool              `json:"local,omitempty"`
	Dockerfile   string            `json:"dockerfile,omitempty"`
	Dependencies []BuildDependency `json:"dependencies,omitempty"`
}
type Project struct {
	Name     string    `json:"name"`
	Dir      string    `json:"dir"`
	Services []Service `json:"services"`
}
type Update struct {
	Image     string `json:"image"`
	Available bool   `json:"available"`
	Target    string `json:"target,omitempty"`
	Type      string `json:"type,omitempty"`
	Unknown   bool   `json:"unknown,omitempty"`
}
type Cache struct {
	CheckedAt    time.Time         `json:"checked_at"`
	Updates      map[string]Update `json:"updates"`
	BuildUpdates map[string]Update `json:"build_updates,omitempty"`
}
type State struct {
	Held map[string]bool `json:"held"`
}

var cfg Config
var command = runCommand
var stdin io.Reader = os.Stdin
var stdout io.Writer = os.Stdout

func runCommand(dir string, args ...string) ([]byte, error) {
	c := exec.Command(args[0], args[1:]...)
	c.Dir = dir
	return c.CombinedOutput()
}
func execute(dir string, args ...string) error {
	b, e := command(dir, args...)
	if e != nil {
		return fmt.Errorf("%s: %w\n%s", strings.Join(args, " "), e, strings.TrimSpace(string(b)))
	}
	return nil
}
func homePath(path string) string { h, _ := os.UserHomeDir(); return filepath.Join(h, path) }
func defaults() Config {
	return Config{ProjectsDir: homePath("projects"), StateDir: homePath(".local/state/whale")}
}
func configPath() string {
	if v := os.Getenv("WHALE_CONFIG"); v != "" {
		return v
	}
	return homePath(".config/whale/config.json")
}
func loadConfig() error {
	cfg = defaults()
	b, e := os.ReadFile(configPath())
	if e == nil {
		if err := json.Unmarshal(b, &cfg); err != nil {
			return err
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if v := os.Getenv("WHALE_PROJECTS_DIR"); v != "" {
		cfg.ProjectsDir = v
	}
	if v := os.Getenv("WHALE_CUP_URL"); v != "" {
		cfg.CupURL = v
	}
	if v := os.Getenv("WHALE_STATE_DIR"); v != "" {
		cfg.StateDir = v
	}
	if cfg.ProjectsDir == "" || cfg.StateDir == "" {
		return errors.New("configuration paths must not be empty")
	}
	return nil
}

func writeJSON(path string, value any) error {
	b, e := json.MarshalIndent(value, "", "  ")
	if e != nil {
		return e
	}
	if e = os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return e
	}
	tmp, e := os.CreateTemp(filepath.Dir(path), ".whale-*")
	if e != nil {
		return e
	}
	defer os.Remove(tmp.Name())
	if e = tmp.Chmod(0600); e != nil {
		tmp.Close()
		return e
	}
	if _, e = tmp.Write(append(b, '\n')); e != nil {
		tmp.Close()
		return e
	}
	if e = tmp.Close(); e != nil {
		return e
	}
	return os.Rename(tmp.Name(), path)
}
func readJSON(path string, v any) error {
	b, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, v)
}
func composeProject(dir string) (Project, error) {
	p := Project{Name: filepath.Base(dir), Dir: dir}
	b, e := command(dir, "docker", "compose", "-f", "compose.yml", "config", "--format", "json")
	if e != nil {
		return p, fmt.Errorf("compose config %s: %w (%s)", dir, e, strings.TrimSpace(string(b)))
	}
	var raw struct {
		Name     string `json:"name"`
		Services map[string]struct {
			Image string          `json:"image"`
			Build json.RawMessage `json:"build"`
		} `json:"services"`
	}
	if e = json.Unmarshal(b, &raw); e != nil {
		return p, fmt.Errorf("compose JSON %s: %w", dir, e)
	}
	if raw.Name != "" {
		p.Name = raw.Name
	}
	for name, v := range raw.Services {
		if v.Image != "" || (len(v.Build) > 0 && string(v.Build) != "null") {
			image := v.Image
			if image == "" {
				image = p.Name + "-" + name
			}
			svc := Service{Name: name, Image: image, Local: (len(v.Build) > 0 && string(v.Build) != "null") || localImage(v.Image)}
			if len(v.Build) > 0 && string(v.Build) != "null" {
				path, err := composeDockerfile(dir, v.Build)
				if err != nil {
					return p, fmt.Errorf("%s/%s: %w", p.Name, name, err)
				}
				svc.Dockerfile = path
				if path != "" {
					svc.Dependencies, err = dockerfileDependencies(path)
					if err != nil {
						return p, fmt.Errorf("%s/%s: %w", p.Name, name, err)
					}
				}
			}
			p.Services = append(p.Services, svc)
		}
	}
	sort.Slice(p.Services, func(i, j int) bool { return p.Services[i].Name < p.Services[j].Name })
	return p, nil
}
func localImage(image string) bool {
	for _, ref := range cfg.LocalImages {
		if ref == image || ref == repository(image) {
			return true
		}
	}
	return false
}
func projects() ([]Project, error) {
	dirs, e := os.ReadDir(cfg.ProjectsDir)
	if e != nil {
		return nil, e
	}
	out := []Project{}
	seen := map[string]bool{}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(cfg.ProjectsDir, d.Name())
		if _, err := os.Stat(filepath.Join(dir, "compose.yml")); err != nil {
			continue
		}
		p, err := composeProject(dir)
		if err != nil {
			return nil, err
		}
		if seen[p.Name] {
			return nil, fmt.Errorf("duplicate compose project %q", p.Name)
		}
		seen[p.Name] = true
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
func statePath() string { return filepath.Join(cfg.StateDir, "state.json") }
func cachePath() string { return filepath.Join(cfg.StateDir, "updates.json") }
func loadState() (State, error) {
	s := State{Held: map[string]bool{}}
	e := readJSON(statePath(), &s)
	if errors.Is(e, os.ErrNotExist) {
		return s, nil
	}
	if s.Held == nil {
		s.Held = map[string]bool{}
	}
	return s, e
}
func loadCache() (Cache, error) {
	c := Cache{Updates: map[string]Update{}, BuildUpdates: map[string]Update{}}
	err := readJSON(cachePath(), &c)
	if c.Updates == nil {
		c.Updates = map[string]Update{}
	}
	if c.BuildUpdates == nil {
		c.BuildUpdates = map[string]Update{}
	}
	return c, err
}

// cupUpdate accepts the detailed Cup v3 server response. Unknown results must not
// be interpreted as available upgrades. The deprecated CLI map shape is also accepted.
func cupUpdate(r io.Reader) (map[string]Update, error) {
	var doc struct {
		Images json.RawMessage `json:"images"`
	}
	if err := json.NewDecoder(io.LimitReader(r, 8<<20)).Decode(&doc); err != nil {
		return nil, err
	}
	if len(doc.Images) == 0 {
		return nil, errors.New("Cup response has no images field")
	}
	updates := map[string]Update{}
	switch doc.Images[0] {
	case '[':
		var images []struct {
			Reference string  `json:"reference"`
			Server    *string `json:"server"`
			Result    struct {
				HasUpdate *bool `json:"has_update"`
				Info      struct {
					Type              string `json:"type"`
					NewTag            string `json:"new_tag"`
					VersionUpdateType string `json:"version_update_type"`
				} `json:"info"`
			} `json:"result"`
		}
		if err := json.Unmarshal(doc.Images, &images); err != nil {
			return nil, err
		}
		for _, image := range images {
			if image.Server != nil && *image.Server != "" {
				return nil, fmt.Errorf("Cup reports remote agent %q; Whale requires a local-only Cup endpoint", *image.Server)
			}
			if image.Reference == "" {
				return nil, errors.New("Cup image missing reference")
			}
			u := Update{Image: image.Reference}
			if image.Result.HasUpdate != nil {
				u.Available = *image.Result.HasUpdate
			} else {
				u.Unknown = true
			}
			if u.Available && image.Result.Info.Type == "version" {
				u.Target = image.Result.Info.NewTag
				u.Type = image.Result.Info.VersionUpdateType
			} else if u.Available && image.Result.Info.Type == "digest" {
				u.Type = "digest"
			}
			updates[u.Image] = u
		}
	case '{':
		var images map[string]*bool
		if err := json.Unmarshal(doc.Images, &images); err != nil {
			return nil, err
		}
		for name, available := range images {
			u := Update{Image: name}
			if available != nil {
				u.Available = *available
			} else {
				u.Unknown = true
			}
			updates[name] = u
		}
	default:
		return nil, errors.New("unexpected Cup images type")
	}
	return updates, nil
}

func cupHost() (string, error) {
	if os.Getenv("DOCKER_CONTEXT") == "" && os.Getenv("DOCKER_HOST") != "" {
		return os.Getenv("DOCKER_HOST"), nil
	}
	b, e := command("", "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	if e == nil && strings.TrimSpace(string(b)) != "" {
		host := strings.TrimSpace(string(b))
		if host != "unix:///var/run/docker.sock" || os.Getenv("DOCKER_CONTEXT") != "" {
			return host, nil
		}
		if _, e := os.Stat("/var/run/docker.sock"); e == nil {
			return host, nil
		}
	}
	if os.Getenv("DOCKER_CONTEXT") == "" && os.Getuid() > 0 {
		path := filepath.Join("/run/user", strconv.Itoa(os.Getuid()), "docker.sock")
		if info, e := os.Stat(path); e == nil && info.Mode()&os.ModeSocket != 0 {
			return "unix://" + path, nil
		}
	}
	if e != nil {
		return "", fmt.Errorf("resolve Docker context: %w", e)
	}
	return strings.TrimSpace(string(b)), nil
}
func nativeCup() ([]byte, error) {
	host, e := cupHost()
	if e != nil {
		return nil, e
	}
	if !strings.HasPrefix(host, "unix://") && !strings.HasPrefix(host, "npipe://") {
		return nil, errors.New("native Cup requires a local Docker socket")
	}
	c := exec.Command("cup", "check", "--raw")
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "DOCKER_HOST=") && !strings.HasPrefix(v, "DOCKER_CONTEXT=") {
			c.Env = append(c.Env, v)
		}
	}
	c.Env = append(c.Env, "DOCKER_HOST="+host)
	c.Stderr = os.Stderr
	return c.Output()
}
func update() error {
	var m map[string]Update
	var e error
	if cfg.CupURL == "" {
		b, err := nativeCup()
		if err != nil {
			return fmt.Errorf("cup check --raw: %w", err)
		}
		m, e = cupUpdate(bytes.NewReader(b))
	} else {
		client := http.Client{Timeout: 20 * time.Second}
		resp, err := client.Get(cfg.CupURL)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("Cup returned HTTP %d", resp.StatusCode)
		}
		m, e = cupUpdate(resp.Body)
	}
	if e != nil {
		return e
	}

	ps, err := projects()
	if err != nil {
		return err
	}
	buildUpdates := checkBuildUpdates(ps)
	if e = writeJSON(cachePath(), Cache{CheckedAt: time.Now(), Updates: m, BuildUpdates: buildUpdates}); e != nil {
		return e
	}
	n := 0
	for _, v := range m {
		if v.Available {
			n++
		}
	}
	state, err := loadState()
	if err != nil {
		return err
	}
	services, projects, images := updateCounts(ps, state, m)
	fmt.Fprintf(stdout, "Checked %d images; %d registry updates (Cup).\n%d upgradable services across %d projects (%d unique images).\n", len(m), n, services, projects, images)
	buildCount, buildProjects := buildUpdateCounts(ps, state, buildUpdates)
	fmt.Fprintf(stdout, "Checked %d Dockerfile image references; %d build dependency updates across %d projects.\n", len(buildUpdates), buildCount, buildProjects)
	return nil
}
func updateCounts(ps []Project, state State, m map[string]Update) (int, int, int) {
	n := 0
	projects := map[string]bool{}
	images := map[string]bool{}
	for _, p := range ps {
		for _, svc := range p.Services {
			if !svc.Local && !state.Held[p.Name] && m[svc.Image].Available {
				n++
				projects[p.Name] = true
				images[svc.Image] = true
			}
		}
	}
	return n, len(projects), len(images)
}
func getProject(ps []Project, name string) (Project, error) {
	for _, p := range ps {
		if p.Name == name {
			return p, nil
		}
	}
	return Project{}, fmt.Errorf("project %q not found", name)
}
func imageTag(image string) string {
	if strings.Contains(image, "@") {
		return image[strings.Index(image, "@")+1:]
	}
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[i+1:]
	}
	return "latest"
}
func coloredStatus(status string) string {
	f, ok := stdout.(*os.File)
	if !ok || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return status
	}
	info, e := f.Stat()
	if e != nil || info.Mode()&os.ModeCharDevice == 0 {
		return status
	}
	color := "33"
	switch status {
	case "current":
		color = "32"
	case "major", "error":
		color = "31"
	case "unchecked", "local", "held":
		color = "90"
	}
	return "\xff\x1b[" + color + "m\xff" + status + "\xff\x1b[0m\xff"
}
func list(upgradable bool, verbose ...bool) error {
	ps, e := projects()
	if e != nil {
		return e
	}
	s, e := loadState()
	if e != nil {
		return e
	}
	cache, e := loadCache()
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', tabwriter.StripEscape)
	fmt.Fprintln(w, "PROJECT\tSERVICE\tCURRENT\tAVAILABLE\tSTATUS")
	for _, p := range ps {
		for _, svc := range p.Services {
			u, ok := cache.Updates[svc.Image]
			status, available := "unchecked", "-"
			if svc.Local {
				status = "local"
			} else if ok && u.Unknown {
				status = "error"
			} else if ok {
				status = "current"
				if u.Available {
					status = u.Type
					if status == "" {
						status = "update"
					}
					available = u.Target
					if u.Type == "digest" {
						available = imageTag(svc.Image)
					}
					if available == "" {
						available = "?"
					}
				}
			}
			if s.Held[p.Name] {
				status = "held"
			}
			if !upgradable || (!svc.Local && u.Available && !s.Held[p.Name]) {
				current := imageTag(svc.Image)
				if len(verbose) > 0 && verbose[0] {
					current = svc.Image
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", p.Name, svc.Name, current, available, coloredStatus(status))
			}
			writeBuildDependencies(w, p, svc, cache, upgradable, len(verbose) > 0 && verbose[0], s.Held[p.Name])
		}
	}
	return w.Flush()
}
func setHold(name string, held bool) error {
	ps, e := projects()
	if e != nil {
		return e
	}
	if _, e = getProject(ps, name); e != nil {
		return e
	}
	s, e := loadState()
	if e != nil {
		return e
	}
	if held {
		s.Held[name] = true
	} else {
		delete(s.Held, name)
	}
	if e = writeJSON(statePath(), s); e != nil {
		return e
	}
	fmt.Fprintf(stdout, "%s: hold=%t\n", name, held)
	return nil
}
func isMutable(image string) bool {
	tag := image
	afterSlash := strings.LastIndex(image, "/")
	if i := strings.LastIndex(image, ":"); i > afterSlash {
		tag = image[i+1:]
	} else {
		return true
	}
	return tag == "latest" || tag == "stable" || tag == "main" || tag == "edge"
}
func upgrade(args []string) error {
	f := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	dry := f.Bool("dry-run", false, "preview")
	yes := f.Bool("yes", false, "confirm")
	f.BoolVar(yes, "y", false, "confirm")
	verbose := f.Bool("verbose", false, "full image references")
	target := f.String("to", "", "verified target image for a single-service project")
	// Standard Go flags stop at the first positional argument. Accept the
	// apt-style spelling `whale upgrade kept --dry-run` as documented.
	parsed := make([]string, 0, len(args))
	positionals := make([]string, 0, 1)
	for i := 0; i < len(args); i++ {
		if args[i] == "--to" || args[i] == "-to" {
			if i+1 == len(args) {
				return errors.New("--to requires an image reference")
			}
			parsed = append(parsed, args[i], args[i+1])
			i++
		} else if strings.HasPrefix(args[i], "-") {
			parsed = append(parsed, args[i])
		} else {
			positionals = append(positionals, args[i])
		}
	}
	if e := f.Parse(append(parsed, positionals...)); e != nil {
		return e
	}
	ps, e := projects()
	if e != nil {
		return e
	}
	s, e := loadState()
	if e != nil {
		return e
	}
	cache, e := loadCache()
	if e != nil {
		return fmt.Errorf("run whale update first: %w", e)
	}
	var chosen []Project
	if f.NArg() > 1 {
		return errors.New("usage: whale upgrade [project] [--dry-run] [--yes] [--to IMAGE]")
	}
	if f.NArg() == 1 {
		p, err := getProject(ps, f.Arg(0))
		if err != nil {
			return err
		}
		chosen = []Project{p}
	} else {
		chosen = ps
	}
	if *target != "" && (len(chosen) != 1 || len(chosen[0].Services) != 1) {
		return errors.New("--to requires one single-service project")
	}
	planned, skipped, completed := 0, 0, 0
	reader := bufio.NewReader(stdin)
	for _, p := range chosen {
		if s.Held[p.Name] {
			skipped++
			fmt.Fprintf(stdout, "Skipping held project %s\n", p.Name)
			continue
		}
		var affected []Service
		for _, v := range p.Services {
			if u, ok := cache.Updates[v.Image]; ok && u.Available && !v.Local {
				affected = append(affected, v)
			}
		}
		buildAffected := []Service{}
		for _, v := range p.Services {
			if len(uniqueUpdatedDependencies(v, cache)) > 0 {
				buildAffected = append(buildAffected, v)
			}
		}
		if len(affected) == 0 && len(buildAffected) == 0 {
			continue
		}
		if len(affected)+len(buildAffected) > 1 {
			skipped++
			fmt.Fprintf(stdout, "Skipping %s: multiple affected services require manual upgrade.\n", p.Name)
			continue
		}
		if len(buildAffected) == 1 {
			if *target != "" {
				return errors.New("--to is not supported for Dockerfile dependencies")
			}
			svc := buildAffected[0]
			deps := uniqueUpdatedDependencies(svc, cache)
			if f.NArg() == 0 {
				major := false
				for _, dep := range deps {
					if cache.BuildUpdates[dep.Image].Type == "major" {
						major = true
					}
				}
				if major {
					skipped++
					fmt.Fprintf(stdout, "Skipping %s/%s: major Dockerfile upgrade requires explicit project selection.\n", p.Name, svc.Name)
					continue
				}
			}
			planned++
			for _, dep := range deps {
				u := cache.BuildUpdates[dep.Image]
				oldLabel, newLabel := imageTag(dep.Image), u.Target
				if *verbose {
					oldLabel = dep.Image
					newLabel = repository(dep.Image) + ":" + u.Target
				}
				fmt.Fprintf(stdout, "Build upgrade %s/%s [%s]: %s -> %s\n", p.Name, svc.Name, dep.Kind, oldLabel, newLabel)
			}
			if *dry {
				continue
			}
			if !*yes {
				fmt.Fprint(stdout, "Proceed with rebuild? [y/N] ")
				answer, _ := reader.ReadString('\n')
				if strings.ToLower(strings.TrimSpace(answer)) != "y" {
					skipped++
					fmt.Fprintln(stdout, "Skipped")
					continue
				}
			}
			if e = performBuild(p, svc, deps, cache.BuildUpdates); e != nil {
				return e
			}
			completed++
			for _, dep := range deps {
				u := cache.BuildUpdates[dep.Image]
				next := repository(dep.Image) + ":" + u.Target
				if _, exists := cache.BuildUpdates[next]; !exists {
					cache.BuildUpdates[next] = Update{Image: next}
				}
			}
			if e = writeJSON(cachePath(), cache); e != nil {
				return fmt.Errorf("rebuild succeeded but cache write failed: %w", e)
			}
			continue
		}
		svc := affected[0]
		if f.NArg() == 0 && cache.Updates[svc.Image].Type == "major" {
			skipped++
			fmt.Fprintf(stdout, "Skipping %s/%s: major upgrade requires an explicit project selection.\n", p.Name, svc.Name)
			continue
		}
		next := *target
		if next == "" {
			u := cache.Updates[svc.Image]
			if u.Target != "" {
				if !validTag(u.Target) {
					return fmt.Errorf("Cup supplied invalid target tag %q", u.Target)
				}
				next = repository(svc.Image) + ":" + u.Target
			} else if !strings.Contains(svc.Image, "@") && (u.Type == "digest" || isMutable(svc.Image)) {
				next = svc.Image
			} else {
				skipped++
				fmt.Fprintf(stdout, "Skipping %s/%s: Cup reports update but no target tag. Use --to IMAGE.\n", p.Name, svc.Name)
				continue
			}
		}
		if next != "" && next != svc.Image {
			if strings.Contains(next, "@") || strings.Contains(svc.Image, "@") {
				return errors.New("digest-based image replacements not supported in v0.1")
			}
			if repository(next) != repository(svc.Image) {
				return fmt.Errorf("target image repository differs: %s vs %s", svc.Image, next)
			}
		}
		planned++
		oldLabel, newLabel := imageTag(svc.Image), imageTag(next)
		if *verbose {
			oldLabel, newLabel = svc.Image, next
		}
		if next == svc.Image {
			fmt.Fprintf(stdout, "Upgrade %s/%s: %s (digest refresh)\n", p.Name, svc.Name, oldLabel)
		} else {
			fmt.Fprintf(stdout, "Upgrade %s/%s: %s -> %s\n", p.Name, svc.Name, oldLabel, newLabel)
		}
		if *dry {
			continue
		}
		if !*yes {
			fmt.Fprint(stdout, "Proceed? [y/N] ")
			answer, _ := reader.ReadString('\n')
			if strings.ToLower(strings.TrimSpace(answer)) != "y" {
				skipped++
				fmt.Fprintln(stdout, "Skipped")
				continue
			}
		}
		if e = perform(p, svc, next); e != nil {
			return e
		}
		completed++
		// Keep shared old-image candidates intact; same-tag refreshes need per-service verification.
		if next != svc.Image {
			if _, exists := cache.Updates[next]; !exists {
				cache.Updates[next] = Update{Image: next}
			}
		} else {
			shared := false
			for _, other := range ps {
				for _, v := range other.Services {
					if v.Image == svc.Image && (other.Name != p.Name || v.Name != svc.Name) {
						shared = true
					}
				}
			}
			if !shared {
				cache.Updates[next] = Update{Image: next}
			}
		}
		if e = writeJSON(cachePath(), cache); e != nil {
			return fmt.Errorf("upgrade succeeded but cache write failed: %w", e)
		}
	}
	if *dry {
		fmt.Fprintf(stdout, "%d to upgrade, %d skipped projects.\n", planned, skipped)
	} else {
		fmt.Fprintf(stdout, "%d upgraded, %d skipped.\n", completed, skipped)
	}
	return nil
}
func validTag(tag string) bool {
	if len(tag) == 0 || len(tag) > 128 {
		return false
	}
	for i, r := range tag {
		ok := r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' || (i > 0 && (r == '.' || r == '-'))
		if !ok {
			return false
		}
	}
	return true
}
func repository(img string) string {
	if i := strings.Index(img, "@"); i >= 0 {
		return img[:i]
	}
	if i := strings.LastIndex(img, ":"); i > strings.LastIndex(img, "/") {
		return img[:i]
	}
	return img
}
func patchImage(compose, service, old, next string) (string, error) {
	if old == next {
		return compose, nil
	}
	lines := strings.SplitAfter(compose, "\n")
	inServices := false
	inService := false
	serviceIndent := -1
	rootServiceIndent := -1
	propertyIndent := -1
	found := 0
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if trim == "services:" && indent == 0 {
			inServices = true
			inService = false
			rootServiceIndent = -1
			propertyIndent = -1
			continue
		}
		if inServices && indent == 0 && trim != "" && !strings.HasPrefix(trim, "#") {
			inServices = false
			inService = false
		}
		if !inServices {
			continue
		}
		if rootServiceIndent == -1 && indent > 0 && trim != "" && !strings.HasPrefix(trim, "#") {
			rootServiceIndent = indent
		}
		if strings.HasSuffix(trim, ":") && strings.TrimSuffix(trim, ":") == service && indent == rootServiceIndent {
			inService = true
			serviceIndent = indent
			propertyIndent = -1
			continue
		}
		if inService && trim != "" && indent <= serviceIndent && !strings.HasPrefix(trim, "#") {
			inService = false
		}
		if !inService {
			continue
		}
		if propertyIndent == -1 && indent > serviceIndent && trim != "" && !strings.HasPrefix(trim, "#") {
			propertyIndent = indent
		}
		if indent == propertyIndent && strings.HasPrefix(trim, "image:") {
			value := strings.TrimSpace(strings.TrimPrefix(trim, "image:"))
			quote := ""
			if len(value) >= 2 && ((value[0] == '\'' && value[len(value)-1] == '\'') || (value[0] == '"' && value[len(value)-1] == '"')) {
				quote = value[:1]
				value = value[1 : len(value)-1]
			}
			if value != old {
				return "", fmt.Errorf("compose image %q differs from resolved image %q; edit manually", value, old)
			}
			prefix := line[:strings.Index(line, "image:")]
			end := ""
			if strings.HasSuffix(line, "\n") {
				end = "\n"
			}
			lines[i] = prefix + "image: " + quote + next + quote + end
			found++
		}
	}
	if found != 1 {
		return "", fmt.Errorf("expected one literal image declaration for service %q, found %d", service, found)
	}
	return strings.Join(lines, ""), nil
}
func perform(p Project, svc Service, target string) error {
	file := filepath.Join(p.Dir, "compose.yml")
	original, e := os.ReadFile(file)
	if e != nil {
		return e
	}
	updated, e := patchImage(string(original), svc.Name, svc.Image, target)
	if e != nil {
		return e
	}
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	backup := filepath.Join(cfg.StateDir, "rollback", p.Name, stamp+".compose.yml")
	if e = os.MkdirAll(filepath.Dir(backup), 0700); e != nil {
		return e
	}
	oldID, e := imageID(svc.Image)
	if e != nil {
		return e
	}
	if e = os.WriteFile(backup+".image-id", []byte(oldID+"\n"), 0600); e != nil {
		return e
	}
	if e = os.WriteFile(backup, original, 0600); e != nil {
		return e
	}
	if updated != string(original) {
		if e = os.WriteFile(file, []byte(updated), 0600); e != nil {
			return e
		}
	}
	restore := func() {
		if updated != string(original) {
			_ = os.WriteFile(file, original, 0600)
		}
	}
	if e = execute(p.Dir, "docker", "compose", "-f", "compose.yml", "config", "-q"); e != nil {
		restore()
		return e
	}
	if e = execute(p.Dir, "docker", "compose", "-f", "compose.yml", "pull", svc.Name); e != nil {
		restore()
		return e
	}
	if e = execute(p.Dir, "docker", "compose", "-f", "compose.yml", "up", "-d", "--wait", "--no-deps", svc.Name); e != nil {
		return fmt.Errorf("upgrade failed; previous config saved at %s; data was NOT rolled back: %w", backup, e)
	}
	fmt.Fprintf(stdout, "Upgraded %s/%s (config backup: %s)\n", p.Name, svc.Name, backup)
	return nil
}

// Inspect exact image IDs, not tags, because mutable tags can move.
func imageID(ref string) (string, error) {
	b, e := command("", "docker", "image", "inspect", "--format", "{{.Id}}", ref)
	if e != nil {
		return "", fmt.Errorf("inspect %s: %w", ref, e)
	}
	id := strings.TrimSpace(string(b))
	if !strings.HasPrefix(id, "sha256:") {
		return "", fmt.Errorf("invalid image ID for %s", ref)
	}
	return id, nil
}
func cleanupCandidates() ([]string, error) {
	protected := map[string]bool{}
	ps, e := projects()
	if e != nil {
		return nil, e
	}
	for _, p := range ps {
		for _, svc := range p.Services {
			id, e := imageID(svc.Image)
			if e != nil {
				return nil, e
			}
			protected[id] = true
		}
	}
	b, e := command("", "docker", "ps", "-aq")
	if e != nil {
		return nil, e
	}
	for _, c := range strings.Fields(string(b)) {
		b, e := command("", "docker", "container", "inspect", "--format", "{{.Image}}", c)
		if e != nil {
			return nil, e
		}
		protected[strings.TrimSpace(string(b))] = true
	}
	root := filepath.Join(cfg.StateDir, "rollback")
	e = filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() || !strings.HasSuffix(path, ".compose.yml") {
			return nil
		}
		b, e := os.ReadFile(path + ".image-id")
		if e != nil {
			return fmt.Errorf("cleanup blocked: legacy or incomplete rollback backup %s has no recorded image ID", path)
		}
		id := strings.TrimSpace(string(b))
		if !strings.HasPrefix(id, "sha256:") {
			return fmt.Errorf("invalid rollback image ID: %s", path)
		}
		protected[id] = true
		return nil
	})
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	b, e = command("", "docker", "image", "ls", "--no-trunc", "--format", "{{.ID}}")
	if e != nil {
		return nil, e
	}
	seen := map[string]bool{}
	var out []string
	for _, id := range strings.Fields(string(b)) {
		if !strings.HasPrefix(id, "sha256:") {
			return nil, fmt.Errorf("invalid image ID %s", id)
		}
		if !protected[id] && !seen[id] {
			out = append(out, id)
			seen[id] = true
		}
	}
	sort.Strings(out)
	return out, nil
}
func autoremove(args []string) error {
	f := flag.NewFlagSet("autoremove", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	yes := f.Bool("yes", false, "confirm")
	f.BoolVar(yes, "y", false, "confirm")
	dry := f.Bool("dry-run", false, "preview")
	if e := f.Parse(args); e != nil {
		return e
	}
	if f.NArg() != 0 {
		return errors.New("autoremove takes no arguments")
	}
	ids, e := cleanupCandidates()
	if e != nil {
		return e
	}
	images, e := cleanupDetails(ids)
	if e != nil {
		return e
	}
	printCleanupImages(stdout, images)
	if *dry || len(ids) == 0 {
		return nil
	}
	if !*yes {
		fmt.Fprint(stdout, "Remove these images? [y/N] ")
		s, _ := bufio.NewReader(stdin).ReadString('\n')
		if strings.ToLower(strings.TrimSpace(s)) != "y" {
			return nil
		}
	}
	fresh, e := cleanupCandidates()
	if e != nil {
		return e
	}
	allowed := map[string]bool{}
	for _, id := range fresh {
		allowed[id] = true
	}
	for _, id := range ids {
		if allowed[id] {
			if e := execute("", "docker", "image", "rm", id); e != nil {
				return e
			}
		}
	}
	return nil
}
func main() {
	if e := loadConfig(); e != nil {
		fmt.Fprintln(os.Stderr, "whale:", e)
		os.Exit(1)
	}
	if len(os.Args) < 2 {
		usage()
		return
	}
	var err error
	switch os.Args[1] {
	case "version", "--version":
		fmt.Fprintln(stdout, "whale", version)
	case "update":
		err = update()
	case "list":
		f := flag.NewFlagSet("list", flag.ContinueOnError)
		up := f.Bool("upgradable", false, "updates only")
		verbose := f.Bool("verbose", false, "full image references")
		if err = f.Parse(os.Args[2:]); err == nil {
			if f.NArg() != 0 {
				err = errors.New("unexpected list arguments")
			} else {
				err = list(*up, *verbose)
			}
		}
	case "hold", "unhold":
		if len(os.Args) != 3 {
			err = errors.New("expected project name")
		} else {
			err = setHold(os.Args[2], os.Args[1] == "hold")
		}
	case "upgrade":
		err = upgrade(os.Args[2:])
	case "autoremove":
		err = autoremove(os.Args[2:])
	case "help", "--help", "-h":
		usage()
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "whale:", err)
		os.Exit(1)
	}
}
func usage() {
	fmt.Fprint(stdout, "Whale — Docker Compose package manager\n\nCommands:\n  update                 Run Cup and cache results\n  list [--upgradable] [--verbose]    List Compose services and update status\n  upgrade [project] [--dry-run] [--yes] [--to IMAGE]\n  hold PROJECT           Prevent project upgrades\n  unhold PROJECT         Allow project upgrades\n  autoremove [--dry-run] [--yes]\n  version\n\nConfiguration: ~/.config/whale/config.json\n")
}
