package cli

import (
	"bytes"
	"errors"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// Keep the application, SQL, configuration and contracts. The original checkout
// remains the source of truth for any local changes to these copied packages.
var runtimeDirs = []string{"apperr", "auth", "cache", "client", "config", "health", "httpcompat", "httpmw", "interceptor", "kernel", "mcp", "mq", "observability", "storage", "testutil"}

// Rewrite only package paths shipped by the framework. Matching all
// descendants would redirect application-defined imports to the upstream module.
var runtimeSubpackages = []string{
	"config/envload", "observability/sli", "observability/audit",
	"httpmw/signature", "httpmw/signature/pgreplay", "httpmw/idempotency", "httpmw/idempotency/pgstore",
	"storage/outbox", "testutil/pgtest", "testutil/commandtest",
	"storage/pghealth", "storage/pglock",
}

var runtimeInternals = []string{"internal/clientip/", "internal/httplimits/", "internal/requestid/", "internal/resp/", "internal/spanattr/"}

func newMigrateCmd() *cobra.Command {
	var out, target, baseline string
	var preview bool
	c := projectCommand("migrate", "Convert a committed scaffold into a separate module consumer", func(cmd *cobra.Command, root, module string) error {
		if !isGitToplevel(root) {
			return errors.New("migration requires a standalone Git project")
		}
		var status bytes.Buffer
		if err := task(cmd, root, &status, "git", "status", "--porcelain=v1", "--untracked-files=normal"); err != nil {
			return err
		}
		if status.Len() != 0 {
			return errors.New("commit or set aside local changes before migrating; ignored files are excluded")
		}
		if baseline == "" {
			if !preview {
				return errors.New("--baseline is required: supply the pristine scaffold commit before any customisations")
			}
			cmd.Println("Plan only. No --baseline supplied; embedded customisations have not been checked.")
		} else if err := checkBaseline(cmd, root, baseline); err != nil {
			return err
		}
		return migrateProject(cmd, root, module, out, target, preview, false)
	})
	c.Flags().StringVar(&baseline, "baseline", "", "full commit ID of the pristine scaffold in this project")
	c.Flags().StringVar(&out, "out", "", "new destination outside the original project")
	c.Flags().StringVar(&target, "to", "latest", "stable framework version")
	c.Flags().BoolVar(&preview, "dry-run", false, "show the migration plan without creating files")
	return c
}

// A clean working tree may still contain committed changes to the embedded
// framework. Require an explicit, trusted ancestor rather than guessing HEAD.
func checkBaseline(cmd *cobra.Command, root, base string) error {
	if (len(base) != 40 && len(base) != 64) || strings.Trim(base, "0123456789abcdef") != "" {
		return errors.New("--baseline must be the full commit ID of the original unmodified scaffold")
	}
	if err := task(cmd, root, cmd.ErrOrStderr(), "git", "merge-base", "--is-ancestor", base, "HEAD"); err != nil {
		return fmt.Errorf("baseline must be an ancestor of this project: %w", err)
	}
	if !gitRefExists(root, base+":kernel/app.go") {
		return errors.New("baseline has no embedded kernel")
	}
	args := []string{"diff", "--name-only", "--no-renames", "--no-ext-diff", base, "--", "proto/gortexa", manifestFile}
	args = append(args, runtimeDirs...)
	args = append(args, runtimeInternals...)
	var changed bytes.Buffer
	if err := task(cmd, root, &changed, "git", args...); err != nil {
		return err
	}
	if changed.Len() != 0 {
		cmd.PrintErr(changed.String())
		return errors.New("embedded files differ from the baseline; port customisations before migrating")
	}
	return nil
}

func migrateProject(cmd *cobra.Command, root, module, out, target string, preview, fresh bool) error {
	if module == layoutModule || !validModulePath(module) || !fileExists(filepath.Join(root, "kernel", "app.go")) || !fileExists(filepath.Join(root, "cmd", "server", "main.go")) {
		return errors.New("expected a scaffold with its own kernel and cmd/server")
	}
	m, ok := readManifest(root)
	legacy := !ok
	const annotations = "proto/gortexa/ai/v1/annotations.proto"
	proto, err := os.ReadFile(filepath.Join(root, annotations))
	if err != nil {
		return err
	}
	if legacy {
		if fileExists(filepath.Join(root, manifestFile)) || !bytes.Contains(proto, []byte(`"`+module+`/gen/gortexa/ai/v1;aiv1"`)) {
			return errors.New("unknown legacy layout or invalid project manifest")
		}
		m = projectManifest{ModulePath: module}
	} else if m.ModulePath != module || m.FrameworkModule || !domainRe.MatchString(m.ProtoNamespace) || !bytes.Contains(proto, []byte(layoutModule+"/api/gen/gortexa/ai/v1")) {
		return errors.New("inconsistent or already migrated project manifest")
	}
	if !preview && out == "" {
		return errors.New("--out is required; migration never writes in place")
	}
	to, err := targetVersion(cmd, root, target)
	if err != nil {
		return err
	}
	var inventory bytes.Buffer
	args := []string{"ls-files", "-z", "--cached"}
	if fresh {
		args = append(args, "--others", "--exclude-standard")
	}
	if err := task(cmd, root, &inventory, "git", args...); err != nil {
		return err
	}
	cmd.Printf("Convert %s to %s@%s\n", module, layoutModule, to)
	cmd.Println("Review local forks first. These root packages are replaced in the new copy:", strings.Join(runtimeDirs, ", "))
	cmd.Println("Also excluded from the new copy:", strings.Join(runtimeInternals, ", "))
	cmd.Println("Preserve application code and proto names; regenerate gen/. Ignored files and Git history are not copied.")
	if legacy {
		cmd.Println("Flat v0.27 layout: map the annotation descriptor to the shared api module.")
	}
	if preview {
		return nil
	}

	dest, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		return errors.New("--out must not exist")
	}
	parent, err := resolveDir(filepath.Dir(dest))
	if err != nil {
		return err
	}
	src, err := resolveDir(root)
	if err != nil {
		return err
	}
	if parent == src || strings.HasPrefix(parent, src+string(os.PathSeparator)) {
		return errors.New("--out must be outside the source tree")
	}
	stage, err := os.MkdirTemp(parent, ".gortexa-migrate-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	for _, rel := range strings.Split(inventory.String(), "\x00") {
		if rel == "" {
			continue
		}
		if err := copyApplicationFile(root, stage, rel, module, legacy); err != nil {
			return fmt.Errorf("copy %q: %w", rel, err)
		}
	}
	m.FrameworkModule = true
	if err := writeManifest(stage, m); err != nil {
		return err
	}
	// Check the source contract before generating from the staged copy. In
	// particular, v0.27 retains its public RPC names and its proto source.
	for _, args := range [][]string{{"lint"}, {"breaking", "--against", src}, {"generate", "--exclude-path", "proto/gortexa"}} {
		if err := task(cmd, stage, cmd.OutOrStdout(), "buf", args...); err != nil {
			return err
		}
	}
	if err := checkGeneratedOutputs(stage, inventory.String(), legacy); err != nil {
		return err
	}
	for _, args := range [][]string{{"get", layoutModule + "@" + to}, {"mod", "tidy"}, {"build", "-o", os.DevNull, "./..."}} {
		if err := task(cmd, stage, cmd.OutOrStdout(), "go", args...); err != nil {
			return err
		}
	}
	got, err := selectedFramework(cmd, stage, "")
	if err != nil {
		return err
	}
	if got != to {
		return fmt.Errorf("resolved %s instead of %s", got, to)
	}
	if err := task(cmd, stage, cmd.OutOrStdout(), "git", "init", "-q", "-b", "main"); err != nil {
		return err
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		return errors.New("destination appeared during migration")
	}
	if err := os.Rename(stage, dest); err != nil {
		return err
	}
	cmd.Println("Built", dest, "— review local customisations and run gortexa check before cut-over.")
	return nil
}

