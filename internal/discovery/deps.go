package discovery

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"go.yaml.in/yaml/v3"
)

// WorkloadEnvSpec captures an environment variable declared on a workload
// (either literal value or via ConfigMap/Secret reference).
type WorkloadEnvSpec struct {
	Name       string `json:"name"`
	Value      string `json:"value,omitempty"`
	SecretName string `json:"secret_name,omitempty"`
	SecretKey  string `json:"secret_key,omitempty"`
	ConfigName string `json:"config_name,omitempty"`
	ConfigKey  string `json:"config_key,omitempty"`
}

// ClusterServiceInfo describes a Service and its backing workload discovered in the live cluster.
type ClusterServiceInfo struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
	Ports     []int  `json:"ports,omitempty"`
	Image     string `json:"image,omitempty"`
}

// ClusterDependencyContext holds live-cluster dependency evidence for an incident's workload.
// Secret values are never stored verbatim; SecretHints may hold sanitized connection topology
// (scheme, host, port, db name with credentials stripped) when the cluster allows reading Secrets.
type ClusterDependencyContext struct {
	Namespace    string               `json:"namespace,omitempty"`
	WorkloadName string               `json:"workload_name,omitempty"`
	EnvSpecs     []WorkloadEnvSpec    `json:"env_specs,omitempty"`
	Services     []ClusterServiceInfo `json:"services,omitempty"`
	SecretHints  map[string]string    `json:"secret_hints,omitempty"`
	Runtime      *WorkloadRuntimeSpec `json:"runtime,omitempty"`
}

// ClusterDependencyInspector queries the live cluster for an incident workload's dependencies.
type ClusterDependencyInspector func(ctx context.Context, entityID core.EntityID) *ClusterDependencyContext

// DependencyPlan is the evidence-backed set of runtime dependencies (DBs, caches, brokers),
// environment variables, and optional background app-start command discovered from the repo's
// own CI configs, docker-compose files, Kubernetes/Helm manifests, and live cluster state.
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
	if len(p.Env) > 0 {
		ek := make([]string, 0, len(p.Env))
		for k := range p.Env {
			ek = append(ek, k)
		}
		sort.Strings(ek)
		parts = append(parts, "wired_env=["+strings.Join(ek, ",")+"] (read connection URIs from these env vars rather than hardcoding credentials; point any other external HTTP URL at a local in-process test server)")
	}
	if len(p.AppStartCommand) > 0 {
		parts = append(parts, fmt.Sprintf("app_start=%q", strings.Join(p.AppStartCommand, " ")))
	}
	return strings.Join(parts, "; ")
}

// DiscoverDependencies inspects repository evidence and optional flat cluster env vars.
func DiscoverDependencies(repoDir string, clusterEnv map[string]string) DependencyPlan {
	var cctx *ClusterDependencyContext
	if len(clusterEnv) > 0 {
		cctx = &ClusterDependencyContext{}
		keys := make([]string, 0, len(clusterEnv))
		for k := range clusterEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			cctx.EnvSpecs = append(cctx.EnvSpecs, WorkloadEnvSpec{Name: k, Value: clusterEnv[k]})
		}
	}
	return DiscoverDependenciesWithCluster(repoDir, cctx)
}

