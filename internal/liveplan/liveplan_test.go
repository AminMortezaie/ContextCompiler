package liveplan

import (
	"os"
	"strings"
	"testing"
)

func TestLivePlanDrifts(t *testing.T) {
	os.Setenv("CC_LIVEPLAN_ADVISOR", "off")
	defer os.Unsetenv("CC_LIVEPLAN_ADVISOR")
	repo := t.TempDir()
	st := State{LastAdvisor: -100, OpenStep: -1, Monitor: newMonitor()}

	nav := func(i int) decision {
		return step(&st, repo, toolEvent{Tool: "bash", Input: map[string]any{"command": "sed -n '1,20p' file" + string(rune('a'+i)) + ".go"}})
	}
	for i := 0; i < 6; i++ {
		d := nav(i)
		if len(d.Matches) != 0 {
			t.Fatalf("unexpected drift at %d: %+v", i, d.Matches)
		}
	}
	d := nav(6)
	if len(d.Matches) != 1 || d.Matches[0].Rule != "dwell_L_navigate" || d.Block {
		t.Fatalf("expected non-blocking prolonged navigation, got %+v", d)
	}
	turn := endTurn(&st, toolEvent{Thought: "keep looking"})
	if !strings.Contains(turn.Advice, "Plan Refiner Guidance") || !strings.Contains(turn.Advice, "navigate") {
		t.Fatalf("expected navigation guidance, got %+v", turn)
	}

	st2 := State{LastAdvisor: -100, OpenStep: -1, Monitor: newMonitor()}
	d = step(&st2, repo, toolEvent{Tool: "edit", Input: map[string]any{"path": "main.go"}})
	if !d.Block || !strings.Contains(d.Advice, "Plan compliance violation") {
		t.Fatalf("expected premature patching block, got %+v", d)
	}
	if len(st2.Monitor.History) != 0 {
		t.Fatalf("blocked patch should be rolled back, history=%v", st2.Monitor.History)
	}

	st3 := State{LastAdvisor: -100, OpenStep: -1, Monitor: newMonitor()}
	step(&st3, repo, toolEvent{Tool: "read", Input: map[string]any{"path": "main.go"}})
	d = step(&st3, repo, toolEvent{Tool: "read", Input: map[string]any{"path": "main.go"}})
	if !d.Block {
		t.Fatalf("expected self-loop block, got %+v", d)
	}

	st4 := State{LastAdvisor: -100, OpenStep: -1, Monitor: newMonitor()}
	step(&st4, repo, toolEvent{Tool: "read", Input: map[string]any{"path": "main.go"}})
	d = settle(&st4, repo)
	if !d.Continue || !strings.Contains(d.Advice, "ended execution") {
		t.Fatalf("expected skip-patching continuation, got %+v", d)
	}
	d = settle(&st4, repo)
	if d.Continue {
		t.Fatalf("skip-patching should fire once, got %+v", d)
	}

	roles := classifyAction("bash", map[string]any{"command": "python3 - <<'PY'\nfrom pathlib import Path\nPath('main.go').write_text('x')\nPY"}, repo, false)
	if len(roles) == 0 || roles[0] != phasePatch {
		t.Fatalf("python write should be patch, got %v", roles)
	}
	roles = classifyAction("bash", map[string]any{"command": "cd . && rg -n foo ."}, repo, false)
	if len(roles) == 0 || roles[0] != phaseNavigate {
		t.Fatalf("rg should be navigation, got %v", roles)
	}
	roles = classifyAction("bash", map[string]any{"command": "go test ./..."}, repo, false)
	if len(roles) == 0 || roles[0] != phaseReproduce {
		t.Fatalf("go test before patch should reproduce, got %v", roles)
	}
}

func TestRecentTrajectoryIncludesActions(t *testing.T) {
	os.Setenv("CC_LIVEPLAN_ADVISOR", "off")
	defer os.Unsetenv("CC_LIVEPLAN_ADVISOR")
	repo := t.TempDir()
	st := State{LastAdvisor: -100, OpenStep: -1, Monitor: newMonitor()}
	step(&st, repo, toolEvent{Tool: "bash", Input: map[string]any{"command": "ls"}})
	observe(&st, toolEvent{Output: "main.go"})
	got := recentTrajectory(&st, Step{})
	if !strings.Contains(got, "ls") || !strings.Contains(got, "main.go") {
		t.Fatalf("trajectory missing action: %s", got)
	}
}