func checkGeneratedOutputs(stage, inventory string, legacy bool) error {
	for rel := range strings.SplitSeq(inventory, "\x00") {
		if !strings.HasPrefix(rel, "gen/") {
			continue
		}
		// Only this v0.27 binding moves to the shared API module.
		if legacy && rel == "gen/gortexa/ai/v1/annotations.pb.go" {
			continue
		}
		if !fileExists(filepath.Join(stage, rel)) {
			return fmt.Errorf("generated output %q would disappear; review it before migrating", rel)
		}
	}
	return nil
}

func copyApplicationFile(root, stage, rel, module string, legacy bool) error {
	if !filepath.IsLocal(rel) {
		return errors.New("invalid source path")
	}
	first, _, _ := strings.Cut(rel, "/")
	if first == "gen" || first == ".git" || rel == manifestFile || slices.Contains(runtimeDirs, first) {
		return nil
	}
	for _, path := range runtimeInternals {
		if strings.HasPrefix(rel, path) {
			return nil
		}
	}
	src, dst := filepath.Join(root, rel), filepath.Join(stage, rel)
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if filepath.IsAbs(target) || !filepath.IsLocal(filepath.Join(filepath.Dir(rel), target)) {
			return errors.New("external symlink")
		}
		return os.Symlink(target, dst)
	}
	if !info.Mode().IsRegular() {
		return errors.New("expected a regular file")
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	switch {
	case strings.HasSuffix(rel, ".go") && !strings.HasPrefix(rel, "tools/"):
		data, err = moduleImports(data, module)
		if err != nil {
			return err
		}
	case legacy && rel == "buf.gen.yaml":
		// protoc-gen-go's import mapping avoids rewriting source contracts.
		const paths = "    opt: paths=source_relative"
		if !bytes.Contains(data, []byte(paths)) {
			return errors.New("custom Buf template; configure the annotation import manually")
		}
		data = bytes.Replace(data, []byte(paths), []byte("    opt:\n      - paths=source_relative\n      - Mgortexa/ai/v1/annotations.proto="+layoutModule+"/api/gen/gortexa/ai/v1"), 1)
	case legacy && rel == "Makefile":
		data = bytes.ReplaceAll(data, []byte("\tbuf generate\n"), []byte("\tbuf generate --exclude-path proto/gortexa\n"))
	}
	return os.WriteFile(dst, data, info.Mode().Perm())
}

// Only rewrite parsed import literals. Strings, comments, RPC names, generated
// bindings and packages with similar prefixes remain application-owned.
func moduleImports(data []byte, module string) ([]byte, error) {
	f, err := parser.ParseFile(token.NewFileSet(), "", data, parser.ImportsOnly)
	if err != nil {
		return nil, err
	}
	changed := false
	for _, imp := range slices.Backward(f.Imports) {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return nil, err
		}
		sub, found := strings.CutPrefix(path, module+"/")
		if !found {
			continue
		}
		if sub == "gen/gortexa/ai/v1" {
			sub = "api/" + sub
		} else if !slices.Contains(runtimeDirs, sub) && !slices.Contains(runtimeSubpackages, sub) {
			continue
		}
		changed = true
		data = slices.Replace(data, int(imp.Path.Pos())-1, int(imp.Path.End())-1, []byte(strconv.Quote(layoutModule+"/"+sub))...)
	}
	if changed {
		// Older scaffolds put the wiring marker between two import groups.
		data = bytes.Replace(data, []byte("\n\t// gortexa:import "), []byte("\n\n\t// gortexa:import "), 1)
		return format.Source(data)
	}
	return data, nil
}
