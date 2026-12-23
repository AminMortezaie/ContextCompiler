package liveplan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/ecloop"
	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

const advisorSystem = `You are an expert Principal Software Engineer acting as an external planning supervisor.
Your job is to analyze an ongoing bug-fix attempt by an autonomous agent and propose
the most useful NEXT SINGLE STEP for the same run.

You NEVER execute commands, edit files, or run tests.
You ONLY:
- understand the issue description,
- read the recent trajectory steps from the current run,
- use the latest guidance from the previous refinement if it exists,
- use the additional hint if provided,
- identify what likely went wrong or what is missing,
- evaluate the recent strategy, and
- output a refined high-level plan for the very next step.

CONSTRAINTS:
- Do NOT invent repository files, APIs, or behavior not supported by the inputs.
- Do NOT output shell commands, code edits, file paths, or git operations.
- Do NOT suggest modifying existing repository tests or project configuration files (e.g., pyproject.toml, setup.cfg, setup.py, tox.ini).
- Base your answer primarily on the issue description and recent trajectory. Use the additional hint only as supporting reference, not as the main evidence.
- Do not assume access to any hidden earlier context.

You will be provided with:
- <issue_description> ... </issue_description>
- <latest_guidance> ... </latest_guidance> (optional; may be empty)
- <recent_trajectory> ... </recent_trajectory>
- <additional_hint> ... </additional_hint> (optional; may be empty)

The recent trajectory is a segment of the current run since the last refinement trigger.
It may show repeated failures, ineffective actions, reasoning errors, tool-calling errors,
missing validation, or stalled progress.

The additional hint is a lightweight suggestion about the current situation.
Use it only to help understand the potential recent problems, while keeping the main focus
on resolving the main task.

Deliver your answer in <new_plan> ... </new_plan>.
The plan should be high-level and directly help the agent recover from the recent issue and proceed to resolve the task.`

const advisorUser = `<issue_description>
{{ISSUE_DESCRIPTION}}
</issue_description>

<latest_guidance>
{{LATEST_GUIDANCE}}
</latest_guidance>

<recent_trajectory>
{{RECENT_TRAJECTORY}}
</recent_trajectory>

<additional_hint>
{{STATE_SUMMARY}}
</additional_hint>

# YOUR TASK

Based on the issue description, the latest guidance (if any), the recent trajectory,
and the additional hint (if provided), propose the most appropriate NEXT STEP for the agent.

Focus primarily on the recent trajectory and what is needed to resolve the main issue.
Use the additional hint only as supporting reference for understanding recent problems,
not as the main evidence.

Requirements:
- Output EXACTLY ONE step.
- The step should be concrete and actionable at a high level, and clearly contribute to resolving the main task.
- The step must directly address the recent problem (if any) shown in the trajectory.
- If previous guidance exists, the new step should be consistent with it unless the recent
  trajectory shows that the guidance was ineffective or no longer appropriate.

Your response MUST follow this EXACT structure:

<new_plan>

### Next Step Plan
[Provide a customized plan for the NEXT step.]

</new_plan>`

type toolEvent struct {
	Tool    string         `json:"tool"`
	Input   map[string]any `json:"input"`
	Output  string         `json:"output"`
	Thought string         `json:"thought"`
	IsError bool           `json:"is_error"`
}

type decision struct {
	Block    bool    `json:"block"`
	Continue bool    `json:"continue,omitempty"`
	Advice   string  `json:"advice,omitempty"`
	Matches  []Match `json:"matches,omitempty"`
	Advisor  bool    `json:"advisor,omitempty"`
}

