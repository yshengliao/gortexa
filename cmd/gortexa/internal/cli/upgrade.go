package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var releaseTag = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func targetVersion(cmd *cobra.Command, dir, target string) (string, error) {
	if target == "latest" {
		var out bytes.Buffer
		if err := task(cmd, dir, &out, "go", "list", "-m", "-f", "{{.Version}}", layoutModule+"@latest"); err != nil {
			return "", err
		}
		target = strings.TrimSpace(out.String())
	}
	if !releaseTag.MatchString(target) {
		return "", errors.New("expected a stable --to vX.Y.Z or latest")
	}
	return target, nil
}

func newUpdateCmd() *cobra.Command {
	var target string
	var preview, replace bool
	c := &cobra.Command{Use: "update", Short: "Install the CLI with go install (does not upgrade a service)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
			defer cancel()
			cmd.SetContext(ctx)
			to, err := targetVersion(cmd, ".", target)
			if err != nil {
				return err
			}
			pkg := layoutModule + "/cmd/gortexa@" + to
			cmd.Printf("CLI %s → %s (%s)\n", cliVersion(), to, pkg)
			if preview {
				return nil
			}
			return installCLI(cmd, pkg, replace)
		}}
	c.Flags().BoolVar(&replace, "replace", false, "back up the existing CLI next to it before replacing it")
	c.Flags().StringVar(&target, "to", "latest", "stable CLI version")
	c.Flags().BoolVar(&preview, "dry-run", false, "show the installation command only")
	c.Flags().BoolVar(&preview, "check", false, "show the current and target CLI versions only")
	c.MarkFlagsMutuallyExclusive("dry-run", "check")
	return c
}

// Build in a separate directory first. Never follow an existing symlink,
// replace an unknown binary implicitly, or overwrite a previous backup.
func installCLI(cmd *cobra.Command, pkg string, replace bool) error {
	var cfg struct{ GOBIN, GOPATH, GOEXE string }
	var out bytes.Buffer
	if err := task(cmd, ".", &out, "go", "env", "-json", "GOBIN", "GOPATH", "GOEXE"); err != nil {
		return err
	}
	if err := json.Unmarshal(out.Bytes(), &cfg); err != nil {
		return err
	}
	dir := cfg.GOBIN
	if dir == "" && cfg.GOPATH != "" {
		dir = filepath.Join(filepath.SplitList(cfg.GOPATH)[0], "bin")
	}
	if !filepath.IsAbs(dir) || (cfg.GOEXE != "" && cfg.GOEXE != ".exe") {
		return errors.New("invalid Go binary directory or executable suffix")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	name := "gortexa" + cfg.GOEXE
	dest := filepath.Join(dir, name)
	info, err := os.Lstat(dest)
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to replace non-regular file %s", dest)
		}
		if !replace {
			return fmt.Errorf("%s exists; use a fresh GOBIN or --replace to retain a backup", dest)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	stage, err := os.MkdirTemp(dir, ".gortexa-install-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err := taskEnv(cmd, ".", cmd.OutOrStdout(), []string{"GOBIN=" + stage}, "go", "install", pkg); err != nil {
		return err
	}
	src := filepath.Join(stage, name)
	if info == nil {
		if err := os.Link(src, dest); err != nil {
			return err
		}
	} else {
		current, err := os.Lstat(dest)
		if err != nil || !os.SameFile(info, current) || !current.Mode().IsRegular() || current.ModTime() != info.ModTime() || current.Size() != info.Size() {
			return errors.New("installed CLI changed during update")
		}
		backup := dest + ".previous"
		if err := os.Link(dest, backup); err != nil {
			return fmt.Errorf("cannot preserve previous CLI at %s: %w", backup, err)
		}
		cmd.Println("Previous CLI retained at", backup)
		if err := os.Rename(src, dest); err != nil {
			return err
		}
	}
	cmd.Println("Installed", dest, "— check PATH with gortexa version.")
	return nil
}

type moduleInfo struct {
	Version string
	Replace *struct{ Path string }
}

func selectedFramework(cmd *cobra.Command, root, modfile string) (string, error) {
	var out bytes.Buffer
	args := []string{"list", "-m", "-json"}
	if modfile != "" {
		args = append(args, "-modfile="+modfile)
	}
	if err := task(cmd, root, &out, "go", append(args, layoutModule)...); err != nil {
		return "", fmt.Errorf("expected an existing Gortexa module dependency: %w", err)
	}
	var info moduleInfo
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		return "", err
	}
	if info.Replace != nil || info.Version == "" {
		return "", errors.New("cannot upgrade a local or replaced Gortexa module")
	}
	return info.Version, nil
}

