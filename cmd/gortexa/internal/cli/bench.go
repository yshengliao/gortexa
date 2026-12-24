package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type benchOptions struct {
	report                             string
	ci                                 bool
	maxRegression                      float64
	scenario, compare, output, profile string
	count, cpu                         int
	duration                           time.Duration
	race                               bool
}

func newBenchCmd() *cobra.Command {
	var opt benchOptions
	c := projectCommand("bench", "Run serial benchmarks and compare matching cases with benchstat", func(cmd *cobra.Command, root, _ string) error {
		return opt.run(cmd, root)
	})
	c.Flags().StringVar(&opt.scenario, "scenario", "all", "all, grpc, http, mcp, cache, limit or page")
	c.Flags().StringVar(&opt.compare, "compare", "", "prior benchmark file or trusted local release tag")
	c.Flags().StringVar(&opt.output, "out", "", "write raw Go benchmark data to a new file")
	c.Flags().StringVar(&opt.profile, "profile", "", "new directory for CPU and memory profiles (one scenario)")
	c.Flags().IntVar(&opt.count, "count", 8, "repetitions")
	c.Flags().IntVar(&opt.cpu, "cpu", 2, "GOMAXPROCS per benchmark")
	c.Flags().DurationVar(&opt.duration, "time", time.Second, "target time per benchmark")
	c.Flags().StringVar(&opt.report, "report", "text", "text, markdown, html or json on stdout")
	c.Flags().BoolVar(&opt.ci, "ci", false, "require comparable samples and fail significant regressions")
	c.Flags().Float64Var(&opt.maxRegression, "max-regression", 10, "maximum regression in percent for --ci")
	c.Flags().BoolVar(&opt.race, "race", false, "check concurrent benchmarks for data races")
	return c
}

var cases = map[string][2]string{
	"all":   {"./...", "."},
	"grpc":  {"./kernel", "^BenchmarkGRPCListPage$"},
	"http":  {"./httpmw", "^BenchmarkHTTP"},
	"mcp":   {"./mcp", "^Benchmark(MCPPost|BridgeHandlePost|ToolsListMemoized|DowngradeMCP)$"},
	"limit": {"./interceptor", "^BenchmarkRateLimiter"},
	"cache": {"./cache", "^BenchmarkMemoryMixed$"},
	"page":  {"./internal/logic", "^Benchmark(ListResources|FullPage|PageWithUpdates)$"},
}

var benchLine = regexp.MustCompile(`(?m)^(Benchmark\S+)\s+\d+\s+[\d.]+\s+ns/op`)

func matchingCases(a, b []byte) error {
	names := func(data []byte) map[string]bool {
		set := map[string]bool{}
		for _, m := range benchLine.FindAllSubmatch(data, -1) {
			set[string(m[1])] = true
		}
		return set
	}
	left, right := names(a), names(b)
	if len(left) == 0 || len(right) == 0 {
		return errors.New("no benchmark samples found")
	}
	for k := range left {
		if right[k] {
			return nil
		}
	}
	return errors.New("no common benchmark cases; supply a baseline captured with the same suite and CPU count")
}

