package initproj

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type cacheEntry struct {
	Hash    string `json:"hash"`
	Summary string `json:"summary"`
	Model   string `json:"model"`
}

type summaryCache map[string]cacheEntry

func loadCache(outDir string) summaryCache {
	data, err := os.ReadFile(filepath.Join(outDir, "cache.json"))
	if err != nil {
		return summaryCache{}
	}
	var c summaryCache
	if err := json.Unmarshal(data, &c); err != nil || c == nil {
		return summaryCache{}
	}
	return c
}

func saveCache(outDir string, c summaryCache) error {
	if err := ensureOutDir(outDir); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(outDir, "cache.json"), data, 0o644)
}

func moduleContentHash(m Module) string {
	pairs := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		pairs = append(pairs, f.Path+"\x00"+f.Hash)
	}
	sort.Strings(pairs)
	sum := sha256.Sum256([]byte(strings.Join(pairs, "\n")))
	return hex.EncodeToString(sum[:])
}

func moduleHasSource(m Module) bool {
	for _, f := range m.Files {
		if f.Lang == "go" || f.Lang == "python" {
			return true
		}
	}
	return false
}
