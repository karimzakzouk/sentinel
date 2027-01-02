package discovery

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// WorkloadRuntimeSpec captures the live workload's runtime definition from Kubernetes
// (PodSpec/Deployment container spec) or repository Deployment manifests.
type WorkloadRuntimeSpec struct {
	Image         string            `json:"image,omitempty"`
	Command       []string          `json:"command,omitempty"`
	Args          []string          `json:"args,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	Ports         []int             `json:"ports,omitempty"`
	ReadinessPath string            `json:"readiness_path,omitempty"`
	ReadinessPort int               `json:"readiness_port,omitempty"`
	LivenessPath  string            `json:"liveness_path,omitempty"`
	LivenessPort  int               `json:"liveness_port,omitempty"`
}

// ReplayRecipe holds the discovered, language-agnostic steps to build and start a service
// in the sandbox for deterministic HTTP replay, cached on FrozenRecipe once verified.
type ReplayRecipe struct {
	Source        string            `json:"source,omitempty"`
	BuildCommands [][]string        `json:"build_commands,omitempty"`
	StartCommand  []string          `json:"start_command,omitempty"`
	WorkDir       string            `json:"work_dir,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	Port          int               `json:"port,omitempty"`
	HealthPath    string            `json:"health_path,omitempty"`
	Verified      bool              `json:"verified,omitempty"`
}

// DockerfileCopyFrom represents a multi-stage COPY --from=<stage> <src> <dst> instruction.
type DockerfileCopyFrom struct {
	From string
	Src  string
	Dst  string
}

// DockerfileStage captures one FROM stage of a parsed Dockerfile.
type DockerfileStage struct {
	Index           int
	Image           string
	Alias           string
	WorkDir         string
	Env             map[string]string
	Expose          []int
	HealthcheckPath string
	Entrypoint      []string
	EntrypointShell bool
	Cmd             []string
	CmdShell        bool
	BuildRuns       []string
	CopyFrom        []DockerfileCopyFrom
	HasSourceCopy   bool
}

// ParsedDockerfile holds all stages parsed from a Dockerfile.
type ParsedDockerfile struct {
	Stages []DockerfileStage
}

var (
	reFromDirective  = regexp.MustCompile(`(?i)^FROM\s+(?:--platform=\S+\s+)?(\S+)(?:\s+AS\s+(\S+))?`)
	reCopyFromFlag   = regexp.MustCompile(`(?i)^--from=(\S+)`)
	reHealthcheckURL = regexp.MustCompile(`https?://(?:localhost|127\.0\.0\.1|0\.0\.0\.0)(?::\d+)?(/[A-Za-z0-9_./?&=%-]*)`)
	rePortNumber     = regexp.MustCompile(`^(\d+)`)
	reFlagPort       = regexp.MustCompile(`(?:--port|-p)(?:=|\s+)(\d+)`)
	reBindPort       = regexp.MustCompile(`:(\d+)\s*$`)
)