func newUpgradeCmd() *cobra.Command {
	var target string
	var preview bool
	c := projectCommand("upgrade", "Upgrade a module consumer after checking its build", func(cmd *cobra.Command, root, module string) error {
		if module == layoutModule || strings.HasPrefix(module, layoutModule+"/") {
			return errors.New("run upgrade in a consuming project")
		}
		if _, err := exec.LookPath("go"); err != nil {
			if errors.Is(err, exec.ErrNotFound) {
				return errors.New("go toolchain not found on PATH")
			}
			return fmt.Errorf("locate Go toolchain: %w", err)
		}
		if err := checkConsumer(cmd, root); err != nil {
			return err
		}
		if fileExists(filepath.Join(root, "kernel", "app.go")) {
			return errors.New("embedded framework detected; use migrate --dry-run first")
		}
		if vendored, err := hasVendor(root); err != nil {
			return err
		} else if vendored {
			return errors.New("vendored project: update and verify vendor manually")
		}
		from, err := selectedFramework(cmd, root, "")
		if err != nil {
			return upgradeError(cmd, root, err)
		}
		to, err := targetVersion(cmd, root, target)
		if err != nil {
			return upgradeError(cmd, root, err)
		}
		cmd.Printf("%s %s → %s\n", layoutModule, from, to)
		if from == to {
			return nil
		}
		if err := stageUpgrade(cmd, root, to, preview); err != nil {
			return upgradeError(cmd, root, err)
		}
		return nil
	})
	c.Flags().StringVar(&target, "to", "latest", "stable framework version")
	c.Flags().BoolVar(&preview, "dry-run", false, "build and compile tests against temporary module files only")
	return c
}

// Ask Go to parse the original file only on failure. Unused replacements
// need not exist, so a missing target is a hint, never a precondition.
func upgradeError(cmd *cobra.Command, root string, cause error) error {
	if _, ok := errors.AsType[*exec.ExitError](cause); !ok || cmd.Context().Err() != nil {
		return cause
	}
	var out bytes.Buffer
	var doc struct {
		Replace []struct {
			New struct{ Path, Version string }
		}
	}
	if task(cmd, root, &out, "go", "mod", "edit", "-json") != nil ||
		json.Unmarshal(out.Bytes(), &doc) != nil {
		return cause
	}
	for _, replacement := range doc.Replace {
		path := replacement.New.Path
		if replacement.New.Version != "" || path == "" || filepath.IsAbs(path) {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, path, "go.mod")); os.IsNotExist(err) {
			return fmt.Errorf("%w (a relative replace target lacks go.mod. Check that the full sibling directory layout is present)", cause)
		}
	}
	return cause
}

