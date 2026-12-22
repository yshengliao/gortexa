package cli

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
)

func newRunCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "run [-- args...]",
		Short:              "Build and run the dev server (go run ./cmd/server)",
		DisableFlagParsing: true,
		RunE: func(_ *cobra.Command, args []string) error {
			root, _, err := findModuleRoot(mustGetwd())
			if err != nil {
				return err
			}
			// Ignore SIGINT/SIGTERM in the CLI while the server child runs. Ctrl-C
			// still reaches the child (same process group), which shuts down
			// gracefully; the CLI then waits for it and propagates its exit status,
			// instead of dying first and orphaning the server mid-shutdown.
			signal.Ignore(os.Interrupt, syscall.SIGTERM)
			// DisableFlagParsing hands cobra's "--" separator through verbatim, and
			// the server's flag.Parse would stop at it, ignoring every flag after.
			if len(args) > 0 && args[0] == "--" {
				args = args[1:]
			}
			return runCmd(root, "go", append([]string{"run", "./cmd/server"}, args...)...)
		},
	}
}

func newToolsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "tools", Short: "Manage the pinned dev toolchain (tools/go.mod directives)"}
	cmd.AddCommand(
		&cobra.Command{
			Use:   "install",
			Short: "Install all pinned tools into GOBIN (go -C tools install tool)",
			Args:  cobra.NoArgs,
			RunE: func(_ *cobra.Command, _ []string) error {
				root, _, err := findModuleRoot(mustGetwd())
				if err != nil {
					return err
				}
				return runCmd(root, "go", "-C", "tools", "install", "tool")
			},
		},
		&cobra.Command{
			Use:   "sync [tool@version ...]",
			Short: "Re-pin tool directives. With args, pins each tool@version; with no args, upgrades all pinned tools to their latest versions.",
			RunE: func(_ *cobra.Command, args []string) error {
				root, _, err := findModuleRoot(mustGetwd())
				if err != nil {
					return err
				}
				if len(args) == 0 {
					// No args: upgrade every declared tool to its latest version.
					return runCmd(root, "go", "-C", "tools", "get", "tool")
				}
				for _, a := range args {
					if err := runCmd(root, "go", "-C", "tools", "get", "-tool", a); err != nil {
						return err
					}
				}
				return nil
			},
		},
	)
	return cmd
}

func newSkillsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "skills", Short: "Manage AI-assist skills (.agents/skills)"}
	var copySkills bool
	install := &cobra.Command{
		Use:   "install",
		Short: "Expose shared skills to Claude Code",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			root, _, err := findModuleRoot(mustGetwd())
			if err != nil {
				return err
			}
			args := []string{"install-skills.sh"}
			if copySkills {
				args = append(args, "--copy")
			}
			return runCmd(root, "bash", args...)
		},
	}
	install.Flags().BoolVar(&copySkills, "copy", false, "Copy skills on filesystems without symlink support")
	cmd.AddCommand(install,
		&cobra.Command{
			Use:   "list",
			Short: "List bundled skills",
			Args:  cobra.NoArgs,
			RunE: func(_ *cobra.Command, _ []string) error {
				root, _, err := findModuleRoot(mustGetwd())
				if err != nil {
					return err
				}
				dir := filepath.Join(root, ".agents", "skills")
				entries, err := os.ReadDir(dir)
				if os.IsNotExist(err) {
					dir = filepath.Join(root, ".skills") // Older scaffolds.
					entries, err = os.ReadDir(dir)
				}
				if err != nil {
					return err
				}
				for _, e := range entries {
					if info, err := os.Stat(filepath.Join(dir, e.Name(), "SKILL.md")); err == nil && info.Mode().IsRegular() {
						fmt.Println("  " + e.Name())
					}
				}
				return nil
			},
		},
	)
	return cmd
}

func newDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check the dev environment (Go toolchain, proto tools on PATH)",
		Args:  cobra.NoArgs,
		RunE:  func(_ *cobra.Command, _ []string) error { return doctor() },
	}
}

func doctor() error {
	ok := true
	if out, err := exec.Command("go", "env", "GOVERSION").Output(); err == nil {
		ver := strings.TrimSpace(string(out))
		switch {
		case goMinorAtLeast(ver, 27):
			fmt.Printf("  [ok]      go: %s\n", ver)
		case goMinorAtLeast(ver, 21):
			fmt.Printf("  [ok]      go: %s (Go 1.27 is auto-downloaded via GOTOOLCHAIN)\n", ver)
		default:
			ok = false
			fmt.Printf("  [OLD]     go: %s — too old to auto-download Go 1.27; install Go >= 1.21 from https://go.dev/dl/\n", ver)
		}
	} else {
		ok = false
		fmt.Println("  [MISSING] go (install Go >= 1.27 from https://go.dev/dl/)")
	}
	for _, t := range []string{"buf", "protoc-gen-go", "protoc-gen-go-grpc", "protoc-gen-grpc-gateway", "protoc-gen-openapiv2", "sqlc", "govulncheck", "benchstat"} {
		if _, err := exec.LookPath(t); err == nil {
			fmt.Printf("  [ok]      %s\n", t)
		} else {
			ok = false
			fmt.Printf("  [MISSING] %s\n", t)
		}
	}
	// Report the project the command is standing in, when there is one. A
	// project scaffolded before v0.28 has no manifest, which is itself the
	// answer to "why is gen not namespacing my services".
	if root, _, err := findModuleRoot(mustGetwd()); err == nil {
		if m, found := readManifest(root); found && m.FrameworkModule {
			ns := m.ProtoNamespace
			if ns == "" {
				ns = "(flat)"
			}
			fmt.Printf("  [ok]      project: module %s, proto namespace %s, framework dependency in go.mod\n", m.ModulePath, ns)
		} else if found {
			fmt.Printf("  [ok]      project: module %s, proto namespace %s, scaffolded by gortexa %s\n",
				m.ModulePath, m.ProtoNamespace, m.CLIVersion)
		} else {
			fmt.Printf("  [info]    project: no %s — scaffolded before v0.28; `gen` keeps using the flat proto layout\n", manifestFile)
		}
	}
	if !ok {
		return fmt.Errorf("environment incomplete — run `gortexa tools install`")
	}
	fmt.Println("environment OK")
	return nil
}

// goMinorAtLeast reports whether a GOVERSION string like "go1.27.0" is at
// least go1.<minor>. Strings it cannot parse (devel builds, a future go2)
// return true: doctor must not block on version formats it cannot read.
func goMinorAtLeast(ver string, minor int) bool {
	rest, found := strings.CutPrefix(ver, "go1.")
	if !found {
		return true
	}
	numEnd := len(rest)
	for i, r := range rest {
		if r < '0' || r > '9' {
			numEnd = i
			break
		}
	}
	n, err := strconv.Atoi(rest[:numEnd])
	if err != nil {
		return true
	}
	return n >= minor
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the gortexa CLI version",
		Args:  cobra.NoArgs,
		Run:   func(_ *cobra.Command, _ []string) { fmt.Println("gortexa", cliVersion()) },
	}
}