// ParseDockerfile parses a Dockerfile (including multi-stage builds, line continuations,
// WORKDIR, ENV, EXPOSE, HEALTHCHECK, COPY --from, RUN, ENTRYPOINT, and CMD in shell or exec form).
func ParseDockerfile(content string) (*ParsedDockerfile, error) {
	lines := joinDockerfileContinuations(content)
	parsed := &ParsedDockerfile{}
	var cur *DockerfileStage

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		instr := strings.ToUpper(fields[0])
		rest := strings.TrimSpace(trimmed[len(fields[0]):])

		if instr == "FROM" {
			m := reFromDirective.FindStringSubmatch(trimmed)
			if len(m) >= 2 {
				st := DockerfileStage{
					Index: len(parsed.Stages),
					Image: m[1],
					Env:   map[string]string{},
				}
				if len(m) >= 3 {
					st.Alias = strings.ToLower(m[2])
				}
				parsed.Stages = append(parsed.Stages, st)
				cur = &parsed.Stages[len(parsed.Stages)-1]
			}
			continue
		}
		if cur == nil {
			continue
		}

		switch instr {
		case "WORKDIR":
			wd := strings.Trim(strings.TrimSpace(rest), `"'`)
			if wd != "" {
				if strings.HasPrefix(wd, "/") || cur.WorkDir == "" {
					cur.WorkDir = filepath.ToSlash(filepath.Clean(wd))
				} else {
					cur.WorkDir = filepath.ToSlash(filepath.Clean(cur.WorkDir + "/" + wd))
				}
			}
		case "ENV":
			parseDockerfileEnv(rest, cur.Env)
		case "EXPOSE":
			for _, tok := range strings.Fields(rest) {
				if m := rePortNumber.FindStringSubmatch(tok); len(m) == 2 {
					if p, err := strconv.Atoi(m[1]); err == nil && p > 0 && p <= 65535 {
						cur.Expose = append(cur.Expose, p)
					}
				}
			}
		case "HEALTHCHECK":
			if m := reHealthcheckURL.FindStringSubmatch(rest); len(m) == 2 {
				cur.HealthcheckPath = m[1]
			}
		case "ENTRYPOINT":
			args, shellForm := parseDockerfileCmdOrEntrypoint(rest)
			cur.Entrypoint = args
			cur.EntrypointShell = shellForm
		case "CMD":
			args, shellForm := parseDockerfileCmdOrEntrypoint(rest)
			cur.Cmd = args
			cur.CmdShell = shellForm
		case "COPY", "ADD":
			parts := strings.Fields(rest)
			var fromStage string
			var positional []string
			for _, tok := range parts {
				if m := reCopyFromFlag.FindStringSubmatch(tok); len(m) == 2 {
					fromStage = strings.ToLower(m[1])
					continue
				}
				if strings.HasPrefix(tok, "--") {
					continue
				}
				positional = append(positional, tok)
			}
			if fromStage != "" && len(positional) >= 2 {
				dst := positional[len(positional)-1]
				for _, src := range positional[:len(positional)-1] {
					cur.CopyFrom = append(cur.CopyFrom, DockerfileCopyFrom{
						From: fromStage,
						Src:  src,
						Dst:  dst,
					})
				}
			} else if fromStage == "" && len(positional) >= 2 {
				// Track when repository source files are copied into the stage.
				for _, src := range positional[:len(positional)-1] {
					if isSourceCopyPath(src) {
						cur.HasSourceCopy = true
					}
				}
			}
		case "RUN":
			runCmd := parseDockerfileRun(rest)
			if runCmd != "" && cur.HasSourceCopy && isBuildRunCommand(runCmd) {
				cur.BuildRuns = append(cur.BuildRuns, runCmd)
			}
		}
	}

	if len(parsed.Stages) == 0 {
		return nil, fmt.Errorf("no FROM stage found in Dockerfile")
	}
	return parsed, nil
}

// joinDockerfileContinuations merges backslash-continued lines into single logical instructions.
func joinDockerfileContinuations(content string) []string {
	rawLines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var out []string
	var buf strings.Builder
	for _, raw := range rawLines {
		trimmed := strings.TrimRight(raw, " 	")
		if buf.Len() == 0 {
			if strings.HasPrefix(strings.TrimSpace(trimmed), "#") {
				continue
			}
		} else {
			if strings.HasPrefix(strings.TrimSpace(trimmed), "#") {
				continue
			}
		}
		if strings.HasSuffix(trimmed, "\\") {
			buf.WriteString(strings.TrimSuffix(trimmed, "\\"))
			buf.WriteByte(' ')
			continue
		}
		buf.WriteString(trimmed)
		out = append(out, buf.String())
		buf.Reset()
	}
	if buf.Len() > 0 {
		out = append(out, buf.String())
	}
	return out
}

func parseDockerfileEnv(rest string, dst map[string]string) {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return
	}
	// Legacy form: ENV KEY value (no '=' in first token)
	firstSp := strings.IndexAny(rest, " 	")
	if firstSp > 0 && !strings.Contains(rest[:firstSp], "=") {
		k := rest[:firstSp]
		v := strings.TrimSpace(rest[firstSp+1:])
		dst[k] = unquoteSimple(v)
		return
	}
	// Key=Value form (potentially multiple pairs with quoted values)
	i := 0
	for i < len(rest) {
		for i < len(rest) && (rest[i] == ' ' || rest[i] == '	') {
			i++
		}
		if i >= len(rest) {
			break
		}
		eq := strings.IndexByte(rest[i:], '=')
		if eq <= 0 {
			break
		}
		key := rest[i : i+eq]
		i += eq + 1
		if i >= len(rest) {
			dst[key] = ""
			break
		}
		var val strings.Builder
		if rest[i] == '"' || rest[i] == '\'' {
			q := rest[i]
			i++
			for i < len(rest) && rest[i] != q {
				if rest[i] == '\\' && i+1 < len(rest) {
					i++
				}
				val.WriteByte(rest[i])
				i++
			}
			if i < len(rest) && rest[i] == q {
				i++
			}
		} else {
			for i < len(rest) && rest[i] != ' ' && rest[i] != '	' {
				val.WriteByte(rest[i])
				i++
			}
		}
		dst[key] = val.String()
	}
}

