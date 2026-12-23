package liveplan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"

	"github.com/aminmortezaie/contextcompiler/internal/ecloop"
)

type State struct {
	Issue          string              `json:"issue"`
	IssueHash      string              `json:"issue_hash"`
	Monitor        Monitor             `json:"monitor"`
	Trajectory     []Step              `json:"trajectory"`
	BlockCount     int                 `json:"block_count"`
	LastAdvisor    int                 `json:"last_advisor"`
	AdvisorCalled  bool                `json:"advisor_called"`
	TriggersSince  int                 `json:"triggers_since_advisor"`
	LatestGuidance string              `json:"latest_guidance,omitempty"`
	Pending        []Match             `json:"pending,omitempty"`
	PendingAdvice  string              `json:"pending_advice,omitempty"`
	TotalBlocks    int                 `json:"total_holds"`
	Continuations  int                 `json:"settle_continuations"`
	Interventions  int                 `json:"interventions"`
	Advisor        ecloop.AdvisorUsage `json:"advisor"`
	Events         []Event             `json:"events,omitempty"`
	OpenStep       int                 `json:"open_step"`
	ToolInTurn     bool                `json:"tool_in_turn"`
}

type Event struct {
	Step     int    `json:"step"`
	Rule     string `json:"rule"`
	Blocking bool   `json:"blocking"`
	Advisor  bool   `json:"advisor"`
	Advice   string `json:"advice,omitempty"`
}

func defaultStateDir(repo string) string {
	if v := os.Getenv("CC_LIVEPLAN_STATE_DIR"); v != "" {
		return v
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		abs = repo
	}
	gitDir := filepath.Join(abs, ".git")
	if fi, err := os.Stat(gitDir); err == nil && fi.IsDir() {
		return filepath.Join(gitDir, "cc-liveplan")
	}
	return filepath.Join(abs, ".cc", "liveplan")
}

func withState(dir string, fn func(*State) error) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "state.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	st := State{LastAdvisor: -100, OpenStep: -1, Monitor: newMonitor()}
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err == nil {
		if err := json.Unmarshal(b, &st); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	st.Monitor.ensure()
	if err := fn(&st); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dir, "state.json"), st); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, "advisor.json"), st.Advisor)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}

func cloneMonitor(m Monitor) Monitor {
	b, _ := json.Marshal(m)
	var c Monitor
	_ = json.Unmarshal(b, &c)
	c.ensure()
	return c
}
