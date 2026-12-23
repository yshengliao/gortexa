package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func invokeCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := newRootCmd()
	var out bytes.Buffer
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.Execute()
	return out.String(), err
}

func TestValidateConfigCLI(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GORTEXA_CONFIG", "")
	t.Setenv("GORTEXA_AUTH__JWT_SECRET", "")
	if err := os.Unsetenv("GORTEXA_AUTH__JWT_SECRET"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GORTEXA_AUTH__ISSUER", "fixture")
	for _, tc := range []struct {
		data            string
		external, valid bool
	}{
		{"server: {addr: ':8000'}", true, true},
		{"server: {addr: ':8000'}", false, false},
		{"server: {max_header_bytes: -1}", true, false},
		{"server: {max_header_bytes: PRIVATE_VALUE}", true, false},
		{"auth: {jwt_secret: PRIVATE_VALUE}", true, false},
		{"cache: {tls: {server_name: PRIVATE_VALUE}}", true, false},
	} {
		writeFixture(t, "test.yaml", tc.data)
		args := []string{"config", "validate", "--file", "test.yaml"}
		if tc.external {
			args = append(args, "--external-auth")
		}
		out, err := invokeCLI(t, args...)
		if (err == nil) != tc.valid {
			t.Errorf("valid=%v, error=%v", tc.valid, err)
		}
		if err != nil {
			out += err.Error()
		}
		if strings.Contains(out, "PRIVATE_VALUE") {
			t.Fatal("configuration contents leaked")
		}
	}
	if _, err := invokeCLI(t, "config", "validate", "--file", "absent.yaml", "--external-auth"); err == nil {
		t.Fatal("explicit missing file accepted")
	}
}

func TestMaintenanceRefusals(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeFixture(t, filepath.Join(root, "go.mod"), "module example.org/app\n\ngo 1.27.0\n")
	for _, args := range [][]string{
		{"update", "--to", "main", "--dry-run"}, {"upgrade", "--to", "v0.28.12", "--dry-run"},
		{"migrate", "--out", "elsewhere"}, {"bench", "--count", "0"}, {"bench", "--scenario", "missing"},
		{"bench", "--compare", "--upload-pack=oops"}, {"config", "validate", "--file", "missing.yaml"},
	} {
		if _, err := invokeCLI(t, args...); err == nil {
			t.Errorf("unexpected success: %v", args)
		}
	}
	if _, err := os.Stat("elsewhere"); !os.IsNotExist(err) {
		t.Fatal("unexpected output")
	}
}

func TestUpgradeWithoutGo(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.org/shop\n")
	// A checkout with neither go nor git must diagnose the toolchain first.
	if err := os.Mkdir(".git", 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := invokeCLI(t, "upgrade", "--dry-run"); err == nil || err.Error() != "go toolchain not found on PATH" {
		t.Fatalf("unexpected toolchain diagnostic: %v", err)
	}
}

func TestUpgradeMissingSibling(t *testing.T) {
	root := filepath.Join(t.TempDir(), "shop")
	const mod = `module example.org/shop

go 1.27.0

require (
	github.com/yshengliao/gortexa v0.29.9
	example.org/extra v0.0.0
)

replace (
	example.org/extra => "../shared source"
)
`
	writeFixture(t, filepath.Join(root, "go.mod"), mod)
	t.Chdir(root)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	writeFixture(t, "shop.go", "package shop\nimport _ \"example.org/extra\"\n")
	for _, exists := range []bool{false, true} {
		if exists {
			writeFixture(t, "../shared source/go.mod", "module example.org/extra\n")
		}
		// An unavailable target keeps the failure offline even when the sibling exists.
		_, err := invokeCLI(t, "upgrade", "--dry-run", "--to", "v0.0.999999")
		if err == nil || strings.Contains(err.Error(), "sibling") == exists {
			t.Fatalf("sibling exists=%v: %v", exists, err)
		}
		if data, err := os.ReadFile("go.mod"); err != nil || string(data) != mod {
			t.Fatalf("changed module: %q, %v", data, err)
		}
		if _, err := os.Stat("go.sum"); !os.IsNotExist(err) {
			t.Fatal("created go.sum")
		}
	}
}

func TestUpgradeStaging(t *testing.T) {
	for _, mode := range []string{"preview", "build-error", "test-error", "wrong-version", "concurrent-edit", "apply"} {
		t.Run(mode, func(t *testing.T) {
			root, bin := t.TempDir(), t.TempDir()
			t.Chdir(root)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CASE", mode)
			const original = "module example.org/shop\nrequire " + layoutModule + " v0.28.11\n"
			writeFixture(t, "go.mod", original)
			writeFixture(t, "go.sum", "old")
			writeScript(t, bin, "go", `set -eu
test "$GOWORK" = off
test "$GOFLAGS" = -mod=readonly
case "$1" in
list)
    v=v0.28.11
    case "$4" in -modfile=*) if [ "$CASE" != wrong-version ]; then v=v0.28.12; fi;; esac
    printf '{"Version":"%s"}' "$v";;
get)
    mod=${2#-modfile=}
    test "$mod" != go.mod
    printf 'new' > "$mod"
    printf 'sum' > "${mod%.mod}.sum";;
mod)
    case "$2" in
    tidy) ;;
    edit) printf '{"Require":[{"Path":"example.org/lib"}]}';;
    *) exit 4;;
    esac;;
test)
    test "$2" = -c
    case "$3" in -modfile=*) ;; *) exit 5;; esac
    test "$4" = -o
    test "$5" = /dev/null
    if [ "$CASE" = test-error ]; then exit 1; fi;;
build)
    test "$3" = -o
    test "$4" = /dev/null
    if [ "$CASE" = build-error ]; then exit 1; fi
    if [ "$CASE" = concurrent-edit ]; then printf 'manual' > go.mod; fi;;
*) exit 2;;
esac`)
			args := []string{"upgrade", "--to", "v0.28.12"}
			if mode == "preview" {
				args = append(args, "--dry-run")
			}
			out, err := invokeCLI(t, args...)
			if (err == nil) != (mode == "apply" || mode == "preview") {
				t.Fatalf("%v: %s", err, out)
			}
			mod, sum := original, "old"
			switch mode {
			case "apply":
				mod, sum = "new", "sum"
			case "concurrent-edit":
				mod = "manual"
			}
			for name, want := range map[string]string{"go.mod": mod, "go.sum": sum} {
				got, err := os.ReadFile(name)
				if err != nil || string(got) != want {
					t.Fatalf("%s: %q, %v", name, got, err)
				}
			}
			if debris, err := filepath.Glob(".gortexa-upgrade-*"); err != nil || len(debris) != 0 {
				t.Fatalf("temporary files: %v %v", debris, err)
			}
		})
	}
}

func TestMigrationChecksRelocatedBinding(t *testing.T) {
	stage := t.TempDir()
	const annotation = "gen/gortexa/ai/v1/annotations.pb.go\x00"
	if err := checkGeneratedOutputs(stage, annotation, true); err != nil {
		t.Fatal(err)
	}
	if err := checkGeneratedOutputs(stage, annotation, false); err == nil {
		t.Fatal("non-legacy migration ignored a missing output")
	}
	for _, name := range []string{"gen/gortexa/ai/v1/custom.pb.go", "gen/shop/v1/annotations.pb.go"} {
		if err := checkGeneratedOutputs(stage, annotation+name+"\x00", true); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("missing output %s: %v", name, err)
		}
	}
}

func TestMigrationBoundaries(t *testing.T) {
	const mod = "example.org/shop"
	src, dst := t.TempDir(), t.TempDir()
	writeFixture(t, filepath.Join(src, "app.go"), `package app
import (
    k "example.org/shop/kernel"
    "example.org/shop/gen/gortexa/ai/v1"
    "example.org/shop/kerneltools"
    "example.org/shop/httpmw/signature"
    "example.org/shop/httpmw/signature/pgreplay"
    "example.org/shop/httpmw/idempotency"
    "example.org/shop/httpmw/idempotency/pgstore"
    "example.org/shop/httpmw/other"
    "example.org/shop/storage/pghealth"
    "example.org/shop/storage/pglock"
    "example.org/shop/storage/pglocklocal"
    "example.org/shop/config/envload"
    "example.org/shop/storage/outbox"
    "example.org/shop/testutil/pgtest"
    "example.org/shop/testutil/commandtest"
    "example.org/shop/testutil/other"
    "example.org/shop/observability/sli"
    "example.org/shop/observability/audit"
    "example.org/shop/observability/slim"
    "example.org/shop/config/envloader"
)
// example.org/shop/kernel
const path = "example.org/shop/kernel"
`)
	if err := copyApplicationFile(src, dst, "app.go", mod, true); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "app.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`k "` + layoutModule + `/kernel"`, layoutModule + "/api/gen/gortexa/ai/v1", mod + "/kerneltools",
		layoutModule + "/httpmw/signature", layoutModule + "/httpmw/signature/pgreplay", layoutModule + "/httpmw/idempotency\"", layoutModule + "/httpmw/idempotency/pgstore", mod + "/httpmw/other",
		layoutModule + "/storage/pghealth", layoutModule + "/storage/pglock", mod + "/storage/pglocklocal",
		layoutModule + "/storage/outbox", layoutModule + "/testutil/pgtest", layoutModule + "/testutil/commandtest", mod + "/testutil/other",
		layoutModule + "/observability/sli", layoutModule + "/observability/audit", mod + "/observability/slim",
		layoutModule + "/config/envload", mod + "/config/envloader", "// " + mod + "/kernel", `const path = "example.org/shop/kernel"`} {
		if !bytes.Contains(got, []byte(s)) {
			t.Fatalf("lost %s in %s", s, got)
		}
	}
	if err := os.Symlink("../outside", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../outside", "link"} {
		if err := copyApplicationFile(src, dst, path, mod, false); err == nil {
			t.Fatalf("unsafe path %s", path)
		}
	}
	for _, path := range []string{"gen/api.go", "kernel/app.go", "internal/resp/client.go"} {
		if err := copyApplicationFile(src, dst, path, mod, false); err != nil {
			t.Fatalf("expected to skip %s: %v", path, err)
		}
	}
}