func unquoteSimple(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func parseDockerfileCmdOrEntrypoint(rest string) ([]string, bool) {
	rest = strings.TrimSpace(rest)
	if strings.HasPrefix(rest, "[") && strings.HasSuffix(rest, "]") {
		var arr []string
		if json.Unmarshal([]byte(rest), &arr) == nil && len(arr) > 0 {
			return arr, false
		}
	}
	if rest == "" {
		return nil, false
	}
	return []string{"sh", "-c", rest}, true
}

func parseDockerfileRun(rest string) string {
	rest = strings.TrimSpace(rest)
	// Strip RUN --mount=... / --network=... flags
	for strings.HasPrefix(rest, "--") {
		sp := strings.IndexAny(rest, " 	")
		if sp < 0 {
			return ""
		}
		rest = strings.TrimSpace(rest[sp+1:])
	}
	if strings.HasPrefix(rest, "[") && strings.HasSuffix(rest, "]") {
		var arr []string
		if json.Unmarshal([]byte(rest), &arr) == nil && len(arr) > 0 {
			return strings.Join(arr, " ")
		}
	}
	return rest
}

func isSourceCopyPath(src string) bool {
	s := strings.TrimSuffix(strings.TrimPrefix(src, "./"), "/")
	if s == "" || s == "." {
		return true
	}
	// Copying a directory (e.g. src/, app/, cmd/, internal/, pkg/) or whole repo copies source.
	if strings.HasSuffix(src, "/") {
		return true
	}
	// Single lockfile/manifest copies before dependency install do NOT mean source is copied yet.
	low := strings.ToLower(filepath.Base(s))
	switch low {
	case "go.mod", "go.sum", "package.json", "package-lock.json", "yarn.lock", "pnpm-lock.yaml",
		"requirements.txt", "pyproject.toml", "poetry.lock", "cargo.toml", "cargo.lock",
		"pom.xml", "gemfile", "gemfile.lock", "tsconfig.json":
		return false
	}
	return true
}

func isBuildRunCommand(cmd string) bool {
	low := strings.ToLower(strings.TrimSpace(cmd))
	if low == "" {
		return false
	}
	// Skip OS user/group/package management and pruning steps not needed for in-sandbox source builds.
	skipPrefixes := []string{
		"apt-get ", "apt ", "apk ", "yum ", "dnf ", "microdnf ",
		"groupadd ", "useradd ", "addgroup ", "adduser ", "chown ", "chmod ",
		"npm prune", "rm -rf /var/lib/apt", "mkdir src && echo",
	}
	for _, p := range skipPrefixes {
		if strings.HasPrefix(low, p) {
			return false
		}
	}
	// Skip dummy layer-cache builds (e.g. "cargo build --release || true")
	if strings.HasSuffix(low, "|| true") {
		return false
	}
	return true
}

// findStage looks up a stage by alias (case-insensitive) or numeric index.
func (p *ParsedDockerfile) findStage(ref string) *DockerfileStage {
	low := strings.ToLower(strings.TrimSpace(ref))
	for i := range p.Stages {
		if p.Stages[i].Alias != "" && p.Stages[i].Alias == low {
			return &p.Stages[i]
		}
	}
	if idx, err := strconv.Atoi(low); err == nil && idx >= 0 && idx < len(p.Stages) {
		return &p.Stages[idx]
	}
	return nil
}

// DeriveReplayRecipe derives a language-agnostic ReplayRecipe from the live workload's runtime
// definition (Kubernetes pod spec or repo Deployment manifest) and the repository's Dockerfile.
func DeriveReplayRecipe(repoDir string, runtime *WorkloadRuntimeSpec) *ReplayRecipe {
	if runtime == nil && repoDir != "" {
		runtime = ExtractWorkloadRuntimeFromRepoManifests(repoDir)
	}

	var df *ParsedDockerfile
	if repoDir != "" {
		if raw, err := os.ReadFile(filepath.Join(repoDir, "Dockerfile")); err == nil && len(raw) > 0 {
			df, _ = ParseDockerfile(string(raw))
		}
	}

	if df == nil && runtime == nil {
		return nil
	}

	recipe := &ReplayRecipe{
		Env: map[string]string{},
	}

	var finalStage *DockerfileStage
	if df != nil && len(df.Stages) > 0 {
		finalStage = &df.Stages[len(df.Stages)-1]
		recipe.WorkDir = finalStage.WorkDir
		for k, v := range finalStage.Env {
			recipe.Env[k] = v
		}
	}

	// Derive build steps + multi-stage artifact copies from referenced builder stage(s).
	if df != nil && finalStage != nil {
		seenBuilder := map[int]bool{}
		for _, cf := range finalStage.CopyFrom {
			bStage := df.findStage(cf.From)
			if bStage == nil {
				continue
			}
			if !seenBuilder[bStage.Index] {
				seenBuilder[bStage.Index] = true
				for _, runCmd := range bStage.BuildRuns {
					recipe.BuildCommands = append(recipe.BuildCommands, []string{"sh", "-c", runCmd})
				}
			}
			if cpCmd := buildArtifactCopyCommand(bStage, finalStage, cf); cpCmd != "" {
				recipe.BuildCommands = append(recipe.BuildCommands, []string{"sh", "-c", cpCmd})
			}
		}
		// Single-stage Dockerfile with post-source build RUNs (no COPY --from).
		if len(seenBuilder) == 0 {
			for _, runCmd := range finalStage.BuildRuns {
				recipe.BuildCommands = append(recipe.BuildCommands, []string{"sh", "-c", runCmd})
			}
		}
	}

	// Compose effective start command following exact OCI + Kubernetes precedence:
	// - podSpec.Command overrides Dockerfile ENTRYPOINT (and clears Dockerfile CMD if podSpec.Args is empty)
	// - podSpec.Args overrides Dockerfile CMD
	var effEntrypoint, effCmd []string
	if finalStage != nil {
		effEntrypoint = append(effEntrypoint, finalStage.Entrypoint...)
		effCmd = append(effCmd, finalStage.Cmd...)
	}
	if runtime != nil {
		if len(runtime.Command) > 0 {
			effEntrypoint = append([]string(nil), runtime.Command...)
			if len(runtime.Args) > 0 {
				effCmd = append([]string(nil), runtime.Args...)
			} else {
				effCmd = nil
			}
		} else if len(runtime.Args) > 0 {
			effCmd = append([]string(nil), runtime.Args...)
		}
		for k, v := range runtime.Env {
			if v != "" {
				recipe.Env[k] = v
			}
		}
	}

	var startCmd []string
	if len(effEntrypoint) > 0 {
		startCmd = append(startCmd, effEntrypoint...)
		startCmd = append(startCmd, effCmd...)
	} else {
		startCmd = append(startCmd, effCmd...)
	}
	if len(startCmd) == 0 {
		return nil
	}

	// Rewrite references to runtime WORKDIR (e.g. /app/shipping-api.jar -> ./shipping-api.jar)
	// so the command runs cleanly directly inside the sandbox repo checkout without requiring /app.
	if finalStage != nil && finalStage.WorkDir != "" && finalStage.WorkDir != "/" {
		wdPrefix := strings.TrimRight(finalStage.WorkDir, "/") + "/"
		for i := range startCmd {
			startCmd[i] = rewriteWorkDirRefs(startCmd[i], wdPrefix)
		}
	}
	recipe.StartCommand = startCmd

	// Discover port (priority: podSpec probes/ports -> Dockerfile EXPOSE -> ENV -> start command flags -> 8080).
	if runtime != nil {
		switch {
		case runtime.ReadinessPort > 0:
			recipe.Port = runtime.ReadinessPort
		case runtime.LivenessPort > 0:
			recipe.Port = runtime.LivenessPort
		case len(runtime.Ports) > 0 && runtime.Ports[0] > 0:
			recipe.Port = runtime.Ports[0]
		}
	}
	if recipe.Port == 0 && finalStage != nil && len(finalStage.Expose) > 0 {
		recipe.Port = finalStage.Expose[0]
	}
	if recipe.Port == 0 {
		for _, k := range []string{"PORT", "SERVER_PORT", "HEALTH_PORT", "HTTP_PORT"} {
			if p, err := strconv.Atoi(recipe.Env[k]); err == nil && p > 0 {
				recipe.Port = p
				break
			}
		}
	}
	if recipe.Port == 0 {
		if m := reBindPort.FindStringSubmatch(recipe.Env["BIND"]); len(m) == 2 {
			if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
				recipe.Port = p
			}
		}
	}
	if recipe.Port == 0 {
		if m := reFlagPort.FindStringSubmatch(strings.Join(startCmd, " ")); len(m) == 2 {
			if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
				recipe.Port = p
			}
		}
	}
	if recipe.Port == 0 {
		recipe.Port = 8080
	}

	// Discover health path (priority: podSpec readiness -> liveness -> Dockerfile HEALTHCHECK -> /health).
	if runtime != nil {
		switch {
		case runtime.ReadinessPath != "":
			recipe.HealthPath = runtime.ReadinessPath
		case runtime.LivenessPath != "":
			recipe.HealthPath = runtime.LivenessPath
		}
	}
	if recipe.HealthPath == "" && finalStage != nil && finalStage.HealthcheckPath != "" {
		recipe.HealthPath = finalStage.HealthcheckPath
	}
	if recipe.HealthPath == "" {
		recipe.HealthPath = "/health"
	}

	switch {
	case df != nil && runtime != nil:
		recipe.Source = "dockerfile+pod_spec"
	case df != nil:
		recipe.Source = "dockerfile"
	default:
		recipe.Source = "pod_spec"
	}
	return recipe
}

