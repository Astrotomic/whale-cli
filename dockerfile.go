package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DockerfileVersion only examines literal, pinned FROM and external COPY --from
// image references. ARG interpolation, remote build contexts and digests are
// deliberately not rewritten.
type BuildDependency struct {
	Line  int    `json:"line"`
	Kind  string `json:"kind"`
	Image string `json:"image"`
}

var versionTag = regexp.MustCompile(`^(v?)([0-9]+(?:\.[0-9]+){0,2})(-[a-zA-Z][a-zA-Z0-9._-]*)?$`)
var authAttribute = regexp.MustCompile(`([a-zA-Z_]+)="([^"]*)"`)

func parseVersionTag(tag string) ([3]int, string, string, bool) {
	var parts [3]int
	m := versionTag.FindStringSubmatch(tag)
	if m == nil {
		return parts, "", "", false
	}
	for i, v := range strings.Split(m[2], ".") {
		n, err := strconv.Atoi(v)
		if err != nil || n > 1000000 {
			return parts, "", "", false
		}
		parts[i] = n
	}
	return parts, m[1], m[3], true
}
func betterVersion(a, b [3]int) bool {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}
func latestCompatibleTag(current string, tags []string) (string, string) {
	v, prefix, suffix, ok := parseVersionTag(current)
	if !ok {
		return "", ""
	}
	best, bestVersion := "", v
	for _, tag := range tags {
		t, p, s, valid := parseVersionTag(tag)
		if !valid || p != prefix || s != suffix || !betterVersion(t, bestVersion) {
			continue
		}
		best, bestVersion = tag, t
	}
	if best == "" {
		return "", ""
	}
	kind := "patch"
	if bestVersion[0] != v[0] {
		kind = "major"
	} else if bestVersion[1] != v[1] {
		kind = "minor"
	}
	return best, kind
}
func externalImage(token string, stages map[string]bool) bool {
	if token == "" || token == "scratch" || strings.ContainsAny(token, "$@") {
		return false
	}
	if stages[strings.ToLower(token)] {
		return false
	}
	if _, err := strconv.Atoi(token); err == nil {
		return false
	}
	if !validTag(imageTag(token)) || !strings.Contains(token, ":") || repository(token) == "" {
		return false
	}
	return true
}
func parseDockerfile(body string) []BuildDependency {
	lines := strings.Split(body, "\n")
	stages := map[string]bool{}
	deps := []BuildDependency{}
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		fields := strings.Fields(trim)
		if len(fields) < 2 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			k := 1
			for k < len(fields) && strings.HasPrefix(fields[k], "--") {
				k++
			}
			if k >= len(fields) {
				continue
			}
			ref := fields[k]
			if externalImage(ref, stages) {
				deps = append(deps, BuildDependency{Line: i, Kind: "FROM", Image: ref})
			}
			if k+2 < len(fields) && strings.EqualFold(fields[k+1], "AS") {
				stages[strings.ToLower(fields[k+2])] = true
			}
		case "COPY":
			ref := ""
			for k := 1; k < len(fields); k++ {
				if strings.HasPrefix(fields[k], "--from=") {
					ref = strings.TrimPrefix(fields[k], "--from=")
					break
				}
				if fields[k] == "--from" && k+1 < len(fields) {
					ref = fields[k+1]
					break
				}
			}
			if externalImage(ref, stages) {
				deps = append(deps, BuildDependency{Line: i, Kind: "COPY", Image: ref})
			}
		}
	}
	return deps
}
func dockerfileDependencies(path string) ([]BuildDependency, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseDockerfile(string(b)), nil
}

// Only source files inside the discovered Compose project may be modified.
func composeDockerfile(projectDir string, build json.RawMessage) (string, error) {
	if len(build) == 0 || string(build) == "null" {
		return "", nil
	}
	var spec struct {
		Context          string `json:"context"`
		Dockerfile       string `json:"dockerfile"`
		DockerfileInline string `json:"dockerfile_inline"`
	}
	if build[0] == '"' {
		if err := json.Unmarshal(build, &spec.Context); err != nil {
			return "", err
		}
	} else if err := json.Unmarshal(build, &spec); err != nil {
		return "", err
	}
	if spec.DockerfileInline != "" || strings.HasPrefix(spec.Context, "https://") || strings.HasPrefix(spec.Context, "http://") || strings.HasPrefix(spec.Context, "git://") {
		return "", nil
	}
	if spec.Context == "" {
		spec.Context = "."
	}
	if spec.Dockerfile == "" {
		spec.Dockerfile = "Dockerfile"
	}
	if strings.ContainsAny(spec.Context, "$") || strings.ContainsAny(spec.Dockerfile, "$") {
		return "", errors.New("unresolved Dockerfile build variables")
	}
	ctx := spec.Context
	if !filepath.IsAbs(ctx) {
		ctx = filepath.Join(projectDir, ctx)
	}
	path := spec.Dockerfile
	if !filepath.IsAbs(path) {
		path = filepath.Join(ctx, path)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("Dockerfile outside project directory: %s", path)
	}
	return resolved, nil
}

