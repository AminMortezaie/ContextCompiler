package rederive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

// ADRDirRel is the canonical directory for ContextCompiler ADR decision cards.
const ADRDirRel = ".contextcompiler/adrs"

// ADRCard is one ultra-compact architectural decision record stored on disk.
type ADRCard struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Status    string   `json:"status"`
	Scope     []string `json:"scope"`
	Decision  string   `json:"decision"`
	Why       string   `json:"why"`
	Invariant string   `json:"invariant,omitempty"`
	Rejected  string   `json:"rejected,omitempty"`
}

// CompiledPrefix is the byte-stable fixed prefix rendered from .contextcompiler/adrs/.
type CompiledPrefix struct {
	RepoRoot     string   `json:"repo_root"`
	ADRCount     int      `json:"adr_count"`
	IncludedIDs  []string `json:"included_ids"`
	ExcludedIDs  []string `json:"excluded_ids,omitempty"`
	PrefixSHA256 string   `json:"prefix_sha256"`
	Tokens       int      `json:"tokens"`
	Bytes        int      `json:"bytes"`
	Prefix       string   `json:"prefix"`
}

var reSlug = regexp.MustCompile("[^a-z0-9]+")

// WriteADR writes one ADRCard deterministically to <repoRoot>/.contextcompiler/adrs/.
func WriteADR(repoRoot string, card ADRCard) (string, error) {
	if strings.TrimSpace(card.ID) == "" {
		return "", fmt.Errorf("adr id is required")
	}
	if strings.TrimSpace(card.Title) == "" {
		return "", fmt.Errorf("adr title is required")
	}
	if strings.TrimSpace(card.Status) == "" {
		card.Status = "accepted"
	}
	dir := filepath.Join(repoRoot, ADRDirRel)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	slug := strings.Trim(reSlug.ReplaceAllString(strings.ToLower(card.Title), "-"), "-")
	if len(slug) > 48 {
		slug = strings.TrimRight(slug[:48], "-")
	}
	if slug == "" {
		slug = "decision"
	}
	// The ID comes from imported JSON, so keep it to filename-safe characters.
	idPart := strings.Trim(reSlug.ReplaceAllString(strings.ToLower(card.ID), "-"), "-")
	if idPart == "" {
		idPart = "adr"
	}
	filename := fmt.Sprintf("%s-%s.md", strings.ToUpper(idPart), slug)
	path := filepath.Join(dir, filename)
	if filepath.Dir(path) != filepath.Clean(dir) {
		return "", fmt.Errorf("adr id %q escapes %s", card.ID, ADRDirRel)
	}

	scope := append([]string(nil), card.Scope...)
	sort.Strings(scope)

	var b strings.Builder
	fmt.Fprintf(&b, "---\n")
	fmt.Fprintf(&b, "id: %s\n", strings.ToUpper(cleanLine(card.ID)))
	fmt.Fprintf(&b, "title: %s\n", cleanLine(card.Title))
	fmt.Fprintf(&b, "status: %s\n", cleanLine(card.Status))
	if len(scope) > 0 {
		fmt.Fprintf(&b, "scope: %s\n", strings.Join(scope, ", "))
	}
	fmt.Fprintf(&b, "---\n")
	fmt.Fprintf(&b, "decision: %s\n", cleanLine(card.Decision))
	fmt.Fprintf(&b, "why: %s\n", cleanLine(card.Why))
	if strings.TrimSpace(card.Invariant) != "" {
		fmt.Fprintf(&b, "invariant: %s\n", cleanLine(card.Invariant))
	}
	if strings.TrimSpace(card.Rejected) != "" {
		fmt.Fprintf(&b, "rejected: %s\n", cleanLine(card.Rejected))
	}

	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// ImportAnswersJSON reads a JSON array of ADRCard objects and writes them to .contextcompiler/adrs/.
func ImportAnswersJSON(repoRoot, jsonPath string) ([]string, error) {
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		return nil, err
	}
	var cards []ADRCard
	if err := json.Unmarshal(raw, &cards); err != nil {
		return nil, fmt.Errorf("parse %s: %w", jsonPath, err)
	}
	var written []string
	for i, c := range cards {
		if strings.TrimSpace(c.ID) == "" {
			c.ID = fmt.Sprintf("ADR-%03d", i+1)
		}
		p, err := WriteADR(repoRoot, c)
		if err != nil {
			return nil, err
		}
		written = append(written, p)
	}
	return written, nil
}

