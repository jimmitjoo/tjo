package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleOutput = `goos: linux
goarch: amd64
pkg: github.com/jimmitjoo/tjo
cpu: Test CPU
BenchmarkTjoRoutingDefaultStack-32    	   45000	      6000 ns/op	    6060 B/op	      89 allocs/op
BenchmarkTjoRoutingDefaultStack-32    	   45000	      5000 ns/op	    6050 B/op	      89 allocs/op
BenchmarkTjoRoutingDefaultStack-32    	   45000	      5500 ns/op	    6055 B/op	      89 allocs/op
BenchmarkTjoValidateStruct-32         	  200000	       993.5 ns/op	     756 B/op	      27 allocs/op
BenchmarkTjoValidateStruct-32         	  200000	      1006.5 ns/op	     756 B/op	      27 allocs/op
PASS
ok  	github.com/jimmitjoo/tjo	1.234s
`

func TestParseAndMedianSummary(t *testing.T) {
	raw, err := parseBenchOutput(strings.NewReader(sampleOutput))
	if err != nil {
		t.Fatalf("parseBenchOutput: %v", err)
	}
	if len(raw["BenchmarkTjoRoutingDefaultStack"]) != 3 {
		t.Fatalf("routing samples = %d, want 3", len(raw["BenchmarkTjoRoutingDefaultStack"]))
	}
	if len(raw["BenchmarkTjoValidateStruct"]) != 2 {
		t.Fatalf("validate samples = %d, want 2", len(raw["BenchmarkTjoValidateStruct"]))
	}

	med := summarize(raw)
	if got := med["BenchmarkTjoRoutingDefaultStack"]; got.NsPerOp != 5500 || got.BytesPerOp != 6055 || got.AllocsPerOp != 89 {
		t.Fatalf("routing median = %+v, want {5500 6055 89}", got)
	}
	if got := med["BenchmarkTjoValidateStruct"]; got.NsPerOp != 1000 || got.BytesPerOp != 756 || got.AllocsPerOp != 27 {
		t.Fatalf("validate even-count median = %+v, want {1000 756 27}", got)
	}
}

func TestCheckBudgetPassAndFailClosed(t *testing.T) {
	results := map[string]Sample{
		"BenchmarkTjoRoutingDefaultStack": {NsPerOp: 5500, BytesPerOp: 6060, AllocsPerOp: 89},
		"BenchmarkTjoValidateStruct":      {NsPerOp: 1000, BytesPerOp: 756, AllocsPerOp: 27},
	}
	budget := BudgetFile{
		Benchmarks: map[string]BudgetEntry{
			"BenchmarkTjoRoutingDefaultStack": {MaxNsPerOp: 40000, MaxBytesPerOp: 8000, MaxAllocsPerOp: 105},
			"BenchmarkTjoValidateStruct":      {MaxNsPerOp: 10000, MaxBytesPerOp: 1024, MaxAllocsPerOp: 32},
		},
	}
	if violations := checkBudget(results, budget); len(violations) != 0 {
		t.Fatalf("valid results failed budget: %v", violations)
	}

	// Missing benchmark fails closed.
	missingBudget := BudgetFile{
		Benchmarks: map[string]BudgetEntry{
			"BenchmarkTjoRoutingDefaultStack": {MaxNsPerOp: 40000, MaxBytesPerOp: 8000, MaxAllocsPerOp: 105},
			"BenchmarkTjoMissing":             {MaxNsPerOp: 10000, MaxBytesPerOp: 1024, MaxAllocsPerOp: 32},
		},
	}
	if violations := checkBudget(results, missingBudget); len(violations) != 1 || !strings.Contains(violations[0], "BenchmarkTjoMissing") {
		t.Fatalf("missing benchmark violations = %v, want single missing failure", violations)
	}

	// Exceeding ns/op, B/op, or allocs/op each produce a violation.
	tightBudget := BudgetFile{
		Benchmarks: map[string]BudgetEntry{
			"BenchmarkTjoRoutingDefaultStack": {MaxNsPerOp: 4000, MaxBytesPerOp: 5000, MaxAllocsPerOp: 80},
		},
	}
	violations := checkBudget(results, tightBudget)
	if len(violations) != 3 {
		t.Fatalf("tight budget violations = %v, want 3 (ns, B, allocs)", violations)
	}
}