// buildArtifactCopyCommand translates a runtime stage's COPY --from=<builder> <src> <dst>
// for built binaries/jars/bundles into a workspace-local cp command (without needing root).
func buildArtifactCopyCommand(builder, runtime *DockerfileStage, cf DockerfileCopyFrom) string {
	src := strings.TrimSpace(cf.Src)
	dst := strings.TrimSpace(cf.Dst)
	// Skip runtime library/site-package/source-tree copies that are already present in the sandbox image/workspace.
	for _, skip := range []string{"/usr/local/lib", "/usr/local/bundle", "/node_modules", "/package.json", "/app/app"} {
		if strings.Contains(src, skip) {
			return ""
		}
	}
	if src == "/app" && (dst == "/app" || dst == "." || dst == "./") {
		return ""
	}
	if builder.WorkDir != "" && strings.TrimRight(src, "/") == strings.TrimRight(builder.WorkDir, "/") {
		return ""
	}
	if strings.HasSuffix(src, "/dist") && (dst == "./dist" || dst == "dist" || dst == "/app/dist") {
		return ""
	}
	if strings.HasSuffix(src, "/bin") && strings.HasPrefix(src, "/usr/local/") {
		return ""
	}

	// Resolve source relative to builder WORKDIR -> workspace "."
	resolvedSrc := src
	if builder.WorkDir != "" && builder.WorkDir != "/" {
		bPrefix := strings.TrimRight(builder.WorkDir, "/") + "/"
		if strings.HasPrefix(resolvedSrc, bPrefix) {
			resolvedSrc = "./" + strings.TrimPrefix(resolvedSrc, bPrefix)
		}
	}

	// Resolve destination:
	// - /usr/local/bin/<name> or /bin/<name> -> ./.sentinel-bin/<name> (added to PATH in replay)
	// - <runtime.WorkDir>/<rel> -> ./<rel>
	// - "." or "./" -> "./"
	resolvedDst := dst
	if strings.HasPrefix(resolvedDst, "/usr/local/bin/") || strings.HasPrefix(resolvedDst, "/usr/bin/") {
		base := filepath.Base(resolvedDst)
		return fmt.Sprintf("mkdir -p .sentinel-bin && cp -a %s .sentinel-bin/%s", resolvedSrc, base)
	}
	if runtime.WorkDir != "" && runtime.WorkDir != "/" {
		rPrefix := strings.TrimRight(runtime.WorkDir, "/") + "/"
		if strings.HasPrefix(resolvedDst, rPrefix) {
			resolvedDst = "./" + strings.TrimPrefix(resolvedDst, rPrefix)
		}
	}
	if resolvedDst == "." || resolvedDst == "./" {
		return fmt.Sprintf("cp -a %s ./", resolvedSrc)
	}
	if strings.HasPrefix(resolvedDst, "./") {
		dir := filepath.Dir(resolvedDst)
		if dir != "." {
			return fmt.Sprintf("mkdir -p %s && cp -a %s %s", dir, resolvedSrc, resolvedDst)
		}
		return fmt.Sprintf("cp -a %s %s", resolvedSrc, resolvedDst)
	}
	return ""
}

