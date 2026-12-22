package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCreateProjectRejectsOptionLikeRepoRef(t *testing.T) {
	// A --repo/--ref that git would parse as a flag (argument injection) must be
	// refused before any git invocation. dest is inside t.TempDir so a regression
	// that reached the clone would be visible, not silently network-dependent.
	dest := filepath.Join(t.TempDir(), "proj")
	cases := []struct {
		name, repo, ref string
	}{
		{"option-like repo", "--upload-pack=touch /tmp/x", "main"},
		{"option-like ref", "https://example.com/x", "--foo"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := createProject(dest, "github.com/example/proj", c.repo, c.ref)
			if err == nil {
				t.Fatal("createProject accepted an option-like repo/ref")
			}
			if _, statErr := os.Stat(dest); statErr == nil {
				t.Fatal("clone ran despite the rejected argument")
			}
		})
	}
}

func TestRewriteModulePath_IssueURLs(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "test.md")
	content := "Visit https://github.com/yshengliao/gortexa/issues for help."
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rewriteModulePath(root, "github.com/yshengliao/gortexa", "example.com/demo"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "Visit https://github.com/yshengliao/gortexa/issues for help." {
		t.Errorf("expected URL to NOT be rewritten, got %q", string(b))
	}
}

// TestRewriteModulePath_RewritesBareModuleButPreservesURL guards both directions
// of the https mask at once: the bare module path (go.mod directive, import paths)
// must still be rewritten, while an https:// link to the upstream repo must be
// preserved. A too-broad mask would fail the first assertion; a missing mask the
// second.
func TestRewriteModulePath_RewritesBareModuleButPreservesURL(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "mixed.go")
	content := "module github.com/yshengliao/gortexa\n" +
		"import \"github.com/yshengliao/gortexa/internal/logic\"\n" +
		"// docs: https://github.com/yshengliao/gortexa\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rewriteModulePath(root, "github.com/yshengliao/gortexa", "example.com/demo"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "module example.com/demo\n" +
		"import \"example.com/demo/internal/logic\"\n" +
		"// docs: https://github.com/yshengliao/gortexa\n"
	if string(b) != want {
		t.Errorf("module path should rewrite while the URL is preserved\n got: %q\nwant: %q", string(b), want)
	}
}

// TestRewriteModulePath_PreservesAPISubmodule guards the api mask. The upstream
// /api submodule owns gortexa/ai/v1/annotations.proto and its Go bindings, and a
// generated project depends on it rather than regenerating its own copy.
// protobuf's global registry is keyed on the proto file path, so retargeting
// that import at the project's own module would link two copies of the same
// descriptor and panic at init. The bare module path around it must still be
// rewritten, and the https:// mask must keep working alongside it.
//
// The mask matches on a module-path boundary, not a bare substring: a sibling
// package whose name merely starts with "api" belongs to the project like any
// other and must be retargeted, or the project fails to compile against a path
// its own module does not provide.
func TestRewriteModulePath_PreservesAPISubmodule(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "mixed.go")
	content := "module github.com/yshengliao/gortexa\n" +
		"import (\n" +
		"\taiv1 \"github.com/yshengliao/gortexa/api/gen/gortexa/ai/v1\"\n" +
		"\tapiutil \"github.com/yshengliao/gortexa/apiutil\"\n" +
		"\tlogic \"github.com/yshengliao/gortexa/internal/logic\"\n" +
		")\n" +
		"// require github.com/yshengliao/gortexa/api v0.28.0\n" +
		"// The bindings live in github.com/yshengliao/gortexa/api.\n" +
		"// docs: https://github.com/yshengliao/gortexa/api\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rewriteModulePath(root, "github.com/yshengliao/gortexa", "example.com/demo"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "module example.com/demo\n" +
		"import (\n" +
		"\taiv1 \"github.com/yshengliao/gortexa/api/gen/gortexa/ai/v1\"\n" +
		"\tapiutil \"example.com/demo/apiutil\"\n" +
		"\tlogic \"example.com/demo/internal/logic\"\n" +
		")\n" +
		"// require github.com/yshengliao/gortexa/api v0.28.0\n" +
		"// The bindings live in github.com/yshengliao/gortexa/api.\n" +
		"// docs: https://github.com/yshengliao/gortexa/api\n"
	if string(b) != want {
		t.Errorf("api submodule import must survive the rewrite\n got: %q\nwant: %q", string(b), want)
	}
}

func TestRedisTestModuleFollowsScaffoldMajor(t *testing.T) {
	for _, tc := range []struct{ module, version string }{{"example.org/app", "v0.0.0"}, {"example.org/app/v2", "v2.0.0"}, {"example.org/app/v10", "v10.0.0"}} {
		root := t.TempDir()
		name := filepath.Join(root, "go.mod")
		content := func(module, version string) string {
			return "module " + module + "/" + redisTests + "\n\nrequire " + module + " " + version + "\nreplace " + module + " => ../../..\n"
		}
		if err := os.WriteFile(name, []byte(content(layoutModule, "v0.0.0")), 0600); err != nil {
			t.Fatal(err)
		}
		if err := rewriteModulePath(root, layoutModule, tc.module); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(name)
		if err != nil || string(data) != content(tc.module, tc.version) {
			t.Fatalf("unexpected Redis test module: %s %v", data, err)
		}
	}
}