func TestCompareRunsDetectsRegressionAndFormatsTable(t *testing.T) {
	base := map[string]Sample{
		"BenchmarkTjoRoutingDefaultStack": {NsPerOp: 5000, BytesPerOp: 6000, AllocsPerOp: 89},
		"BenchmarkTjoValidateStruct":      {NsPerOp: 1000, BytesPerOp: 756, AllocsPerOp: 27},
		"BenchmarkTjoTiny":                {NsPerOp: 100, BytesPerOp: 32, AllocsPerOp: 1},
	}

	// Within 25% threshold + tiny noise floor ignored -> pass.
	okHead := map[string]Sample{
		"BenchmarkTjoRoutingDefaultStack": {NsPerOp: 5900, BytesPerOp: 6000, AllocsPerOp: 89},
		"BenchmarkTjoValidateStruct":      {NsPerOp: 900, BytesPerOp: 756, AllocsPerOp: 27},
		"BenchmarkTjoTiny":                {NsPerOp: 180, BytesPerOp: 32, AllocsPerOp: 1},
	}
	table, failures := compareRuns(base, okHead, 0.25, 500, nil, false)
	if len(failures) != 0 {
		t.Fatalf("within-threshold comparison failed: %v\n%s", failures, table)
	}
	if !strings.Contains(table, "| Benchmark |") || !strings.Contains(table, "BenchmarkTjoRoutingDefaultStack") {
		t.Fatalf("comparison table missing headers/rows:\n%s", table)
	}

	// >25% latency slowdown on a benchmark above minNs -> fail.
	slowHead := map[string]Sample{
		"BenchmarkTjoRoutingDefaultStack": {NsPerOp: 7000, BytesPerOp: 6000, AllocsPerOp: 89},
		"BenchmarkTjoValidateStruct":      {NsPerOp: 1000, BytesPerOp: 756, AllocsPerOp: 27},
		"BenchmarkTjoTiny":                {NsPerOp: 100, BytesPerOp: 32, AllocsPerOp: 1},
	}
	_, failures = compareRuns(base, slowHead, 0.25, 500, nil, false)
	if len(failures) != 1 || !strings.Contains(failures[0], "BenchmarkTjoRoutingDefaultStack") {
		t.Fatalf("slowdown failures = %v, want single failure on routing", failures)
	}

	// >25% alloc jump also fails.
	allocHead := map[string]Sample{
		"BenchmarkTjoRoutingDefaultStack": {NsPerOp: 5000, BytesPerOp: 6000, AllocsPerOp: 120},
		"BenchmarkTjoValidateStruct":      {NsPerOp: 1000, BytesPerOp: 756, AllocsPerOp: 27},
		"BenchmarkTjoTiny":                {NsPerOp: 100, BytesPerOp: 32, AllocsPerOp: 1},
	}
	_, failures = compareRuns(base, allocHead, 0.25, 500, nil, false)
	if len(failures) != 1 || !strings.Contains(failures[0], "allocs/op") {
		t.Fatalf("alloc regression failures = %v, want allocs/op failure", failures)
	}
}

