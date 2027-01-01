package discovery

import (
	"regexp"
	"strings"
)

var (
	reExactVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+){1,3}$`)
	reGemfileRuby  = regexp.MustCompile(`(?m)^\s*ruby\s+["']([0-9]+(?:\.[0-9]+){1,3})["']`)
	reGoToolchain  = regexp.MustCompile(`(?m)^toolchain\s+go([0-9]+(?:\.[0-9]+){1,3})\s*$`)
	reImageVersion = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)*)(.*)$`)
	reRustChannel  = regexp.MustCompile(`(?m)^\s*channel\s*=\s*["']([0-9]+(?:\.[0-9]+){1,3})["']`)
)

// exactVersionPins collects exact runtime version pins declared by the repository.
// Floating constraints (for example "~> 3.3") are ignored.
func exactVersionPins(bundle EvidenceBundle) []string {
	seen := map[string]bool{}
	var pins []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		v = strings.TrimPrefix(v, "v")
		if !reExactVersion.MatchString(v) || seen[v] {
			return
		}
		seen[v] = true
		pins = append(pins, v)
	}
	for _, f := range bundle.Files {
		switch f.Path {
		case "Gemfile":
			if m := reGemfileRuby.FindStringSubmatch(f.Content); len(m) == 2 {
				add(m[1])
			}
		case ".ruby-version", ".python-version", ".nvmrc", ".node-version", ".go-version", ".java-version":
			add(strings.TrimSpace(strings.Split(f.Content, "\n")[0]))
		case ".tool-versions":
			for _, line := range strings.Split(f.Content, "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					add(fields[1])
				}
			}
		case "rust-toolchain":
			add(strings.TrimSpace(strings.Split(f.Content, "\n")[0]))
		case "rust-toolchain.toml":
			if m := reRustChannel.FindStringSubmatch(f.Content); len(m) == 2 {
				add(m[1])
			}
		case "go.mod":
			if m := reGoToolchain.FindStringSubmatch(f.Content); len(m) == 2 {
				add(m[1])
			}
		}
	}
	return pins
}

// refineImageWithPins returns more specific variants of an already discovered image
// when a repository pin is a stricter version of the image tag. The image name itself
// is not invented: only the version component of the discovered tag is replaced, and
// the original image remains a fallback candidate.
func refineImageWithPins(image string, pins []string) []string {
	image = strings.TrimSpace(image)
	if image == "" || len(pins) == 0 {
		return nil
	}
	slash := strings.LastIndex(image, "/")
	colon := strings.LastIndex(image, ":")
	if colon <= slash {
		return nil
	}
	repo := image[:colon]
	tag := image[colon+1:]
	m := reImageVersion.FindStringSubmatch(tag)
	if len(m) != 3 {
		return nil
	}
	tagVer, suffix := m[1], m[2]
	var out []string
	seen := map[string]bool{}
	for _, pin := range pins {
		if pin == tagVer {
			continue
		}
		if !strings.HasPrefix(pin, tagVer+".") {
			continue
		}
		refined := repo + ":" + pin + suffix
		if refined == image || seen[refined] {
			continue
		}
		seen[refined] = true
		out = append(out, refined)
	}
	return out
}

func expandCandidatesWithVersionPins(cands []RecipeCandidate, pins []string) []RecipeCandidate {
	if len(pins) == 0 {
		return cands
	}
	var out []RecipeCandidate
	for _, c := range cands {
		for _, img := range refineImageWithPins(c.SandboxImage, pins) {
			cp := c
			cp.SandboxImage = img
			cp.Rationale = strings.TrimSpace(c.Rationale + " (image refined to repository version pin " + img + ")")
			out = append(out, cp)
		}
		out = append(out, c)
	}
	return out
}