// DiscoverDependenciesWithCluster inspects repository evidence (GitHub Actions, GitLab CI,
// docker-compose, k8s/Helm manifests) AND live-cluster workload specs/Services to build a
// DependencyPlan with clean ephemeral sandbox credentials and matching env wiring.
func DiscoverDependenciesWithCluster(repoDir string, cluster *ClusterDependencyContext) DependencyPlan {
	plan := DependencyPlan{
		Env: map[string]string{},
	}
	byName := map[string]*core.SandboxService{}
	addService := func(svc core.SandboxService) {
		svc.Name = sanitizeServiceName(svc.Name)
		if svc.Name == "" || strings.TrimSpace(svc.Image) == "" {
			return
		}
		if cluster != nil {
			if cImg, cPort, cAliases := matchClusterService(cluster, svc.Name, svc.Ports, svc.HostAliases); cImg != "" {
				svc.Image = cImg
				if cPort > 0 {
					svc.Ports = mergeInts(svc.Ports, []int{cPort})
				}
				svc.HostAliases = mergeUnique(svc.HostAliases, cAliases)
			}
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

	// 4. Repo Kubernetes / Helm manifests (k8s/, deploy/, manifests/) — literal values AND valueFrom refs.
	var envSpecs []WorkloadEnvSpec
	manifestNamespace := ""
	manifestWorkload := ""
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
				specs, ns, wl := parseK8sManifestEnvSpecs(string(b))
				if manifestNamespace == "" && ns != "" {
					manifestNamespace = ns
				}
				if manifestWorkload == "" && wl != "" {
					manifestWorkload = wl
				}
				for _, sp := range specs {
					envSpecs = append(envSpecs, sp)
					if sp.Value != "" {
						if _, set := plan.Env[sp.Name]; !set {
							plan.Env[sp.Name] = sp.Value
						}
					}
					plan.Evidence = mergeUnique(plan.Evidence, []string{rel})
				}
			}
		}
	}

	// 5. Merge live cluster workload EnvSpecs + sanitized SecretHints.
	if cluster != nil {
		if cluster.Namespace != "" {
			manifestNamespace = cluster.Namespace
		}
		if cluster.WorkloadName != "" {
			manifestWorkload = cluster.WorkloadName
		}
		for _, sp := range cluster.EnvSpecs {
			envSpecs = append(envSpecs, sp)
			if strings.TrimSpace(sp.Name) != "" && strings.TrimSpace(sp.Value) != "" {
				if _, set := plan.Env[sp.Name]; !set {
					plan.Env[sp.Name] = sp.Value
					plan.Evidence = mergeUnique(plan.Evidence, []string{"cluster_env"})
				}
			}
		}
		for k, hint := range cluster.SecretHints {
			if strings.TrimSpace(k) != "" && strings.TrimSpace(hint) != "" {
				if _, set := plan.Env[k]; !set {
					plan.Env[k] = hint
					plan.Evidence = mergeUnique(plan.Evidence, []string{"cluster_secret_topology"})
				}
			}
		}
	}

	// 6. Infer dependency sidecars from connection URIs AND host:port pairs in plan.Env.
	envKeys := make([]string, 0, len(plan.Env))
	for k := range plan.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	attachOrAdd := func(svc core.SandboxService) {
		if cluster != nil {
			if cImg, cPort, cAliases := matchClusterService(cluster, svc.Name, svc.Ports, svc.HostAliases); cImg != "" {
				svc.Image = cImg
				if cPort > 0 {
					svc.Ports = mergeInts(svc.Ports, []int{cPort})
				}
				svc.HostAliases = mergeUnique(svc.HostAliases, cAliases)
			}
		}
		for _, existing := range byName {
			if sameServiceKind(existing.Image, svc.Image) {
				existing.HostAliases = mergeUnique(existing.HostAliases, svc.HostAliases)
				existing.Ports = mergeInts(existing.Ports, svc.Ports)
				for ek, ev := range svc.Env {
					if existing.Env == nil {
						existing.Env = map[string]string{}
					}
					if _, set := existing.Env[ek]; !set {
						existing.Env[ek] = ev
					}
				}
				return
			}
		}
		addService(svc)
	}

	for _, k := range envKeys {
		v := plan.Env[k]
		if svc, ok := inferServiceFromURI(k, v); ok {
			attachOrAdd(svc)
			plan.Env[k] = rewriteURIForSandbox(v, svc)
			continue
		}
		if svc, ok := inferServiceFromHostPort(k, v); ok {
			attachOrAdd(svc)
		}
	}

	// 7. Infer dependencies from split env vars (POSTGRES_HOST/POSTGRES_DB, REDIS_HOST, etc.)
	//    and valueFrom.secretKeyRef / configMapKeyRef declarations in k8s manifests & live cluster specs.
	inferServicesFromEnvSpecs(envSpecs, manifestNamespace, manifestWorkload, cluster, plan.Env, attachOrAdd, &plan.Evidence)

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

