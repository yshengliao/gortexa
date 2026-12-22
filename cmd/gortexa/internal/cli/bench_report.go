package cli

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

func (o benchOptions) reportStats(cmd *cobra.Command, root, dir string, files []string) error {
	stat := func(csvFormat bool) (string, error) {
		args := files
		if csvFormat {
			args = append([]string{"-format=csv"}, files...)
		}
		name := "benchstat"
		if fileExists(filepath.Join(root, "tools", "go.mod")) {
			name = "go"
			args = append([]string{"-C", "tools", "tool", "benchstat"}, args...)
		}
		var result bytes.Buffer
		if err := task(cmd, root, &result, name, args...); err != nil {
			return "", err
		}
		return strings.ReplaceAll(result.String(), dir+string(filepath.Separator), ""), nil
	}
	summary, err := stat(false)
	if err != nil {
		return err
	}
	var w strings.Builder
	switch o.report {
	case "html":
		fmt.Fprintf(&w, "<!doctype html><meta charset=utf-8><title>Gortexa benchmarks</title><pre>%s</pre>\n", html.EscapeString(summary))
	case "markdown":
		fmt.Fprintln(&w, "## Gortexa benchmarks")
		for line := range strings.Lines(summary) {
			fmt.Fprint(&w, "    "+line)
		}
	case "json":
		if err := json.NewEncoder(&w).Encode(map[string]string{"scenario": o.scenario, "benchstat": summary}); err != nil {
			return err
		}
	default:
		fmt.Fprint(&w, summary)
	}
	if _, err := fmt.Fprint(cmd.OutOrStdout(), w.String()); err != nil {
		return err
	}
	if !o.ci {
		return nil
	}
	table, err := stat(true)
	if err != nil {
		return err
	}
	return checkRegression(table, o.maxRegression)
}

// Use benchstat's significance decision. A missing pair must never silently
// turn a dropped benchmark or incompatible host into a passing CI result.
func checkRegression(table string, threshold float64) error {
	r := csv.NewReader(strings.NewReader(table))
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return err
	}
	var unit string
	count := 0
	for _, row := range rows {
		if len(row) < 3 || row[0] == "geomean" {
			continue
		}
		if row[0] == "" {
			unit = ""
			if row[2] == "CI" {
				unit = row[1]
			}
			continue
		}
		switch unit {
		case "sec/op", "B/op", "allocs/op", "p95-us", "p99-us", "req/s":
		default:
			continue
		}
		if len(row) < 7 || row[1] == "" || row[3] == "" || row[5] == "" {
			return fmt.Errorf("incomplete comparison for %s %s", row[0], unit)
		}
		_, samples, found := strings.Cut(row[6], "n=")
		if !found {
			return fmt.Errorf("missing sample count for %s %s", row[0], unit)
		}
		for _, n := range strings.Split(samples, "+") {
			size, err := strconv.Atoi(n)
			if err != nil || size < 8 {
				return fmt.Errorf("need eight samples per side for %s %s", row[0], unit)
			}
		}
		count++
		if row[5] == "~" {
			continue
		}
		base, e1 := strconv.ParseFloat(row[1], 64)
		current, e2 := strconv.ParseFloat(row[3], 64)
		if e1 != nil || e2 != nil || math.IsNaN(base) || math.IsNaN(current) || math.IsInf(base, 0) || math.IsInf(current, 0) {
			return errors.New("invalid benchstat measurement")
		}
		delta := current - base
		if unit == "req/s" {
			delta = -delta
		}
		if delta*100 > base*threshold {
			return fmt.Errorf("%s %s regressed beyond %.2f%%", row[0], unit, threshold)
		}
	}
	if count == 0 {
		return errors.New("no comparable benchmark measurements")
	}
	return nil
}
