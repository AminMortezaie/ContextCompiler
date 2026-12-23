package liveplan

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

const (
	dwellThreshold      = 7
	advisorCooldown     = 5
	maxConsecutiveBlock = 5
	selfLoopThreshold   = 2
	cycleThreshold      = 2
	maxRepeats          = 5
	maxRepeatsLimit     = 1
	repeatedViewAt      = 2
	thoughtSelfLoop     = 3
)

const (
	msgDwellNavigate  = "You seem to navigate between files and code locations in the past 7 steps. You have the following options to explore next, which increases your chance to solve the problem: (1) keep exploring the code base as you do, but focus on the relevant code only; (2) create and run reproduction test to better localize the bug; (3) if you already have enough information, edit the source code to implement the fix."
	msgDwellReproduce = "You are trying to reproduce the bug in that last 7 steps. Reproduction test generation can be hard. If you observe that, within a few attempts, you cannot resolve the dependencies to successfully create or run reproduction tests, you may pay more attention to the details in the issue description to locate the bug without reproduction. Alternatively, if you think that you have enough information and localized potential locations of the bug, you may start patching."
	msgDwellPatch     = "It seems that you have spent the last 7 steps editing files to patch the bug. The following options could increase your chances of solving the problem: (1) If the edits are unsuccessful, reconsider the edit location or string replacements. (2) Long sequences of edits, especially unsuccessful ones, could indicate incorrect localization. Look at related code locations and come up with more effective edits to resolve the issue. (3) Validate changes step by step, rather than making multiple changes and validating them later. This will help you determine which changes broke the code."
	msgDwellValidate  = "It seems that you have spent the last 7 steps validating the changes you have made. Either you are trying to write more tests to verify your patch, or you cannot execute tests successfully due to dependency or environmental issues. Please reflect on your code execution rather than writing additional tests. If you are confident that the patch is correct, submit the patch. If you are still not confident after reviewing and reasoning about the fix, you may revisit the patch."
	msgSelfLoop       = "It seems that you are repeating action {action} in the last trajectory steps. Very likely, the observation has not been changed. Concretely reason if this action can help you resolve the issue. If not, think about a better action in the next step so that you can resolve the problem."
	msgCycle          = "It seems that you have repeated actions {action 1, action 2, ...} in trajectory steps {X}--{Y}, and now you are revisiting {action 1}. Ensure that you are not repeating the ineffective actions again. First reason about why you are revisiting and then think about what should be the next proper step. Do not repeat the same actions, e.g., reading the same file location, unless you are certain that the outcome will help you better reason about future steps and resolve the issue."
	msgMaxRepeats     = "If you cannot make further progress, stop or submit your patch."
	msgRepeatedView   = "You have already reviewed this location. If this is to verify a recent edit, focus on the changed lines; otherwise, view a new relevant location or proceed to edit or test."
	msgThoughtSelf    = "You are repeating the same reasoning without producing executable actions. This suggests either a format error in your response or circular reasoning. Please review the action format requirements and try a different approach."
	msgThoughtCycle   = "You are oscillating between different reasoning patterns without producing executable actions. This suggests you are stuck in a loop. Please try a fundamentally different approach or review the action format requirements."
	msgPlan           = "Plan compliance violation: {violation}. Expected to {expected}. Skipped phases: {skipped}. Follow the instructions to ensure thorough problem solving."
)

type Match struct {
	Rule     string `json:"rule"`
	Message  string `json:"message"`
	Blocking bool   `json:"blocking"`
	Step     int    `json:"step"`
}

type Step struct {
	Index       int      `json:"index"`
	Action      string   `json:"action"`
	Thought     string   `json:"thought,omitempty"`
	Observation string   `json:"observation,omitempty"`
	Roles       []string `json:"roles,omitempty"`
	Blocked     bool     `json:"blocked,omitempty"`
}

type Monitor struct {
	StepIndex int      `json:"step_index"`
	History   []string `json:"history"`
	Actions   []string `json:"actions"`
	Thoughts  []string `json:"thoughts"`
	Current   string   `json:"current"`
	Previous  string   `json:"previous"`

	DwellPhase string `json:"dwell_phase"`
	DwellCount int    `json:"dwell_count"`

	NavViews     []string        `json:"nav_views"`
	WarnedViews  map[string]bool `json:"warned_views"`
	PatternCount map[string]int  `json:"pattern_count"`
	MaxRepeats   map[string]int  `json:"max_repeats"`

	PlanIndex      int            `json:"plan_index"`
	SeenPhases     map[string]int `json:"seen_phases"`
	ViolationPhase map[string]int `json:"violation_phase"`
	ViolationCombo map[string]int `json:"violation_combo"`
	HasPatch       bool           `json:"has_patch"`
	Validated      bool           `json:"validated"`
}