func TestCompareRunsPerBenchmarkOverridesAndAllowRegression(t *testing.T) {
	base := map[string]Sample{
		"BenchmarkTjoJobsClaimSQLite":     {NsPerOp: 80000, BytesPerOp: 5000, AllocsPerOp: 118},
		"BenchmarkTjoRoutingDefaultStack": {NsPerOp: 5000, BytesPerOp: 6000, AllocsPerOp: 89},
	}
	head := map[string]Sample{
		"BenchmarkTjoJobsClaimSQLite":     {NsPerOp: 140000, BytesPerOp: 5000, AllocsPerOp: 118}, // +75%
		"BenchmarkTjoRoutingDefaultStack": {NsPerOp: 7000, BytesPerOp: 6000, AllocsPerOp: 89},    // +40%
	}

	budget := &BudgetFile{
		MaxRegression: 0.25,
		Benchmarks: map[string]BudgetEntry{
			"BenchmarkTjoJobsClaimSQLite":     {SkipRelative: true},
			"BenchmarkTjoRoutingDefaultStack": {MaxRegression: 0.50},
		},
	}
	table, failures := compareRuns(base, head, 0.25, 500, budget, false)
	if len(failures) != 0 {
		t.Fatalf("expected skip_relative and per-benchmark max_regression to pass, got %v\n%s", failures, table)
	}
	if !strings.Contains(table, "| SKIP |") {
		t.Fatalf("expected SKIP status for skip_relative benchmark:\n%s", table)
	}

	// Exceeding the per-benchmark max_regression still fails.
	slowerHead := map[string]Sample{
		"BenchmarkTjoJobsClaimSQLite":     {NsPerOp: 140000, BytesPerOp: 5000, AllocsPerOp: 118},
		"BenchmarkTjoRoutingDefaultStack": {NsPerOp: 8000, BytesPerOp: 6000, AllocsPerOp: 89}, // +60% > 50%
	}
	_, failures = compareRuns(base, slowerHead, 0.25, 500, budget, false)
	if len(failures) != 1 || !strings.Contains(failures[0], "BenchmarkTjoRoutingDefaultStack") {
		t.Fatalf("expected routing to exceed its 50%% override, got %v", failures)
	}

	// allowRegression keeps the comparison visible while allowing deliberate slowdowns.
	allowedTable, failures := compareRuns(base, slowerHead, 0.25, 500, budget, true)
	if len(failures) != 0 {
		t.Fatalf("allowRegression=true should not return failures, got %v", failures)
	}
	if !strings.Contains(allowedTable, "| ALLOWED |") {
		t.Fatalf("expected ALLOWED status in comparison table:\n%s", allowedTable)
	}
}

// TestBudgetJSONIsValid guards benchmarks/budget.json so malformed JSON or
// non-positive ceilings fail immediately under `go test ./...`.
func TestBudgetJSONIsValid(t *testing.T) {
	budgetPath := filepath.Join("..", "..", "benchmarks", "budget.json")
	raw, err := os.ReadFile(budgetPath)
	if err != nil {
		t.Fatalf("read %s: %v", budgetPath, err)
	}
	var bf BudgetFile
	if err := json.Unmarshal(raw, &bf); err != nil {
		t.Fatalf("unmarshal %s: %v", budgetPath, err)
	}
	if bf.MaxRegression <= 0 || bf.MaxRegression > 1 {
		t.Fatalf("max_regression = %v, want in (0, 1]", bf.MaxRegression)
	}
	wantNames := []string{
		"BenchmarkTjoRoutingDefaultStack",
		"BenchmarkTjoRoutingParam",
		"BenchmarkTjoRenderPage",
		"BenchmarkTjoRenderBlock",
		"BenchmarkTjoValidateStruct",
		"BenchmarkTjoValidateBindJSON",
		"BenchmarkTjoQueryBuilderSelect",
		"BenchmarkTjoJobsClaimSQLite",
	}
	for _, name := range wantNames {
		b, ok := bf.Benchmarks[name]
		if !ok {
			t.Errorf("budget.json missing %s", name)
			continue
		}
		if b.MaxNsPerOp <= 0 || b.MaxBytesPerOp <= 0 || b.MaxAllocsPerOp <= 0 {
			t.Errorf("budget.json %s has non-positive ceiling: %+v", name, b)
		}
	}
	if !bf.Benchmarks["BenchmarkTjoJobsClaimSQLite"].SkipRelative {
		t.Errorf("BenchmarkTjoJobsClaimSQLite should set skip_relative: true for shared CI runner disk I/O noise")
	}
}
