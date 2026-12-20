package speccmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Supported output formats for cc spec.
const (
	FormatOpenSpec = "openspec"
	FormatSpecKit  = "speckit"
	FormatKiro     = "kiro"
	FormatJSON     = "json"
)

// ValidFormat reports whether format is one of the supported cc spec formats.
func ValidFormat(format string) bool {
	switch format {
	case FormatOpenSpec, FormatSpecKit, FormatKiro, FormatJSON:
		return true
	}
	return false
}

// Render formats pkt as a single string in the requested format.
func Render(pkt SpecPacket, format string) (string, error) {
	switch format {
	case "", FormatOpenSpec:
		return renderOpenSpec(pkt), nil
	case FormatSpecKit:
		return renderSpecKit(pkt), nil
	case FormatKiro:
		return renderKiro(pkt), nil
	case FormatJSON:
		b, err := json.MarshalIndent(pkt, "", "  ")
		if err != nil {
			return "", err
		}
		return string(b) + "\n", nil
	default:
		return "", fmt.Errorf("unsupported format %q (want openspec|speckit|kiro|json)", format)
	}
}

// WriteDir writes multi-file spec artifacts for format into dir.
// Returns the list of written file paths.
func WriteDir(pkt SpecPacket, format, dir string) ([]string, error) {
	if !ValidFormat(format) {
		return nil, fmt.Errorf("unsupported format %q (want openspec|speckit|kiro|json)", format)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	var files map[string]string
	switch format {
	case FormatOpenSpec:
		files = map[string]string{
			"proposal.md": renderOpenSpecProposal(pkt),
			"design.md":   renderOpenSpecDesign(pkt),
			"tasks.md":    renderTasksDoc("Tasks", pkt),
		}
	case FormatSpecKit:
		files = map[string]string{
			"spec.md":  renderSpecKitSpec(pkt),
			"plan.md":  renderSpecKitPlan(pkt),
			"tasks.md": renderTasksDoc("Tasks", pkt),
		}
	case FormatKiro:
		files = map[string]string{
			"requirements.md": renderKiroRequirements(pkt),
			"design.md":       renderKiroDesign(pkt),
			"tasks.md":        renderTasksDoc("Tasks", pkt),
		}
	case FormatJSON:
		data, err := Render(pkt, FormatJSON)
		if err != nil {
			return nil, err
		}
		files = map[string]string{"spec.json": data}
	}

	written := make([]string, 0, len(files))
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return nil, err
		}
		written = append(written, p)
	}
	return written, nil
}

func renderOpenSpec(pkt SpecPacket) string {
	var b strings.Builder
	b.WriteString("# Proposal / Goal\n\n")
	fmt.Fprintf(&b, "- **Kind:** %s\n", pkt.Kind)
	fmt.Fprintf(&b, "- **Task:** %s\n\n", pkt.Task)
	writeProposalSummary(&b, pkt)
	writeGuardrails(&b, pkt.Guardrails)
	writeRepoRules(&b, "## Repo Rules", pkt.RepoRules)
	writeFileAnchors(&b, "## Edit Targets", pkt.FilesToEdit, pkt.ReadOnlyFiles, pkt.Tests, pkt.Callers, pkt.Callees)
	writeNewFiles(&b, "## Files to Create", pkt.NewFiles)
	writeCoupledAssets(&b, "## Coupled Asset / Cache-Bust Chain", pkt.CoupledAssets)
	writeSurgicalContext(&b, "## Surgical Context", pkt.SurgicalContext)
	writeTasks(&b, "## Tasks", pkt.Tasks)
	writeVerification(&b, "## Verification", pkt.Verification)
	return b.String()
}

func renderOpenSpecProposal(pkt SpecPacket) string {
	var b strings.Builder
	b.WriteString("# Proposal / Goal\n\n")
	fmt.Fprintf(&b, "- **Kind:** %s\n", pkt.Kind)
	fmt.Fprintf(&b, "- **Task:** %s\n\n", pkt.Task)
	writeProposalSummary(&b, pkt)
	writeGuardrails(&b, pkt.Guardrails)
	writeRepoRules(&b, "## Repo Rules", pkt.RepoRules)
	return b.String()
}

func renderOpenSpecDesign(pkt SpecPacket) string {
	var b strings.Builder
	b.WriteString("# Design & Context\n\n")
	writeFileAnchors(&b, "## Edit Targets", pkt.FilesToEdit, pkt.ReadOnlyFiles, pkt.Tests, pkt.Callers, pkt.Callees)
	writeNewFiles(&b, "## Files to Create", pkt.NewFiles)
	writeCoupledAssets(&b, "## Coupled Asset / Cache-Bust Chain", pkt.CoupledAssets)
	writeSurgicalContext(&b, "## Surgical Context", pkt.SurgicalContext)
	return b.String()
}