// Registry discovery is read-only and never pulls images to the local daemon.
var registryClient = &http.Client{Timeout: 15 * time.Second}

func registryTags(ctx context.Context, image string) ([]string, error) {
	repo := repository(image)
	host, path := "docker.io", repo
	if first := strings.IndexByte(repo, '/'); first >= 0 {
		prefix := repo[:first]
		if strings.ContainsAny(prefix, ".:") || prefix == "localhost" {
			host, path = prefix, repo[first+1:]
		}
	}
	if host == "docker.io" && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	if host == "docker.io" {
		return dockerHubTags(ctx, path)
	}
	return ociTags(ctx, host, path)
}
func getRegistryJSON(ctx context.Context, address string, bearer string, target any) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", address, nil)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := registryClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp, fmt.Errorf("registry HTTP %d", resp.StatusCode)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(target); err != nil {
		return nil, err
	}
	return resp, nil
}
func dockerHubTags(ctx context.Context, path string) ([]string, error) {
	endpoint := "https://hub.docker.com/v2/repositories/" + path + "/tags?page_size=100&ordering=last_updated"
	tags := []string{}
	for pages := 0; endpoint != "" && pages < 20; pages++ {
		var doc struct {
			Next    string `json:"next"`
			Results []struct {
				Name string `json:"name"`
			} `json:"results"`
		}
		_, err := getRegistryJSON(ctx, endpoint, "", &doc)
		if err != nil {
			return nil, err
		}
		for _, t := range doc.Results {
			tags = append(tags, t.Name)
		}
		if doc.Next != "" && !strings.HasPrefix(doc.Next, "https://hub.docker.com/") {
			return nil, errors.New("unexpected Docker Hub pagination URL")
		}
		endpoint = doc.Next
	}
	if len(tags) == 0 {
		return nil, errors.New("Docker Hub returned no tags")
	}
	return tags, nil
}
func bearerToken(ctx context.Context, challenge string, scope string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return "", errors.New("registry requires unsupported authentication")
	}
	args := map[string]string{}
	for _, m := range authAttribute.FindAllStringSubmatch(challenge, -1) {
		args[strings.ToLower(m[1])] = m[2]
	}
	realm := args["realm"]
	u, err := url.Parse(realm)
	if err != nil || u.Scheme != "https" {
		return "", errors.New("invalid registry auth realm")
	}
	q := u.Query()
	if args["service"] != "" {
		q.Set("service", args["service"])
	}
	if args["scope"] != "" {
		q.Set("scope", args["scope"])
	} else {
		q.Set("scope", scope)
	}
	u.RawQuery = q.Encode()
	var result struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	_, err = getRegistryJSON(ctx, u.String(), "", &result)
	if err != nil {
		return "", err
	}
	if result.Token != "" {
		return result.Token, nil
	}
	if result.AccessToken != "" {
		return result.AccessToken, nil
	}
	return "", errors.New("registry supplied no bearer token")
}
func ociTags(ctx context.Context, host, path string) ([]string, error) {
	// Disallow external host redirects during tokenless discovery; the client
	// still accepts the registry's standard HTTPS Bearer challenge.
	endpoint := "https://" + host + "/v2/" + path + "/tags/list?n=1000"
	token := ""
	tags := []string{}
	for pages := 0; endpoint != "" && pages < 20; pages++ {
		var doc struct {
			Tags []string `json:"tags"`
		}
		resp, err := getRegistryJSON(ctx, endpoint, token, &doc)
		if err != nil && resp != nil && resp.StatusCode == http.StatusUnauthorized && token == "" {
			challenge := resp.Header.Get("Www-Authenticate")
			resp.Body.Close()
			token, err = bearerToken(ctx, challenge, "repository:"+path+":pull")
			if err != nil {
				return nil, err
			}
			resp, err = getRegistryJSON(ctx, endpoint, token, &doc)
		}
		if err != nil {
			if resp != nil {
				resp.Body.Close()
			}
			return nil, err
		}
		tags = append(tags, doc.Tags...)
		next := ""
		if link := resp.Header.Get("Link"); link != "" {
			a := strings.IndexByte(link, '<')
			b := strings.IndexByte(link, '>')
			if a >= 0 && b > a {
				u, err := url.Parse(link[a+1 : b])
				if err != nil {
					return nil, err
				}
				base, _ := url.Parse(endpoint)
				next = base.ResolveReference(u).String()
			}
		}
		if next != "" && !strings.HasPrefix(next, "https://"+host+"/") {
			return nil, errors.New("unsafe registry pagination URL")
		}
		endpoint = next
	}
	if len(tags) == 0 {
		return nil, errors.New("registry returned no tags")
	}
	return tags, nil
}
func checkBuildUpdates(ps []Project) map[string]Update {
	updates := map[string]Update{}
	byRepository := map[string][]string{}
	for _, p := range ps {
		for _, svc := range p.Services {
			for _, dep := range svc.Dependencies {
				if _, ok := updates[dep.Image]; !ok {
					updates[dep.Image] = Update{Image: dep.Image}
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for ref := range updates {
		repo := repository(ref)
		tags, ok := byRepository[repo]
		if !ok {
			var err error
			tags, err = registryTags(ctx, ref)
			if err != nil {
				for key, u := range updates {
					if repository(key) == repo {
						u.Unknown = true
						updates[key] = u
					}
				}
				byRepository[repo] = nil
				continue
			}
			byRepository[repo] = tags
		}
		if tags == nil {
			continue
		}
		u := updates[ref]
		target, kind := latestCompatibleTag(imageTag(ref), tags)
		if target != "" {
			u.Available = true
			u.Target = target
			u.Type = kind
		}
		updates[ref] = u
	}
	return updates
}
func uniqueUpdatedDependencies(svc Service, cache Cache) []BuildDependency {
	var result []BuildDependency
	for _, d := range svc.Dependencies {
		if cache.BuildUpdates[d.Image].Available {
			result = append(result, d)
		}
	}
	return result
}
func buildUpdateCounts(ps []Project, state State, updates map[string]Update) (int, int) {
	n := 0
	p := map[string]bool{}
	for _, pr := range ps {
		if state.Held[pr.Name] {
			continue
		}
		for _, svc := range pr.Services {
			for _, dep := range svc.Dependencies {
				if updates[dep.Image].Available {
					n++
					p[pr.Name] = true
				}
			}
		}
	}
	return n, len(p)
}
func patchDockerfile(body string, deps []BuildDependency, updates map[string]Update) (string, error) {
	lines := strings.SplitAfter(body, "\n")
	changed := 0
	for _, dep := range deps {
		if dep.Line < 0 || dep.Line >= len(lines) {
			return "", errors.New("Dockerfile changed since discovery")
		}
		target := updates[dep.Image].Target
		if !validTag(target) || repository(dep.Image) == "" {
			return "", fmt.Errorf("invalid build target for %s", dep.Image)
		}
		replacement := repository(dep.Image) + ":" + target
		current := lines[dep.Line]
		var oldToken, newToken string
		if dep.Kind == "FROM" {
			oldToken = dep.Image
			newToken = replacement
		} else {
			oldToken = "--from=" + dep.Image
			newToken = "--from=" + replacement
			if !strings.Contains(current, oldToken) {
				oldToken = dep.Image
				newToken = replacement
			}
		}
		index := strings.Index(current, oldToken)
		if index < 0 || (index > 0 && !strings.ContainsRune(" \t", rune(current[index-1]))) {
			return "", fmt.Errorf("Dockerfile dependency at line %d changed", dep.Line+1)
		}
		last := index + len(oldToken)
		if last < len(current) && !strings.ContainsRune(" \t\r\n", rune(current[last])) {
			return "", fmt.Errorf("unsafe Dockerfile rewrite at line %d", dep.Line+1)
		}
		lines[dep.Line] = current[:index] + newToken + current[last:]
		changed++
	}
	if changed == 0 {
		return "", errors.New("no Dockerfile upgrades selected")
	}
	return strings.Join(lines, ""), nil
}

// Save the image of the service's existing container, not just the image
// currently pointed to by its mutable tag.
func priorServiceImageID(p Project, svc Service) (string, error) {
	b, err := command(p.Dir, "docker", "compose", "-f", "compose.yml", "ps", "-a", "-q", svc.Name)
	if err == nil {
		ids := strings.Fields(string(b))
		if len(ids) > 1 {
			return "", fmt.Errorf("service %s has multiple containers; aborting to protect rollback", svc.Name)
		}
		if len(ids) == 1 {
			b, err = command("", "docker", "container", "inspect", "--format", "{{.Image}}", ids[0])
			if err != nil {
				return "", err
			}
			id := strings.TrimSpace(string(b))
			if !strings.HasPrefix(id, "sha256:") {
				return "", fmt.Errorf("invalid running image ID %s", id)
			}
			return id, nil
		}
	}
	return imageID(svc.Image)
}
func atomicDockerfile(path string, body []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".whale-dockerfile-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err = f.Write(body); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func performBuild(p Project, svc Service, deps []BuildDependency, updates map[string]Update) error {
	if svc.Dockerfile == "" {
		return errors.New("build service has no Dockerfile")
	}
	original, err := os.ReadFile(svc.Dockerfile)
	if err != nil {
		return err
	}
	// Re-parse immediately before patching to reject stale line positions.
	actual := parseDockerfile(string(original))
	if len(actual) != len(svc.Dependencies) {
		return errors.New("Dockerfile changed since discovery; run whale update again")
	}
	for i := range actual {
		if actual[i] != svc.Dependencies[i] {
			return errors.New("Dockerfile changed since discovery; run whale update again")
		}
	}
	patched, err := patchDockerfile(string(original), deps, updates)
	if err != nil {
		return err
	}
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	backup := filepath.Join(cfg.StateDir, "rollback", p.Name, stamp+".compose.yml")
	if err = os.MkdirAll(filepath.Dir(backup), 0700); err != nil {
		return err
	}
	oldID, err := priorServiceImageID(p, svc)
	if err != nil {
		return err
	}
	compose, err := os.ReadFile(filepath.Join(p.Dir, "compose.yml"))
	if err != nil {
		return err
	}
	if err = os.WriteFile(backup+".image-id", []byte(oldID+"\n"), 0600); err != nil {
		return err
	}
	if err = os.WriteFile(backup, compose, 0600); err != nil {
		return err
	}
	if err = os.WriteFile(backup+".Dockerfile", original, 0600); err != nil {
		return err
	}
	info, err := os.Stat(svc.Dockerfile)
	if err != nil {
		return err
	}
	if err = atomicDockerfile(svc.Dockerfile, []byte(patched), info.Mode().Perm()); err != nil {
		return err
	}
	restore := func() error { return atomicDockerfile(svc.Dockerfile, original, info.Mode().Perm()) }
	if err = execute(p.Dir, "docker", "compose", "-f", "compose.yml", "config", "-q"); err != nil {
		if restoreErr := restore(); restoreErr != nil {
			return fmt.Errorf("%w; also failed restoring Dockerfile: %v", err, restoreErr)
		}
		return err
	}
	if err = execute(p.Dir, "docker", "compose", "-f", "compose.yml", "build", "--pull", svc.Name); err != nil {
		if restoreErr := restore(); restoreErr != nil {
			return fmt.Errorf("%w; also failed restoring Dockerfile: %v", err, restoreErr)
		}
		return fmt.Errorf("build failed; Dockerfile restored; backup %s: %w", backup, err)
	}
	if err = execute(p.Dir, "docker", "compose", "-f", "compose.yml", "up", "-d", "--wait", "--no-deps", svc.Name); err != nil {
		return fmt.Errorf("rebuild succeeded but deployment failed; Dockerfile backup %s.Dockerfile; previous image ID %s; data NOT rolled back: %w", backup, oldID, err)
	}
	fmt.Fprintf(stdout, "Rebuilt %s/%s (Dockerfile backup: %s.Dockerfile)\n", p.Name, svc.Name, backup)
	return nil
}

// An explicit local workflow can inspect the parsed build dependencies without
// executing the registry API, which is deliberately restricted to whale update.
func writeBuildDependencies(w io.Writer, p Project, svc Service, cache Cache, upgradable bool, verbose bool, held bool) {
	for _, dep := range svc.Dependencies {
		u, found := cache.BuildUpdates[dep.Image]
		if upgradable && (!u.Available || held) {
			continue
		}
		status := "unchecked"
		available := "-"
		if found {
			status = "current"
			if u.Unknown {
				status = "error"
			} else if u.Available {
				status = u.Type
				available = u.Target
			}
		}
		if held {
			status = "held"
		}
		current := imageTag(dep.Image)
		if verbose {
			current = dep.Image
		}
		fmt.Fprintf(w, "%s\t%s [%s]\t%s\t%s\t%s\n", p.Name, svc.Name, dep.Kind, current, available, coloredStatus(status))
	}
}