// LoadADRs reads and parses all ADR cards from <repoRoot>/.contextcompiler/adrs/ in deterministic ID order.
func LoadADRs(repoRoot string) ([]ADRCard, error) {
	dir := filepath.Join(repoRoot, ADRDirRel)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	var cards []ADRCard
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		c := parseADRMarkdown(string(raw), strings.TrimSuffix(name, filepath.Ext(name)))
		if strings.ToLower(c.Status) == "deprecated" || strings.ToLower(c.Status) == "superseded" {
			continue
		}
		cards = append(cards, c)
	}
	sort.Slice(cards, func(i, j int) bool {
		if cards[i].ID != cards[j].ID {
			return cards[i].ID < cards[j].ID
		}
		return cards[i].Title < cards[j].Title
	})
	return cards, nil
}

// CompilePrefix builds a 100% byte-stable fixed-prefix ADR context bundle.
// No timestamps, no random IDs, deterministic sort order -> prompt cache stays warm.
func CompilePrefix(repoRoot string, maxTokens int) (CompiledPrefix, error) {
	if maxTokens <= 0 {
		maxTokens = 1500
	}
	cards, err := LoadADRs(repoRoot)
	if err != nil {
		return CompiledPrefix{}, err
	}
	res := CompiledPrefix{
		RepoRoot: repoRoot,
		ADRCount: len(cards),
	}
	if len(cards) == 0 {
		return res, nil
	}

	var body strings.Builder
	body.WriteString("## Architectural Decisions (Fixed Prefix — Do Not Violate)\n")
	used := tokens.Estimate(body.String()) + 20

	for _, c := range cards {
		entry := formatCompactADR(c)
		t := tokens.Estimate(entry)
		if used+t > maxTokens {
			res.ExcludedIDs = append(res.ExcludedIDs, c.ID)
			continue
		}
		body.WriteString(entry)
		used += t
		res.IncludedIDs = append(res.IncludedIDs, c.ID)
	}

	if len(res.IncludedIDs) == 0 {
		return res, nil
	}

	content := strings.ReplaceAll(body.String(), "\r\n", "\n")
	sum := sha256.Sum256([]byte(content))
	hash := hex.EncodeToString(sum[:8])

	prefix := fmt.Sprintf("<!-- CC-ADR-PREFIX sha256:%s -->\n%s<!-- /CC-ADR-PREFIX -->\n", hash, content)
	res.PrefixSHA256 = hash
	res.Prefix = prefix
	res.Bytes = len(prefix)
	res.Tokens = tokens.Estimate(prefix)
	return res, nil
}

func formatCompactADR(c ADRCard) string {
	var b strings.Builder
	scope := ""
	if len(c.Scope) > 0 {
		scope = " [" + strings.Join(c.Scope, ", ") + "]"
	}
	fmt.Fprintf(&b, "- %s %s%s\n", c.ID, c.Title, scope)
	if c.Decision != "" {
		fmt.Fprintf(&b, "  Decision: %s\n", c.Decision)
	}
	if c.Why != "" {
		fmt.Fprintf(&b, "  Why: %s\n", c.Why)
	}
	if c.Invariant != "" {
		fmt.Fprintf(&b, "  Invariant: %s\n", c.Invariant)
	}
	if c.Rejected != "" {
		fmt.Fprintf(&b, "  Rejected: %s\n", c.Rejected)
	}
	return b.String()
}

func parseADRMarkdown(raw, fallbackID string) ADRCard {
	c := ADRCard{ID: fallbackID, Status: "accepted"}
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || t == "---" {
			continue
		}
		idx := strings.IndexByte(t, ':')
		if idx <= 0 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(t[:idx]))
		v := strings.TrimSpace(t[idx+1:])
		switch k {
		case "id":
			c.ID = strings.ToUpper(v)
		case "title":
			c.Title = v
		case "status":
			c.Status = v
		case "scope":
			c.Scope = nil
			for _, s := range strings.Split(v, ",") {
				if s = strings.TrimSpace(s); s != "" {
					c.Scope = append(c.Scope, s)
				}
			}
			sort.Strings(c.Scope)
		case "decision":
			c.Decision = v
		case "why":
			c.Why = v
		case "invariant":
			c.Invariant = v
		case "rejected":
			c.Rejected = v
		}
	}
	return c
}

func cleanLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
