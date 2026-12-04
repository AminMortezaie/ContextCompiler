package fieldlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const DefaultOpenCodeBin = "/home/box/.opencode/bin/opencode"

// ResolveOpenCodeBin picks the OpenCode binary: explicit value, then
// OPENCODE_BIN, then PATH, then the fallback constant.
func ResolveOpenCodeBin(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if env := os.Getenv("OPENCODE_BIN"); env != "" {
		return env
	}
	if p, err := exec.LookPath("opencode"); err == nil {
		return p
	}
	return DefaultOpenCodeBin
}

// ExportOptions controls how a saved OpenCode session export is located.
type ExportOptions struct {
	Dir        string
	Session    string
	Title      string
	ExportJSON string
	Bin        string
}

func LoadExportFile(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("%s: invalid JSON (%d bytes): %w", path, len(b), err)
	}
	return v, nil
}

func runOpenCode(opts ExportOptions, args ...string) ([]byte, error) {
	cmd := exec.Command(ResolveOpenCodeBin(opts.Bin), args...)
	if opts.Dir != "" {
		cmd.Dir = opts.Dir
	}
	cmd.Env = os.Environ()
	return cmd.Output()
}

// runExport captures `opencode export` through a regular file. The real CLI
// does not reliably drain stdout when it is a pipe, so a temp file is used
// instead. Stderr is captured separately and never mixed into the JSON.
func runExport(opts ExportOptions, args ...string) ([]byte, error) {
	f, err := os.CreateTemp("", "cc-opencode-export-*.json")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	defer os.Remove(path)

	cmd := exec.Command(ResolveOpenCodeBin(opts.Bin), args...)
	if opts.Dir != "" {
		cmd.Dir = opts.Dir
	}
	cmd.Env = os.Environ()
	var stderr bytes.Buffer
	cmd.Stdout = f
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	if err := f.Close(); err != nil && runErr == nil {
		runErr = err
	}
	out, readErr := os.ReadFile(path)
	if readErr != nil {
		return nil, readErr
	}
	if runErr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return out, fmt.Errorf("%v: %s", runErr, msg)
		}
		return out, runErr
	}
	return out, nil
}

func listSessions(opts ExportOptions, n int) []map[string]any {
	out, err := runOpenCode(opts, "session", "list", "-n", strconv.Itoa(n), "--format", "json")
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		return nil
	}
	var list []map[string]any
	if json.Unmarshal(out, &list) != nil {
		return nil
	}
	return list
}

func resolveSessionID(opts ExportOptions) string {
	if opts.Session != "" && opts.Session != "latest" {
		return opts.Session
	}
	if opts.Session == "latest" {
		sessions := listSessions(opts, 20)
		if len(sessions) > 0 {
			if id, ok := sessions[0]["id"].(string); ok {
				return id
			}
		}
		return ""
	}
	if opts.Title != "" {
		sessions := listSessions(opts, 50)
		var best map[string]any
		var bestUpdated float64
		for _, s := range sessions {
			title, _ := s["title"].(string)
			if !strings.Contains(title, opts.Title) {
				continue
			}
			updated := number(s["updated"])
			if best == nil || updated > bestUpdated {
				best, bestUpdated = s, updated
			}
		}
		if best != nil {
			if id, ok := best["id"].(string); ok {
				return id
			}
		}
	}
	return ""
}

func findSessionFile(sid string) map[string]any {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		return nil
	}
	root := filepath.Join(base, "opencode")
	var found map[string]any
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || found != nil || d.IsDir() {
			return nil
		}
		if strings.Contains(d.Name(), sid) && strings.HasSuffix(d.Name(), ".json") {
			if v, err := LoadExportFile(path); err == nil {
				found = v
			}
		}
		return nil
	})
	return found
}

func exportSession(opts ExportOptions, sid string) (map[string]any, error) {
	out, err := runExport(opts, "export", sid)
	if err != nil {
		if v := findSessionFile(sid); v != nil {
			return v, fmt.Errorf("opencode export failed (%v); used local session file", err)
		}
		return nil, fmt.Errorf("opencode export failed: %w", err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		if v := findSessionFile(sid); v != nil {
			return v, fmt.Errorf("opencode export returned empty output (0 bytes); used local session file")
		}
		return nil, fmt.Errorf("opencode export returned empty output (0 bytes)")
	}
	var v map[string]any
	if err := json.Unmarshal(out, &v); err != nil {
		if fv := findSessionFile(sid); fv != nil {
			return fv, fmt.Errorf("opencode export invalid JSON (%d bytes): %v; used local session file", len(out), err)
		}
		return nil, fmt.Errorf("opencode export invalid JSON (%d bytes): %v", len(out), err)
	}
	return v, nil
}

// LoadExport returns an already-saved export, or resolves --session/--title.
// It makes no paid run calls. A non-nil error with a non-nil export means the
// export was unusable but a local session file fallback was found.
func LoadExport(opts ExportOptions) (map[string]any, error) {
	if opts.ExportJSON != "" {
		return LoadExportFile(opts.ExportJSON)
	}
	if opts.Session == "" && opts.Title == "" {
		return nil, nil
	}
	sid := resolveSessionID(opts)
	if sid == "" {
		return nil, fmt.Errorf("could not resolve session id")
	}
	return exportSession(opts, sid)
}

// FillFromExport fills only unknown token/cost/time fields from an OpenCode
// session export. Explicit values always win. tokens_out is filled from
// info.tokens.output plus info.tokens.reasoning (reasoning is reported
// separately); missing/null reasoning counts as 0.
func FillFromExport(rec *Record, exp map[string]any) {
	if rec == nil || exp == nil {
		return
	}
	info, _ := exp["info"].(map[string]any)
	tokens, _ := info["tokens"].(map[string]any)
	cache, _ := tokens["cache"].(map[string]any)

	if rec.TokensIn == nil {
		rec.TokensIn = intPtr(tokens["input"])
	}
	if rec.TokensOut == nil {
		if out, ok := NumberOK(tokens["output"]); ok {
			// OpenCode reports reasoning separately; count it as output.
			// Missing/null reasoning contributes 0.
			reason, _ := NumberOK(tokens["reasoning"])
			v := int(out + reason)
			rec.TokensOut = &v
		}
	}
	if rec.TokensCached == nil {
		rec.TokensCached = intPtr(cache["read"])
	}
	if rec.CostUSD == nil {
		rec.CostUSD = floatPtr(info["cost"])
	}
	if rec.WallMin == nil {
		t, _ := info["time"].(map[string]any)
		if created, okC := NumberOK(t["created"]); okC {
			if updated, okU := NumberOK(t["updated"]); okU {
				v := Round3((updated - created) / 60000.0)
				rec.WallMin = &v
			}
		}
	}
}

func number(v any) float64 {
	n, _ := NumberOK(v)
	return n
}

func NumberOK(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func intPtr(v any) *int {
	n, ok := NumberOK(v)
	if !ok {
		return nil
	}
	i := int(n)
	return &i
}

func floatPtr(v any) *float64 {
	n, ok := NumberOK(v)
	if !ok {
		return nil
	}
	return &n
}
