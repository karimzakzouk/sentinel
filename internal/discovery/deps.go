package discovery

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"go.yaml.in/yaml/v3"
)

// DependencyPlan is the evidence-backed set of runtime dependencies (DBs, caches, brokers),
// environment variables, and optional background app-start command discovered from the repo's
// own CI configs, docker-compose files, Kubernetes/Helm manifests, and live cluster env.
type DependencyPlan struct {
	Services        []core.SandboxService `json:"services,omitempty"`
	Env             map[string]string     `json:"env,omitempty"`
	AppStartCommand []string              `json:"app_start_command,omitempty"`
	Evidence        []string              `json:"evidence,omitempty"`
}

// Summary returns a concise human-readable description of active sandbox dependencies for prompts.
func (p DependencyPlan) Summary() string {
	if len(p.Services) == 0 && len(p.AppStartCommand) == 0 {
		return "none (sealed sandbox with no external network; use in-process test clients/servers unless a dependency is listed)"
	}
	var parts []string
	for _, s := range p.Services {
		portStr := ""
		if len(s.Ports) > 0 {
			var ps []string
			for _, pt := range s.Ports {
				ps = append(ps, strconv.Itoa(pt))
			}
			portStr = ":" + strings.Join(ps, ",")
		}
		aliases := ""
		if len(s.HostAliases) > 0 {
			aliases = " aliases=[" + strings.Join(s.HostAliases, ",") + "]"
		}
		parts = append(parts, fmt.Sprintf("%s (%s%s%s, from %s)", s.Name, s.Image, portStr, aliases, s.Source))
	}
	if len(p.AppStartCommand) > 0 {
		parts = append(parts, fmt.Sprintf("app_start=%q", strings.Join(p.AppStartCommand, " ")))
	}
	return strings.Join(parts, "; ")
}

// DiscoverDependencies inspects repository evidence (GitHub Actions, GitLab CI, docker-compose,
// k8s/Helm manifests) and optional live-cluster workload env vars to build a DependencyPlan.
func DiscoverDependencies(repoDir string, clusterEnv map[string]string) DependencyPlan {
	plan := DependencyPlan{
		Env: map[string]string{},
	}
	byName := map[string]*core.SandboxService{}
	addService := func(svc core.SandboxService) {
		svc.Name = sanitizeServiceName(svc.Name)
		if svc.Name == "" || strings.TrimSpace(svc.Image) == "" {
			return
		}
		if existing, ok := byName[svc.Name]; ok {
			for k, v := range svc.Env {
				if existing.Env == nil {
					existing.Env = map[string]string{}
				}
				if _, set := existing.Env[k]; !set {
					existing.Env[k] = v
				}
			}
			existing.Ports = mergeInts(existing.Ports, svc.Ports)
			existing.HostAliases = mergeUnique(existing.HostAliases, svc.HostAliases)
			return
		}
		cp := svc
		cp.HostAliases = mergeUnique([]string{svc.Name}, svc.HostAliases)
		byName[svc.Name] = &cp
	}

	// 1. GitHub Actions workflows (.github/workflows/*.yml|*.yaml)
	wfDir := filepath.Join(repoDir, ".github", "workflows")
	if entries, err := os.ReadDir(wfDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
				continue
			}
			rel := filepath.ToSlash(filepath.Join(".github", "workflows", e.Name()))
			b, rerr := os.ReadFile(filepath.Join(wfDir, e.Name()))
			if rerr != nil {
				continue
			}
			svcs, envs, appStart := parseGHADependencies(rel, string(b))
			for _, s := range svcs {
				addService(s)
				plan.Evidence = mergeUnique(plan.Evidence, []string{rel})
			}
			for k, v := range envs {
				if _, set := plan.Env[k]; !set {
					plan.Env[k] = v
				}
			}
			if len(plan.AppStartCommand) == 0 && len(appStart) > 0 {
				plan.AppStartCommand = appStart
				plan.Evidence = mergeUnique(plan.Evidence, []string{rel})
			}
		}
	}

	// 2. GitLab CI (.gitlab-ci.yml)
	if b, err := os.ReadFile(filepath.Join(repoDir, ".gitlab-ci.yml")); err == nil {
		svcs, envs := parseGitLabDependencies(".gitlab-ci.yml", string(b))
		for _, s := range svcs {
			addService(s)
			plan.Evidence = mergeUnique(plan.Evidence, []string{".gitlab-ci.yml"})
		}
		for k, v := range envs {
			if _, set := plan.Env[k]; !set {
				plan.Env[k] = v
			}
		}
	}

	// 3. Docker Compose (docker-compose.yml/yaml, compose.yml/yaml)
	for _, name := range []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"} {
		if b, err := os.ReadFile(filepath.Join(repoDir, name)); err == nil {
			svcs, envs := parseComposeDependencies(name, string(b))
			for _, s := range svcs {
				addService(s)
				plan.Evidence = mergeUnique(plan.Evidence, []string{name})
			}
			for k, v := range envs {
				if _, set := plan.Env[k]; !set {
					plan.Env[k] = v
				}
			}
		}
	}

	// 4. Repo Kubernetes / Helm manifests (k8s/, deploy/, manifests/)
	for _, dirName := range []string{"k8s", "deploy", "manifests"} {
		mDir := filepath.Join(repoDir, dirName)
		if entries, err := os.ReadDir(mDir); err == nil {
			for _, e := range entries {
				if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
					continue
				}
				rel := filepath.ToSlash(filepath.Join(dirName, e.Name()))
				b, rerr := os.ReadFile(filepath.Join(mDir, e.Name()))
				if rerr != nil {
					continue
				}
				envs := parseK8sManifestEnv(string(b))
				for k, v := range envs {
					if _, set := plan.Env[k]; !set {
						plan.Env[k] = v
					}
					plan.Evidence = mergeUnique(plan.Evidence, []string{rel})
				}
			}
		}
	}

	// 5. Merge live cluster workload env (non-empty literal values)
	for k, v := range clusterEnv {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			if _, set := plan.Env[k]; !set {
				plan.Env[k] = v
				plan.Evidence = mergeUnique(plan.Evidence, []string{"cluster_env"})
			}
		}
	}

	// 6. Infer dependency sidecars from connection-URI env vars (postgresql://, redis://, mysql://, mongodb://, amqp://)
	envKeys := make([]string, 0, len(plan.Env))
	for k := range plan.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		v := plan.Env[k]
		if svc, ok := inferServiceFromURI(k, v); ok {
			attached := false
			for _, existing := range byName {
				if sameServiceKind(existing.Image, svc.Image) {
					existing.HostAliases = mergeUnique(existing.HostAliases, svc.HostAliases)
					for ek, ev := range svc.Env {
						if existing.Env == nil {
							existing.Env = map[string]string{}
						}
						if _, set := existing.Env[ek]; !set {
							existing.Env[ek] = ev
						}
					}
					attached = true
					break
				}
			}
			if !attached {
				addService(svc)
			}
		}
	}

	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		plan.Services = append(plan.Services, *byName[n])
	}
	if len(plan.Env) == 0 {
		plan.Env = nil
	}
	return plan
}