// SanitizeConnectionURI strips real passwords/tokens from a live Secret value and retains only
// the structural connection topology (scheme, host, port, db name, query) with clean ephemeral
// sandbox credentials. Returns ("", false) if the value is not a recognized service URI.
func SanitizeConnectionURI(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if !strings.Contains(v, "://") {
		return "", false
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "postgres", "postgresql":
		u.User = url.UserPassword("postgres", "postgres")
		q := u.Query()
		if q.Get("sslmode") == "" {
			q.Set("sslmode", "disable")
		}
		u.RawQuery = q.Encode()
		return u.String(), true
	case "redis", "rediss":
		u.Scheme = "redis"
		u.User = nil
		return u.String(), true
	case "mysql":
		u.User = url.UserPassword("root", "root")
		return u.String(), true
	case "mongodb", "mongodb+srv":
		u.User = nil
		return u.String(), true
	case "amqp", "amqps":
		u.Scheme = "amqp"
		u.User = url.UserPassword("guest", "guest")
		return u.String(), true
	default:
		return "", false
	}
}

func rewriteURIForSandbox(raw string, svc core.SandboxService) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" {
		return raw
	}
	port := 0
	if len(svc.Ports) > 0 {
		port = svc.Ports[0]
	} else if p := u.Port(); p != "" {
		port, _ = strconv.Atoi(p)
	}
	host := "127.0.0.1"
	if port > 0 {
		u.Host = fmt.Sprintf("%s:%d", host, port)
	} else {
		u.Host = host
	}
	switch strings.ToLower(u.Scheme) {
	case "postgres", "postgresql":
		user := svc.Env["POSTGRES_USER"]
		if user == "" {
			user = "postgres"
		}
		pass := svc.Env["POSTGRES_PASSWORD"]
		if pass == "" {
			pass = "postgres"
		}
		u.User = url.UserPassword(user, pass)
		q := u.Query()
		if q.Get("sslmode") == "" {
			q.Set("sslmode", "disable")
		}
		u.RawQuery = q.Encode()
	case "redis", "rediss":
		u.Scheme = "redis"
		u.User = nil
	case "mysql":
		pass := svc.Env["MYSQL_ROOT_PASSWORD"]
		if pass == "" {
			pass = "root"
		}
		u.User = url.UserPassword("root", pass)
	}
	return u.String()
}

func matchClusterService(cluster *ClusterDependencyContext, name string, ports []int, aliases []string) (string, int, []string) {
	if cluster == nil {
		return "", 0, nil
	}
	wantNames := map[string]bool{strings.ToLower(name): true}
	for _, a := range aliases {
		a = strings.ToLower(strings.TrimSpace(a))
		if a != "" {
			wantNames[a] = true
			wantNames[strings.Split(a, ".")[0]] = true
		}
	}
	wantPorts := map[int]bool{}
	for _, p := range ports {
		if p > 0 {
			wantPorts[p] = true
		}
	}
	for _, cs := range cluster.Services {
		csLow := strings.ToLower(cs.Name)
		matched := wantNames[csLow] || strings.Contains(csLow, strings.ToLower(name))
		if !matched {
			for _, pt := range cs.Ports {
				if wantPorts[pt] {
					matched = true
					break
				}
			}
		}
		if matched {
			var extra []string
			if cs.Name != "" {
				extra = append(extra, cs.Name)
				if cs.Namespace != "" {
					extra = append(extra, fmt.Sprintf("%s.%s.svc.cluster.local", cs.Name, cs.Namespace))
					extra = append(extra, fmt.Sprintf("%s.%s.svc", cs.Name, cs.Namespace))
				}
			}
			pt := 0
			if len(cs.Ports) > 0 {
				pt = cs.Ports[0]
			}
			return cs.Image, pt, extra
		}
	}
	return "", 0, nil
}

