package liveplan

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/ecloop"
)

const (
	phaseNavigate  = "L_navigate"
	phaseReproduce = "L_reproduce"
	phasePatch     = "P"
	phaseNewTest   = "V_newly_generated_test"
	phaseRegress   = "V_regression_test"
	phaseGeneral   = "general"
)

var (
	testHints = []string{"test_", "repro", "reproduc", "debug", "_test", "/tests/", "/test/"}

	navCmds = map[string]bool{
		"grep": true, "egrep": true, "fgrep": true, "rg": true, "ripgrep": true,
		"find": true, "cat": true, "ls": true, "head": true, "tail": true,
		"awk": true, "nl": true, "sed": true, "wc": true, "less": true, "more": true,
		"diff": true, "tree": true, "stat": true, "file": true, "readlink": true,
		"du": true, "which": true, "type": true, "pwd": true, "git": true,
		"sort": true, "uniq": true, "cut": true, "tr": true, "xargs": true,
	}
	editCmds = map[string]bool{
		"touch": true, "rm": true, "mv": true, "cp": true, "truncate": true,
		"tee": true, "patch": true, "apply_patch": true,
	}
	pyCmds = map[string]bool{"python": true, "python3": true, "python2": true, "pytest": true, "pylint": true, "node": true, "nodejs": true}

	redirectRE  = regexp.MustCompile(`(?:^|[ \t])(?:[0-9]?>>?\|?)[ \t]*([^\s;&|()<>]+)`)
	sedInplace  = regexp.MustCompile(`(?:^|\s)(?:-[a-zA-Z]*i[a-zA-Z]*|--in-place)`)
	scriptWrite = regexp.MustCompile(`(?i)write_text|write_bytes|\.write\s*\(|open\s*\([^\n]*['"][wax]b?['"]|writeFile(?:Sync)?\s*\(|appendFile(?:Sync)?\s*\(`)
	envAssign   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	pathish     = regexp.MustCompile(`(?i)(^[/~.]|/|\.(?:py|go|rs|java|js|ts|c|h|cpp|rb|mod|sum|json|yaml|yml|toml|md)$)`)
)

type shellSeg struct {
	text string
	body string
}

// splitShell splits a bash command on top-level ; && || newline and |.
// Heredoc bodies stay attached to the command that opened them.
func splitShell(s string) []shellSeg {
	var segs []shellSeg
	var cur strings.Builder
	var body strings.Builder
	inSingle, inDouble := false, false
	depth := 0
	flush := func() {
		text := strings.TrimSpace(cur.String())
		if text != "" {
			segs = append(segs, shellSeg{text: text, body: body.String()})
		}
		cur.Reset()
		body.Reset()
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && !inSingle && i+1 < len(s) {
			cur.WriteByte(c)
			cur.WriteByte(s[i+1])
			i++
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			cur.WriteByte(c)
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			cur.WriteByte(c)
			continue
		}
		if inSingle || inDouble {
			cur.WriteByte(c)
			continue
		}
		if c == '<' && i+1 < len(s) && s[i+1] == '<' && !(i+2 < len(s) && s[i+2] == '<') {
			delim, next, ok := heredocDelim(s, i+2)
			if ok {
				cur.WriteString(s[i:next])
				nl := strings.IndexByte(s[next:], '\n')
				if nl < 0 {
					i = next - 1
					continue
				}
				start := next + nl + 1
				end, after := heredocEnd(s, start, delim)
				body.WriteString(s[start:end])
				i = after - 1
				continue
			}
		}
		if c == '(' {
			depth++
		}
		if c == ')' && depth > 0 {
			depth--
		}
		if depth == 0 {
			if c == ';' || c == '\n' {
				flush()
				continue
			}
			if (c == '&' || c == '|') && i+1 < len(s) && s[i+1] == c {
				flush()
				i++
				continue
			}
			if c == '|' {
				flush()
				continue
			}
			if c == '&' && !(i > 0 && (s[i-1] == '>' || s[i-1] == '<')) && !(i+1 < len(s) && s[i+1] == '>') {
				flush()
				continue
			}
		}
		cur.WriteByte(c)
	}
	flush()
	return segs
}