func (o benchOptions) run(cmd *cobra.Command, root string) error {
	spec, ok := cases[o.scenario]
	if !ok || o.count < 1 || o.cpu < 1 || o.duration <= 0 {
		return errors.New("invalid scenario, count, CPU count or duration")
	}
	if o.ci && (o.compare == "" || o.count < 8 || o.maxRegression < 0 || math.IsNaN(o.maxRegression) || math.IsInf(o.maxRegression, 0)) {
		return errors.New("--ci requires --compare, at least eight repetitions and a finite nonnegative threshold")
	}
	switch o.report {
	case "text", "json", "markdown", "html":
	default:
		return errors.New("invalid --report format")
	}
	if o.race && o.report != "text" {
		return errors.New("race diagnostics require --report text")
	}
	if o.profile != "" && o.compare != "" {
		return errors.New("run profiling separately from timing comparisons")
	}
	if o.profile != "" && o.scenario == "all" {
		return errors.New("profiling requires a single --scenario")
	}
	if o.race && o.compare != "" {
		return errors.New("race-instrumented timings cannot be compared")
	}
	// Reject known output conflicts before measuring. The final O_EXCL open
	// still protects a file created after this check.
	if o.output != "" {
		if _, err := os.Lstat(o.output); err == nil {
			return &os.PathError{Op: "create", Path: o.output, Err: os.ErrExist}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := os.Stat(filepath.Dir(o.output)); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp("", "gortexa-bench-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	measure := func(tree, profile string) ([]byte, error) {
		args := []string{"test", "-p=1", "-run=^$", "-bench=" + spec[1], "-benchmem", "-count=" + strconv.Itoa(o.count), "-cpu=" + strconv.Itoa(o.cpu), "-benchtime=" + o.duration.String()}
		if tree != root {
			overlay, err := benchmarkOverlay(root, tree, dir)
			if err != nil {
				return nil, err
			}
			if overlay != "" {
				args = append(args, "-overlay="+overlay)
			}
		}
		if o.race {
			args = append(args, "-race")
		}
		if profile != "" {
			dest, err := filepath.Abs(profile)
			if err != nil {
				return nil, err
			}
			if err := os.Mkdir(dest, 0700); err != nil {
				return nil, err
			}
			args = append(args, "-o", filepath.Join(dest, "bench.test"), "-cpuprofile="+filepath.Join(dest, "cpu.pprof"), "-memprofile="+filepath.Join(dest, "memory.pprof"))
		}
		var data bytes.Buffer
		if err := task(cmd, tree, &data, "go", append(args, spec[0])...); err != nil {
			cmd.PrintErr(data.String())
			return nil, err
		}
		if !benchLine.Match(data.Bytes()) {
			return nil, fmt.Errorf("no %s benchmarks in %s; use a saved baseline with matching tests", o.scenario, tree)
		}
		return data.Bytes(), nil
	}
	var baseline []byte
	var files []string
	if o.compare != "" {
		if releaseTag.MatchString(o.compare) {
			if !isGitToplevel(root) || !gitRefExists(root, "refs/tags/"+o.compare) {
				return fmt.Errorf("missing local release tag %q", o.compare)
			}
			tree := filepath.Join(dir, "baseline")
			if err := task(cmd, root, cmd.ErrOrStderr(), "git", "clone", "--quiet", "--no-hardlinks", "--no-checkout", "--", root, tree); err != nil {
				return err
			}
			if err := task(cmd, tree, cmd.ErrOrStderr(), "git", "checkout", "--quiet", "--detach", "refs/tags/"+o.compare); err != nil {
				return err
			}
			baseline, err = measure(tree, "")
		} else {
			if strings.HasPrefix(o.compare, "-") {
				return errors.New("invalid --compare file")
			}
			baseline, err = os.ReadFile(o.compare)
		}
		if err != nil {
			return err
		}
		path := filepath.Join(dir, "baseline.txt")
		if err := os.WriteFile(path, baseline, 0600); err != nil {
			return err
		}
		files = append(files, path)
	}
	data, err := measure(root, o.profile)
	if err != nil {
		return err
	}
	if o.output != "" {
		f, err := os.OpenFile(o.output, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	if o.compare != "" {
		if err := matchingCases(baseline, data); err != nil {
			return err
		}
	}
	if o.race {
		_, err := cmd.OutOrStdout().Write(data)
		return err
	}
	path := filepath.Join(dir, "current.txt")
	if err := os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	files = append(files, path)
	return o.reportStats(cmd, root, dir, files)
}

// Apply only the current benchmark files to a trusted release. Go's overlay
// leaves the tag and its production code untouched, including new benchmarks
// that the old release did not yet ship.
func benchmarkOverlay(root, tree, dir string) (string, error) {
	module, _ := readModulePath(filepath.Join(root, "go.mod"))
	if module != layoutModule {
		return "", nil
	}
	files := map[string]string{}
	for _, pkg := range []string{"apperr", "cache", "httpmw", "interceptor", "internal/logic", "kernel", "mcp"} {
		entries, err := os.ReadDir(filepath.Join(root, pkg))
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() && strings.Contains(entry.Name(), "bench") && strings.HasSuffix(entry.Name(), "_test.go") {
				files[filepath.Join(tree, pkg, entry.Name())] = filepath.Join(root, pkg, entry.Name())
			}
		}
	}
	data, err := json.Marshal(map[string]any{"Replace": files})
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "overlay.json")
	return path, os.WriteFile(path, data, 0600)
}