// Command implements `cc liveplan`.
func Command(args []string, stdout, stderr *os.File) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: cc liveplan <init|step|observe|turn|settle> --repo <dir>")
		return 2
	}
	fs := flag.NewFlagSet("liveplan "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "repository directory")
	stateDir := fs.String("state", "", "state directory")
	issueFile := fs.String("issue-file", "", "issue text")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	repoAbs, err := filepath.Abs(*repo)
	if err != nil {
		return fail(stdout, stderr, err)
	}
	dir := *stateDir
	if dir == "" {
		dir = defaultStateDir(repoAbs)
	}
	var ev toolEvent
	if args[0] == "step" || args[0] == "observe" || args[0] == "turn" {
		if err := json.NewDecoder(os.Stdin).Decode(&ev); err != nil && !errors.Is(err, io.EOF) {
			return fail(stdout, stderr, err)
		}
	}
	var out decision
	err = withState(dir, func(st *State) error {
		switch args[0] {
		case "init":
			if *issueFile == "" {
				return errors.New("--issue-file is required")
			}
			b, err := os.ReadFile(*issueFile)
			if err != nil {
				return err
			}
			issue := string(b)
			sum := sha256.Sum256(b)
			h := hex.EncodeToString(sum[:8])
			if st.IssueHash != h {
				*st = State{Issue: issue, IssueHash: h, LastAdvisor: -100, OpenStep: -1, Monitor: newMonitor()}
			}
			return nil
		case "step":
			out = step(st, repoAbs, ev)
			return nil
		case "observe":
			observe(st, ev)
			return nil
		case "turn":
			out = endTurn(st, ev)
			return nil
		case "settle":
			out = settle(st, repoAbs)
			return nil
		default:
			return fmt.Errorf("unknown subcommand %q", args[0])
		}
	})
	if err != nil {
		return fail(stdout, stderr, err)
	}
	enc := json.NewEncoder(stdout)
	_ = enc.Encode(out)
	return 0
}

func fail(stdout, stderr io.Writer, err error) int {
	_ = json.NewEncoder(stdout).Encode(map[string]string{"error": err.Error()})
	fmt.Fprintln(stderr, "liveplan:", err)
	return 1
}

func step(st *State, repo string, ev toolEvent) decision {
	action := actionText(ev.Tool, ev.Input)
	before := cloneMonitor(st.Monitor)
	roles := classifyAction(ev.Tool, ev.Input, repo, st.Monitor.HasPatch)
	matches := st.Monitor.propose(action, roles)
	st.ToolInTurn = true
	rec := Step{Index: before.StepIndex, Action: action, Thought: ev.Thought, Roles: roles}

	if len(matches) == 0 {
		st.BlockCount = 0
		st.Trajectory = append(st.Trajectory, rec)
		st.OpenStep = len(st.Trajectory) - 1
		return decision{}
	}

	blocking := anyBlocking(matches) && st.BlockCount < maxConsecutiveBlock
	if blocking {
		// Discard the tentative monitor update, keeping non-blocking dwell and
		// repeated-view bookkeeping and the plan-violation counts.
		after := st.Monitor
		st.Monitor = before
		st.Monitor.DwellPhase = after.DwellPhase
		st.Monitor.DwellCount = after.DwellCount
		st.Monitor.NavViews = after.NavViews
		st.Monitor.WarnedViews = after.WarnedViews
		st.Monitor.ViolationPhase = after.ViolationPhase
		st.Monitor.ViolationCombo = after.ViolationCombo
		st.BlockCount++
		st.TotalBlocks++
		rec.Blocked = true
		advice, used := intervene(st, matches, rec)
		st.Trajectory = append(st.Trajectory, rec)
		st.OpenStep = -1
		return decision{Block: true, Advice: advice, Matches: matches, Advisor: used}
	}

	st.BlockCount = 0
	st.Trajectory = append(st.Trajectory, rec)
	st.OpenStep = len(st.Trajectory) - 1
	st.Pending = append(st.Pending, matches...)
	return decision{Matches: matches}
}

func observe(st *State, ev toolEvent) {
	if st.OpenStep < 0 || st.OpenStep >= len(st.Trajectory) {
		return
	}
	obs := ev.Output
	if len(obs) > 5000 {
		obs = obs[:2500] + "\n\n... [truncated] ...\n\n" + obs[len(obs)-2500:]
	}
	st.Trajectory[st.OpenStep].Observation = obs
	st.OpenStep = -1
}

