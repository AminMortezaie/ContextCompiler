package speccmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/llm"
)

type layer2Output struct {
	Proposal string   `json:"proposal"`
	Tasks    []string `json:"tasks"`
}

func resolveLLMClient(modelOverride string) (llm.Client, bool) {
	key := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	base := strings.TrimSpace(os.Getenv("OPENAI_BASE_URL"))
	model := strings.TrimSpace(modelOverride)
	if model == "" {
		model = strings.TrimSpace(os.Getenv("OPENAI_MODEL"))
	}
	if key == "" {
		key = strings.TrimSpace(os.Getenv("GROQ_API_KEY"))
		if key != "" && base == "" {
			base = "https://api.groq.com/openai/v1"
		}
		if key != "" && model == "" {
			model = "openai/gpt-oss-20b"
		}
	}
	if key == "" {
		return nil, false
	}
	return llm.NewOpenAI(key, base, model), true
}

func synthesizeLayer2(ctx context.Context, pkt *SpecPacket, opts Options) {
	client := opts.LLMClient
	if client == nil {
		var ok bool
		client, ok = resolveLLMClient(opts.Model)
		if !ok {
			if opts.Warn != nil {
				fmt.Fprintln(opts.Warn, "cc spec: -llm requested but OPENAI_API_KEY/GROQ_API_KEY is not set; falling back to Layer-1 deterministic spec")
			}
			return
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Kind: %s\nTask: %s\n\nScoped files:\n", pkt.Kind, pkt.Task)
	for _, f := range pkt.FilesToEdit {
		fmt.Fprintf(&b, "- %s", f.Path)
		if len(f.Symbols) > 0 {
			names := make([]string, len(f.Symbols))
			for i, s := range f.Symbols {
				names[i] = fmt.Sprintf("%s(L%d-L%d)", s.Name, s.StartLine, s.EndLine)
			}
			fmt.Fprintf(&b, " [%s]", strings.Join(names, ", "))
		}
		b.WriteByte('\n')
	}
	if len(pkt.Verification) > 0 {
		b.WriteString("\nVerification:\n")
		for _, v := range pkt.Verification {
			fmt.Fprintf(&b, "- %s\n", v.Command)
		}
	}
	if pkt.SurgicalContext != "" {
		ctxSlice := pkt.SurgicalContext
		if len(ctxSlice) > 6000 {
			ctxSlice = ctxSlice[:6000]
		}
		fmt.Fprintf(&b, "\nSurgical context:\n%s\n", ctxSlice)
	}

	resp, err := client.Generate(ctx, llm.Request{
		System: "You are a concise software spec editor. Given a deterministic Layer-1 spec packet, return ONLY valid JSON with keys \"proposal\" (2-3 concrete sentences explaining root cause/approach) and \"tasks\" (3-5 concise, ordered implementation/verification steps referencing exact files/symbols). No markdown prose outside JSON.",
		Prompt: b.String(),
	})
	if err != nil {
		if opts.Warn != nil {
			fmt.Fprintf(opts.Warn, "cc spec: -llm synthesis failed (%v); falling back to Layer-1 deterministic spec\n", err)
		}
		return
	}

	parsed, err := parseLayer2JSON(resp.Text)
	if err != nil {
		if opts.Warn != nil {
			fmt.Fprintf(opts.Warn, "cc spec: -llm returned invalid JSON (%v); falling back to Layer-1 deterministic spec\n", err)
		}
		return
	}
	if p := strings.TrimSpace(parsed.Proposal); p != "" {
		pkt.Proposal = p
	}
	var cleanTasks []string
	for _, t := range parsed.Tasks {
		if t = strings.TrimSpace(t); t != "" {
			cleanTasks = append(cleanTasks, t)
		}
	}
	if len(cleanTasks) > 0 {
		pkt.Tasks = cleanTasks
	}
	pkt.SynthesizedBy = client.Name()
}

func parseLayer2JSON(raw string) (layer2Output, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		s = s[start : end+1]
	}
	var out layer2Output
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return layer2Output{}, err
	}
	return out, nil
}