func TestRegressionGate(t *testing.T) {
	for _, tc := range []struct {
		unit, row string
		pass      bool
	}{
		{"sec/op", "100,1%,110,1%,+10%,p=0.000 n=8", true},
		{"sec/op", "100,1%,111,1%,+11%,p=0.000 n=8", false},
		{"sec/op", "100,1%,120,1%,~,p=0.130 n=8", true},
		{"req/s", "100,1%,80,1%,-20%,p=0.000 n=8", false},
		{"req/s", "100,1%,120,1%,+20%,p=0.000 n=8+10", true},
		{"B/op", "0,0%,1,0%,?,p=0.000 n=8", false},
		{"allocs/op", "1,1%,1,1%,~,p=1.000 n=2+8", false},
		{"p99-us", "1,1%,,,,", false},
	} {
		err := checkRegression(","+tc.unit+",CI,"+tc.unit+",CI,vs base,P\nCase,"+tc.row+"\n", 10)
		if (err == nil) != tc.pass {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestMaintenanceFailuresPropagate(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeFixture(t, "go.mod", "module example.org/shop\n")
	writeScript(t, bin, "go", `echo "$@"; exit 3`)
	writeScript(t, bin, "govulncheck", `echo "$@"; exit 3`)
	for _, tc := range []struct{ args, want string }{
		{"audit --integration", "-scan=symbol -tags=integration -test ./..."},
		{"check", "mod tidy -diff"},
		{"outdated --json", "list -m -u -json all"},
	} {
		out, err := invokeCLI(t, strings.Fields(tc.args)...)
		if err == nil || !strings.Contains(out, tc.want) {
			t.Errorf("%s: %q, %v", tc.args, out, err)
		}
	}
}

func TestCLIUpdatePreservesCustomBinary(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOBIN", bin)
	writeScript(t, bin, "go", `case "$1" in
env) printf '{"GOBIN":"%s"}' "$GOBIN";;
install) printf 'replacement' > "$GOBIN/gortexa";;
*) exit 3;;
esac`)
	target := filepath.Join(bin, "gortexa")
	writeFixture(t, target, "my-build")
	args := []string{"update", "--to", "v0.28.12"}
	if _, err := invokeCLI(t, args...); err == nil {
		t.Fatal("overwrote a custom installation")
	}
	read := func(file, want string) {
		t.Helper()
		got, err := os.ReadFile(file)
		if err != nil || string(got) != want {
			t.Fatalf("%s: %s %v", file, got, err)
		}
	}
	read(target, "my-build")
	args = append(args, "--replace")
	if _, err := invokeCLI(t, args...); err != nil {
		t.Fatal(err)
	}
	read(target, "replacement")
	read(target+".previous", "my-build")
	if _, err := invokeCLI(t, args...); err == nil {
		t.Fatal("backup clobbered")
	}
	read(target+".previous", "my-build")
}

func TestUpgradeProtectsNestedModule(t *testing.T) {
	repo := t.TempDir()
	root := filepath.Join(repo, "services", "shop")
	writeFixture(t, filepath.Join(root, "go.mod"), "module example.org/shop\n")
	writeFixture(t, filepath.Join(root, "go.sum"), "original\n")
	gitRun(t, repo, "init", "-q")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-qm", "baseline")
	t.Chdir(root)
	t.Setenv("GOWORK", "off")
	cmd := newRootCmd()
	cmd.SetContext(t.Context())
	writeFixture(t, filepath.Join(repo, "go.mod"), "module example.org/unrelated\n")
	if err := checkConsumer(cmd, root); err != nil {
		t.Fatalf("unrelated changes blocked clean module: %v", err)
	}
	for _, name := range []string{"go.mod", "go.sum"} {
		writeFixture(t, name, "local edits\n")
		if name == "go.sum" {
			gitRun(t, root, "add", name)
		}
		if err := checkConsumer(cmd, root); err == nil || !strings.Contains(err.Error(), "local changes") {
			t.Errorf("missed local changes to %s: %v", name, err)
		}
		gitRun(t, root, "restore", "--staged", "--worktree", "--", name)
	}
}

func TestUpgradeProtectsWorkspace(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.org/tenant\n")
	writeFixture(t, "go.work", "go 1.27.0\nuse .\n")
	t.Setenv("GOWORK", "")
	if _, err := invokeCLI(t, "upgrade", "--to", "v0.28.12"); err == nil || !strings.Contains(err.Error(), "go.work") {
		t.Fatalf("ignored workspace: %v", err)
	}
}

func TestMigrationStopsBeforeDroppingCommittedCustomisations(t *testing.T) {
	root := setupFixtureProject(t)
	t.Chdir(root)
	writeFixture(t, "kernel/app.go", "package kernel")
	gitRun(t, root, "init", "-q")
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "commit", "-qm", "original scaffold")
	base, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, "kernel/app.go", "package kernel\nfunc Custom(){}")
	writeFixture(t, "auth/tenant.go", "package auth")
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "commit", "-qm", "tenant customisation")
	dst := filepath.Join(t.TempDir(), "app")
	out, err := invokeCLI(t, "migrate", "--baseline", strings.TrimSpace(string(base)), "--out", dst, "--to", "v0.28.12")
	if err == nil || !strings.Contains(out, "kernel/app.go") || !strings.Contains(out, "auth/tenant.go") {
		t.Fatalf("customisation missed: %q %v", out, err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("created an incomplete copy")
	}
	if !strings.Contains(readFile(t, "kernel/app.go"), "Custom") {
		t.Fatal("changed source")
	}
}

func TestUpgradeRejectsDroppedExtension(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeFixture(t, "go.mod", "module example.org/shop\nrequire example.org/custom v1.0.0\n")
	next := filepath.Join(root, "next.mod")
	writeFixture(t, next, "module example.org/shop\n")
	cmd := newRootCmd()
	cmd.SetContext(t.Context())
	if err := protectDirectRequirements(cmd, root, next); err == nil || !strings.Contains(err.Error(), "example.org/custom") {
		t.Fatalf("lost dependency: %v", err)
	}
}

func TestCheckBuildsFromModuleRoot(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/app\n\ngo 1.27.0\n")
	// Vet and test compilation can pass even when an executable has no entry point.
	writeFixture(t, filepath.Join(root, "main.go"), "package main\n")
	writeFixture(t, filepath.Join(root, "cmd/demo/main.go"), "package main\nfunc main() {}\n")
	t.Chdir(filepath.Join(root, "cmd/demo"))
	t.Setenv("GOPROXY", "off")
	out, err := invokeCLI(t, "check")
	if err == nil || !strings.Contains(out, "go build ") || !strings.Contains(out, "example.com/app") {
		t.Fatalf("expected a root build error, got %q, %v", out, err)
	}
}

func TestCheckVendoredConsumer(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=readonly")
	mod := "module example.com/app\n\ngo 1.27.0\n\nrequire example.com/lib v1.0.0\n\nreplace example.com/lib => ./lib\n"
	writeFixture(t, "go.mod", mod)
	writeFixture(t, "lib/go.mod", "module example.com/lib\n\ngo 1.27.0\n")
	writeFixture(t, "lib/lib.go", "package lib\n")
	writeFixture(t, "main.go", "package main\nimport _ \"example.com/lib\"\nfunc main() {}\n")
	writeFixture(t, "vendor/keep.txt", "custom")
	if out, err := invokeCLI(t, "upgrade", "--dry-run"); err == nil || !strings.Contains(err.Error(), "vendor") {
		t.Fatalf("upgrade with missing vendor manifest: %q, %v", out, err)
	}
	if out, err := invokeCLI(t, "check"); err == nil || !strings.Contains(out, "inconsistent vendoring") {
		t.Fatalf("missing vendor manifest: %q, %v", out, err)
	}
	if data, err := os.ReadFile("vendor/keep.txt"); err != nil || string(data) != "custom" {
		t.Fatal("vendor changed")
	}
	if out, err := exec.Command("go", "mod", "vendor").CombinedOutput(); err != nil {
		t.Fatalf("vendor fixture: %s, %v", out, err)
	}
	if out, err := invokeCLI(t, "check"); err != nil {
		t.Fatalf("valid vendor: %q, %v", out, err)
	}
	writeFixture(t, "go.mod", strings.Replace(mod, "v1.0.0", "v1.1.0", 1))
	if out, err := invokeCLI(t, "check"); err == nil || !strings.Contains(out, "inconsistent vendoring") {
		t.Fatalf("stale vendor manifest: %q, %v", out, err)
	}
}