func endTurn(st *State, ev toolEvent) decision {
	if !st.ToolInTurn && strings.TrimSpace(ev.Thought) != "" {
		before := cloneMonitor(st.Monitor)
		matches := st.Monitor.proposeThought(ev.Thought)
		rec := Step{Index: before.StepIndex, Thought: ev.Thought, Roles: []string{"thought"}}
		if len(matches) > 0 {
			blocking := anyBlocking(matches) && st.BlockCount < maxConsecutiveBlock
			if blocking {
				after := st.Monitor
				st.Monitor = before
				st.Monitor.DwellPhase = after.DwellPhase
				st.Monitor.DwellCount = after.DwellCount
				st.BlockCount++
				st.TotalBlocks++
				rec.Blocked = true
				advice, used := intervene(st, matches, rec)
				st.Trajectory = append(st.Trajectory, rec)
				st.ToolInTurn = false
				return decision{Continue: true, Advice: advice, Matches: matches, Advisor: used}
			}
			st.BlockCount = 0
			st.Trajectory = append(st.Trajectory, rec)
			st.Pending = append(st.Pending, matches...)
		} else {
			st.BlockCount = 0
			st.Trajectory = append(st.Trajectory, rec)
		}
	} else if ev.Thought != "" {
		// Attach the assistant thought to the steps of this turn.
		for i := len(st.Trajectory) - 1; i >= 0; i-- {
			if st.Trajectory[i].Thought == "" {
				st.Trajectory[i].Thought = ev.Thought
			} else {
				break
			}
		}
	}
	st.ToolInTurn = false
	return flushPending(st)
}

func flushPending(st *State) decision {
	if len(st.Pending) == 0 {
		if st.PendingAdvice != "" {
			advice := st.PendingAdvice
			st.PendingAdvice = ""
			return decision{Advice: advice}
		}
		return decision{}
	}
	matches := st.Pending
	st.Pending = nil
	advice, used := intervene(st, matches, Step{})
	return decision{Advice: advice, Matches: matches, Advisor: used}
}

func settle(st *State, repo string) decision {
	pending := flushPending(st)
	if repoHasPatch(repo) {
		if !st.Monitor.HasPatch {
			st.Monitor.HasPatch = true
			if st.Monitor.PlanIndex < 2 {
				st.Monitor.PlanIndex = 2
			}
		}
	} else if st.Monitor.HasPatch {
		// A recorded patch that left no working-tree change is not a patch.
		st.Monitor.HasPatch = false
		if st.Monitor.PlanIndex > 1 {
			st.Monitor.PlanIndex = 1
		}
	}
	if hit := st.Monitor.checkEnding(); hit != nil {
		advice, used := intervene(st, []Match{*hit}, Step{})
		st.Continuations++
		if pending.Advice != "" {
			advice = pending.Advice + "\n" + advice
		}
		return decision{Continue: true, Advice: advice, Matches: []Match{*hit}, Advisor: used}
	}
	if pending.Advice != "" {
		return decision{Continue: true, Advice: pending.Advice, Matches: pending.Matches, Advisor: pending.Advisor}
	}
	return decision{}
}

func repoHasPatch(repo string) bool {
	if err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "HEAD").Run(); err != nil {
		return false
	}
	cmd := exec.Command("git", "-C", repo, "status", "--porcelain")
	b, err := cmd.Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if len(line) < 4 {
			continue
		}
		p := strings.TrimSpace(line[3:])
		if strings.Contains(p, "cc-liveplan") || strings.Contains(p, ".cc/") {
			continue
		}
		if ecloop.IsSourcePath(p) {
			return true
		}
	}
	return false
}

func intervene(st *State, matches []Match, extra Step) (string, bool) {
	var hints []string
	var rules []string
	for _, m := range matches {
		hints = append(hints, m.Message)
		rules = append(rules, m.Rule)
	}
	predefined := strings.Join(unique(hints), "\n")
	advice := predefined
	used := false
	since := st.Monitor.StepIndex - st.LastAdvisor
	cooling := st.AdvisorCalled && since < advisorCooldown && st.TriggersSince < advisorCooldown
	if !cooling {
		if custom, ok := callAdvisor(st, predefined, extra); ok {
			advice = custom
			used = true
		}
		st.LastAdvisor = st.Monitor.StepIndex
		st.AdvisorCalled = true
		st.TriggersSince = 0
	} else {
		st.TriggersSince++
	}
	st.LatestGuidance = advice
	st.Interventions++
	st.Events = append(st.Events, Event{Step: st.Monitor.StepIndex, Rule: strings.Join(rules, ","), Blocking: anyBlocking(matches), Advisor: used, Advice: advice})
	return "[Plan Refiner Guidance]\n\n" + advice, used
}

