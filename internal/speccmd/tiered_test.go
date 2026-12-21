package speccmd

import "testing"

func TestIsNonCodeDocOrSkill(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"internal/skills/discovery/graphql.go", false},
		{"pkg/cmd/skills/install/install.go", false},
		{"docs/generator/render.py", false},
		{"skills/foo/SKILL.md", true},
		{"docs/guide.md", true},
		{".cursor/skills/helper.py", true},
		{".claude/agents/run.sh", true},
	}
	for _, tt := range tests {
		if got := isNonCodeDocOrSkill(tt.path); got != tt.want {
			t.Errorf("isNonCodeDocOrSkill(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}
