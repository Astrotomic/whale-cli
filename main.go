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
	"strings"
	"time"
)

var version = "dev"

type Config struct {
	ProjectsDir string `json:"projects_dir"`
	CupURL      string `json:"cup_url"`
	StateDir    string `json:"state_dir"`
}
type Service struct {
	Name  string `json:"name"`
	Image string `json:"image"`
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
}
type Cache struct {
	CheckedAt time.Time         `json:"checked_at"`
	Updates   map[string]Update `json:"updates"`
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
	return Config{ProjectsDir: homePath("projects"), CupURL: "http://127.0.0.1:8000/api/v3/json", StateDir: homePath(".local/state/whale")}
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
	if cfg.ProjectsDir == "" || cfg.StateDir == "" || cfg.CupURL == "" {
		return errors.New("configuration paths and Cup URL must not be empty")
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
			Image string `json:"image"`
		} `json:"services"`
	}
	if e = json.Unmarshal(b, &raw); e != nil {
		return p, fmt.Errorf("compose JSON %s: %w", dir, e)
	}
	if raw.Name != "" {
		p.Name = raw.Name
	}
	for name, v := range raw.Services {
		if v.Image != "" {
			p.Services = append(p.Services, Service{name, v.Image})
		}
	}
	sort.Slice(p.Services, func(i, j int) bool { return p.Services[i].Name < p.Services[j].Name })
	return p, nil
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
	c := Cache{Updates: map[string]Update{}}
	return c, readJSON(cachePath(), &c)
}
func cupUpdate(r io.Reader) (map[string]Update, error) {
	var doc struct {
		Images map[string]json.RawMessage `json:"images"`
		Data   map[string]json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(r, 8<<20)).Decode(&doc); err != nil {
		return nil, err
	}
	images := doc.Images
	if len(images) == 0 {
		images = doc.Data
	}
	if images == nil {
		return nil, errors.New("Cup response has no images/data object")
	}
	updates := map[string]Update{}
	for name, raw := range images {
		u := Update{Image: name}
		var b bool
		if json.Unmarshal(raw, &b) == nil {
			u.Available = !b
			updates[name] = u
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return nil, fmt.Errorf("unknown Cup entry for %s", name)
		}
		for _, key := range []string{"update_available", "has_update", "updateAvailable"} {
			if v, ok := obj[key]; ok {
				json.Unmarshal(v, &u.Available)
			}
		}
		for _, key := range []string{"target", "latest_version", "latestVersion"} {
			if v, ok := obj[key]; ok {
				json.Unmarshal(v, &u.Target)
			}
		}
		for _, key := range []string{"type", "update_type"} {
			if v, ok := obj[key]; ok {
				json.Unmarshal(v, &u.Type)
			}
		}
		if v, ok := obj["status"]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil {
				u.Available = u.Available || strings.Contains(strings.ToLower(s), "update")
			}
		}
		updates[name] = u
	}
	return updates, nil
}
func update() error {
	client := http.Client{Timeout: 20 * time.Second}
	resp, e := client.Get(cfg.CupURL)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("Cup returned HTTP %d", resp.StatusCode)
	}
	m, e := cupUpdate(resp.Body)
	if e != nil {
		return e
	}
	if e = writeJSON(cachePath(), Cache{CheckedAt: time.Now(), Updates: m}); e != nil {
		return e
	}
	n := 0
	for _, v := range m {
		if v.Available {
			n++
		}
	}
	fmt.Fprintf(stdout, "Checked %d images; %d updates available (Cup).\n", len(m), n)
	return nil
}
func getProject(ps []Project, name string) (Project, error) {
	for _, p := range ps {
		if p.Name == name {
			return p, nil
		}
	}
	return Project{}, fmt.Errorf("project %q not found", name)
}
func list(upgradable bool) error {
	ps, e := projects()
	if e != nil {
		return e
	}
	s, e := loadState()
	if e != nil {
		return e
	}
	cache, _ := loadCache()
	fmt.Fprintln(stdout, "PROJECT\tSERVICE\tIMAGE\tSTATUS")
	for _, p := range ps {
		for _, svc := range p.Services {
			u, ok := cache.Updates[svc.Image]
			status := "unknown"
			if ok {
				if u.Available {
					status = "upgradable"
				} else {
					status = "current"
				}
			}
			if s.Held[p.Name] {
				status = "held"
			}
			if upgradable && (!ok || !u.Available) {
				continue
			}
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", p.Name, svc.Name, svc.Image, status)
		}
	}
	return nil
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
	target := f.String("to", "", "verified target image for a single-service project")
	if e := f.Parse(args); e != nil {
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
	for _, p := range chosen {
		if s.Held[p.Name] {
			fmt.Fprintf(stdout, "Skipping held project %s\n", p.Name)
			continue
		}
		var affected []Service
		for _, v := range p.Services {
			if u, ok := cache.Updates[v.Image]; ok && u.Available {
				affected = append(affected, v)
			}
		}
		if len(affected) == 0 {
			continue
		}
		if len(affected) > 1 {
			return fmt.Errorf("%s: multiple services require explicit separate upgrades (not supported in v0.1)", p.Name)
		}
		svc := affected[0]
		next := *target
		if next == "" {
			if isMutable(svc.Image) {
				next = svc.Image
			} else {
				fmt.Fprintf(stdout, "Skipping %s/%s: Cup reports update but no verified target. Use --to IMAGE.\n", p.Name, svc.Name)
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
		fmt.Fprintf(stdout, "Upgrade %s/%s: %s -> %s\n", p.Name, svc.Name, svc.Image, next)
		if *dry {
			continue
		}
		if !*yes {
			fmt.Fprint(stdout, "Proceed? [y/N] ")
			reader := bufio.NewReader(stdin)
			answer, _ := reader.ReadString('\n')
			if strings.ToLower(strings.TrimSpace(answer)) != "y" {
				fmt.Fprintln(stdout, "Skipped")
				continue
			}
		}
		if e = perform(p, svc, next); e != nil {
			return e
		}
	}
	return nil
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
	found := 0
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if trim == "services:" && indent == 0 {
			inServices = true
			inService = false
			continue
		}
		if inServices && indent == 0 && trim != "" && !strings.HasPrefix(trim, "#") {
			inServices = false
			inService = false
		}
		if !inServices {
			continue
		}
		if strings.HasSuffix(trim, ":") && strings.TrimSuffix(trim, ":") == service && indent > 0 {
			inService = true
			serviceIndent = indent
			continue
		}
		if inService && trim != "" && indent <= serviceIndent && !strings.HasPrefix(trim, "#") {
			inService = false
		}
		if !inService {
			continue
		}
		if strings.HasPrefix(trim, "image:") {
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
func autoremove(args []string) error {
	f := flag.NewFlagSet("autoremove", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	yes := f.Bool("yes", false, "confirm")
	dry := f.Bool("dry-run", false, "preview")
	if e := f.Parse(args); e != nil {
		return e
	}
	if f.NArg() != 0 {
		return errors.New("autoremove takes no arguments")
	}
	fmt.Fprintln(stdout, "Conservative cleanup: only dangling images. Tagged unused images and volumes are preserved.")
	if *dry {
		return nil
	}
	if !*yes {
		fmt.Fprint(stdout, "Prune dangling images? [y/N] ")
		reader := bufio.NewReader(stdin)
		s, _ := reader.ReadString('\n')
		if strings.ToLower(strings.TrimSpace(s)) != "y" {
			return nil
		}
	}
	b, e := command("", "docker", "image", "prune", "-f")
	if e != nil {
		return fmt.Errorf("docker image prune: %w (%s)", e, bytes.TrimSpace(b))
	}
	fmt.Fprint(stdout, string(b))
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
		err = list(len(os.Args) > 2 && os.Args[2] == "--upgradable")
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
	fmt.Fprint(stdout, "Whale — Docker Compose package manager\n\nCommands:\n  update                 Read Cup update API and cache results\n  list [--upgradable]    List Compose services and update status\n  upgrade [project] [--dry-run] [--yes] [--to IMAGE]\n  hold PROJECT           Prevent project upgrades\n  unhold PROJECT         Allow project upgrades\n  autoremove [--dry-run] [--yes]\n  version\n\nConfiguration: ~/.config/whale/config.json\n")
}