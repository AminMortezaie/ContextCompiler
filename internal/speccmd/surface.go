package speccmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Active-surface classifications for top-level repository directories.
const (
	SurfacePrimary     = "ACTIVE-PRIMARY"
	SurfaceSecondary   = "ACTIVE-SECONDARY"
	SurfaceLowActivity = "LOW-ACTIVITY/UNWIRED"
)

// SurfaceInfo summarizes activity and deployment wiring for a top-level directory.
type SurfaceInfo struct {
	Dir           string `json:"dir"`
	Status        string `json:"status"`
	FileCount     int    `json:"file_count"`
	RecentTouches int    `json:"recent_touches"`
	Wired         bool   `json:"wired"`
}

// SurfaceManifest maps top-level directories to their active-surface status.
type SurfaceManifest struct {
	Surfaces map[string]SurfaceInfo `json:"surfaces"`
	ActiveUI []string               `json:"active_ui"`
	Summary  string                 `json:"summary"`
}

// StatusFor returns the active-surface classification for rel.
// Root-level files and unknown directories default to SurfacePrimary.
func (m SurfaceManifest) StatusFor(rel string) string {
	rel = filepath.ToSlash(rel)
	idx := strings.IndexByte(rel, '/')
	if idx <= 0 {
		return SurfacePrimary
	}
	if info, ok := m.Surfaces[rel[:idx]]; ok {
		return info.Status
	}
	return SurfacePrimary
}

var entrypointConfigs = []string{
	"Dockerfile", "Dockerfile.ec2", "docker-entrypoint.sh", "docker-entrypoint-mcp.sh",
	"start.sh", "vercel.json", "AGENTS.md", "Makefile", "Procfile", "docker-compose.yml",
}

// BuildSurfaceManifest inspects recent git commit velocity and entrypoint configs
// to distinguish active surfaces from legacy/shadow directories.
// Non-git directories degrade gracefully with all surfaces marked ACTIVE-PRIMARY.
func BuildSurfaceManifest(ctx context.Context, repoRoot string, srcFiles []string) SurfaceManifest {
	recentTop := make(map[string]int)
	recentSub := make(map[string]int)
	totalTouches := 0

	if repoRoot != "" {
		gctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		cmd := exec.CommandContext(gctx, "git", "-C", repoRoot, "log", "-n", "200", "--name-only", "--pretty=format:")
		out, err := cmd.Output()
		cancel()
		if err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				p := strings.TrimSpace(line)
				if p == "" {
					continue
				}
				parts := strings.Split(p, "/")
				if len(parts) < 2 {
					continue
				}
				recentTop[parts[0]]++
				recentSub[parts[0]+"/"+parts[1]]++
				totalTouches++
			}
		}
	}

	var entryText strings.Builder
	if repoRoot != "" {
		for _, cfg := range entrypointConfigs {
			data, err := os.ReadFile(filepath.Join(repoRoot, cfg))
			if err == nil {
				if len(data) > 64*1024 {
					data = data[:64*1024]
				}
				entryText.WriteByte('\n')
				entryText.Write(data)
			}
		}
	}
	entryStr := entryText.String()

	topCounts := make(map[string]int)
	for _, f := range srcFiles {
		f = filepath.ToSlash(f)
		if idx := strings.IndexByte(f, '/'); idx > 0 {
			topCounts[f[:idx]]++
		}
	}

	surfaces := make(map[string]SurfaceInfo, len(topCounts))
	ordered := make([]SurfaceInfo, 0, len(topCounts))
	for dir, count := range topCounts {
		touches := recentTop[dir]
		wired := false
		if entryStr != "" {
			re := regexp.MustCompile(`\b` + regexp.QuoteMeta(dir) + `(?:/|\.|\b)`)
			wired = re.MatchString(entryStr)
		}
		status := SurfacePrimary
		if totalTouches > 0 {
			switch {
			case wired || touches >= 15:
				status = SurfacePrimary
			case touches >= 3 || count >= 40:
				status = SurfaceSecondary
			default:
				status = SurfaceLowActivity
			}
		}
		info := SurfaceInfo{
			Dir:           dir,
			Status:        status,
			FileCount:     count,
			RecentTouches: touches,
			Wired:         wired,
		}
		surfaces[dir] = info
		ordered = append(ordered, info)
	}

	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].RecentTouches != ordered[j].RecentTouches {
			return ordered[i].RecentTouches > ordered[j].RecentTouches
		}
		if ordered[i].FileCount != ordered[j].FileCount {
			return ordered[i].FileCount > ordered[j].FileCount
		}
		return ordered[i].Dir < ordered[j].Dir
	})

	var lines []string
	if len(ordered) > 0 {
		lines = append(lines, "Top-level repository surfaces (auto-detected from git history & deployment entrypoints):")
		for _, info := range ordered {
			wiredTag := ""
			if info.Wired {
				wiredTag = ", wired in entrypoint"
			}
			lines = append(lines, fmt.Sprintf("- %s/ : [%s] (%d src files, %d touches in last 200 commits%s)",
				info.Dir, info.Status, info.FileCount, info.RecentTouches, wiredTag))
		}
	}

	type subPair struct {
		sub   string
		count int
	}
	var subs []subPair
	for k, v := range recentSub {
		low := strings.ToLower(k)
		if strings.Contains(low, "static") || strings.Contains(low, "web") ||
			strings.Contains(low, "app") || strings.Contains(low, "ui") || strings.Contains(low, "frontend") {
			subs = append(subs, subPair{k, v})
		}
	}
	sort.Slice(subs, func(i, j int) bool {
		if subs[i].count != subs[j].count {
			return subs[i].count > subs[j].count
		}
		return subs[i].sub < subs[j].sub
	})
	var activeUI []string
	for i := 0; i < len(subs) && i < 5; i++ {
		activeUI = append(activeUI, fmt.Sprintf("%s/ (%d touches)", subs[i].sub, subs[i].count))
	}
	if len(activeUI) > 0 {
		lines = append(lines, "Most actively maintained web/UI subdirs: "+strings.Join(activeUI, ", "))
	}

	return SurfaceManifest{
		Surfaces: surfaces,
		ActiveUI: activeUI,
		Summary:  strings.Join(lines, "\n"),
	}
}