func renderSpecKit(pkt SpecPacket) string {
	var b strings.Builder
	b.WriteString("# Specification\n\n")
	fmt.Fprintf(&b, "- **Kind:** %s\n", pkt.Kind)
	fmt.Fprintf(&b, "- **Goal:** %s\n\n", pkt.Task)
	writeProposalSummary(&b, pkt)
	writeGuardrails(&b, pkt.Guardrails)
	writeRepoRules(&b, "## Constitution", pkt.RepoRules)
	writeFileAnchors(&b, "## Implementation Plan", pkt.FilesToEdit, pkt.ReadOnlyFiles, pkt.Tests, pkt.Callers, pkt.Callees)
	writeNewFiles(&b, "## Files to Create", pkt.NewFiles)
	writeCoupledAssets(&b, "## Coupled Assets & Cache-Bust Chain", pkt.CoupledAssets)
	writeSurgicalContext(&b, "## Surgical Context", pkt.SurgicalContext)
	writeTasks(&b, "## Tasks", pkt.Tasks)
	writeVerification(&b, "## Verification", pkt.Verification)
	return b.String()
}

func renderSpecKitSpec(pkt SpecPacket) string {
	var b strings.Builder
	b.WriteString("# Specification\n\n")
	fmt.Fprintf(&b, "- **Kind:** %s\n", pkt.Kind)
	fmt.Fprintf(&b, "- **Goal:** %s\n\n", pkt.Task)
	writeProposalSummary(&b, pkt)
	writeGuardrails(&b, pkt.Guardrails)
	writeRepoRules(&b, "## Constitution", pkt.RepoRules)
	return b.String()
}

func renderSpecKitPlan(pkt SpecPacket) string {
	var b strings.Builder
	b.WriteString("# Implementation Plan\n\n")
	writeFileAnchors(&b, "## Edit Targets", pkt.FilesToEdit, pkt.ReadOnlyFiles, pkt.Tests, pkt.Callers, pkt.Callees)
	writeNewFiles(&b, "## Files to Create", pkt.NewFiles)
	writeCoupledAssets(&b, "## Coupled Assets & Cache-Bust Chain", pkt.CoupledAssets)
	writeSurgicalContext(&b, "## Surgical Context", pkt.SurgicalContext)
	return b.String()
}

func renderKiro(pkt SpecPacket) string {
	var b strings.Builder
	if pkt.Kind == "bugfix" {
		b.WriteString("# Bugfix Requirements\n\n")
	} else {
		b.WriteString("# Requirements\n\n")
	}
	fmt.Fprintf(&b, "- **Task:** %s\n\n", pkt.Task)
	writeProposalSummary(&b, pkt)
	writeGuardrails(&b, pkt.Guardrails)
	writeRepoRules(&b, "## Steering Rules", pkt.RepoRules)
	writeFileAnchors(&b, "## Design", pkt.FilesToEdit, pkt.ReadOnlyFiles, pkt.Tests, pkt.Callers, pkt.Callees)
	writeNewFiles(&b, "## Files to Create", pkt.NewFiles)
	writeCoupledAssets(&b, "## Coupled Assets & Cache-Bust Chain", pkt.CoupledAssets)
	writeSurgicalContext(&b, "## Surgical Context", pkt.SurgicalContext)
	writeTasks(&b, "## Tasks", pkt.Tasks)
	writeVerification(&b, "## Verification", pkt.Verification)
	return b.String()
}

func renderKiroRequirements(pkt SpecPacket) string {
	var b strings.Builder
	if pkt.Kind == "bugfix" {
		b.WriteString("# Bugfix Requirements\n\n")
	} else {
		b.WriteString("# Requirements\n\n")
	}
	fmt.Fprintf(&b, "- **Task:** %s\n\n", pkt.Task)
	writeProposalSummary(&b, pkt)
	writeGuardrails(&b, pkt.Guardrails)
	writeRepoRules(&b, "## Steering Rules", pkt.RepoRules)
	return b.String()
}

func renderKiroDesign(pkt SpecPacket) string {
	var b strings.Builder
	b.WriteString("# Design\n\n")
	writeFileAnchors(&b, "## Edit Targets", pkt.FilesToEdit, pkt.ReadOnlyFiles, pkt.Tests, pkt.Callers, pkt.Callees)
	writeNewFiles(&b, "## Files to Create", pkt.NewFiles)
	writeCoupledAssets(&b, "## Coupled Assets & Cache-Bust Chain", pkt.CoupledAssets)
	writeSurgicalContext(&b, "## Surgical Context", pkt.SurgicalContext)
	return b.String()
}

func renderTasksDoc(title string, pkt SpecPacket) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", title)
	for i, t := range pkt.Tasks {
		fmt.Fprintf(&b, "- [ ] %d. %s\n", i+1, t)
	}
	b.WriteByte('\n')
	writeVerification(&b, "## Verification", pkt.Verification)
	return b.String()
}