var intendedPlan = []string{"L", "P", "V"}

func newMonitor() Monitor {
	return Monitor{
		WarnedViews:    map[string]bool{},
		PatternCount:   map[string]int{},
		MaxRepeats:     map[string]int{},
		SeenPhases:     map[string]int{},
		ViolationPhase: map[string]int{},
		ViolationCombo: map[string]int{},
	}
}

func (m *Monitor) ensure() {
	if m.WarnedViews == nil {
		m.WarnedViews = map[string]bool{}
	}
	if m.PatternCount == nil {
		m.PatternCount = map[string]int{}
	}
	if m.MaxRepeats == nil {
		m.MaxRepeats = map[string]int{}
	}
	if m.SeenPhases == nil {
		m.SeenPhases = map[string]int{}
	}
	if m.ViolationPhase == nil {
		m.ViolationPhase = map[string]int{}
	}
	if m.ViolationCombo == nil {
		m.ViolationCombo = map[string]int{}
	}
}

func phaseName(p string) string {
	switch phasePrefix(p) {
	case "L":
		if p == phaseReproduce {
			return "reproducing"
		}
		return "navigation"
	case "P":
		return "patching"
	case "V":
		return "testing"
	}
	return p
}

func planMatch(code, expected string) bool {
	return code == expected || phasePrefix(code) == expected
}

func (m *Monitor) planViolation(kind string, skipped []string, violation, expected string) *Match {
	var report []string
	for _, p := range skipped {
		if m.ViolationPhase[p] < 1 {
			report = append(report, p)
		}
	}
	if len(report) == 0 {
		return nil
	}
	combo := strings.Join(report, ",")
	if m.ViolationCombo[combo] >= 1 {
		return nil
	}
	m.ViolationCombo[combo]++
	names := make([]string, len(report))
	for i, p := range report {
		m.ViolationPhase[p]++
		names[i] = phaseName(p)
	}
	msg := strings.NewReplacer(
		"{violation}", violation,
		"{expected}", expected,
		"{skipped}", strings.Join(names, ", "),
	).Replace(msgPlan)
	return &Match{Rule: "plan_compliance_" + kind, Message: msg, Blocking: true, Step: m.StepIndex}
}

func (m *Monitor) checkPlan(role string) *Match {
	cat := phasePrefix(role)
	if cat == "" {
		return nil
	}
	if _, seen := m.SeenPhases[role]; seen {
		if m.PlanIndex < len(intendedPlan) && planMatch(role, intendedPlan[m.PlanIndex]) {
			m.PlanIndex++
		}
		return nil
	}
	for _, prev := range m.History[:len(m.History)-1] {
		if prev == role {
			m.SeenPhases[role] = m.StepIndex
			if m.PlanIndex < len(intendedPlan) && planMatch(role, intendedPlan[m.PlanIndex]) {
				m.PlanIndex++
			}
			return nil
		}
	}
	for m.PlanIndex < len(intendedPlan) {
		satisfied := false
		for seen := range m.SeenPhases {
			if planMatch(seen, intendedPlan[m.PlanIndex]) {
				satisfied = true
				break
			}
		}
		if !satisfied {
			break
		}
		m.PlanIndex++
	}
	if m.PlanIndex >= len(intendedPlan) {
		m.SeenPhases[role] = m.StepIndex
		return nil
	}
	expected := intendedPlan[m.PlanIndex]
	m.SeenPhases[role] = m.StepIndex
	if planMatch(role, expected) {
		m.PlanIndex++
		return nil
	}
	found := -1
	for i := m.PlanIndex; i < len(intendedPlan); i++ {
		if planMatch(role, intendedPlan[i]) {
			found = i
			break
		}
	}
	if found <= m.PlanIndex {
		return nil
	}
	skipped := append([]string(nil), intendedPlan[m.PlanIndex:found]...)
	m.PlanIndex = found + 1
	names := make([]string, len(skipped))
	for i, p := range skipped {
		names[i] = phaseName(p)
	}
	return m.planViolation("phase_skip", skipped,
		"skipped from expected phase to "+phaseName(role),
		"complete "+strings.Join(names, ", ")+" first")
}

