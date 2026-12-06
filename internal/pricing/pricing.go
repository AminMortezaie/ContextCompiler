// Package pricing loads the checked-in per-model token price table and turns
// token counts into estimated USD cost and time.
package pricing

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/aminmortezaie/contextcompiler/configs"
)

// Model is one row in configs/pricing.json. Prices are USD per 1,000,000
// tokens. Unpublished values stay null instead of being guessed.
type Model struct {
	InputPerMTok       float64  `json:"input_per_mtok"`
	OutputPerMTok      float64  `json:"output_per_mtok"`
	CachedInputPerMTok *float64 `json:"cached_input_per_mtok"`
	OutputTokensPerS   *float64 `json:"output_tokens_per_s"`
	Source             string   `json:"source"`
	AsOf               string   `json:"as_of"`
	Verified           bool     `json:"verified"`
	Notes              string   `json:"notes"`
}

// Table is the whole checked-in pricing file.
type Table struct {
	AsOf   string           `json:"as_of"`
	Models map[string]Model `json:"models"`
}

// DefaultPath is the pricing table path: CC_PRICING, then configs/pricing.json
// in the working directory, then pricing.json or configs/pricing.json next to
// the executable.
func DefaultPath() string {
	if v := os.Getenv("CC_PRICING"); v != "" {
		return v
	}
	if _, err := os.Stat(filepath.Join("configs", "pricing.json")); err == nil {
		return filepath.Join("configs", "pricing.json")
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for _, p := range []string{
			filepath.Join(dir, "pricing.json"),
			filepath.Join(dir, "configs", "pricing.json"),
		} {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return filepath.Join("configs", "pricing.json")
}

// Load reads and minimally validates a pricing table.
func Load(path string) (*Table, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parse(b, path)
}

// LoadDefault resolves DefaultPath and falls back to the embedded checked-in
// table when the file cannot be loaded.
func LoadDefault() (*Table, error) {
	path := DefaultPath()
	if t, err := Load(path); err == nil {
		return t, nil
	}
	return parse(configs.PricingJSON, "embedded")
}

func parse(b []byte, name string) (*Table, error) {
	var t Table
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("pricing %s: %w", name, err)
	}
	if t.Models == nil {
		return nil, fmt.Errorf("pricing %s: no models", name)
	}
	for model, m := range t.Models {
		if m.InputPerMTok < 0 || m.OutputPerMTok < 0 {
			return nil, fmt.Errorf("pricing %s: model %q has negative price", name, model)
		}
	}
	return &t, nil
}

// Cost prices an input/output token pair. ok is false when the model is not in
// the table or either count is negative.
func (t *Table) Cost(model string, tokensIn, tokensOut int64) (usd float64, ok bool) {
	return t.CostWithCached(model, tokensIn, tokensOut, 0)
}

// CostWithCached prices cached input tokens at the model's cached rate (falling
// back to the normal input rate when no cached rate is published).
func (t *Table) CostWithCached(model string, tokensIn, tokensOut, tokensCached int64) (usd float64, ok bool) {
	if t == nil || tokensIn < 0 || tokensOut < 0 || tokensCached < 0 {
		return 0, false
	}
	m, found := t.Models[model]
	if !found {
		return 0, false
	}
	cachedRate := m.InputPerMTok
	if m.CachedInputPerMTok != nil {
		cachedRate = *m.CachedInputPerMTok
	}
	return float64(tokensIn)/1e6*m.InputPerMTok +
		float64(tokensCached)/1e6*cachedRate +
		float64(tokensOut)/1e6*m.OutputPerMTok, true
}

// CostTokens prices a single token count at the model's input rate. It is used
// for the deterministic split-vs-single estimate, where only a total token
// estimate exists.
func (t *Table) CostTokens(model string, tokens int64) (usd float64, ok bool) {
	if t == nil || tokens < 0 {
		return 0, false
	}
	m, found := t.Models[model]
	if !found {
		return 0, false
	}
	return float64(tokens) / 1e6 * m.InputPerMTok, true
}

// TimeForOutput estimates wall time for an output token count. It only works
// when the model row has a (usually assumed) output_tokens_per_s value.
func (t *Table) TimeForOutput(model string, tokensOut int64) (seconds float64, ok bool) {
	if t == nil || tokensOut < 0 {
		return 0, false
	}
	m, found := t.Models[model]
	if !found || m.OutputTokensPerS == nil || *m.OutputTokensPerS <= 0 {
		return 0, false
	}
	return float64(tokensOut) / *m.OutputTokensPerS, true
}
