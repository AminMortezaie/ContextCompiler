// Package ecloop implements an evidence-conditioned execution layer for pi:
// one budgeted advisor call compiles a compact contract, and deterministic
// gates hold source edits until the contract's blocking evidence is observed.
package ecloop

const (
	Version                = 1
	DefaultAPIModel        = "deepseek-v4.1-flash"
	DefaultPricingModel    = "opencode-go/deepseek-v4.1-flash"
	DefaultBaseURL         = "https://opencode.ai/inference/go/openai/v1"
	DefaultMaxRepoFiles    = 50
	DefaultMaxSignatures   = 8
	DefaultMaxRepoViewSize = 12000
	DefaultMaxRequiredFile = 4
	DefaultMaxRequiredPkg  = 2
	DefaultMaxAPINames     = 6
	DefaultMaxConditions   = 16
	DefaultHoldBudget      = 3
)

// APISymbol is an API name implied by the issue, optionally tied to a file.
type APISymbol struct {
	Name     string `json:"name"`
	File     string `json:"file,omitempty"`
	Exported bool   `json:"exported,omitempty"`
}

// Condition is one deterministically checkable evidence requirement.
type Condition struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Target      string `json:"target"`
	Description string `json:"description,omitempty"`
	Blocking    bool   `json:"blocking"`
}

// AdvisorUsage records the single contract-compilation LLM call.
type AdvisorUsage struct {
	Model           string  `json:"model"`
	Endpoint        string  `json:"endpoint,omitempty"`
	CallCount       int     `json:"call_count"`
	Success         bool    `json:"success"`
	InputTokens     int     `json:"input_tokens"`
	CachedTokens    int     `json:"cached_tokens"`
	OutputTokens    int     `json:"output_tokens"`
	ReasoningTokens int     `json:"reasoning_tokens"`
	FinishReason    string  `json:"finish_reason"`
	TotalTokens     int     `json:"total_tokens"`
	CostUSD         float64 `json:"cost_usd"`
	CacheHit        bool    `json:"cache_hit,omitempty"`
	Error           string  `json:"error,omitempty"`
	CreatedAt       string  `json:"created_at,omitempty"`
	IssueHash       string  `json:"issue_hash,omitempty"`
}

// Contract is the compact task-specific evidence contract.
type Contract struct {
	Version            int          `json:"version"`
	IssueHash          string       `json:"issue_hash"`
	RepoViewHash       string       `json:"repo_view_hash"`
	Model              string       `json:"model"`
	RequiredFiles      []string     `json:"required_files"`
	RequiredPackages   []string     `json:"required_packages"`
	ExportedAPINames   []APISymbol  `json:"exported_api_names"`
	EvidenceConditions []Condition  `json:"evidence_conditions"`
	Notes              string       `json:"notes,omitempty"`
	Advisor            AdvisorUsage `json:"advisor"`
}

// ConditionState is the mutable evidence status for one condition.
type ConditionState struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Target      string `json:"target"`
	Description string `json:"description,omitempty"`
	Blocking    bool   `json:"blocking"`
	Satisfied   bool   `json:"satisfied"`
	Evidence    string `json:"evidence,omitempty"`
}

// State is the deterministic evidence and gate state for a task.
type State struct {
	Version             int              `json:"version"`
	IssueHash           string           `json:"issue_hash"`
	Conditions          []ConditionState `json:"conditions"`
	InspectedFiles      []string         `json:"inspected_files"`
	EditedFiles         []string         `json:"edited_files"`
	HoldCounts          map[string]int   `json:"hold_counts"`
	TotalHolds          int              `json:"total_holds"`
	SoftPasses          int              `json:"soft_passes"`
	SettleContinuations int              `json:"settle_continuations"`
	ToolActions         int              `json:"tool_actions"`
	SourceEditAttempts  int              `json:"source_edit_attempts"`
}