func heredocDelim(s string, i int) (string, int, bool) {
	for i < len(s) && (s[i] == '-' || s[i] == ' ' || s[i] == '\t') {
		i++
	}
	quote := byte(0)
	if i < len(s) && (s[i] == '\'' || s[i] == '"') {
		quote = s[i]
		i++
	}
	start := i
	for i < len(s) && (s[i] == '_' || s[i] >= 'a' && s[i] <= 'z' || s[i] >= 'A' && s[i] <= 'Z' || s[i] >= '0' && s[i] <= '9') {
		i++
	}
	if i == start {
		return "", i, false
	}
	delim := s[start:i]
	if quote != 0 && i < len(s) && s[i] == quote {
		i++
	}
	return delim, i, true
}

func heredocEnd(s string, start int, delim string) (int, int) {
	i := start
	for i < len(s) {
		nl := strings.IndexByte(s[i:], '\n')
		lineEnd := len(s)
		if nl >= 0 {
			lineEnd = i + nl
		}
		if strings.TrimSpace(s[i:lineEnd]) == delim {
			after := lineEnd
			if after < len(s) {
				after++
			}
			return i, after
		}
		if nl < 0 {
			return len(s), len(s)
		}
		i = lineEnd + 1
	}
	return len(s), len(s)
}

func isTestPath(p string) bool {
	s := strings.ToLower(strings.Trim(p, `"'`))
	for _, h := range testHints {
		if strings.Contains(s, h) {
			return true
		}
	}
	base := path.Base(s)
	return strings.HasSuffix(base, "_test.go") || base == "tests" || strings.Contains(s, "/tests/")
}

func hasTestHint(s string) bool {
	low := strings.ToLower(s)
	for _, h := range testHints {
		if strings.Contains(low, h) {
			return true
		}
	}
	return false
}

func testPhase(hasPatch bool) string {
	if hasPatch {
		return phaseRegress
	}
	return phaseReproduce
}

func commandWords(seg string) []string {
	fields := strings.Fields(seg)
	for len(fields) > 0 {
		w := fields[0]
		if envAssign.MatchString(w) || w == "sudo" || w == "time" || w == "command" || w == "env" || w == "then" || w == "do" || w == "else" || w == "{" || w == "!" {
			fields = fields[1:]
			continue
		}
		break
	}
	return fields
}

func redirectTargets(seg string) []string {
	var out []string
	for _, m := range redirectRE.FindAllStringSubmatch(seg, -1) {
		t := strings.Trim(m[1], `"'`)
		if t == "" || strings.HasPrefix(t, "&") || t == "/dev/null" || t == "/dev/stdout" || t == "/dev/stderr" {
			continue
		}
		if strings.HasPrefix(t, ">") {
			continue
		}
		out = append(out, t)
	}
	return out
}

func writeTargets(seg shellSeg) []string {
	targets := redirectTargets(seg.text)
	words := commandWords(seg.text)
	if len(words) == 0 {
		return targets
	}
	cmd := path.Base(words[0])
	if (cmd == "sed" || cmd == "gsed" || cmd == "perl") && sedInplace.MatchString(seg.text) {
		for _, w := range words[1:] {
			w = strings.Trim(w, `"'`)
			if pathish.MatchString(w) && !strings.HasPrefix(w, "-") {
				targets = append(targets, w)
			}
		}
	}
	if editCmds[cmd] {
		for _, w := range words[1:] {
			w = strings.Trim(w, `"'`)
			if pathish.MatchString(w) && !strings.HasPrefix(w, "-") {
				targets = append(targets, w)
			}
		}
	}
	if pyCmds[cmd] && scriptWrite.MatchString(seg.text+"\n"+seg.body) {
		for _, w := range strings.Fields(seg.text + "\n" + seg.body) {
			w = strings.Trim(w, `"'(),`)
			if pathish.MatchString(w) && !strings.HasPrefix(w, "-") {
				targets = append(targets, w)
			}
		}
		if len(targets) == 0 {
			targets = append(targets, "script-write")
		}
	}
	return targets
}