func inferServicesFromEnvSpecs(
	specs []WorkloadEnvSpec,
	namespace, workload string,
	cluster *ClusterDependencyContext,
	env map[string]string,
	attach func(core.SandboxService),
	evidence *[]string,
) {
	if len(specs) == 0 {
		return
	}
	pgHost := ""
	pgDB := ""
	pgPort := 5432
	pgUserVar := ""
	pgPassVar := ""
	pgHostVar := ""
	var pgURLVars []WorkloadEnvSpec
	var redisURLVars []WorkloadEnvSpec
	redisHost := ""
	redisHostVar := ""
	var mysqlURLVars []WorkloadEnvSpec
	var mongoURLVars []WorkloadEnvSpec
	var amqpURLVars []WorkloadEnvSpec

	seenSpec := map[string]bool{}
	for _, sp := range specs {
		name := strings.TrimSpace(sp.Name)
		if name == "" {
			continue
		}
		key := name + "|" + sp.Value + "|" + sp.SecretName + "|" + sp.SecretKey
		if seenSpec[key] {
			continue
		}
		seenSpec[key] = true
		up := strings.ToUpper(name)
		secLow := strings.ToLower(sp.SecretName + " " + sp.SecretKey)

		switch {
		case up == "POSTGRES_HOST" || up == "PGHOST":
			pgHostVar = name
			if sp.Value != "" {
				pgHost = sp.Value
			}
		case up == "POSTGRES_DB" || up == "PGDATABASE":
			if sp.Value != "" {
				pgDB = sp.Value
			}
		case up == "POSTGRES_PORT" || up == "PGPORT":
			if pt, err := strconv.Atoi(sp.Value); err == nil && pt > 0 {
				pgPort = pt
			}
		case up == "POSTGRES_USER" || up == "PGUSER":
			pgUserVar = name
		case up == "POSTGRES_PASSWORD" || up == "PGPASSWORD":
			pgPassVar = name
		case strings.HasSuffix(up, "_DATABASE_URL") || up == "DATABASE_URL" || up == "DB_URL" || up == "POSTGRES_URL" || up == "POSTGRESQL_URL" || strings.HasSuffix(up, "_DSN"):
			if strings.Contains(secLow, "mysql") {
				mysqlURLVars = append(mysqlURLVars, sp)
			} else if strings.Contains(secLow, "mongo") {
				mongoURLVars = append(mongoURLVars, sp)
			} else {
				pgURLVars = append(pgURLVars, sp)
			}
		case up == "REDIS_URL" || strings.HasSuffix(up, "_REDIS_URL") || up == "VALKEY_URL":
			redisURLVars = append(redisURLVars, sp)
		case up == "REDIS_HOST":
			redisHostVar = name
			if sp.Value != "" {
				redisHost = sp.Value
			}
		case up == "MYSQL_URL" || strings.HasSuffix(up, "_MYSQL_URL"):
			mysqlURLVars = append(mysqlURLVars, sp)
		case up == "MONGO_URL" || up == "MONGODB_URI" || up == "MONGODB_URL":
			mongoURLVars = append(mongoURLVars, sp)
		case up == "RABBITMQ_URL" || up == "AMQP_URL":
			amqpURLVars = append(amqpURLVars, sp)
		}
	}

	if pgHost != "" || pgHostVar != "" || len(pgURLVars) > 0 {
		pgUser := "postgres"
		for _, sp := range pgURLVars {
			if sp.Value != "" {
				if u, err := url.Parse(strings.TrimSpace(sp.Value)); err == nil && u.User != nil {
					if un := strings.TrimSpace(u.User.Username()); un != "" && !strings.ContainsAny(un, " \t\n\r'\"") {
						pgUser = un
					}
					if pgDB == "" {
						if db := strings.TrimPrefix(strings.TrimSpace(u.Path), "/"); db != "" {
							pgDB = sanitizeDBName(db)
						}
					}
				}
			}
		}
		dbName := pgDB
		if dbName == "" && len(pgURLVars) > 0 {
			sk := strings.ToLower(pgURLVars[0].SecretKey)
			sk = strings.TrimSuffix(sk, "-url")
			sk = strings.TrimSuffix(sk, "_url")
			sk = strings.TrimSuffix(sk, "-dsn")
			sk = strings.TrimSuffix(sk, "_dsn")
			if sk != "" && sk != "url" && sk != "dsn" {
				dbName = sanitizeDBName(sk)
			}
		}
		if dbName == "" && workload != "" {
			dbName = sanitizeDBName(strings.TrimSuffix(strings.TrimSuffix(workload, "-api"), "-worker"))
		}
		if dbName == "" {
			dbName = "postgres"
		}
		aliases := []string{"postgres"}
		if pgHost != "" && pgHost != "localhost" && pgHost != "127.0.0.1" {
			aliases = append(aliases, pgHost)
			if short := strings.Split(pgHost, ".")[0]; short != "" {
				aliases = append(aliases, short)
			}
		}
		if namespace != "" {
			aliases = append(aliases, fmt.Sprintf("postgres.%s.svc.cluster.local", namespace))
		}
		src := "k8s_env:postgres"
		if cluster != nil {
			src = "cluster_workload:postgres"
		}
		attach(core.SandboxService{
			Name:  "postgres",
			Image: "postgres:16-alpine",
			Env: map[string]string{
				"POSTGRES_USER":     pgUser,
				"POSTGRES_PASSWORD": pgUser,
				"POSTGRES_DB":       dbName,
			},
			Ports:       []int{pgPort},
			HostAliases: mergeUnique(nil, aliases),
			Source:      src,
		})
		*evidence = mergeUnique(*evidence, []string{src})
		dsn := fmt.Sprintf("postgresql://%s:%s@127.0.0.1:%d/%s?sslmode=disable", pgUser, pgUser, pgPort, dbName)
		for _, sp := range pgURLVars {
			if _, exists := env[sp.Name]; !exists {
				env[sp.Name] = dsn
			}
		}
		if pgHostVar != "" {
			env[pgHostVar] = "127.0.0.1"
		}
		if pgUserVar != "" {
			if _, exists := env[pgUserVar]; !exists {
				env[pgUserVar] = "postgres"
			}
		}
		if pgPassVar != "" {
			if _, exists := env[pgPassVar]; !exists {
				env[pgPassVar] = "postgres"
			}
		}
		if pgDB != "" {
			env["POSTGRES_DB"] = pgDB
		}
	}

	if redisHost != "" || redisHostVar != "" || len(redisURLVars) > 0 {
		aliases := []string{"redis"}
		if redisHost != "" && redisHost != "localhost" && redisHost != "127.0.0.1" {
			aliases = append(aliases, redisHost)
			if short := strings.Split(redisHost, ".")[0]; short != "" {
				aliases = append(aliases, short)
			}
		}
		if namespace != "" {
			aliases = append(aliases, fmt.Sprintf("redis.%s.svc.cluster.local", namespace))
		}
		src := "k8s_env:redis"
		if cluster != nil {
			src = "cluster_workload:redis"
		}
		attach(core.SandboxService{
			Name:        "redis",
			Image:       "redis:7-alpine",
			Ports:       []int{6379},
			HostAliases: mergeUnique(nil, aliases),
			Source:      src,
		})
		*evidence = mergeUnique(*evidence, []string{src})
		for _, sp := range redisURLVars {
			if _, exists := env[sp.Name]; !exists {
				env[sp.Name] = "redis://127.0.0.1:6379/0"
			}
		}
		if redisHostVar != "" {
			env[redisHostVar] = "127.0.0.1"
		}
	}

	if len(mysqlURLVars) > 0 {
		attach(core.SandboxService{
			Name:        "mysql",
			Image:       "mysql:8",
			Env:         map[string]string{"MYSQL_ROOT_PASSWORD": "root", "MYSQL_DATABASE": "app"},
			Ports:       []int{3306},
			HostAliases: []string{"mysql"},
			Source:      "k8s_env:mysql",
		})
		for _, sp := range mysqlURLVars {
			if _, exists := env[sp.Name]; !exists {
				env[sp.Name] = "mysql://root:root@127.0.0.1:3306/app"
			}
		}
	}

	if len(mongoURLVars) > 0 {
		attach(core.SandboxService{
			Name:        "mongo",
			Image:       "mongo:7",
			Ports:       []int{27017},
			HostAliases: []string{"mongo", "mongodb"},
			Source:      "k8s_env:mongo",
		})
		for _, sp := range mongoURLVars {
			if _, exists := env[sp.Name]; !exists {
				env[sp.Name] = "mongodb://127.0.0.1:27017/app"
			}
		}
	}

	if len(amqpURLVars) > 0 {
		attach(core.SandboxService{
			Name:        "rabbitmq",
			Image:       "rabbitmq:3-alpine",
			Ports:       []int{5672},
			HostAliases: []string{"rabbitmq"},
			Source:      "k8s_env:rabbitmq",
		})
		for _, sp := range amqpURLVars {
			if _, exists := env[sp.Name]; !exists {
				env[sp.Name] = "amqp://guest:guest@127.0.0.1:5672/"
			}
		}
	}
}