func unique(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func callAdvisor(st *State, hint string, extra Step) (string, bool) {
	if os.Getenv("CC_LIVEPLAN_ADVISOR") == "off" {
		return "", false
	}
	base, key := ecloop.AdvisorEndpoint()
	if key == "" {
		st.Advisor.Error = "missing advisor API key"
		return "", false
	}
	issue := st.Issue
	if len(issue) > 12000 {
		issue = issue[:12000]
	}
	prompt := strings.NewReplacer(
		"{{ISSUE_DESCRIPTION}}", issue,
		"{{LATEST_GUIDANCE}}", st.LatestGuidance,
		"{{RECENT_TRAJECTORY}}", recentTrajectory(st, extra),
		"{{STATE_SUMMARY}}", hint,
	).Replace(advisorUser)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	res, err := ecloop.CallAdvisor(ctx, base, key, ecloop.DefaultAPIModel, advisorSystem, prompt, st.IssueHash)
	u := res.Usage
	st.Advisor.Model = ecloop.DefaultAPIModel
	st.Advisor.Endpoint = base
	st.Advisor.CallCount++
	st.Advisor.InputTokens += u.InputTokens
	st.Advisor.CachedTokens += u.CachedTokens
	st.Advisor.OutputTokens += u.OutputTokens
	st.Advisor.ReasoningTokens += u.ReasoningTokens
	st.Advisor.TotalTokens += u.TotalTokens
	st.Advisor.FinishReason = u.FinishReason
	st.Advisor.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	st.Advisor.IssueHash = st.IssueHash
	if table, e := pricing.LoadDefault(); e == nil && table != nil {
		if usd, ok := table.CostWithCached(ecloop.DefaultPricingModel, int64(u.InputTokens), int64(u.OutputTokens), int64(u.CachedTokens)); ok {
			st.Advisor.CostUSD = math.Round((st.Advisor.CostUSD+usd)*1e12) / 1e12
		}
	}
	if err != nil {
		st.Advisor.Success = false
		st.Advisor.Error = err.Error()
		return "", false
	}
	plan := extractPlan(res.Text)
	if plan == "" {
		st.Advisor.Success = false
		st.Advisor.Error = "advisor returned no plan"
		return "", false
	}
	st.Advisor.Success = true
	st.Advisor.Error = ""
	return plan, true
}

func extractPlan(text string) string {
	text = strings.TrimSpace(text)
	start := strings.Index(text, "<new_plan>")
	if start < 0 {
		return text
	}
	rest := text[start+len("<new_plan>"):]
	if end := strings.Index(rest, "</new_plan>"); end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}

func recentTrajectory(st *State, extra Step) string {
	var b strings.Builder
	from := 0
	if st.AdvisorCalled {
		from = st.LastAdvisor + 1
	}
	n := 0
	for _, s := range st.Trajectory {
		if s.Index < from {
			continue
		}
		if s.Action == "" && len(s.Roles) == 1 && s.Roles[0] == "thought" && s.Thought == "" {
			continue
		}
		n++
		fmt.Fprintf(&b, "## Step %d\n\n", s.Index)
		if s.Thought != "" {
			fmt.Fprintf(&b, "**Thought:**\n%s\n\n", s.Thought)
		}
		action := s.Action
		if s.Blocked {
			action += "\n[blocked by monitor]"
		}
		fmt.Fprintf(&b, "**Action:**\n```bash\n%s\n```\n\n", action)
		if s.Observation != "" {
			fmt.Fprintf(&b, "**Observation:**\n```\n%s\n```\n", s.Observation)
		}
		b.WriteString("\n")
	}
	if extra.Blocked && (len(st.Trajectory) == 0 || st.Trajectory[len(st.Trajectory)-1].Index != extra.Index) {
		n++
		fmt.Fprintf(&b, "## Step %d\n\n**Action:**\n```bash\n%s\n[blocked by monitor]\n```\n\n", extra.Index, extra.Action)
	}
	if n == 0 {
		return "No actions taken yet."
	}
	return b.String()
}
