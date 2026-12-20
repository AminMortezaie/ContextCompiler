package speccmd

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestBuildFlowGraphCrossLayerWebAndBackendEdges(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Backend Python multi-layer: FastAPI router -> service -> repository -> types (with multi-line imports)
	// plus handler -> HTML template.
	mustWrite("backend/web/routes/job_pages.py",
		"from fastapi import APIRouter\n"+
			"from web.services import (\n"+
			"    job_service,  # inline comment\n"+
			")\n"+
			"from web.types import (\n"+
			"    JobDetail,\n"+
			")\n"+
			"router = APIRouter(prefix=\"/api/jobs\")\n"+
			"@router.get(\"/<slug>\")\n"+
			"def job_detail(request, slug):\n"+
			"    data = job_service.get_job(slug)\n"+
			"    return templates.TemplateResponse(\"jobs/detail.html\", {\"request\": request, \"job\": data})\n")
	mustWrite("backend/web/services/job_service.py",
		"from ..repository import (\n"+
			"    job_repo,\n"+
			")\n"+
			"def get_job(slug):\n"+
			"    return job_repo.find_by_slug(slug)\n")
	mustWrite("backend/web/repository/job_repo.py",
		"from web.types import JobDetail\n"+
			"def find_by_slug(slug):\n"+
			"    return JobDetail(slug=slug)\n")
	mustWrite("backend/web/types.py", "class JobDetail: pass\n")

	// HTML template -> static JS/CSS (cache-buster ?v=123, url_for, /static/, non-minified preference).
	mustWrite("backend/templates/jobs/detail.html",
		"<!doctype html>\n<html>\n<head>\n"+
			"  <link rel=\"stylesheet\" href=\"/static/css/job-posting.min.css?v=42\">\n"+
			"  <link rel=\"stylesheet\" href=\"{{ url_for('static', filename='css/badge.css?v=9') }}\">\n"+
			"</head>\n<body>\n"+
			"  <script src=\"/static/js/render.js?v=123\"></script>\n"+
			"</body>\n</html>\n")
	mustWrite("backend/static/css/job-posting.css", ".job { color: red; }\n")
	mustWrite("backend/static/css/job-posting.min.css", ".job{color:red}\n")
	mustWrite("backend/static/css/badge.css", ".badge { font-weight: bold; }\n")
	mustWrite("backend/static/js/render.js", "fetch('/api/jobs/acme');\n")

	// Frontend TSX -> CSS imports (relative + alias).
	mustWrite("frontend/components/CompanyCard.tsx",
		"import \"./CompanyCard.css\";\n"+
			"import styles from \"@/styles/salary.css\";\n"+
			"export function CompanyCard() { return styles; }\n")
	mustWrite("frontend/components/CompanyCard.css", ".card {}\n")
	mustWrite("frontend/styles/salary.css", ".salary {}\n")

	src := []string{
		"backend/web/routes/job_pages.py",
		"backend/web/services/job_service.py",
		"backend/web/repository/job_repo.py",
		"backend/web/types.py",
		"backend/templates/jobs/detail.html",
		"backend/static/css/job-posting.css",
		"backend/static/css/job-posting.min.css",
		"backend/static/css/badge.css",
		"backend/static/js/render.js",
		"frontend/components/CompanyCard.tsx",
		"frontend/components/CompanyCard.css",
		"frontend/styles/salary.css",
	}

	g := BuildFlowGraph(root, src)

	assertEdge := func(from, to string) {
		t.Helper()
		if !slices.Contains(g.Imports[from], to) {
			t.Fatalf("expected Imports[%s] to contain %s; got %v", from, to, g.Imports[from])
		}
		if !slices.Contains(g.ImportedBy[to], from) {
			t.Fatalf("expected ImportedBy[%s] to contain %s; got %v", to, from, g.ImportedBy[to])
		}
	}

	// Backend multi-layer edges.
	assertEdge("backend/web/routes/job_pages.py", "backend/web/services/job_service.py")
	assertEdge("backend/web/routes/job_pages.py", "backend/web/types.py")
	assertEdge("backend/web/services/job_service.py", "backend/web/repository/job_repo.py")
	assertEdge("backend/web/repository/job_repo.py", "backend/web/types.py")

	// FastAPI APIRouter(prefix="/api/jobs") route + fetch matching.
	if !slices.Contains(g.FEToBE["backend/static/js/render.js"], "backend/web/routes/job_pages.py") {
		t.Fatalf("expected FastAPI route match render.js -> job_pages.py, got FEToBE=%+v routes=%+v", g.FEToBE, g.FileRoutes)
	}

	// Handler -> HTML template -> static JS/CSS (non-minified preferred, ?v= stripped, url_for supported).
	assertEdge("backend/web/routes/job_pages.py", "backend/templates/jobs/detail.html")
	assertEdge("backend/templates/jobs/detail.html", "backend/static/css/job-posting.css")
	assertEdge("backend/templates/jobs/detail.html", "backend/static/css/badge.css")
	assertEdge("backend/templates/jobs/detail.html", "backend/static/js/render.js")

	// TSX -> CSS imports.
	assertEdge("frontend/components/CompanyCard.tsx", "frontend/components/CompanyCard.css")
	assertEdge("frontend/components/CompanyCard.tsx", "frontend/styles/salary.css")
}

