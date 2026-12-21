package initproj

import (
	"regexp"
	"strings"
)

const maxErrorStringsPerFile = 20

var errorLineCues = []string{
	"error", "err", "fail", "raise", "throw", "panic", "warn", "fatal",
	"reject", "status", "429", "timeout", "exceed", "invalid", "denied",
	"refused", "limit", "fmt.errorf", "errors.new", "log.", "logger.",
	"console.error", "err(",
}

var quotedLiteralRe = regexp.MustCompile(`"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|` + "`[^`]*`")

var literalWordRe = regexp.MustCompile(`[A-Za-z0-9]+`)

// extractErrorStrings scans source text for distinctive diagnostic/error
// string literals on error-like lines and returns them deduplicated and capped.
func extractErrorStrings(src string) []string {
	if src == "" {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, line := range strings.Split(src, "\n") {
		if !lineHasErrorCue(line) {
			continue
		}
		for _, m := range quotedLiteralRe.FindAllString(line, -1) {
			lit := unquoteErrorLiteral(m)
			if !isDistinctiveErrorLiteral(lit) {
				continue
			}
			if seen[lit] {
				continue
			}
			seen[lit] = true
			out = append(out, lit)
			if len(out) >= maxErrorStringsPerFile {
				return out
			}
		}
	}
	return out
}

func lineHasErrorCue(line string) bool {
	low := strings.ToLower(line)
	for _, cue := range errorLineCues {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}

func unquoteErrorLiteral(raw string) string {
	if len(raw) < 2 {
		return ""
	}
	lit := raw[1 : len(raw)-1]
	replacer := strings.NewReplacer(`\"`, `"`, `\'`, `'`, `\\`, `\`, `\n`, ` `, `\t`, ` `)
	return strings.TrimSpace(replacer.Replace(lit))
}

func isDistinctiveErrorLiteral(lit string) bool {
	if len(lit) < 12 || len(lit) > 100 {
		return false
	}
	low := strings.ToLower(lit)
	if strings.Contains(lit, "://") || strings.HasPrefix(low, "http:") || strings.HasPrefix(low, "https:") || strings.HasPrefix(low, "www.") {
		return false
	}
	if strings.HasPrefix(lit, "/") || strings.HasPrefix(lit, "./") || strings.HasPrefix(lit, "../") || strings.HasPrefix(lit, "~/") {
		return false
	}
	hasSpace := strings.ContainsAny(lit, " \t")
	if !hasSpace && (strings.ContainsAny(lit, `/\`) || strings.Contains(lit, "..")) {
		return false
	}
	if isSQLLiteral(low) {
		return false
	}
	return len(literalWordRe.FindAllString(lit, -1)) >= 3
}

func isSQLLiteral(low string) bool {
	s := strings.TrimSpace(low)
	switch {
	case strings.HasPrefix(s, "select ") && (strings.Contains(s, " from ") || strings.Contains(s, "*")):
		return true
	case strings.HasPrefix(s, "insert into "):
		return true
	case strings.HasPrefix(s, "update ") && strings.Contains(s, " set "):
		return true
	case strings.HasPrefix(s, "delete from "):
		return true
	case strings.HasPrefix(s, "create table "), strings.HasPrefix(s, "alter table "), strings.HasPrefix(s, "drop table "):
		return true
	}
	return false
}