const (
	surfaceFlowCacheVersion = 3
	surfaceFlowCacheFile    = "surface-flow-cache.json"
)

type surfaceFlowCache struct {
	Version  int             `json:"version"`
	Head     string          `json:"head"`
	Manifest SurfaceManifest `json:"manifest"`
	Flow     FlowGraph       `json:"flow"`
	CoChange CoChangeGraph   `json:"cochange,omitempty"`
}

func gitHeadSHA(ctx context.Context, repoRoot string) string {
	if repoRoot == "" {
		return ""
	}
	gctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	out, err := exec.CommandContext(gctx, "git", "-C", repoRoot, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// LoadOrBuildSurfaceAndFlow loads a HEAD-keyed SurfaceManifest + FlowGraph cache
// from <ccDir>/surface-flow-cache.json when the repository HEAD matches.
func LoadOrBuildSurfaceAndFlow(ctx context.Context, repoRoot, ccDir string, srcFiles []string) (SurfaceManifest, FlowGraph) {
	m, f, _ := LoadOrBuildRepoSignals(ctx, repoRoot, ccDir, srcFiles)
	return m, f
}

// LoadOrBuildRepoSignals loads a HEAD-keyed SurfaceManifest + FlowGraph + CoChangeGraph
// cache from <ccDir>/surface-flow-cache.json when HEAD matches, or builds and atomically
// refreshes it on miss/HEAD change. Non-git repos and unwritable cache dirs degrade gracefully.
func LoadOrBuildRepoSignals(ctx context.Context, repoRoot, ccDir string, srcFiles []string) (SurfaceManifest, FlowGraph, CoChangeGraph) {
	head := gitHeadSHA(ctx, repoRoot)
	cachePath := ""
	if head != "" && ccDir != "" {
		cachePath = filepath.Join(ccDir, surfaceFlowCacheFile)
		if raw, err := os.ReadFile(cachePath); err == nil {
			var cached surfaceFlowCache
			if json.Unmarshal(raw, &cached) == nil && cached.Version == surfaceFlowCacheVersion && cached.Head == head {
				return cached.Manifest, cached.Flow, cached.CoChange
			}
		}
	}

	manifest := BuildSurfaceManifest(ctx, repoRoot, srcFiles)
	flow := BuildFlowGraph(repoRoot, srcFiles)
	cochange := BuildCoChangeGraph(ctx, repoRoot, srcFiles)

	if cachePath != "" {
		payload, err := json.Marshal(surfaceFlowCache{
			Version:  surfaceFlowCacheVersion,
			Head:     head,
			Manifest: manifest,
			Flow:     flow,
			CoChange: cochange,
		})
		if err == nil {
			if tmp, terr := os.CreateTemp(ccDir, ".surface-flow-cache-*.tmp"); terr == nil {
				tmpName := tmp.Name()
				_, werr := tmp.Write(payload)
				cerr := tmp.Close()
				if werr == nil && cerr == nil {
					if rerr := os.Rename(tmpName, cachePath); rerr != nil {
						_ = os.Remove(tmpName)
					}
				} else {
					_ = os.Remove(tmpName)
				}
			}
		}
	}
	return manifest, flow, cochange
}