func (m *Monitor) checkEnding() *Match {
	if m.PlanIndex >= len(intendedPlan) {
		return nil
	}
	skipped := append([]string(nil), intendedPlan[m.PlanIndex:]...)
	var report []string
	for _, p := range skipped {
		if m.ViolationPhase[p] < 1 {
			report = append(report, p)
		}
	}
	if len(report) == 0 {
		return nil
	}
	names := make([]string, len(report))
	for i, p := range report {
		names[i] = phaseName(p)
	}
	return m.planViolation("premature_ending", skipped, "ended execution", "complete phases: "+strings.Join(names, ", "))
}

func (m *Monitor) checkDwell(role string, transitioned bool) *Match {
	if m.DwellPhase == "" || role != m.DwellPhase || transitioned {
		m.DwellPhase = role
		m.DwellCount = 1
		return nil
	}
	m.DwellCount++
	if m.DwellCount < dwellThreshold {
		return nil
	}
	m.DwellCount = 0
	switch {
	case role == phaseNavigate:
		return &Match{Rule: "dwell_L_navigate", Message: msgDwellNavigate, Step: m.StepIndex}
	case role == phaseReproduce:
		return &Match{Rule: "dwell_L_reproduce", Message: msgDwellReproduce, Step: m.StepIndex}
	case phasePrefix(role) == "P":
		return &Match{Rule: "dwell_P", Message: msgDwellPatch, Step: m.StepIndex}
	case phasePrefix(role) == "V":
		return &Match{Rule: "dwell_V", Message: msgDwellValidate, Step: m.StepIndex}
	}
	return nil
}

func (m *Monitor) checkRepeatedView(action string) *Match {
	n := 0
	for _, a := range m.NavViews {
		if a == action {
			n++
		}
	}
	m.NavViews = append(m.NavViews, action)
	if n+1 < repeatedViewAt || m.WarnedViews[action] {
		return nil
	}
	m.WarnedViews[action] = true
	return &Match{Rule: "repeated_view", Message: msgRepeatedView, Step: m.StepIndex}
}

func selfLoop(path []string, threshold int) bool {
	if len(path) < threshold {
		return false
	}
	tail := path[len(path)-threshold:]
	for _, n := range tail[1:] {
		if n != tail[0] {
			return false
		}
	}
	return true
}

func twoNodeCycle(seg []string, threshold int) []string {
	if len(seg) < 5 {
		return nil
	}
	cur := seg[len(seg)-1]
	start0 := len(seg) - 20
	if start0 < 0 {
		start0 = 0
	}
	for start := start0; start < len(seg)-4; start++ {
		sub := seg[start : len(seg)-1]
		if len(sub) < threshold*2 {
			continue
		}
		uniq := []string{}
		seen := map[string]bool{}
		for _, n := range sub {
			if !seen[n] {
				seen[n] = true
				uniq = append(uniq, n)
			}
		}
		if len(uniq) != 2 || cur != sub[0] {
			continue
		}
		a, b := uniq[0], uniq[1]
		expected := sub[0]
		cycles := 0
		ok := true
		for i, n := range sub {
			if n != expected {
				ok = false
				break
			}
			if expected == a {
				expected = b
			} else {
				expected = a
			}
			if i > 0 && i%2 == 0 {
				cycles++
			}
		}
		if ok && cycles >= threshold {
			return []string{a, b}
		}
	}
	return nil
}

func multiNodeCycle(seg []string, threshold int) []string {
	if len(seg) < 7 {
		return nil
	}
	cur := seg[len(seg)-1]
	maxLen := (len(seg) - 1) / threshold
	if maxLen > 10 {
		maxLen = 10
	}
	for cycleLen := 3; cycleLen <= maxLen; cycleLen++ {
		minLen := cycleLen * threshold
		if len(seg) < minLen+1 {
			continue
		}
		start0 := len(seg) - minLen - 5
		if start0 < 0 {
			start0 = 0
		}
		for start := start0; start < len(seg)-minLen; start++ {
			sub := seg[start : len(seg)-1]
			if len(sub) < minLen {
				continue
			}
			pattern := sub[:cycleLen]
			if cur != pattern[0] {
				continue
			}
			uniq := map[string]bool{}
			for _, n := range pattern {
				uniq[n] = true
			}
			if len(uniq) < 3 {
				continue
			}
			ok := true
			for i := 0; i < minLen; i++ {
				if sub[i] != pattern[i%cycleLen] {
					ok = false
					break
				}
			}
			if ok && len(sub) >= minLen {
				return append([]string(nil), pattern...)
			}
		}
	}
	return nil
}