// ExtractWorkloadRuntimeFromRepoManifests parses Kubernetes Deployment/StatefulSet/DaemonSet
// YAML manifests inside the repo (k8s/, deploy/, manifests/) as a fallback when no live cluster
// inspection context is present.
func ExtractWorkloadRuntimeFromRepoManifests(repoDir string) *WorkloadRuntimeSpec {
	var paths []string
	for _, dir := range []string{"k8s", "deploy", "manifests", "kubernetes"} {
		matches, _ := filepath.Glob(filepath.Join(repoDir, dir, "*.y*ml"))
		paths = append(paths, matches...)
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) == 0 {
			continue
		}
		if spec := ParseK8sWorkloadYAML(raw); spec != nil {
			return spec
		}
	}
	return nil
}

// ParseK8sWorkloadYAML extracts a WorkloadRuntimeSpec from a Kubernetes Deployment/StatefulSet/DaemonSet YAML.
func ParseK8sWorkloadYAML(raw []byte) *WorkloadRuntimeSpec {
	type httpGet struct {
		Path string `yaml:"path"`
		Port any    `yaml:"port"`
	}
	type probe struct {
		HTTPGet *httpGet `yaml:"httpGet"`
	}
	type portSpec struct {
		ContainerPort int `yaml:"containerPort"`
	}
	type envSpec struct {
		Name  string `yaml:"name"`
		Value string `yaml:"value"`
	}
	type container struct {
		Name           string     `yaml:"name"`
		Image          string     `yaml:"image"`
		Command        []string   `yaml:"command"`
		Args           []string   `yaml:"args"`
		Env            []envSpec  `yaml:"env"`
		Ports          []portSpec `yaml:"ports"`
		ReadinessProbe *probe     `yaml:"readinessProbe"`
		LivenessProbe  *probe     `yaml:"livenessProbe"`
	}
	type doc struct {
		Kind string `yaml:"kind"`
		Spec struct {
			Template struct {
				Spec struct {
					Containers []container `yaml:"containers"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}

	var d doc
	if err := yaml.Unmarshal(raw, &d); err != nil {
		return nil
	}
	kind := strings.ToLower(strings.TrimSpace(d.Kind))
	if kind != "deployment" && kind != "statefulset" && kind != "daemonset" {
		return nil
	}
	if len(d.Spec.Template.Spec.Containers) == 0 {
		return nil
	}
	c := d.Spec.Template.Spec.Containers[0]
	out := &WorkloadRuntimeSpec{
		Image:   c.Image,
		Command: append([]string(nil), c.Command...),
		Args:    append([]string(nil), c.Args...),
		Env:     map[string]string{},
	}
	for _, ev := range c.Env {
		if ev.Name != "" && ev.Value != "" {
			out.Env[ev.Name] = ev.Value
		}
	}
	for _, pt := range c.Ports {
		if pt.ContainerPort > 0 {
			out.Ports = append(out.Ports, pt.ContainerPort)
		}
	}
	parsePortAny := func(v any) int {
		switch x := v.(type) {
		case int:
			return x
		case string:
			n, _ := strconv.Atoi(x)
			return n
		}
		return 0
	}
	if c.ReadinessProbe != nil && c.ReadinessProbe.HTTPGet != nil {
		out.ReadinessPath = c.ReadinessProbe.HTTPGet.Path
		out.ReadinessPort = parsePortAny(c.ReadinessProbe.HTTPGet.Port)
	}
	if c.LivenessProbe != nil && c.LivenessProbe.HTTPGet != nil {
		out.LivenessPath = c.LivenessProbe.HTTPGet.Path
		out.LivenessPort = parsePortAny(c.LivenessProbe.HTTPGet.Port)
	}
	return out
}

// rewriteWorkDirRefs rewrites absolute references to the runtime WORKDIR (e.g. "/app/x.jar")
// into workspace-relative "./x.jar". Relative paths such as "./app/sidekiq_init.rb" merely
// contain the same characters and must be left untouched.
func rewriteWorkDirRefs(tok, wdPrefix string) string {
	if strings.HasPrefix(tok, wdPrefix) {
		return "./" + strings.TrimPrefix(tok, wdPrefix)
	}
	var b strings.Builder
	rest := tok
	for {
		idx := strings.Index(rest, wdPrefix)
		if idx < 0 {
			b.WriteString(rest)
			return b.String()
		}
		// Only treat the match as an absolute path when it starts a shell word.
		boundary := idx == 0 || strings.ContainsRune(" \t\"'=(:", rune(rest[idx-1]))
		b.WriteString(rest[:idx])
		if boundary {
			b.WriteString("./")
		} else {
			b.WriteString(wdPrefix)
		}
		rest = rest[idx+len(wdPrefix):]
	}
}
