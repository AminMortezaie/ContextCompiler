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

func TestIsNonProductionPath(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"microbench/src/main/java/io/netty/HttpRequestEncoderBenchmark.java", true},
		{"example/src/main/resources/cors/css/cors.css", true},
		{"codec-http2/src/test/resources/testdata/testSpecExampleC3.json", true},
		{"playground/lib/src/entry-1.css", true},
		{"codec-http/src/main/java/io/netty/handler/codec/http/DefaultHttpHeadersFactory.java", false},
		{"packages/vite/src/node/plugins/css.ts", false},
	}
	for _, tt := range tests {
		if got := isNonProductionPath(tt.path); got != tt.want {
			t.Errorf("isNonProductionPath(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
	if taskMentionsNonProd("Fix production HTTP header parsing") {
		t.Fatal("production task must not allow non-production paths")
	}
	if !taskMentionsNonProd("Update the benchmark and example fixtures") {
		t.Fatal("explicit benchmark/example/fixture task must allow non-production paths")
	}
}