func classifySeg(seg shellSeg, hasPatch bool) string {
	words := commandWords(seg.text)
	if len(words) == 0 {
		return phaseGeneral
	}
	cmd := path.Base(words[0])
	full := seg.text + "\n" + seg.body
	writes := writeTargets(seg)
	if len(writes) > 0 {
		nontest := false
		for _, w := range writes {
			if !isTestPath(w) {
				nontest = true
			}
		}
		if nontest {
			return phasePatch
		}
		return testPhase(hasPatch)
	}
	switch cmd {
	case "go":
		if len(words) > 1 {
			switch words[1] {
			case "test", "vet":
				return testPhase(hasPatch)
			case "build":
				if hasPatch {
					return phaseRegress
				}
				return phaseGeneral
			case "fmt":
				return phasePatch
			case "list", "env", "version", "doc":
				return phaseNavigate
			}
		}
		return phaseGeneral
	case "gofmt", "goimports":
		if strings.Contains(seg.text, "-w") {
			return phasePatch
		}
		return phaseNavigate
	case "make":
		if len(words) > 1 && (words[1] == "test" || words[1] == "check") {
			return testPhase(hasPatch)
		}
		return phaseGeneral
	case "git":
		if len(words) > 1 {
			switch words[1] {
			case "apply", "checkout", "restore", "mv", "rm", "am":
				return phasePatch
			case "log", "diff", "show", "status", "grep", "blame", "ls-files", "rev-parse", "branch":
				if hasTestHint(full) {
					return testPhase(hasPatch)
				}
				return phaseNavigate
			}
		}
		return phaseGeneral
	}
	if pyCmds[cmd] {
		if seg.body != "" || strings.Contains(seg.text, " -c") || cmd == "pytest" || hasTestHint(full) {
			return testPhase(hasPatch)
		}
		return phaseGeneral
	}
	if navCmds[cmd] {
		if hasTestHint(full) {
			return testPhase(hasPatch)
		}
		return phaseNavigate
	}
	return phaseGeneral
}

// classifyAction returns the LivePlan roles of one pi tool call, in order,
// with consecutive duplicates and general roles removed.
func classifyAction(tool string, input map[string]any, repo string, hasPatch bool) []string {
	tool = strings.ToLower(strings.TrimSpace(tool))
	switch tool {
	case "read", "grep", "find", "ls":
		p := stringInput(input, "path", "file_path", "file", "pattern")
		if isTestPath(p) {
			return []string{testPhase(hasPatch)}
		}
		return []string{phaseNavigate}
	case "edit", "write", "multi_edit":
		p := stringInput(input, "path", "file_path", "file")
		if isTestPath(p) {
			return []string{testPhase(hasPatch)}
		}
		return []string{phasePatch}
	case "bash", "shell", "powershell":
		cmd := stringInput(input, "command", "cmd")
		changed, targets := ecloop.SourceChanging(tool, input, repo)
		var roles []string
		add := func(r string) {
			if r == phaseGeneral {
				return
			}
			if len(roles) > 0 && roles[len(roles)-1] == r {
				return
			}
			roles = append(roles, r)
		}
		segs := splitShell(cmd)
		for _, seg := range segs {
			add(classifySeg(seg, hasPatch))
		}
		if changed {
			sawPatch := false
			for _, r := range roles {
				if r == phasePatch {
					sawPatch = true
				}
			}
			if !sawPatch {
				testOnly := len(targets) > 0
				for _, t := range targets {
					if !isTestPath(t) {
						testOnly = false
					}
				}
				if testOnly && len(targets) > 0 {
					add(testPhase(hasPatch))
				} else {
					roles = append([]string{phasePatch}, roles...)
					roles = dedupeRoles(roles)
				}
			}
		}
		return roles
	default:
		return nil
	}
}

func dedupeRoles(roles []string) []string {
	var out []string
	for _, r := range roles {
		if len(out) > 0 && out[len(out)-1] == r {
			continue
		}
		out = append(out, r)
	}
	return out
}

func stringInput(input map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := input[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func actionText(tool string, input map[string]any) string {
	tool = strings.ToLower(strings.TrimSpace(tool))
	switch tool {
	case "bash", "shell", "powershell":
		return strings.TrimSpace(stringInput(input, "command", "cmd"))
	case "read":
		return "read " + stringInput(input, "path", "file_path", "file")
	case "edit", "write", "multi_edit":
		b, _ := json.Marshal(input)
		return tool + " " + string(b)
	default:
		p := stringInput(input, "path", "file_path", "file")
		if p != "" {
			return tool + " " + p
		}
		return tool
	}
}

func normalizeAction(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func phasePrefix(role string) string {
	if role == "" || role == phaseGeneral {
		return ""
	}
	if i := strings.IndexByte(role, '_'); i > 0 {
		return role[:i]
	}
	return role
}
