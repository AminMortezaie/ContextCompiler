package ecloop

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func DefaultStateDir(repo string) string {
	if v := os.Getenv("CC_ECLOOP_STATE_DIR"); v != "" {
		return v
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		abs = repo
	}
	gitDir := filepath.Join(abs, ".git")
	if fi, err := os.Stat(gitDir); err == nil && fi.IsDir() {
		return filepath.Join(gitDir, "cc-ecloop")
	}
	return filepath.Join(abs, ".cc", "ecloop")
}

func contractPath(stateDir string) string { return filepath.Join(stateDir, "contract.json") }
func statePath(stateDir string) string    { return filepath.Join(stateDir, "state.json") }
func advisorPath(stateDir string) string  { return filepath.Join(stateDir, "advisor.json") }
func lockPath(stateDir string) string     { return filepath.Join(stateDir, "compile.lock") }

func readJSON(path string, dst any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	ok = true
	return nil
}

func LoadContract(stateDir string) (Contract, error) {
	var c Contract
	if err := readJSON(contractPath(stateDir), &c); err != nil {
		return Contract{}, err
	}
	if c.Version == 0 {
		c.Version = Version
	}
	return c, nil
}

func SaveContract(stateDir string, c Contract) error {
	return writeJSONAtomic(contractPath(stateDir), c)
}

func LoadAdvisor(stateDir string) (AdvisorUsage, error) {
	var u AdvisorUsage
	err := readJSON(advisorPath(stateDir), &u)
	return u, err
}

func SaveAdvisor(stateDir string, u AdvisorUsage) error {
	return writeJSONAtomic(advisorPath(stateDir), u)
}

func LoadState(stateDir string) (State, error) {
	var s State
	err := readJSON(statePath(stateDir), &s)
	if err != nil {
		return State{}, err
	}
	if s.HoldCounts == nil {
		s.HoldCounts = map[string]int{}
	}
	return s, nil
}

func SaveState(stateDir string, s State) error {
	if s.HoldCounts == nil {
		s.HoldCounts = map[string]int{}
	}
	return writeJSONAtomic(statePath(stateDir), s)
}

func newState(c Contract) State {
	conds := make([]ConditionState, 0, len(c.EvidenceConditions))
	for _, cond := range c.EvidenceConditions {
		conds = append(conds, ConditionState{
			ID: cond.ID, Kind: cond.Kind, Target: cond.Target,
			Description: cond.Description, Blocking: cond.Blocking,
		})
	}
	return State{Version: Version, IssueHash: c.IssueHash, Conditions: conds, HoldCounts: map[string]int{}}
}

func loadOrInitState(stateDir string, c Contract) (State, error) {
	s, err := LoadState(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return newState(c), nil
		}
		return State{}, err
	}
	if s.IssueHash != c.IssueHash || !sameConditionSet(s.Conditions, c.EvidenceConditions) {
		return newState(c), nil
	}
	return s, nil
}

func sameConditionSet(states []ConditionState, conds []Condition) bool {
	if len(states) != len(conds) {
		return false
	}
	for i := range conds {
		if states[i].ID != conds[i].ID || states[i].Kind != conds[i].Kind || states[i].Target != conds[i].Target {
			return false
		}
	}
	return true
}

func ensureStateDir(stateDir string) error {
	if stateDir == "" {
		return fmt.Errorf("empty state dir")
	}
	return os.MkdirAll(stateDir, 0o755)
}