func (m *Monitor) checkOscillation(path []string, thought bool) *Match {
	if len(path) < 2 {
		return nil
	}
	last := path[len(path)-1]
	earlier := false
	for _, n := range path[:len(path)-1] {
		if n == last {
			earlier = true
			break
		}
	}
	if !earlier {
		return nil
	}
	window := path
	if len(window) > 30 {
		window = window[len(window)-30:]
	}
	selfT := selfLoopThreshold
	cycT := cycleThreshold
	prefix := "oscillation"
	selfMsg := msgSelfLoop
	cycMsg := msgCycle
	if thought {
		selfT = thoughtSelfLoop
		cycT = cycleThreshold
		prefix = "thought_oscillation"
		selfMsg = msgThoughtSelf
		cycMsg = msgThoughtCycle
	}
	if selfLoop(window, selfT) {
		id := prefix + "_self:" + last
		return m.oscillationHit(id, prefix+"_self_loop", strings.ReplaceAll(selfMsg, "{action}", `"`+short(last, 160)+`"`))
	}
	cycle := multiNodeCycle(window, cycT)
	if cycle == nil {
		cycle = twoNodeCycle(window, cycT)
	}
	if cycle == nil {
		return nil
	}
	sorted := append([]string(nil), cycle...)
	sortStrings(sorted)
	id := prefix + "_cycle:" + strings.Join(sorted, "\x00")
	acts := make([]string, len(cycle))
	for i, n := range cycle {
		acts[i] = `"` + short(n, 80) + `"`
	}
	msg := strings.NewReplacer(
		"{action 1, action 2, ...}", strings.Join(acts, ", "),
		"{X}--{Y}", fmt.Sprintf("%d--%d", m.StepIndex-len(cycle)*2, m.StepIndex),
		"{action 1}", `"`+short(last, 160)+`"`,
	).Replace(cycMsg)
	return m.oscillationHit(id, prefix+"_cycle", msg)
}

func (m *Monitor) oscillationHit(id, rule, msg string) *Match {
	if m.MaxRepeats[id] >= maxRepeatsLimit {
		return nil
	}
	m.PatternCount[id]++
	if m.PatternCount[id] >= maxRepeats {
		m.MaxRepeats[id]++
		m.PatternCount[id] = 0
		return &Match{Rule: rule + "_max_repeats", Message: msgMaxRepeats, Blocking: true, Step: m.StepIndex}
	}
	return &Match{Rule: rule, Message: msg, Blocking: true, Step: m.StepIndex}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func short(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func thoughtHash(s string) string {
	sum := sha256.Sum256([]byte(normalizeAction(s)))
	return hex.EncodeToString(sum[:8])
}

// propose extends the monitor with one action and returns the drifts it causes.
func (m *Monitor) propose(action string, roles []string) []Match {
	m.ensure()
	sig := normalizeAction(action)
	m.Actions = append(m.Actions, sig)
	before := append([]string(nil), m.History...)
	var matches []Match

	transitioned := false
	for _, role := range roles {
		m.History = append(m.History, role)
		if role == phasePatch {
			m.HasPatch = true
			m.Validated = false
		}
		if phasePrefix(role) == "V" && m.HasPatch {
			m.Validated = true
		}
		changed := m.Current == "" || role != m.Current
		if m.Current != "" && role != m.Current {
			m.Previous = m.Current
		}
		m.Current = role
		if changed {
			transitioned = true
			saved := m.History
			m.History = append([]string(nil), before...)
			m.History = append(m.History, role)
			if hit := m.checkPlan(role); hit != nil {
				matches = append(matches, *hit)
			}
			m.History = saved
		}
		before = append(before, role)
	}
	if len(roles) > 0 {
		final := roles[len(roles)-1]
		if hit := m.checkDwell(final, transitioned && m.Previous != "" && len(roles) > 1); hit != nil {
			matches = append(matches, *hit)
		}
		if final == phaseNavigate {
			if hit := m.checkRepeatedView(sig); hit != nil {
				matches = append(matches, *hit)
			}
		}
	}
	if hit := m.checkOscillation(m.Actions, false); hit != nil {
		matches = append(matches, *hit)
	}
	m.StepIndex++
	return matches
}

func (m *Monitor) proposeThought(thought string) []Match {
	m.ensure()
	h := thoughtHash(thought)
	m.Thoughts = append(m.Thoughts, h)
	var matches []Match
	if hit := m.checkOscillation(m.Thoughts, true); hit != nil {
		matches = append(matches, *hit)
	}
	m.StepIndex++
	return matches
}

func anyBlocking(ms []Match) bool {
	for _, x := range ms {
		if x.Blocking {
			return true
		}
	}
	return false
}