func writeProposalSummary(b *strings.Builder, pkt SpecPacket) {
	if pkt.Proposal == "" && pkt.SynthesizedBy == "" {
		return
	}
	if pkt.SynthesizedBy != "" {
		fmt.Fprintf(b, "- **Synthesized by:** %s\n\n", pkt.SynthesizedBy)
	}
	if pkt.Proposal != "" {
		fmt.Fprintf(b, "%s\n\n", pkt.Proposal)
	}
}

func writeGuardrails(b *strings.Builder, guardrails []string) {
	if len(guardrails) == 0 {
		return
	}
	b.WriteString("### Scope & Guardrails\n")
	for _, g := range guardrails {
		fmt.Fprintf(b, "- %s\n", g)
	}
	b.WriteByte('\n')
}

func writeRepoRules(b *strings.Builder, heading string, rules []RuleExcerpt) {
	if len(rules) == 0 {
		return
	}
	b.WriteString(heading + "\n\n")
	for _, r := range rules {
		fmt.Fprintf(b, "### %s\n%s\n\n", r.Source, r.Excerpt)
	}
}

func writeFileAnchors(b *strings.Builder, heading string, files, readOnly []FileAnchor, tests, callers, callees []string) {
	b.WriteString(heading + "\n\n")
	if len(files) == 0 {
		b.WriteString("- _(no files selected)_\n\n")
	} else {
		for _, f := range files {
			var syms []string
			for _, s := range f.Symbols {
				syms = append(syms, fmt.Sprintf("%s (L%d-L%d)", s.Name, s.StartLine, s.EndLine))
			}
			line := "- `" + f.Path + "`"
			if len(syms) > 0 {
				line += " — " + strings.Join(syms, ", ")
			}
			if f.Reason != "" {
				line += " _(" + f.Reason + ")_"
			}
			b.WriteString(line + "\n")
		}
		b.WriteByte('\n')
	}
	if len(readOnly) > 0 {
		b.WriteString("### Read-Only Context (signatures / neighbors — do not edit unless required)\n\n")
		for _, f := range readOnly {
			line := "- `" + f.Path + "`"
			if f.Reason != "" {
				line += " _(" + f.Reason + ")_"
			}
			b.WriteString(line + "\n")
		}
		b.WriteByte('\n')
	}
	if len(tests) > 0 {
		b.WriteString("**Related tests:** `" + strings.Join(tests, "`, `") + "`\n\n")
	}
	if len(callers) > 0 {
		b.WriteString("**1-hop callers:**\n")
		for _, c := range callers {
			fmt.Fprintf(b, "- `%s`\n", c)
		}
		b.WriteByte('\n')
	}
	if len(callees) > 0 {
		b.WriteString("**1-hop callees:**\n")
		for _, c := range callees {
			fmt.Fprintf(b, "- `%s`\n", c)
		}
		b.WriteByte('\n')
	}
}

func writeNewFiles(b *strings.Builder, heading string, newFiles []NewFileTarget) {
	if len(newFiles) == 0 {
		return
	}
	b.WriteString(heading + "\n\n")
	for _, nf := range newFiles {
		line := "- `" + nf.Path + "`"
		if nf.Reason != "" {
			line += " _(" + nf.Reason + ")_"
		}
		b.WriteString(line + "\n")
	}
	b.WriteByte('\n')
}

func writeCoupledAssets(b *strings.Builder, heading string, links []AssetLink) {
	if len(links) == 0 {
		return
	}
	b.WriteString(heading + "\n\n")
	for _, l := range links {
		if l.CacheBust != "" {
			fmt.Fprintf(b, "- `%s` -> `%s` (cache-bust: `%s`)\n", l.From, l.To, l.CacheBust)
		} else {
			fmt.Fprintf(b, "- `%s` -> `%s`\n", l.From, l.To)
		}
	}
	b.WriteByte('\n')
}

func writeSurgicalContext(b *strings.Builder, heading, ctx string) {
	if ctx == "" {
		return
	}
	b.WriteString(heading + "\n\n")
	b.WriteString(ctx)
	b.WriteString("\n\n")
}

func writeTasks(b *strings.Builder, heading string, tasks []string) {
	if len(tasks) == 0 {
		return
	}
	b.WriteString(heading + "\n\n")
	for i, t := range tasks {
		fmt.Fprintf(b, "- [ ] %d. %s\n", i+1, t)
	}
	b.WriteByte('\n')
}

func writeVerification(b *strings.Builder, heading string, cmds []VerifyCommand) {
	b.WriteString(heading + "\n\n")
	if len(cmds) == 0 {
		b.WriteString("- _(no automated verification command detected)_\n")
		return
	}
	for _, v := range cmds {
		fmt.Fprintf(b, "- `%s` — %s\n", v.Command, v.Reason)
	}
}
