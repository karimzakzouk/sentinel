package codemap

import (
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

const (
	maxIndexedFileBytes = 256 * 1024
	maxIndexedFiles     = 800
)

// Symbol represents a function, method, class, struct, interface, or type definition.
type Symbol struct {
	Name      string
	Kind      string
	File      string
	StartLine int // 1-indexed
	EndLine   int // 1-indexed
	StartByte uint32
	EndByte   uint32
	Signature string
}

// Reference represents an identifier reference to a symbol inside a file.
type Reference struct {
	TargetName      string
	File            string
	Line            int // 1-indexed
	EnclosingSymbol string
	LineText        string
}

// RepoMap holds Tree-sitter parsed symbols and cross-file references for a repository.
type RepoMap struct {
	RootDir    string
	Files      []string
	FileLines  map[string][]string
	Symbols    []Symbol
	ByFile     map[string][]Symbol
	ByName     map[string][]Symbol
	References []Reference
	RefsByName map[string][]Reference
	// edges[fromFile][toFile] = weight
	edges map[string]map[string]float64
}

var skipDirs = map[string]bool{
	".git": true, "vendor": true, "node_modules": true, "target": true,
	"dist": true, "build": true, "__pycache__": true, ".venv": true,
	"venv": true, ".idea": true, ".vscode": true, ".next": true,
	"coverage": true,
}

// Build indexes source files in repoDir using pure-Go Tree-sitter grammars.
func Build(repoDir string) (*RepoMap, error) {
	absRoot, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, err
	}
	rm := &RepoMap{
		RootDir:    absRoot,
		FileLines:  make(map[string][]string),
		ByFile:     make(map[string][]Symbol),
		ByName:     make(map[string][]Symbol),
		RefsByName: make(map[string][]Reference),
		edges:      make(map[string]map[string]float64),
	}

	type indexedFile struct {
		rel   string
		path  string
		entry *grammars.LangEntry
	}
	var indexed []indexedFile

	// Pass 1: walk files, record lines, parse one AST at a time to extract symbols, and drop tree immediately.
	_ = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if p != absRoot && (skipDirs[name] || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if len(rm.Files) >= maxIndexedFiles {
			return filepath.SkipAll
		}
		rel, err := filepath.Rel(absRoot, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil || info.Size() == 0 || info.Size() > maxIndexedFileBytes {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || !utf8.Valid(b) {
			return nil
		}
		rm.Files = append(rm.Files, rel)
		lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
		rm.FileLines[rel] = lines

		entry := grammars.DetectLanguage(rel)
		if entry == nil {
			return nil
		}
		tree, perr := entry.Parse(b)
		if perr != nil || tree == nil || tree.RootNode() == nil {
			return nil
		}
		lang := entry.Language()
		syms := extractSymbols(tree.RootNode(), lang, b, rel, lines)
		for _, s := range syms {
			rm.Symbols = append(rm.Symbols, s)
			rm.ByFile[rel] = append(rm.ByFile[rel], s)
			rm.ByName[s.Name] = append(rm.ByName[s.Name], s)
		}
		tree.Release()
		indexed = append(indexed, indexedFile{rel: rel, path: p, entry: entry})
		return nil
	})
	sort.Strings(rm.Files)

	// Pass 2: extract identifier references one file at a time (releasing each AST immediately).
	for _, ix := range indexed {
		b, err := os.ReadFile(ix.path)
		if err != nil {
			continue
		}
		tree, perr := ix.entry.Parse(b)
		if perr != nil || tree == nil || tree.RootNode() == nil {
			continue
		}
		lang := ix.entry.Language()
		lines := rm.FileLines[ix.rel]
		fileSyms := rm.ByFile[ix.rel]
		refs := extractReferences(tree.RootNode(), lang, b, ix.rel, lines, fileSyms, rm.ByName)
		tree.Release()
		for _, r := range refs {
			rm.References = append(rm.References, r)
			rm.RefsByName[r.TargetName] = append(rm.RefsByName[r.TargetName], r)
			for _, def := range rm.ByName[r.TargetName] {
				if def.File != ix.rel {
					if rm.edges[ix.rel] == nil {
						rm.edges[ix.rel] = make(map[string]float64)
					}
					rm.edges[ix.rel][def.File] += 1.0
				}
			}
		}
	}

	return rm, nil
}

func isDefinitionNodeType(t string) bool {
	if t == "" {
		return false
	}
	switch t {
	case "function_declaration", "function_definition", "function_item",
		"method_declaration", "method_definition", "method", "singleton_method",
		"class_declaration", "class_definition", "class",
		"struct_item", "struct_specifier", "impl_item", "trait_item",
		"interface_declaration", "type_declaration", "type_spec", "type_alias_declaration",
		"enum_declaration", "enum_item", "constructor_declaration",
		"module", "mod_item", "def":
		return true
	}
	return strings.HasSuffix(t, "_declaration") && strings.Contains(t, "func") ||
		strings.HasSuffix(t, "_definition") && (strings.Contains(t, "func") || strings.Contains(t, "class") || strings.Contains(t, "method"))
}

func extractNodeName(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if nameNode := node.ChildByFieldName("name", lang); nameNode != nil {
		return strings.TrimSpace(nameNode.Text(src))
	}
	if typeNode := node.ChildByFieldName("type", lang); typeNode != nil && node.Type(lang) == "impl_item" {
		return strings.TrimSpace(typeNode.Text(src))
	}
	for i := 0; i < node.NamedChildCount(); i++ {
		ch := node.NamedChild(i)
		if ch == nil {
			continue
		}
		ct := ch.Type(lang)
		if ct == "identifier" || ct == "type_identifier" || ct == "field_identifier" || ct == "property_identifier" || ct == "constant" {
			return strings.TrimSpace(ch.Text(src))
		}
	}
	return ""
}

func extractSymbols(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, rel string, lines []string) []Symbol {
	var syms []Symbol
	seen := map[string]bool{}
	gotreesitter.Walk(root, func(node *gotreesitter.Node, depth int) gotreesitter.WalkAction {
		if node == nil || depth > 8 {
			return gotreesitter.WalkContinue
		}
		nt := node.Type(lang)
		if !isDefinitionNodeType(nt) {
			return gotreesitter.WalkContinue
		}
		if nt == "type_declaration" && node.NamedChildCount() > 0 {
			return gotreesitter.WalkContinue
		}
		name := extractNodeName(node, lang, src)
		if name == "" || len(name) > 120 || strings.ContainsAny(name, "\n\r\t ") {
			return gotreesitter.WalkContinue
		}
		startLine := int(node.StartPoint().Row) + 1
		endLine := int(node.EndPoint().Row) + 1
		key := fmt.Sprintf("%s:%d:%s", name, startLine, nt)
		if seen[key] {
			return gotreesitter.WalkContinue
		}
		seen[key] = true

		sig := ""
		if startLine >= 1 && startLine <= len(lines) {
			sig = strings.TrimSpace(lines[startLine-1])
			if len(sig) > 110 {
				sig = sig[:110] + "..."
			}
		}
		syms = append(syms, Symbol{
			Name:      name,
			Kind:      nt,
			File:      rel,
			StartLine: startLine,
			EndLine:   endLine,
			StartByte: node.StartByte(),
			EndByte:   node.EndByte(),
			Signature: sig,
		})
		return gotreesitter.WalkContinue
	})
	return syms
}

func isIdentifierNodeType(t string) bool {
	switch t {
	case "identifier", "field_identifier", "property_identifier", "type_identifier", "constant", "scoped_identifier":
		return true
	}
	return false
}

func enclosingSymbolAt(fileSyms []Symbol, line int) string {
	best := ""
	bestSpan := math.MaxInt
	for _, s := range fileSyms {
		if line >= s.StartLine && line <= s.EndLine {
			span := s.EndLine - s.StartLine
			if span < bestSpan {
				bestSpan = span
				best = s.Name
			}
		}
	}
	return best
}

func extractReferences(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, rel string, lines []string, fileSyms []Symbol, byName map[string][]Symbol) []Reference {
	var refs []Reference
	seen := map[string]bool{}

	gotreesitter.Walk(root, func(node *gotreesitter.Node, _ int) gotreesitter.WalkAction {
		if node == nil {
			return gotreesitter.WalkContinue
		}
		if !isIdentifierNodeType(node.Type(lang)) {
			return gotreesitter.WalkContinue
		}
		name := strings.TrimSpace(node.Text(src))
		if len(name) < 2 {
			return gotreesitter.WalkContinue
		}
		if _, known := byName[name]; !known {
			return gotreesitter.WalkContinue
		}
		line := int(node.StartPoint().Row) + 1
		for _, def := range fileSyms {
			if def.Name == name && def.StartLine == line {
				return gotreesitter.WalkContinue
			}
		}
		key := fmt.Sprintf("%s:%d", name, line)
		if seen[key] {
			return gotreesitter.WalkContinue
		}
		seen[key] = true

		lineText := ""
		if line >= 1 && line <= len(lines) {
			lineText = strings.TrimSpace(lines[line-1])
			if len(lineText) > 120 {
				lineText = lineText[:120] + "..."
			}
		}
		refs = append(refs, Reference{
			TargetName:      name,
			File:            rel,
			Line:            line,
			EnclosingSymbol: enclosingSymbolAt(fileSyms, line),
			LineText:        lineText,
		})
		return gotreesitter.WalkContinue
	})
	return refs
}

// RankFiles runs Personalized PageRank over the cross-file symbol reference graph,
// boosted by seedFiles (stack frames, deploy diff files, eBPF route matches).
func (rm *RepoMap) RankFiles(seedFiles []string) []string {
	if len(rm.Files) == 0 {
		return nil
	}
	seedSet := make(map[string]bool, len(seedFiles))
	for _, sf := range seedFiles {
		clean := filepath.ToSlash(filepath.Clean(sf))
		seedSet[clean] = true
		for _, f := range rm.Files {
			if f == clean || strings.HasSuffix(f, "/"+clean) || strings.HasSuffix(clean, "/"+f) {
				seedSet[f] = true
			}
		}
	}

	n := len(rm.Files)
	rank := make(map[string]float64, n)
	pers := make(map[string]float64, n)
	totalPers := 0.0
	for _, f := range rm.Files {
		w := 1.0
		if seedSet[f] {
			w = 10.0
		}
		pers[f] = w
		totalPers += w
	}
	for _, f := range rm.Files {
		pers[f] /= totalPers
		rank[f] = pers[f]
	}

	const damping = 0.85
	for iter := 0; iter < 15; iter++ {
		next := make(map[string]float64, n)
		for _, f := range rm.Files {
			next[f] = (1.0 - damping) * pers[f]
		}
		for from, targets := range rm.edges {
			sumW := 0.0
			for _, w := range targets {
				sumW += w
			}
			if sumW == 0 {
				continue
			}
			for to, w := range targets {
				next[to] += damping * rank[from] * (w / sumW)
			}
		}
		rank = next
	}

	ranked := append([]string(nil), rm.Files...)
	sort.Slice(ranked, func(i, j int) bool {
		if math.Abs(rank[ranked[i]]-rank[ranked[j]]) > 1e-9 {
			return rank[ranked[i]] > rank[ranked[j]]
		}
		return ranked[i] < ranked[j]
	})
	return ranked
}

// RenderMap returns a compact Aider-style repository map within maxTokens (~4 chars/token).
func (rm *RepoMap) RenderMap(seedFiles []string, maxTokens int) string {
	if maxTokens <= 0 {
		maxTokens = 1500
	}
	maxChars := maxTokens * 4
	ranked := rm.RankFiles(seedFiles)
	var b strings.Builder
	b.WriteString("Repository Map (ranked by relevance & symbol references):\n")
	for _, f := range ranked {
		syms := rm.ByFile[f]
		var entry strings.Builder
		fmt.Fprintf(&entry, "%s:\n", f)
		if len(syms) == 0 {
			entry.WriteString("  (no indexed symbols)\n")
		} else {
			limit := len(syms)
			if limit > 25 {
				limit = 25
			}
			for _, s := range syms[:limit] {
				fmt.Fprintf(&entry, "  L%d-%d %s\n", s.StartLine, s.EndLine, s.Signature)
			}
			if len(syms) > limit {
				fmt.Fprintf(&entry, "  ... (+%d more symbols)\n", len(syms)-limit)
			}
		}
		if b.Len()+entry.Len() > maxChars {
			b.WriteString("... (repo map truncated to token budget)\n")
			break
		}
		b.WriteString(entry.String())
	}
	return b.String()
}

// InspectSymbol returns the full source of matching symbol definitions with 1-indexed line numbers.
func (rm *RepoMap) InspectSymbol(name, fileHint string) string {
	name = strings.TrimSpace(name)
	fileHint = filepath.ToSlash(strings.TrimSpace(fileHint))
	defs := rm.ByName[name]
	if len(defs) == 0 {
		low := strings.ToLower(name)
		for k, v := range rm.ByName {
			if strings.ToLower(k) == low {
				defs = append(defs, v...)
			}
		}
	}
	if len(defs) == 0 {
		return fmt.Sprintf("symbol %q not found in repository index", name)
	}
	var filtered []Symbol
	if fileHint != "" {
		for _, d := range defs {
			if d.File == fileHint || strings.HasSuffix(d.File, fileHint) {
				filtered = append(filtered, d)
			}
		}
	}
	if len(filtered) > 0 {
		defs = filtered
	}
	if len(defs) > 4 {
		defs = defs[:4]
	}
	var b strings.Builder
	for _, d := range defs {
		fmt.Fprintf(&b, "=== %s:%d-%d (%s %s) ===\n", d.File, d.StartLine, d.EndLine, d.Kind, d.Name)
		lines := rm.FileLines[d.File]
		end := d.EndLine
		truncated := false
		if end-d.StartLine+1 > 160 {
			end = d.StartLine + 159
			truncated = true
		}
		for ln := d.StartLine; ln <= end && ln <= len(lines); ln++ {
			fmt.Fprintf(&b, "%4d | %s\n", ln, lines[ln-1])
		}
		if truncated {
			fmt.Fprintf(&b, "... (truncated at 160 lines; use read_range for lines %d-%d)\n", end+1, d.EndLine)
		}
	}
	return b.String()
}

// FindCallers lists sites that reference the given symbol.
func (rm *RepoMap) FindCallers(symbol string, maxResults int) string {
	symbol = strings.TrimSpace(symbol)
	if maxResults <= 0 {
		maxResults = 25
	}
	refs := rm.RefsByName[symbol]
	if len(refs) == 0 {
		return fmt.Sprintf("no callers/references found for %q", symbol)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Callers/references of %q (%d total):\n", symbol, len(refs))
	limit := len(refs)
	if limit > maxResults {
		limit = maxResults
	}
	for _, r := range refs[:limit] {
		enc := ""
		if r.EnclosingSymbol != "" {
			enc = " in " + r.EnclosingSymbol
		}
		fmt.Fprintf(&b, "  %s:%d%s: %s\n", r.File, r.Line, enc, r.LineText)
	}
	if len(refs) > limit {
		fmt.Fprintf(&b, "  ... (+%d more)\n", len(refs)-limit)
	}
	return b.String()
}

// FindCallees lists repository symbols referenced inside the given symbol's body.
func (rm *RepoMap) FindCallees(symbol, fileHint string) string {
	symbol = strings.TrimSpace(symbol)
	fileHint = filepath.ToSlash(strings.TrimSpace(fileHint))
	defs := rm.ByName[symbol]
	if len(defs) == 0 {
		return fmt.Sprintf("symbol %q not found", symbol)
	}
	var target *Symbol
	for i := range defs {
		if fileHint == "" || defs[i].File == fileHint || strings.HasSuffix(defs[i].File, fileHint) {
			target = &defs[i]
			break
		}
	}
	if target == nil {
		target = &defs[0]
	}
	seen := map[string]bool{}
	var callees []string
	for _, r := range rm.References {
		if r.File == target.File && r.Line >= target.StartLine && r.Line <= target.EndLine && r.TargetName != target.Name {
			if !seen[r.TargetName] {
				seen[r.TargetName] = true
				locs := rm.ByName[r.TargetName]
				locStr := ""
				if len(locs) > 0 {
					locStr = fmt.Sprintf(" (%s:%d)", locs[0].File, locs[0].StartLine)
				}
				callees = append(callees, fmt.Sprintf("  %s%s at L%d", r.TargetName, locStr, r.Line))
			}
		}
	}
	if len(callees) == 0 {
		return fmt.Sprintf("no project callees found inside %s (%s:%d-%d)", target.Name, target.File, target.StartLine, target.EndLine)
	}
	sort.Strings(callees)
	return fmt.Sprintf("Callees of %s (%s:%d-%d):\n%s\n", target.Name, target.File, target.StartLine, target.EndLine, strings.Join(callees, "\n"))
}

// ReadRange returns a bounded 1-indexed line slice of a repository file.
func (rm *RepoMap) ReadRange(relPath string, startLine, endLine int) (string, error) {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(relPath)))
	lines, ok := rm.FileLines[clean]
	if !ok {
		return "", fmt.Errorf("file %q not found in repository", relPath)
	}
	if startLine < 1 {
		startLine = 1
	}
	if endLine < startLine || endLine > len(lines) {
		endLine = len(lines)
	}
	if endLine-startLine+1 > 250 {
		endLine = startLine + 249
	}
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s:%d-%d (of %d lines) ===\n", clean, startLine, endLine, len(lines))
	for ln := startLine; ln <= endLine; ln++ {
		fmt.Fprintf(&b, "%4d | %s\n", ln, lines[ln-1])
	}
	return b.String(), nil
}

// Search performs a bounded case-insensitive substring search across indexed files.
func (rm *RepoMap) Search(query, pathPrefix string, maxResults int) string {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return "empty search query"
	}
	if maxResults <= 0 {
		maxResults = 30
	}
	prefix := filepath.ToSlash(strings.TrimSpace(pathPrefix))
	var hits []string
	for _, f := range rm.Files {
		if prefix != "" && !strings.HasPrefix(f, prefix) {
			continue
		}
		for i, line := range rm.FileLines[f] {
			if strings.Contains(strings.ToLower(line), q) {
				txt := strings.TrimSpace(line)
				if len(txt) > 120 {
					txt = txt[:120] + "..."
				}
				hits = append(hits, fmt.Sprintf("  %s:%d: %s", f, i+1, txt))
				if len(hits) >= maxResults {
					return fmt.Sprintf("Search results for %q (capped at %d):\n%s\n", query, maxResults, strings.Join(hits, "\n"))
				}
			}
		}
	}
	if len(hits) == 0 {
		return fmt.Sprintf("no matches found for %q", query)
	}
	return fmt.Sprintf("Search results for %q (%d matches):\n%s\n", query, len(hits), strings.Join(hits, "\n"))
}