// Never silently operate on a parent project or bypass a workspace override.
func checkConsumer(cmd *cobra.Command, root string) error {
	for dir := mustGetwd(); dir != root; dir = filepath.Dir(dir) {
		if filepath.Dir(dir) == dir || fileExists(filepath.Join(dir, "go.mod")) {
			return errors.New("run upgrade in the intended consumer module root")
		}
	}
	if os.Getenv("GOWORK") != "off" {
		if os.Getenv("GOWORK") != "" && os.Getenv("GOWORK") != "auto" {
			return errors.New("active Go workspace; review overrides and set GOWORK=off to upgrade one module")
		}
		for dir := root; ; dir = filepath.Dir(dir) {
			if fileExists(filepath.Join(dir, "go.work")) {
				return errors.New("go.work found; review overrides and set GOWORK=off to upgrade one module")
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	// A consumer can be nested in a monorepo. Check from the module
	// directory so the pathspec never includes an unrelated sibling.
	for dir := root; ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); os.IsNotExist(err) {
			if filepath.Dir(dir) == dir {
				return nil
			}
			continue
		} else if err != nil {
			return fmt.Errorf("locate consumer worktree: %w", err)
		}
		var status bytes.Buffer
		if err := task(cmd, root, &status, "git", "status", "--porcelain=v1", "--", "go.mod", "go.sum"); err != nil {
			return err
		}
		if status.Len() != 0 {
			return errors.New("go.mod or go.sum has local changes; preserve them before upgrading")
		}
		return nil
	}
}

// A build may succeed even if tidy drops a dependency used by an external
// generator or a separately built extension. Leave such changes for review.
func protectDirectRequirements(cmd *cobra.Command, root, modfile string) error {
	direct := func(file string) (map[string]bool, error) {
		var out bytes.Buffer
		if err := task(cmd, root, &out, "go", "mod", "edit", "-json", file); err != nil {
			return nil, err
		}
		var doc struct {
			Require []struct {
				Path     string
				Indirect bool
			}
		}
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			return nil, err
		}
		modules := make(map[string]bool)
		for _, r := range doc.Require {
			if !r.Indirect {
				modules[r.Path] = true
			}
		}
		return modules, nil
	}
	old, err := direct(filepath.Join(root, "go.mod"))
	if err != nil {
		return err
	}
	next, err := direct(modfile)
	if err != nil {
		return err
	}
	for path := range old {
		if !next[path] {
			return fmt.Errorf("upgrade would remove direct requirement %s; review module changes manually", path)
		}
	}
	return nil
}

// Let Go resolve the entire graph using -modfile. A failed download, tidy or
// build must never leave a consumer half upgraded.
func stageUpgrade(cmd *cobra.Command, root, to string, preview bool) error {
	dir, err := os.MkdirTemp(root, ".gortexa-upgrade-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	names := []string{"go.sum", "go.mod"}
	original := map[string][]byte{}
	for _, name := range names {
		src := filepath.Join(root, name)
		info, err := os.Lstat(src)
		if name == "go.sum" && os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("expected a regular %s", name)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		original[name] = data
		if err := os.WriteFile(filepath.Join(dir, name), data, info.Mode().Perm()); err != nil {
			return err
		}
	}
	modfile := filepath.Join(dir, "go.mod")
	flag := "-modfile=" + modfile
	// A directory output requires a main package. Discard build artefacts so
	// library-only modules work too. Compile tests without running init or TestMain.
	for _, args := range [][]string{
		{"get", flag, layoutModule + "@" + to},
		{"mod", "tidy", flag},
		{"build", flag, "-o", os.DevNull, "./..."},
		{"test", "-c", flag, "-o", os.DevNull, "./..."},
	} {
		if err := task(cmd, root, cmd.OutOrStdout(), "go", args...); err != nil {
			return err
		}
	}
	chosen, err := selectedFramework(cmd, root, modfile)
	if err != nil {
		return err
	}
	if err := protectDirectRequirements(cmd, root, modfile); err != nil {
		return err
	}
	if chosen != to {
		return fmt.Errorf("resolved %s instead of %s", chosen, to)
	}
	for _, name := range names {
		src := filepath.Join(root, name)
		info, err := os.Lstat(src)
		if err == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected file type for %s", name)
		}
		if original[name] == nil && os.IsNotExist(err) {
			continue
		}
		current, err := os.ReadFile(src)
		if err != nil || original[name] == nil || !bytes.Equal(original[name], current) {
			return fmt.Errorf("%s changed during upgrade; retry", name)
		}
	}
	if preview {
		cmd.Println("Build and test compilation passed. No project files changed.")
		return nil
	}
	// Publish checksums first. Restore them if publishing go.mod fails.
	sum := filepath.Join(root, "go.sum")
	if err := os.Rename(filepath.Join(dir, "go.sum"), sum); err != nil {
		return err
	}
	if err := os.Rename(modfile, filepath.Join(root, "go.mod")); err != nil {
		if original["go.sum"] == nil {
			return errors.Join(err, os.Remove(sum))
		}
		return errors.Join(err, os.WriteFile(sum, original["go.sum"], 0600))
	}
	cmd.Println("Updated go.mod and go.sum. Review the diff and run gortexa check.")
	return nil
}
