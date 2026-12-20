// Command benchcheck parses `go test -bench -benchmem` output, enforces
// benchmarks/budget.json ceilings, and optionally compares a PR run against a
// base run on the same runner (#182).
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Sample holds one benchmark iteration's metrics.
type Sample struct {
	NsPerOp     float64
	BytesPerOp  float64
	AllocsPerOp float64
}

// BudgetEntry sets the absolute upper bounds and optional relative-gate rules
// for one benchmark.
type BudgetEntry struct {
	MaxNsPerOp     float64 `json:"max_ns_per_op"`
	MaxBytesPerOp  float64 `json:"max_bytes_per_op"`
	MaxAllocsPerOp float64 `json:"max_allocs_per_op"`
	MaxRegression  float64 `json:"max_regression,omitempty"`
	SkipRelative   bool    `json:"skip_relative,omitempty"`
}

// BudgetFile is the schema of benchmarks/budget.json.
type BudgetFile struct {
	MaxRegression float64                `json:"max_regression"`
	MinNsForDelta float64                `json:"min_ns_for_delta,omitempty"`
	Benchmarks    map[string]BudgetEntry `json:"benchmarks"`
}

func parseBenchOutput(r io.Reader) (map[string][]Sample, error) {
	out := make(map[string][]Sample)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "Benchmark") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		name := stripCPUCount(fields[0])
		var s Sample
		var hasNs bool
		for i := 2; i+1 < len(fields); i += 2 {
			val, err := strconv.ParseFloat(fields[i], 64)
			if err != nil {
				continue
			}
			switch fields[i+1] {
			case "ns/op":
				s.NsPerOp = val
				hasNs = true
			case "B/op":
				s.BytesPerOp = val
			case "allocs/op":
				s.AllocsPerOp = val
			}
		}
		if hasNs {
			out[name] = append(out[name], s)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("benchcheck: no benchmark lines found in input")
	}
	return out, nil
}

func stripCPUCount(name string) string {
	idx := strings.LastIndexByte(name, '-')
	if idx <= 0 || idx == len(name)-1 {
		return name
	}
	for _, r := range name[idx+1:] {
		if r < '0' || r > '9' {
			return name
		}
	}
	return name[:idx]
}

func summarize(samples map[string][]Sample) map[string]Sample {
	out := make(map[string]Sample, len(samples))
	for name, list := range samples {
		if len(list) == 0 {
			continue
		}
		ns := make([]float64, len(list))
		bytes := make([]float64, len(list))
		allocs := make([]float64, len(list))
		for i, s := range list {
			ns[i] = s.NsPerOp
			bytes[i] = s.BytesPerOp
			allocs[i] = s.AllocsPerOp
		}
		out[name] = Sample{
			NsPerOp:     median(ns),
			BytesPerOp:  median(bytes),
			AllocsPerOp: median(allocs),
		}
	}
	return out
}

