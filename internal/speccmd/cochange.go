package speccmd

import (
	"context"
	"io"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	coChangeMaxCommits          = "300"
	coChangeMaxCommitFiles      = 15
	coChangeMinSupport          = 2
	coChangeMinProb             = 0.30
	coChangeMaxNeighborsPerFile = 12
	coChangeMaxCandidates       = 8
	coChangeMaxLogBytes         = 8 << 20
)

// CoChangeEdge records conditional co-change probability P(Path|seed) and commit support.
type CoChangeEdge struct {
	Path    string  `json:"path"`
	Prob    float64 `json:"prob"`
	Support int     `json:"support"`
}

// CoChangeGraph maps existing source files to their strongest git co-change neighbors.
type CoChangeGraph struct {
	Neighbors map[string][]CoChangeEdge `json:"neighbors,omitempty"`
}

var coChangeNoiseNames = map[string]bool{
	"package-lock.json": true,
	"yarn.lock":         true,
	"pnpm-lock.yaml":    true,
	"go.sum":            true,
	"cargo.lock":        true,
	"poetry.lock":       true,
	"uv.lock":           true,
	"composer.lock":     true,
	"gemfile.lock":      true,
}

func isCoChangeNoise(rel string) bool {
	p := strings.ToLower(filepath.ToSlash(rel))
	if isNonCodeDocOrSkill(p) {
		return true
	}
	return coChangeNoiseNames[path.Base(p)]
}

// BuildCoChangeGraph builds a HEAD-bounded (<= HEAD, zero leakage) co-change graph
// from the last 300 commits, ignoring bulk commits (>15 files), deleted files, and noise.
func BuildCoChangeGraph(ctx context.Context, repoRoot string, srcFiles []string) CoChangeGraph {
	if repoRoot == "" || len(srcFiles) == 0 || !dirExists(repoRoot, ".git") {
		return CoChangeGraph{}
	}
	validFiles := make(map[string]bool, len(srcFiles))
	for _, f := range srcFiles {
		p := filepath.ToSlash(f)
		if p != "" && !isCoChangeNoise(p) && fileExists(repoRoot, p) {
			validFiles[p] = true
		}
	}
	if len(validFiles) == 0 {
		return CoChangeGraph{}
	}

	gctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(gctx, "git", "-C", repoRoot, "log", "HEAD", "-n", coChangeMaxCommits, "--name-only", "--pretty=format:---")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return CoChangeGraph{}
	}
	if err := cmd.Start(); err != nil {
		return CoChangeGraph{}
	}
	raw, rerr := io.ReadAll(io.LimitReader(stdout, coChangeMaxLogBytes))
	_, _ = io.Copy(io.Discard, stdout)
	werr := cmd.Wait()
	if len(raw) == 0 && (rerr != nil || werr != nil) {
		return CoChangeGraph{}
	}
	return parseCoChangeLog(string(raw), validFiles)
}

func parseCoChangeLog(raw string, validFiles map[string]bool) CoChangeGraph {
	fileCount := make(map[string]int)
	pairCount := make(map[string]map[string]int)

	processCommit := func(rawFiles []string) {
		if len(rawFiles) == 0 || len(rawFiles) > coChangeMaxCommitFiles {
			return
		}
		kept := make([]string, 0, len(rawFiles))
		for _, f := range rawFiles {
			if validFiles[f] && !isCoChangeNoise(f) {
				kept = append(kept, f)
			}
		}
		for _, f := range kept {
			fileCount[f]++
		}
		if len(kept) < 2 {
			return
		}
		for i, a := range kept {
			peers := pairCount[a]
			if peers == nil {
				peers = make(map[string]int)
				pairCount[a] = peers
			}
			for j, b := range kept {
				if i != j {
					peers[b]++
				}
			}
		}
	}

	var cur []string
	curSeen := make(map[string]bool)
	flush := func() {
		processCommit(cur)
		cur = cur[:0]
		clear(curSeen)
	}
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		if s == "---" {
			flush()
			continue
		}
		p := filepath.ToSlash(s)
		if !curSeen[p] {
			curSeen[p] = true
			cur = append(cur, p)
		}
	}
	flush()

	neighbors := make(map[string][]CoChangeEdge)
	for a, peers := range pairCount {
		denom := fileCount[a]
		if denom <= 0 {
			continue
		}
		var edges []CoChangeEdge
		for b, sup := range peers {
			if sup < coChangeMinSupport {
				continue
			}
			prob := float64(sup) / float64(denom)
			if prob < coChangeMinProb {
				continue
			}
			edges = append(edges, CoChangeEdge{Path: b, Prob: prob, Support: sup})
		}
		if len(edges) == 0 {
			continue
		}
		sort.Slice(edges, func(i, j int) bool {
			if edges[i].Prob != edges[j].Prob {
				return edges[i].Prob > edges[j].Prob
			}
			if edges[i].Support != edges[j].Support {
				return edges[i].Support > edges[j].Support
			}
			return edges[i].Path < edges[j].Path
		})
		if len(edges) > coChangeMaxNeighborsPerFile {
			edges = edges[:coChangeMaxNeighborsPerFile]
		}
		neighbors[a] = edges
	}
	if len(neighbors) == 0 {
		return CoChangeGraph{}
	}
	return CoChangeGraph{Neighbors: neighbors}
}

// Expand scores co-changed neighbors for the ordered Stage-1 seed files,
// excluding seeds themselves and returning up to limit deterministic paths.
func (g CoChangeGraph) Expand(seeds []string, allowed map[string]bool, limit int) []string {
	if len(g.Neighbors) == 0 || len(seeds) == 0 || limit <= 0 {
		return nil
	}
	seedSet := make(map[string]bool, len(seeds))
	for _, s := range seeds {
		seedSet[s] = true
	}
	scores := make(map[string]float64)
	for idx, s := range seeds {
		edges := g.Neighbors[s]
		if len(edges) == 0 {
			continue
		}
		w := 1.0 / (1.0 + 0.2*float64(idx))
		for _, e := range edges {
			if seedSet[e.Path] || (allowed != nil && !allowed[e.Path]) {
				continue
			}
			scores[e.Path] += w * e.Prob * (1.0 + 0.1*float64(min(e.Support, 10)))
		}
	}
	return topScoredKeys(scores, limit)
}