func TestBuildFlowGraphDynamicJSImport(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("app/main.js", "const mod = await import(\"./foo.js?v=2\");\n")
	mustWrite("app/foo.js", "export const value = 1;\n")

	g := BuildFlowGraph(root, []string{"app/main.js", "app/foo.js"})
	if !slices.Contains(g.Imports["app/main.js"], "app/foo.js") {
		t.Fatalf("expected dynamic import edge app/main.js -> app/foo.js, got Imports=%v", g.Imports)
	}
	if !slices.Contains(g.ImportedBy["app/foo.js"], "app/main.js") {
		t.Fatalf("expected ImportedBy[app/foo.js] to contain app/main.js, got %v", g.ImportedBy["app/foo.js"])
	}
}

func TestSurfaceFlowCacheVersionInvalidation(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	ccDir := filepath.Join(repo, ".cc")
	if err := os.MkdirAll(ccDir, 0o755); err != nil {
		t.Fatal(err)
	}

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}
	mustWrite := func(rel, body string) {
		t.Helper()
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	runGit("init")
	mustWrite("app/routes.py", "def page(): return render_template(\"home.html\")\n")
	mustWrite("app/templates/home.html", "<script src=\"/static/app.js?v=1\"></script>\n")
	mustWrite("app/static/app.js", "console.log(1);\n")
	runGit("add", ".")
	runGit("commit", "-m", "init")
	head := gitHeadSHA(ctx, repo)

	// Seed a stale v2 cache at the exact same HEAD with empty edges.
	stale, _ := json.Marshal(surfaceFlowCache{
		Version: surfaceFlowCacheVersion - 1,
		Head:    head,
		Manifest: SurfaceManifest{
			Summary: "STALE_V2_SENTINEL",
		},
	})
	cachePath := filepath.Join(ccDir, surfaceFlowCacheFile)
	if err := os.WriteFile(cachePath, stale, 0o644); err != nil {
		t.Fatal(err)
	}

	src := []string{"app/routes.py", "app/templates/home.html", "app/static/app.js"}
	m, f, _ := LoadOrBuildRepoSignals(ctx, repo, ccDir, src)
	if m.Summary == "STALE_V2_SENTINEL" {
		t.Fatalf("expected stale cache version to be invalidated")
	}
	if !slices.Contains(f.Imports["app/routes.py"], "app/templates/home.html") {
		t.Fatalf("expected rebuilt cross-layer edge routes.py -> home.html, got %+v", f.Imports)
	}
	if !slices.Contains(f.Imports["app/templates/home.html"], "app/static/app.js") {
		t.Fatalf("expected rebuilt cross-layer edge home.html -> app.js, got %+v", f.Imports)
	}

	// Verify disk cache now has current schema version.
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var saved surfaceFlowCache
	if err := json.Unmarshal(raw, &saved); err != nil || saved.Version != surfaceFlowCacheVersion || saved.Head != head {
		t.Fatalf("unexpected saved cache: err=%v ver=%d head=%q", err, saved.Version, saved.Head)
	}
}

