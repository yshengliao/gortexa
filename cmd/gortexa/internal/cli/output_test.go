package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBenchPreflightOutput(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFixture(t, "go.mod", "module example.org/check\n")
	writeFixture(t, "taken", "keep")
	// A missing comparison file distinguishes preflight from starting the work.
	for _, tc := range []struct {
		out  string
		want error
	}{
		{"taken", os.ErrExist}, {"missing/result", os.ErrNotExist}, {"free", os.ErrNotExist},
	} {
		_, err := invokeCLI(t, "bench", "--out", tc.out, "--compare", "no-baseline")
		var pe *os.PathError
		if !errors.Is(err, tc.want) || !errors.As(err, &pe) {
			t.Fatalf("%s: %v", tc.out, err)
		}
		if (pe.Path == "no-baseline") != (tc.out == "free") {
			t.Fatalf("%s: wrong failure order: %v", tc.out, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "taken")); err != nil || string(b) != "keep" {
		t.Fatalf("overwrote existing data: %v", err)
	}
	if _, err := os.Lstat("free"); !os.IsNotExist(err) {
		t.Fatalf("created output on failure: %v", err)
	}
}

func TestCreateReportsFinalDestination(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "shop")
	out, err := invokeCLI(t, "create", dest, "--repo", "file://"+setupLayoutRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "next: cd ") != 1 || !strings.Contains(out, "next: cd "+dest+" &&") {
		t.Fatalf("incorrect instructions: %q", out)
	}
}

// This local layout deliberately lacks the kernel needed by the migration.
// On that failure the intermediate layout must not be advertised as usable.
func TestCreateDoesNotAnnounceStagingLayout(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "shop")
	out, err := invokeCLI(t, "create", dest, "--repo", "file://"+setupLayoutRepo(t), "--ref", "main", "--framework-version", "v0.30.2")
	if err == nil || !strings.Contains(err.Error(), "expected a scaffold") {
		t.Fatalf("expected migration failure, got %v", err)
	}
	if strings.Contains(out, "next: cd ") || strings.Contains(out, "==> created") {
		t.Fatalf("advertised a temporary layout: %q", out)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("unexpected destination: %v", err)
	}
}
