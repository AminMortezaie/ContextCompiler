package ecloop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func runCLI(t *testing.T, stdin string, args ...string) (int, []byte, []byte) {
	t.Helper()
	dir := t.TempDir()
	outPath := filepath.Join(dir, "stdout")
	errPath := filepath.Join(dir, "stderr")
	outF, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer outF.Close()
	errF, err := os.Create(errPath)
	if err != nil {
		t.Fatal(err)
	}
	defer errF.Close()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(stdin); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	defer func() {
		os.Stdin = oldStdin
		_ = r.Close()
	}()

	code := Command(args, outF, errF)
	out, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	errOut, err := os.ReadFile(errPath)
	if err != nil {
		t.Fatal(err)
	}
	return code, out, errOut
}

func makeRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	src := "package main\n\nfunc Foo() int { return 1 }\n"
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

func handContract() Contract {
	return Contract{
		Version:       Version,
		IssueHash:     "issue-hash",
		Model:         DefaultPricingModel,
		RequiredFiles: []string{"main.go"},
		EvidenceConditions: []Condition{
			{ID: "inspect_file:main.go", Kind: "inspect_file", Target: "main.go", Description: "read main.go", Blocking: true},
			{ID: "inspect_symbol:Foo", Kind: "inspect_symbol", Target: "Foo", Description: "inspect Foo", Blocking: true},
			{ID: "reproduce", Kind: "reproduce", Target: "issue failure", Description: "run failing test", Blocking: true},
		},
	}
}

func decodeJSON(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("invalid JSON %q: %v", string(data), err)
	}
}

func TestCLIContractGateObserve(t *testing.T) {
	repo := makeRepo(t)
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := SaveContract(stateDir, handContract()); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCLI(t, "", "contract", "--repo", repo, "--state", stateDir)
	if code != 0 {
		t.Fatalf("contract exit %d: %s", code, errOut)
	}
	var gotContract Contract
	decodeJSON(t, out, &gotContract)
	if gotContract.Model != DefaultPricingModel || len(gotContract.EvidenceConditions) != 3 {
		t.Fatalf("unexpected contract: %+v", gotContract)
	}

	code, out, errOut = runCLI(t, `{"tool":"edit","input":{"path":"main.go"}}`, "gate", "--repo", repo, "--state", stateDir)
	if code != 0 {
		t.Fatalf("gate exit %d: %s", code, errOut)
	}
	var gate GateDecision
	decodeJSON(t, out, &gate)
	if !gate.Hold || len(gate.Missing) != 3 || gate.State.TotalHolds != 1 {
		t.Fatalf("expected initial hold with 3 missing, got %+v", gate)
	}

	code, out, errOut = runCLI(t, `{"tool":"read","input":{"path":"main.go"},"output":"func Foo() int"}`, "observe", "--repo", repo, "--state", stateDir)
	if code != 0 {
		t.Fatalf("observe read exit %d: %s", code, errOut)
	}
	var st State
	decodeJSON(t, out, &st)
	satisfied := map[string]bool{}
	for _, c := range st.Conditions {
		satisfied[c.ID] = c.Satisfied
	}
	if !satisfied["inspect_file:main.go"] || !satisfied["inspect_symbol:Foo"] || satisfied["reproduce"] {
		t.Fatalf("unexpected conditions after read: %+v", st.Conditions)
	}

	code, out, errOut = runCLI(t, `{"tool":"bash","input":{"command":"go test ./..."},"output":"ok"}`, "observe", "--repo", repo, "--state", stateDir)
	if code != 0 {
		t.Fatalf("observe bash exit %d: %s", code, errOut)
	}
	decodeJSON(t, out, &st)
	for _, c := range st.Conditions {
		if !c.Satisfied {
			t.Fatalf("expected all conditions satisfied, %s still unmet", c.ID)
		}
	}

	code, out, errOut = runCLI(t, `{"tool":"edit","input":{"path":"main.go"}}`, "gate", "--repo", repo, "--state", stateDir)
	if code != 0 {
		t.Fatalf("gate2 exit %d: %s", code, errOut)
	}
	var gate2 GateDecision
	decodeJSON(t, out, &gate2)
	if gate2.Hold || len(gate2.Missing) != 0 || gate2.State.SourceEditAttempts != 2 {
		t.Fatalf("expected pass after evidence, got %+v", gate2)
	}
}

func TestCLIObserveSettle(t *testing.T) {
	repo := makeRepo(t)

	stateContinue := filepath.Join(t.TempDir(), "state")
	if err := SaveContract(stateContinue, handContract()); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCLI(t, "", "settle", "--repo", repo, "--state", stateContinue)
	if code != 0 {
		t.Fatalf("settle exit %d: %s", code, errOut)
	}
	var sd SettleDecision
	decodeJSON(t, out, &sd)
	if !sd.Continue || !sd.PatchEmpty || len(sd.Missing) != 3 || sd.State.SettleContinuations != 1 {
		t.Fatalf("expected first continuation, got %+v", sd)
	}

	stateDone := filepath.Join(t.TempDir(), "state")
	if err := SaveContract(stateDone, handContract()); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runCLI(t, `{"tool":"edit","input":{"path":"main.go"}}`, "observe", "--repo", repo, "--state", stateDone)
	if code != 0 {
		t.Fatalf("observe edit exit %d: %s", code, errOut)
	}
	var st State
	decodeJSON(t, out, &st)
	if len(st.EditedFiles) != 1 || st.EditedFiles[0] != "main.go" {
		t.Fatalf("expected edited main.go, got %+v", st.EditedFiles)
	}
	runCLI(t, `{"tool":"read","input":{"path":"main.go"},"output":"func Foo() int"}`, "observe", "--repo", repo, "--state", stateDone)
	runCLI(t, `{"tool":"bash","input":{"command":"go test ./..."},"output":"ok"}`, "observe", "--repo", repo, "--state", stateDone)

	code, out, errOut = runCLI(t, "", "settle", "--repo", repo, "--state", stateDone)
	if code != 0 {
		t.Fatalf("settle done exit %d: %s", code, errOut)
	}
	sd = SettleDecision{}
	decodeJSON(t, out, &sd)
	if sd.Continue || sd.PatchEmpty || len(sd.Missing) != 0 || sd.State.SettleContinuations != 0 {
		t.Fatalf("expected no continuation after evidence and edit, got %+v", sd)
	}
}
