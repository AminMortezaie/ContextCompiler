package compiler

import (
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/state"
)

// TaskContract is the structured view of what a task needs for context compilation.
type TaskContract struct {
	Question      string   `json:"question"`
	ProjectHints  []string `json:"project_hints,omitempty"`
	RequiredKinds []string `json:"required_kinds,omitempty"`
	Keywords      []string `json:"keywords,omitempty"`
}

// AuditEntry records why an entity (or edge/snippet) was included or excluded.
type AuditEntry struct {
	ID        string  `json:"id"`
	Action    string  `json:"action"` // "include" | "exclude"
	Reason    string  `json:"reason"`
	Score     float64 `json:"score,omitempty"`
	Source    string  `json:"source,omitempty"` // lexical|vector|graph|expand|permission
	EdgeID    string  `json:"edge_id,omitempty"`
	EpisodeID string  `json:"episode_id,omitempty"`
}

var defaultKinds = []string{
	"project", "decision", "ticket", "user", "conversation", "task", "team",
}

// BuildContractFromQuestion heuristically derives a contract from natural-language task text.
// Callers may pass a fully specified TaskContract instead.
func BuildContractFromQuestion(question string) TaskContract {
	q := strings.ToLower(question)
	var keywords []string
	for _, kw := range []string{
		"project x", "delay", "delayed", "decision", "backend", "ticket",
		"auth", "api redesign", "freeze", "sso", "scope creep",
		"schedule slip", "slip", "caused", "cause", "approved", "approval",
		"decision id", "owns", "owner", "ownership", "responsible", "implementing",
		"prioritized", "action", "right now",
	} {
		if strings.Contains(q, kw) {
			keywords = append(keywords, kw)
		}
	}
	var projects []string
	if strings.Contains(q, "project x") {
		projects = append(projects, "project x", "proj-x")
	}
	return TaskContract{
		Question:      question,
		ProjectHints:  projects,
		RequiredKinds: append([]string(nil), defaultKinds...),
		Keywords:      keywords,
	}
}

// BuildContextContract derives a contract for a repo context.json compile.
// Unlike the org-state default, it keeps document entities (modules/files)
// selectable and adds task words so path/name/text overlap can rank them.
func BuildContextContract(question string) TaskContract {
	return ContextContract(TaskContract{Question: question})
}

// ContextContract augments a caller contract for context.json compiles. It
// adds the document kind and task keywords without touching other compiles.
func ContextContract(c TaskContract) TaskContract {
	if c.Question == "" {
		return c
	}
	if len(c.RequiredKinds) == 0 && len(c.Keywords) == 0 && len(c.ProjectHints) == 0 {
		c = BuildContractFromQuestion(c.Question)
	}
	c.RequiredKinds = appendUnique(c.RequiredKinds, string(state.KindDocument))
	c.Keywords = appendUnique(c.Keywords, taskKeywords(c.Question)...)
	return c
}

var contextStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"into": true, "about": true, "this": true, "that": true, "these": true,
	"those": true, "when": true, "where": true, "which": true, "what": true,
	"why": true, "how": true, "does": true, "did": true, "are": true,
	"was": true, "were": true, "will": true, "would": true, "should": true,
	"can": true, "could": true, "fix": true, "add": true, "make": true,
	"update": true, "change": true, "explain": true, "use": true, "using": true,
}

func taskKeywords(question string) []string {
	fields := strings.FieldsFunc(strings.ToLower(question), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if len(f) < 3 || contextStopwords[f] {
			continue
		}
		out = append(out, f)
		if len(out) >= 12 {
			break
		}
	}
	return out
}

func appendUnique(dst []string, vals ...string) []string {
	seen := make(map[string]bool, len(dst)+len(vals))
	for _, v := range dst {
		seen[v] = true
	}
	for _, v := range vals {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		dst = append(dst, v)
	}
	return dst
}

// Normalize fills in a contract when optional fields are omitted.
func (c TaskContract) Normalize() TaskContract {
	out := c
	if out.Question == "" {
		return out
	}
	if len(out.RequiredKinds) == 0 && len(out.Keywords) == 0 && len(out.ProjectHints) == 0 {
		return BuildContractFromQuestion(out.Question)
	}
	if len(out.RequiredKinds) == 0 {
		out.RequiredKinds = append([]string(nil), defaultKinds...)
	}
	return out
}