func median(vals []float64) float64 {
	cp := slices.Clone(vals)
	slices.Sort(cp)
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

func checkBudget(results map[string]Sample, budget BudgetFile) []string {
	names := make([]string, 0, len(budget.Benchmarks))
	for name := range budget.Benchmarks {
		names = append(names, name)
	}
	slices.Sort(names)

	var violations []string
	for _, name := range names {
		limit := budget.Benchmarks[name]
		got, ok := results[name]
		if !ok {
			violations = append(violations, fmt.Sprintf("%s: missing from benchmark output", name))
			continue
		}
		if limit.MaxNsPerOp > 0 && got.NsPerOp > limit.MaxNsPerOp {
			violations = append(violations, fmt.Sprintf("%s: %.1f ns/op exceeds budget %.1f ns/op", name, got.NsPerOp, limit.MaxNsPerOp))
		}
		if limit.MaxBytesPerOp > 0 && got.BytesPerOp > limit.MaxBytesPerOp {
			violations = append(violations, fmt.Sprintf("%s: %.0f B/op exceeds budget %.0f B/op", name, got.BytesPerOp, limit.MaxBytesPerOp))
		}
		if limit.MaxAllocsPerOp > 0 && got.AllocsPerOp > limit.MaxAllocsPerOp {
			violations = append(violations, fmt.Sprintf("%s: %.0f allocs/op exceeds budget %.0f allocs/op", name, got.AllocsPerOp, limit.MaxAllocsPerOp))
		}
	}
	return violations
}

func formatResultsTable(results map[string]Sample, budget *BudgetFile) string {
	names := make([]string, 0, len(results))
	for name := range results {
		names = append(names, name)
	}
	slices.Sort(names)

	var b strings.Builder
	b.WriteString("| Benchmark | Median ns/op | B/op | allocs/op | Budget |\n")
	b.WriteString("|---|---:|---:|---:|---|\n")
	for _, name := range names {
		s := results[name]
		status := "n/a"
		if budget != nil {
			if lim, ok := budget.Benchmarks[name]; ok {
				if s.NsPerOp <= lim.MaxNsPerOp && s.BytesPerOp <= lim.MaxBytesPerOp && s.AllocsPerOp <= lim.MaxAllocsPerOp {
					status = "PASS"
				} else {
					status = "FAIL"
				}
			}
		}
		fmt.Fprintf(&b, "| `%s` | %.1f | %.0f | %.0f | %s |\n", name, s.NsPerOp, s.BytesPerOp, s.AllocsPerOp, status)
	}
	return b.String()
}

func compareRuns(base, head map[string]Sample, defaultMaxRegression, minNs float64, budget *BudgetFile, allowRegression bool) (string, []string) {
	names := make([]string, 0, len(head))
	for name := range head {
		names = append(names, name)
	}
	slices.Sort(names)

	var b strings.Builder
	b.WriteString("| Benchmark | Base ns/op | Head ns/op | Time delta | Base allocs | Head allocs | Status |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---|\n")

	var failures []string
	for _, name := range names {
		h := head[name]
		old, ok := base[name]
		if !ok {
			fmt.Fprintf(&b, "| `%s` | new | %.1f | new | new | %.0f | NEW |\n", name, h.NsPerOp, h.AllocsPerOp)
			continue
		}
		nsDelta := 0.0
		if old.NsPerOp > 0 {
			nsDelta = (h.NsPerOp - old.NsPerOp) / old.NsPerOp
		}
		allocDelta := 0.0
		if old.AllocsPerOp > 0 {
			allocDelta = (h.AllocsPerOp - old.AllocsPerOp) / old.AllocsPerOp
		}

		maxRegression := defaultMaxRegression
		skipRelative := false
		if budget != nil {
			if entry, exists := budget.Benchmarks[name]; exists {
				if entry.SkipRelative {
					skipRelative = true
				}
				if entry.MaxRegression > 0 {
					maxRegression = entry.MaxRegression
				}
			}
		}

		status := "OK"
		if skipRelative {
			status = "SKIP"
		} else {
			var regressed []string
			if maxRegression > 0 && old.NsPerOp >= minNs && nsDelta > maxRegression {
				regressed = append(regressed, fmt.Sprintf("%s: %.1f ns/op -> %.1f ns/op (+%.1f%% exceeds %.0f%% regression limit)", name, old.NsPerOp, h.NsPerOp, nsDelta*100, maxRegression*100))
			}
			if maxRegression > 0 && old.AllocsPerOp > 0 && allocDelta > maxRegression {
				regressed = append(regressed, fmt.Sprintf("%s: %.0f allocs/op -> %.0f allocs/op (+%.1f%% exceeds %.0f%% regression limit)", name, old.AllocsPerOp, h.AllocsPerOp, allocDelta*100, maxRegression*100))
			}
			if len(regressed) > 0 {
				if allowRegression {
					status = "ALLOWED"
				} else {
					status = "REGRESSED"
					failures = append(failures, regressed...)
				}
			}
		}
		fmt.Fprintf(&b, "| `%s` | %.1f | %.1f | %+.1f%% | %.0f | %.0f | %s |\n", name, old.NsPerOp, h.NsPerOp, nsDelta*100, old.AllocsPerOp, h.AllocsPerOp, status)
	}
	return b.String(), failures
}

func readBenchFile(path string) (map[string]Sample, error) {
	var r io.Reader
	if path == "" || path == "-" {
		r = os.Stdin
	} else {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	raw, err := parseBenchOutput(r)
	if err != nil {
		return nil, err
	}
	return summarize(raw), nil
}

func main() {
	inputPath := flag.String("input", "-", "benchmark output file (or - for stdin)")
	budgetPath := flag.String("budget", "", "path to benchmarks/budget.json")
	basePath := flag.String("base", "", "optional base benchmark output for relative comparison")
	maxRegression := flag.Float64("max-regression", -1, "max allowed relative slowdown (defaults to budget.json max_regression or 0.25)")
	minNs := flag.Float64("min-ns", -1, "noise floor in ns/op below which relative time deltas are ignored (default 500)")
	allowRegression := flag.Bool("allow-regression", false, "report relative regressions without failing the check (absolute budgets still fail)")
	summaryPath := flag.String("summary", "", "optional file to append Markdown summary (e.g. GITHUB_STEP_SUMMARY)")
	flag.Parse()

	head, err := readBenchFile(*inputPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	var budget *BudgetFile
	var failures []string
	if *budgetPath != "" {
		raw, err := os.ReadFile(*budgetPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error reading budget %s: %v\n", *budgetPath, err)
			os.Exit(1)
		}
		var bf BudgetFile
		if err := json.Unmarshal(raw, &bf); err != nil {
			fmt.Fprintf(os.Stderr, "error parsing budget %s: %v\n", *budgetPath, err)
			os.Exit(1)
		}
		budget = &bf
		failures = append(failures, checkBudget(head, bf)...)
	}

	var report strings.Builder
	if *basePath != "" {
		base, err := readBenchFile(*basePath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error reading base %s: %v\n", *basePath, err)
			os.Exit(1)
		}
		threshold := *maxRegression
		if threshold < 0 {
			if budget != nil && budget.MaxRegression > 0 {
				threshold = budget.MaxRegression
			} else {
				threshold = 0.25
			}
		}
		floor := *minNs
		if floor < 0 {
			if budget != nil && budget.MinNsForDelta > 0 {
				floor = budget.MinNsForDelta
			} else {
				floor = 500
			}
		}
		table, cmpFailures := compareRuns(base, head, threshold, floor, budget, *allowRegression)
		report.WriteString("## Benchmark comparison (base vs PR)\n\n")
		report.WriteString(table)
		failures = append(failures, cmpFailures...)
	} else {
		report.WriteString("## Benchmark results\n\n")
		report.WriteString(formatResultsTable(head, budget))
	}

	fmt.Print(report.String())
	if *summaryPath != "" {
		f, err := os.OpenFile(*summaryPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error writing summary %s: %v\n", *summaryPath, err)
			os.Exit(1)
		}
		_, _ = f.WriteString(report.String() + "\n")
		_ = f.Close()
	}

	if len(failures) > 0 {
		fmt.Fprintln(os.Stderr, "\nBenchmark budget check FAILED:")
		for _, f := range failures {
			fmt.Fprintf(os.Stderr, "  - %s\n", f)
		}
		os.Exit(1)
	}
}
