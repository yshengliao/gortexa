package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/yshengliao/gortexa/config"
)

// Maintenance commands use the customer's private-module and proxy settings.
// Never let a read-only check silently complete the project's module files.
func task(cmd *cobra.Command, root string, stdout io.Writer, name string, args ...string) error {
	return taskEnv(cmd, root, stdout, nil, name, args...)
}

func taskEnv(cmd *cobra.Command, root string, stdout io.Writer, env []string, name string, args ...string) error {
	p := exec.CommandContext(cmd.Context(), name, args...)
	p.Dir = root
	p.Env = append(p.Environ(), "GOFLAGS=-mod=readonly", "GOWORK=off")
	p.Env = append(p.Env, env...)
	p.Stdout = stdout
	p.Stderr = cmd.ErrOrStderr()
	p.WaitDelay = 2 * time.Second
	if err := p.Run(); err != nil {
		if cmd.Context().Err() != nil {
			return cmd.Context().Err()
		}
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func projectCommand(name, short string, run func(*cobra.Command, string, string) error) *cobra.Command {
	var timeout time.Duration
	c := &cobra.Command{Use: name, Short: short, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if timeout <= 0 {
			return errors.New("--timeout must be positive")
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
		defer cancel()
		cmd.SetContext(ctx)
		root, module, err := findModuleRoot(mustGetwd())
		if err != nil {
			return err
		}
		return run(cmd, root, module)
	}}
	c.Flags().DurationVar(&timeout, "timeout", 15*time.Minute, "time limit for the entire command")
	return c
}

func newConfigCmd() *cobra.Command {
	var file, dotenv, prefix string
	var external bool
	parent := &cobra.Command{Use: "config", Short: "Inspect framework configuration"}
	c := &cobra.Command{Use: "validate", Short: "Validate the effective configuration without starting a server", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		opts := []config.Option{config.WithEnvPrefix(prefix)}
		if file == "" {
			file = os.Getenv("GORTEXA_CONFIG")
		}
		if file == "" && fileExists("etc/config.yaml") {
			file = "etc/config.yaml"
		}
		if file != "" {
			opts = append(opts, config.WithConfigFile(file))
		}
		if dotenv != "" {
			opts = append(opts, config.WithDotEnvFile(dotenv))
		}
		// Decoding errors may contain the original YAML or environment values.
		var err error
		if external {
			_, err = config.BuildForExternalAuth(opts...)
		} else {
			var cfg *config.Config
			cfg, err = config.BuildUnvalidated(opts...)
			if err == nil {
				err = cfg.Validate()
			}
		}
		if err != nil {
			if strings.HasPrefix(err.Error(), "invalid config: ") {
				return err
			}
			return errors.New("configuration could not be loaded; check file paths, keys and value types (details redacted)")
		}
		cmd.Println("configuration valid")
		return nil
	}}
	c.Flags().StringVar(&file, "file", "", "YAML file (default GORTEXA_CONFIG or etc/config.yaml when present)")
	c.Flags().StringVar(&dotenv, "dotenv", "", "optional dotenv file")
	c.Flags().StringVar(&prefix, "prefix", "GORTEXA_", "environment variable prefix")
	c.Flags().BoolVar(&external, "external-auth", false, "application owns authentication; skip JWT requirements")
	parent.AddCommand(c)
	return parent
}

const redisTests = "internal/resp/redistest"

// A missing modules.txt can itself indicate an incomplete vendor tree.
func hasVendor(root string) (bool, error) {
	info, err := os.Stat(filepath.Join(root, "vendor"))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect vendor directory: %w", err)
	}
	return info.IsDir(), nil
}

func newCheckCmd() *cobra.Command {
	var integration, audit bool
	c := projectCommand("check", "Check module hygiene, build all packages, vet and run race tests", func(cmd *cobra.Command, root, _ string) error {
		tests := []string{"test", "-race"}
		if integration {
			tests = append(tests, "-tags=integration")
		}
		dirs := []string{root}
		if fileExists(filepath.Join(root, redisTests, "go.mod")) {
			dirs = append(dirs, filepath.Join(root, redisTests))
		}
		for _, dir := range dirs {
			vendored, err := hasVendor(dir)
			if err != nil {
				return err
			}
			mode := "-mod=readonly"
			if vendored {
				mode = "-mod=vendor"
			}
			for _, args := range [][]string{
				{"mod", "tidy", "-diff"},
				{"build", mode, "-o", os.DevNull, "./..."},
				{"vet", mode, "./..."},
				append(tests, mode, "./..."),
			} {
				cmd.PrintErrln("go", strings.Join(args, " "))
				if err := task(cmd, dir, cmd.OutOrStdout(), "go", args...); err != nil {
					return err
				}
			}
		}
		if audit {
			return runAudit(cmd, root, integration, "symbol")
		}
		return nil
	})
	c.Flags().BoolVar(&integration, "integration", false, "include tests requiring isolated services")
	c.Flags().BoolVar(&audit, "audit", false, "also run govulncheck")
	return c
}

func newAuditCmd() *cobra.Command {
	var integration bool
	var scan string
	c := projectCommand("audit", "Run govulncheck on the selected module", func(cmd *cobra.Command, root, _ string) error {
		return runAudit(cmd, root, integration, scan)
	})
	c.Flags().BoolVar(&integration, "integration", false, "include integration-tagged code")
	c.Flags().StringVar(&scan, "scan", "symbol", "symbol (reachable calls), package or module")
	return c
}

func runAudit(cmd *cobra.Command, root string, integration bool, scan string) error {
	if scan != "symbol" && scan != "package" && scan != "module" {
		return errors.New("invalid --scan level")
	}
	args := []string{"-scan=" + scan}
	if integration {
		args = append(args, "-tags=integration", "-test")
	}
	args = append(args, "./...")
	run := func(dir string) error {
		if fileExists(filepath.Join(root, "tools", "go.mod")) {
			return task(cmd, root, cmd.OutOrStdout(), "go", append([]string{"-C", "tools", "tool", "govulncheck", "-C", dir}, args...)...)
		}
		return task(cmd, dir, cmd.OutOrStdout(), "govulncheck", args...)
	}
	if err := run(root); err != nil {
		return err
	}
	if integration && fileExists(filepath.Join(root, redisTests, "go.mod")) {
		return run(filepath.Join(root, redisTests))
	}
	return nil
}

func newOutdatedCmd() *cobra.Command {
	var jsonOutput, all bool
	c := projectCommand("outdated", "List available Go dependency updates", func(cmd *cobra.Command, root, _ string) error {
		dirs := []string{root}
		if all {
			for _, sub := range []string{"api", "tools", redisTests} {
				if fileExists(filepath.Join(root, sub, "go.mod")) {
					dirs = append(dirs, filepath.Join(root, sub))
				}
			}
		}
		for _, dir := range dirs {
			if !jsonOutput {
				cmd.PrintErrln("Checking", dir)
			}
			args := []string{"list", "-m", "-u"}
			if jsonOutput {
				args = append(args, "-json")
			} else {
				args = append(args, "-f", "{{if .Update}}{{.Path}} {{.Version}} -> {{.Update.Version}}{{end}}")
			}
			if err := task(cmd, dir, cmd.OutOrStdout(), "go", append(args, "all")...); err != nil {
				return err
			}
		}
		return nil
	})
	c.Flags().BoolVar(&all, "all-modules", false, "also check api, tools and Redis test modules if present")
	c.Flags().BoolVar(&jsonOutput, "json", false, "stream Go module JSON including unchanged modules")
	return c
}
