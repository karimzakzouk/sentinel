package logs

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

var (
	reTimestamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`)
	reUUID      = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	reIP        = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`)
	reHex       = regexp.MustCompile(`\b0x[0-9a-fA-F]+\b`)
	reNumber    = regexp.MustCompile(`\b\d+(?:\.\d+)?\b`)
	reErrorLine = regexp.MustCompile(`(?i)(\b(panic(?:k?ed|s)?|fatal|error|exception|nil pointer|nullpointer|traceback|segfault|oom|exit code [1-9])\b|[a-z]+(exception|error)\b)`)
)

// TemplateResult is the normalized Drain log template for a log line.
type TemplateResult struct {
	ID       string `json:"id"`
	Template string `json:"template"`
	Count    int64  `json:"count"`
	IsNew    bool   `json:"is_new"`
	IsError  bool   `json:"is_error"`
}

type cluster struct {
	id     string
	tokens []string
	count  int64
}

type drainNode struct {
	children map[string]*drainNode
	clusters []*cluster
}

// Drain implements the Drain fixed-depth prefix tree log template miner.
type Drain struct {
	mu          sync.Mutex
	root        *drainNode
	depth       int
	simThresh   float64
	maxChildren int
}

func NewDrain(depth int, simThresh float64) *Drain {
	if depth < 2 {
		depth = 4
	}
	if simThresh <= 0 || simThresh > 1 {
		simThresh = 0.5
	}
	return &Drain{
		root:        &drainNode{children: make(map[string]*drainNode)},
		depth:       depth,
		simThresh:   simThresh,
		maxChildren: 100,
	}
}

func maskLine(line string) string {
	s := reTimestamp.ReplaceAllString(line, "<TS>")
	s = reUUID.ReplaceAllString(s, "<UUID>")
	s = reIP.ReplaceAllString(s, "<IP>")
	s = reHex.ReplaceAllString(s, "<HEX>")
	s = reNumber.ReplaceAllString(s, "<NUM>")
	return s
}

// Add ingests a raw log line and returns its matched or newly created template.
func (d *Drain) Add(rawLine string) TemplateResult {
	isErr := reErrorLine.MatchString(rawLine)
	masked := maskLine(strings.TrimSpace(rawLine))
	tokens := strings.Fields(masked)
	if len(tokens) == 0 {
		return TemplateResult{ID: "empty", Template: "", IsError: isErr}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	// Level 1: token length bucket.
	lenKey := strconv.Itoa(len(tokens))
	node := d.getOrCreateChild(d.root, lenKey)

	// Levels 2..depth: prefix tokens.
	for i := 0; i < d.depth-2 && i < len(tokens); i++ {
		tok := tokens[i]
		if strings.HasPrefix(tok, "<") && strings.HasSuffix(tok, ">") {
			tok = "<*>"
		}
		if next, ok := node.children[tok]; ok {
			node = next
		} else if len(node.children) < d.maxChildren {
			node = d.getOrCreateChild(node, tok)
		} else {
			node = d.getOrCreateChild(node, "<*>")
		}
	}

	var best *cluster
	bestSim := -1.0
	for _, c := range node.clusters {
		sim := tokenSimilarity(c.tokens, tokens)
		if sim > bestSim {
			bestSim = sim
			best = c
		}
	}

	if best != nil && bestSim >= d.simThresh {
		for i := range best.tokens {
			if best.tokens[i] != tokens[i] {
				best.tokens[i] = "<*>"
			}
		}
		best.count++
		return TemplateResult{
			ID:       best.id,
			Template: strings.Join(best.tokens, " "),
			Count:    best.count,
			IsNew:    false,
			IsError:  isErr,
		}
	}

	tmpl := strings.Join(tokens, " ")
	sum := sha256.Sum256([]byte(tmpl))
	id := "tmpl-" + hex.EncodeToString(sum[:6])
	c := &cluster{id: id, tokens: append([]string(nil), tokens...), count: 1}
	node.clusters = append(node.clusters, c)
	return TemplateResult{ID: id, Template: tmpl, Count: 1, IsNew: true, IsError: isErr}
}

func (d *Drain) getOrCreateChild(parent *drainNode, key string) *drainNode {
	if child, ok := parent.children[key]; ok {
		return child
	}
	child := &drainNode{children: make(map[string]*drainNode)}
	parent.children[key] = child
	return child
}

func tokenSimilarity(a, b []string) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	matches := 0
	for i := range a {
		if a[i] == b[i] || a[i] == "<*>" {
			matches++
		}
	}
	return float64(matches) / float64(len(a))
}

// ExtractErrorSignature pulls the primary panic/exception/error line for Judge signature matching.
func ExtractErrorSignature(logText string) string {
	for _, line := range strings.Split(logText, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if reErrorLine.MatchString(trimmed) {
			return maskLine(trimmed)
		}
	}
	return ""
}
