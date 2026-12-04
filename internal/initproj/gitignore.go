package initproj

import "strings"

type ignoreRule struct {
	base     string
	pattern  string
	negate   bool
	dirOnly  bool
	anchored bool
}

type ignoreList struct {
	rules []ignoreRule
}

func (l *ignoreList) add(base string, data []byte) {
	for _, line := range strings.Split(string(data), "\n") {
		if r, ok := parseIgnoreRule(base, line); ok {
			l.rules = append(l.rules, r)
		}
	}
}

func parseIgnoreRule(base, line string) (ignoreRule, bool) {
	line = strings.TrimRight(line, " \t\r")
	if line == "" || strings.HasPrefix(line, "#") {
		return ignoreRule{}, false
	}
	r := ignoreRule{base: base}
	if strings.HasPrefix(line, "!") {
		r.negate = true
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly = true
		line = strings.TrimSuffix(line, "/")
	}
	if strings.HasPrefix(line, "/") {
		r.anchored = true
		line = line[1:]
	}
	if strings.Contains(line, "/") {
		r.anchored = true
	}
	if line == "" {
		return ignoreRule{}, false
	}
	r.pattern = line
	return r, true
}

func (l *ignoreList) ignored(path string, isDir bool) bool {
	ignored := false
	for _, r := range l.rules {
		rel, ok := relBelow(r.base, path)
		if !ok {
			continue
		}
		if r.dirOnly && !isDir {
			continue
		}
		name := rel
		if !r.anchored {
			if i := strings.LastIndex(rel, "/"); i >= 0 {
				name = rel[i+1:]
			}
		}
		if globMatch(r.pattern, name) {
			ignored = !r.negate
		}
	}
	return ignored
}

func relBelow(base, path string) (string, bool) {
	if base == "" {
		return path, true
	}
	if path == base {
		return "", true
	}
	if strings.HasPrefix(path, base+"/") {
		return path[len(base)+1:], true
	}
	return "", false
}

// globMatch matches a slash-separated name against a glob supporting * ? and **.
func globMatch(pattern, name string) bool {
	for len(pattern) > 0 {
		switch {
		case strings.HasPrefix(pattern, "**"):
			rest := pattern[2:]
			if strings.HasPrefix(rest, "/") {
				rest = rest[1:]
				if globMatch(rest, name) {
					return true
				}
				for i := 0; i < len(name); i++ {
					if name[i] == '/' && globMatch(rest, name[i+1:]) {
						return true
					}
				}
				return false
			}
			if globMatch(rest, name) {
				return true
			}
			for i := 0; i < len(name); i++ {
				if globMatch(rest, name[i+1:]) {
					return true
				}
			}
			return false
		case pattern[0] == '*':
			rest := pattern[1:]
			for i := 0; i <= len(name); i++ {
				if globMatch(rest, name[i:]) {
					return true
				}
				if i < len(name) && name[i] == '/' {
					break
				}
			}
			return false
		case pattern[0] == '?':
			if len(name) == 0 || name[0] == '/' {
				return false
			}
			pattern = pattern[1:]
			name = name[1:]
		default:
			if len(name) == 0 || pattern[0] != name[0] {
				return false
			}
			pattern = pattern[1:]
			name = name[1:]
		}
	}
	return len(name) == 0
}