func sanitizeDBName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else if r == '-' {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

var hostPortRe = regexp.MustCompile(`^([a-zA-Z0-9][a-zA-Z0-9._-]*):(\d{2,5})$`)

func inferServiceFromHostPort(envName, rawVal string) (core.SandboxService, bool) {
	m := hostPortRe.FindStringSubmatch(strings.TrimSpace(rawVal))
	if len(m) != 3 {
		return core.SandboxService{}, false
	}
	host := m[1]
	port, err := strconv.Atoi(m[2])
	if err != nil || port <= 0 || port > 65535 {
		return core.SandboxService{}, false
	}
	var aliases []string
	if host != "localhost" && host != "127.0.0.1" && host != "0.0.0.0" {
		aliases = append(aliases, host)
		if short := strings.Split(host, ".")[0]; short != "" && short != host {
			aliases = append(aliases, short)
		}
	}
	lowHost := strings.ToLower(host)
	switch {
	case port == 5432 || strings.Contains(lowHost, "postgres"):
		return core.SandboxService{
			Name:  "postgres",
			Image: "postgres:16-alpine",
			Env: map[string]string{
				"POSTGRES_USER":     "postgres",
				"POSTGRES_PASSWORD": "postgres",
				"POSTGRES_DB":       "postgres",
			},
			Ports:       []int{port},
			HostAliases: aliases,
			Source:      "hostport:" + envName,
		}, true
	case port == 6379 || strings.Contains(lowHost, "redis") || strings.Contains(lowHost, "valkey"):
		return core.SandboxService{
			Name:        "redis",
			Image:       "redis:7-alpine",
			Ports:       []int{port},
			HostAliases: aliases,
			Source:      "hostport:" + envName,
		}, true
	case port == 3306 || strings.Contains(lowHost, "mysql") || strings.Contains(lowHost, "mariadb"):
		return core.SandboxService{
			Name:        "mysql",
			Image:       "mysql:8",
			Env:         map[string]string{"MYSQL_ROOT_PASSWORD": "root"},
			Ports:       []int{port},
			HostAliases: aliases,
			Source:      "hostport:" + envName,
		}, true
	case port == 27017 || strings.Contains(lowHost, "mongo"):
		return core.SandboxService{
			Name:        "mongo",
			Image:       "mongo:7",
			Ports:       []int{port},
			HostAliases: aliases,
			Source:      "hostport:" + envName,
		}, true
	case port == 5672 || strings.Contains(lowHost, "rabbit"):
		return core.SandboxService{
			Name:        "rabbitmq",
			Image:       "rabbitmq:3-alpine",
			Ports:       []int{port},
			HostAliases: aliases,
			Source:      "hostport:" + envName,
		}, true
	}
	return core.SandboxService{}, false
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
				Image:       strings.TrimSpace(s.Image),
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
				for _, line := range strings.Split(step.Run, "\n") {
					trimmed := strings.TrimSpace(line)
					if strings.HasSuffix(trimmed, " &") {
						cmd := strings.TrimSpace(strings.TrimSuffix(trimmed, "&"))
						if cmd != "" && !strings.HasPrefix(cmd, "#") {
							appStart = []string{"sh", "-c", cmd}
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
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return nil, nil
	}
	envs := map[string]string{}
	if vars, ok := doc["variables"].(map[string]any); ok {
		for k, v := range vars {
			envs[k] = fmt.Sprint(v)
		}
	}
	var svcs []core.SandboxService
	extractSvcList := func(raw any) {
		list, ok := raw.([]any)
		if !ok {
			return
		}
		for _, item := range list {
			switch v := item.(type) {
			case string:
				img := strings.TrimSpace(v)
				if img == "" {
					continue
				}
				name := imageBaseName(img)
				var ports []int
				if pt := defaultPortForImage(img); pt > 0 {
					ports = []int{pt}
				}
				svcs = append(svcs, core.SandboxService{
					Name:        name,
					Image:       img,
					Ports:       ports,
					HostAliases: []string{name},
					Source:      "gitlab_ci:" + path,
				})
			case map[string]any:
				img, _ := v["name"].(string)
				img = strings.TrimSpace(img)
				if img == "" {
					continue
				}
				alias, _ := v["alias"].(string)
				name := alias
				if name == "" {
					name = imageBaseName(img)
				}
				var ports []int
				if pt := defaultPortForImage(img); pt > 0 {
					ports = []int{pt}
				}
				aliases := []string{name}
				if alias != "" && alias != name {
					aliases = append(aliases, alias)
				}
				svcs = append(svcs, core.SandboxService{
					Name:        name,
					Image:       img,
					Ports:       ports,
					HostAliases: aliases,
					Source:      "gitlab_ci:" + path,
				})
			}
		}
	}
	extractSvcList(doc["services"])
	for _, val := range doc {
		if job, ok := val.(map[string]any); ok {
			extractSvcList(job["services"])
			if vars, ok := job["variables"].(map[string]any); ok {
				for k, v := range vars {
					if _, exists := envs[k]; !exists {
						envs[k] = fmt.Sprint(v)
					}
				}
			}
		}
	}
	return svcs, envs
}

func parseComposeDependencies(path, content string) ([]core.SandboxService, map[string]string) {
	var doc struct {
		Services map[string]struct {
			Image       string `yaml:"image"`
			Build       any    `yaml:"build"`
			Ports       []any  `yaml:"ports"`
			Environment any    `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return nil, nil
	}
	envs := map[string]string{}
	var svcs []core.SandboxService
	for name, s := range doc.Services {
		sEnv := parseComposeEnv(s.Environment)
		if s.Build != nil || strings.TrimSpace(s.Image) == "" {
			for k, v := range sEnv {
				if _, exists := envs[k]; !exists {
					envs[k] = v
				}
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
			Image:       strings.TrimSpace(s.Image),
			Env:         sEnv,
			Ports:       ports,
			HostAliases: []string{name},
			Source:      "compose:" + path,
		})
	}
	return svcs, envs
}

func parseComposeEnv(raw any) map[string]string {
	out := map[string]string{}
	switch v := raw.(type) {
	case map[string]any:
		for k, val := range v {
			if val != nil {
				out[k] = fmt.Sprint(val)
			}
		}
	case []any:
		for _, item := range v {
			s := fmt.Sprint(item)
			if k, val, ok := strings.Cut(s, "="); ok {
				out[strings.TrimSpace(k)] = strings.TrimSpace(val)
			}
		}
	}
	return out
}

func parseK8sManifestEnvSpecs(content string) ([]WorkloadEnvSpec, string, string) {
	var specs []WorkloadEnvSpec
	namespace := ""
	workload := ""
	dec := yaml.NewDecoder(strings.NewReader(content))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc == nil {
			continue
		}
		if meta, ok := doc["metadata"].(map[string]any); ok {
			if ns, _ := meta["namespace"].(string); ns != "" && namespace == "" {
				namespace = ns
			}
			if n, _ := meta["name"].(string); n != "" && workload == "" {
				workload = n
			}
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
				if strings.TrimSpace(name) == "" {
					continue
				}
				sp := WorkloadEnvSpec{Name: name}
				if val, ok := em["value"].(string); ok && val != "" && !strings.Contains(val, "$(") {
					sp.Value = val
				}
				if vf, ok := em["valueFrom"].(map[string]any); ok {
					if skr, ok := vf["secretKeyRef"].(map[string]any); ok {
						sp.SecretName, _ = skr["name"].(string)
						sp.SecretKey, _ = skr["key"].(string)
					}
					if cmr, ok := vf["configMapKeyRef"].(map[string]any); ok {
						sp.ConfigName, _ = cmr["name"].(string)
						sp.ConfigKey, _ = cmr["key"].(string)
					}
				}
				if sp.Value != "" || sp.SecretName != "" || sp.ConfigName != "" {
					specs = append(specs, sp)
				}
			}
		}
	}
	return specs, namespace, workload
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