type ghaFullWorkflow struct {
	Env  map[string]string `yaml:"env"`
	Jobs map[string]struct {
		Env      map[string]string `yaml:"env"`
		Services map[string]struct {
			Image string            `yaml:"image"`
			Env   map[string]string `yaml:"env"`
			Ports []any             `yaml:"ports"`
		} `yaml:"services"`
		Steps []struct {
			Name string            `yaml:"name"`
			Env  map[string]string `yaml:"env"`
			Run  string            `yaml:"run"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func parseGHADependencies(path, content string) ([]core.SandboxService, map[string]string, []string) {
	var wf ghaFullWorkflow
	if err := yaml.Unmarshal([]byte(content), &wf); err != nil {
		return nil, nil, nil
	}
	envs := map[string]string{}
	for k, v := range wf.Env {
		if !strings.Contains(v, "${{") {
			envs[k] = v
		}
	}
	var svcs []core.SandboxService
	var appStart []string
	for _, job := range wf.Jobs {
		for k, v := range job.Env {
			if !strings.Contains(v, "${{") {
				envs[k] = v
			}
		}
		for sName, s := range job.Services {
			if strings.TrimSpace(s.Image) == "" {
				continue
			}
			var ports []int
			for _, p := range s.Ports {
				if pt := parsePortSpec(fmt.Sprint(p)); pt > 0 {
					ports = append(ports, pt)
				}
			}
			if len(ports) == 0 {
				if pt := defaultPortForImage(s.Image); pt > 0 {
					ports = []int{pt}
				}
			}
			svcs = append(svcs, core.SandboxService{
				Name:        sName,
				Image:       s.Image,
				Env:         s.Env,
				Ports:       ports,
				HostAliases: []string{sName},
				Source:      "github_actions:" + path,
			})
		}
		for _, step := range job.Steps {
			for k, v := range step.Env {
				if !strings.Contains(v, "${{") {
					envs[k] = v
				}
			}
			if len(appStart) == 0 && step.Run != "" {
				for _, raw := range strings.Split(step.Run, "\n") {
					line := strings.TrimSpace(raw)
					if strings.HasSuffix(line, " &") && !strings.HasPrefix(line, "#") {
						bg := strings.TrimSpace(strings.TrimSuffix(line, "&"))
						if bg != "" {
							appStart = []string{"sh", "-c", bg}
							break
						}
					}
				}
			}
		}
	}
	return svcs, envs, appStart
}

func parseGitLabDependencies(path, content string) ([]core.SandboxService, map[string]string) {
	var raw map[string]any
	if err := yaml.Unmarshal([]byte(content), &raw); err != nil {
		return nil, nil
	}
	envs := map[string]string{}
	var svcs []core.SandboxService
	extractServices := func(val any) {
		list, ok := val.([]any)
		if !ok {
			return
		}
		for _, item := range list {
			switch t := item.(type) {
			case string:
				name := imageBaseName(t)
				var ports []int
				if pt := defaultPortForImage(t); pt > 0 {
					ports = []int{pt}
				}
				svcs = append(svcs, core.SandboxService{
					Name:        name,
					Image:       t,
					Ports:       ports,
					HostAliases: []string{name},
					Source:      "gitlab_ci:" + path,
				})
			case map[string]any:
				img := fmt.Sprint(t["name"])
				if img == "" || img == "<nil>" {
					continue
				}
				alias := fmt.Sprint(t["alias"])
				if alias == "" || alias == "<nil>" {
					alias = imageBaseName(img)
				}
				var ports []int
				if pt := defaultPortForImage(img); pt > 0 {
					ports = []int{pt}
				}
				svcs = append(svcs, core.SandboxService{
					Name:        alias,
					Image:       img,
					Ports:       ports,
					HostAliases: []string{alias},
					Source:      "gitlab_ci:" + path,
				})
			}
		}
	}
	if vars, ok := raw["variables"].(map[string]any); ok {
		for k, v := range vars {
			if s, ok := v.(string); ok {
				envs[k] = s
			}
		}
	}
	extractServices(raw["services"])
	for _, v := range raw {
		if job, ok := v.(map[string]any); ok {
			extractServices(job["services"])
		}
	}
	return svcs, envs
}

type composeFile struct {
	Services map[string]struct {
		Image       string `yaml:"image"`
		Build       any    `yaml:"build"`
		Environment any    `yaml:"environment"`
		Ports       []any  `yaml:"ports"`
	} `yaml:"services"`
}

func parseComposeDependencies(path, content string) ([]core.SandboxService, map[string]string) {
	var cf composeFile
	if err := yaml.Unmarshal([]byte(content), &cf); err != nil {
		return nil, nil
	}
	var svcs []core.SandboxService
	envs := map[string]string{}
	for name, s := range cf.Services {
		sEnv := parseComposeEnv(s.Environment)
		if s.Build != nil || strings.TrimSpace(s.Image) == "" {
			for k, v := range sEnv {
				envs[k] = v
			}
			continue
		}
		var ports []int
		for _, p := range s.Ports {
			if pt := parsePortSpec(fmt.Sprint(p)); pt > 0 {
				ports = append(ports, pt)
			}
		}
		if len(ports) == 0 {
			if pt := defaultPortForImage(s.Image); pt > 0 {
				ports = []int{pt}
			}
		}
		svcs = append(svcs, core.SandboxService{
			Name:        name,
			Image:       s.Image,
			Env:         sEnv,
			Ports:       ports,
			HostAliases: []string{name},
			Source:      "compose:" + path,
		})
	}
	return svcs, envs
}

func parseComposeEnv(v any) map[string]string {
	out := map[string]string{}
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if val != nil {
				out[k] = fmt.Sprint(val)
			}
		}
	case []any:
		for _, item := range t {
			s := fmt.Sprint(item)
			if idx := strings.IndexByte(s, '='); idx > 0 {
				out[strings.TrimSpace(s[:idx])] = strings.TrimSpace(s[idx+1:])
			}
		}
	}
	return out
}

func parseK8sManifestEnv(content string) map[string]string {
	out := map[string]string{}
	dec := yaml.NewDecoder(strings.NewReader(content))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc == nil {
			continue
		}
		spec, _ := doc["spec"].(map[string]any)
		tmpl, _ := spec["template"].(map[string]any)
		pSpec, _ := tmpl["spec"].(map[string]any)
		containers, _ := pSpec["containers"].([]any)
		for _, c := range containers {
			cm, _ := c.(map[string]any)
			envList, _ := cm["env"].([]any)
			for _, ev := range envList {
				em, _ := ev.(map[string]any)
				name, _ := em["name"].(string)
				val, _ := em["value"].(string)
				if name != "" && val != "" && !strings.Contains(val, "$(") {
					out[name] = val
				}
			}
		}
	}
	return out
}

func inferServiceFromURI(envName, rawVal string) (core.SandboxService, bool) {
	v := strings.TrimSpace(rawVal)
	if !strings.Contains(v, "://") {
		return core.SandboxService{}, false
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme == "" {
		return core.SandboxService{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.TrimSpace(u.Hostname())
	port := 0
	if p := u.Port(); p != "" {
		port, _ = strconv.Atoi(p)
	}
	var aliases []string
	if host != "" && host != "localhost" && host != "127.0.0.1" {
		aliases = append(aliases, host)
		if short := strings.Split(host, ".")[0]; short != "" && short != host {
			aliases = append(aliases, short)
		}
	}
	switch scheme {
	case "postgres", "postgresql":
		if port == 0 {
			port = 5432
		}
		user := "postgres"
		pass := "postgres"
		if u.User != nil {
			if un := u.User.Username(); un != "" {
				user = un
			}
			if pw, ok := u.User.Password(); ok && pw != "" {
				pass = pw
			}
		}
		db := strings.TrimPrefix(u.Path, "/")
		if db == "" {
			db = user
		}
		return core.SandboxService{
			Name:  "postgres",
			Image: "postgres:16-alpine",
			Env: map[string]string{
				"POSTGRES_USER":     user,
				"POSTGRES_PASSWORD": pass,
				"POSTGRES_DB":       db,
			},
			Ports:       []int{port},
			HostAliases: aliases,
			Source:      "uri:" + envName,
		}, true
	case "redis", "rediss":
		if port == 0 {
			port = 6379
		}
		return core.SandboxService{
			Name:        "redis",
			Image:       "redis:7-alpine",
			Ports:       []int{port},
			HostAliases: aliases,
			Source:      "uri:" + envName,
		}, true
	case "mysql":
		if port == 0 {
			port = 3306
		}
		pass := "root"
		if u.User != nil {
			if pw, ok := u.User.Password(); ok && pw != "" {
				pass = pw
			}
		}
		db := strings.TrimPrefix(u.Path, "/")
		env := map[string]string{"MYSQL_ROOT_PASSWORD": pass}
		if db != "" {
			env["MYSQL_DATABASE"] = db
		}
		return core.SandboxService{
			Name:        "mysql",
			Image:       "mysql:8",
			Env:         env,
			Ports:       []int{port},
			HostAliases: aliases,
			Source:      "uri:" + envName,
		}, true
	case "mongodb", "mongodb+srv":
		if port == 0 {
			port = 27017
		}
		return core.SandboxService{
			Name:        "mongo",
			Image:       "mongo:7",
			Ports:       []int{port},
			HostAliases: aliases,
			Source:      "uri:" + envName,
		}, true
	case "amqp", "amqps":
		if port == 0 {
			port = 5672
		}
		return core.SandboxService{
			Name:        "rabbitmq",
			Image:       "rabbitmq:3-alpine",
			Ports:       []int{port},
			HostAliases: aliases,
			Source:      "uri:" + envName,
		}, true
	}
	return core.SandboxService{}, false
}

func parsePortSpec(spec string) int {
	spec = strings.TrimSpace(strings.Trim(spec, "\"'"))
	if idx := strings.IndexByte(spec, '/'); idx >= 0 {
		spec = spec[:idx]
	}
	parts := strings.Split(spec, ":")
	last := parts[len(parts)-1]
	pt, _ := strconv.Atoi(strings.TrimSpace(last))
	return pt
}

func defaultPortForImage(img string) int {
	low := strings.ToLower(img)
	switch {
	case strings.Contains(low, "postgres"):
		return 5432
	case strings.Contains(low, "redis") || strings.Contains(low, "valkey"):
		return 6379
	case strings.Contains(low, "mysql") || strings.Contains(low, "mariadb"):
		return 3306
	case strings.Contains(low, "mongo"):
		return 27017
	case strings.Contains(low, "rabbit"):
		return 5672
	default:
		return 0
	}
}

func imageBaseName(img string) string {
	s := strings.Split(img, ":")[0]
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = s[idx+1:]
	}
	return sanitizeServiceName(s)
}

func sameServiceKind(imgA, imgB string) bool {
	return imageBaseName(imgA) == imageBaseName(imgB) && imageBaseName(imgA) != ""
}

func sanitizeServiceName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else if r == '_' || r == '.' {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func mergeInts(a, b []int) []int {
	seen := map[int]bool{}
	var out []int
	for _, x := range a {
		if x > 0 && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	for _, x := range b {
		if x > 0 && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}