func TestFilenameStemBoostAndChannelMergeSurvival(t *testing.T) {
	task := "Fix job pages salary badge and update mcp types and db migrations"
	taskTokens := tokenizeText(task)

	// Backend and frontend exact-stem candidates should score strongly.
	for _, want := range []string{
		"web/routes/job_pages.py",
		"mcp/types.py",
		"db/migrations.py",
		"static/css/badge.css",
		"static/css/salary.css",
	} {
		if b := filenameStemBoost(want, taskTokens); b < 8.0 {
			t.Fatalf("expected strong stem boost (>=8.0) for %s, got %.2f", want, b)
		}
	}
	if b := filenameStemBoost("web/routes/unrelated.py", taskTokens); b != 0 {
		t.Fatalf("expected 0 boost for unrelated file, got %.2f", b)
	}

	// Ensure ChG_stem survives mergeRecallPool even when all other channels are saturated.
	manifest := SurfaceManifest{
		Surfaces: map[string]SurfaceInfo{
			"web":    {Dir: "web", Status: SurfacePrimary},
			"mcp":    {Dir: "mcp", Status: SurfacePrimary},
			"db":     {Dir: "db", Status: SurfacePrimary},
			"legacy": {Dir: "legacy", Status: SurfaceLowActivity},
		},
	}
	allSrc := []string{
		"web/routes/job_pages.py",
		"mcp/types.py",
		"db/migrations.py",
		"legacy/job_pages.py", // low-activity shadow should be excluded
	}
	chG := rankFilenameStemMatches(allSrc, manifest, taskTokens, 6)
	if slices.Contains(chG, "legacy/job_pages.py") {
		t.Fatalf("low-activity shadow file must not enter ChG_stem: %v", chG)
	}

	mk := func(prefix string, n int) []string {
		out := make([]string, n)
		for i := 0; i < n; i++ {
			out[i] = prefix + "_" + string(rune('a'+i)) + ".py"
		}
		return out
	}
	channels := map[string][]string{
		"ChA_cc":        mk("a", 12),
		"ChB_grep":      mk("b", 12),
		"ChC_mod":       mk("c", 12),
		"ChD_1hop":      mk("d", 12),
		"ChE_http_flow": mk("e", 10),
		"ChF_cochange":  mk("f", 8),
		"ChG_stem":      chG,
	}
	pool := mergeRecallPool(channels, maxVerifyPool)
	if len(pool) != maxVerifyPool {
		t.Fatalf("pool len=%d, want %d", len(pool), maxVerifyPool)
	}
	for _, want := range []string{"web/routes/job_pages.py", "mcp/types.py", "db/migrations.py"} {
		if !slices.Contains(pool, want) {
			t.Fatalf("expected stem-boosted file %s to survive mergeRecallPool, pool=%v", want, pool)
		}
	}
}

func TestBuildFlowGraphJavaMultiModuleImportsAndTestPairing(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("clients/src/main/java/org/apache/kafka/clients/Consumer.java",
		"package org.apache.kafka.clients;\n"+
			"import org.apache.kafka.common.utils.Utils;\n"+
			"import static org.apache.kafka.common.utils.Utils.format;\n"+
			"public class Consumer {\n"+
			"  public String poll() { return Utils.format(\"x\"); }\n"+
			"}\n")
	mustWrite("clients/src/main/java/org/apache/kafka/common/utils/Utils.java",
		"package org.apache.kafka.common.utils;\n"+
			"public class Utils {\n"+
			"  public static String format(String s) { return s; }\n"+
			"}\n")
	mustWrite("core/src/main/java/kafka/server/KafkaServer.java",
		"package kafka.server;\n"+
			"import org.apache.kafka.clients.Consumer;\n"+
			"public class KafkaServer {\n"+
			"  public void start() { new Consumer().poll(); }\n"+
			"}\n")
	mustWrite("clients/src/test/java/org/apache/kafka/clients/ConsumerTest.java",
		"package org.apache.kafka.clients;\n"+
			"import org.apache.kafka.clients.Consumer;\n"+
			"public class ConsumerTest {\n"+
			"  public void testPoll() { new Consumer().poll(); }\n"+
			"}\n")
	mustWrite("clients/target/generated/Skip.java", "package skip;\npublic class Skip {}\n")

	src := []string{
		"clients/src/main/java/org/apache/kafka/clients/Consumer.java",
		"clients/src/main/java/org/apache/kafka/common/utils/Utils.java",
		"core/src/main/java/kafka/server/KafkaServer.java",
		"clients/src/test/java/org/apache/kafka/clients/ConsumerTest.java",
	}
	g := BuildFlowGraph(root, src)
	assertEdge := func(from, to string) {
		t.Helper()
		if !slices.Contains(g.Imports[from], to) {
			t.Fatalf("expected Imports[%s] to contain %s; got %v", from, to, g.Imports[from])
		}
	}
	assertEdge("clients/src/main/java/org/apache/kafka/clients/Consumer.java", "clients/src/main/java/org/apache/kafka/common/utils/Utils.java")
	assertEdge("core/src/main/java/kafka/server/KafkaServer.java", "clients/src/main/java/org/apache/kafka/clients/Consumer.java")
	assertEdge("clients/src/test/java/org/apache/kafka/clients/ConsumerTest.java", "clients/src/main/java/org/apache/kafka/clients/Consumer.java")
	if slices.Contains(g.Imports["clients/src/main/java/org/apache/kafka/clients/Consumer.java"], "clients/target/generated/Skip.java") {
		t.Fatalf("generated target/ sources must not enter the flow graph")
	}
}
