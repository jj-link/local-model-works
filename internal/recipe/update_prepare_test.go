package recipe

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jj-link/local-model-works/internal/db"
	"github.com/jj-link/local-model-works/internal/events"
)

const sameRevisionRemote = "https://github.com/lmw-fixtures/same-revision"

// sameRevisionCompiler compiles one fixed source like a maintained compiler:
// the version follows the previous saved version, the package carries compiler
// annotations, and args stands for the reviewed source edits it applies.
type sameRevisionCompiler struct{ args string }

func (c *sameRevisionCompiler) Lookup(RepositorySource, string) (RepositoryCompiler, bool) {
	return c, true
}

func (c *sameRevisionCompiler) Compile(_ context.Context, source RepositorySource, _ string, previous *RecipeDetail) (*PackResult, error) {
	version := "1.0.0"
	if previous != nil {
		parsed, err := Parse(previous.Manifest)
		if err != nil {
			return nil, err
		}
		var major, minor, patch int
		if _, err := fmt.Sscanf(parsed.Metadata.Version, "%d.%d.%d", &major, &minor, &patch); err != nil {
			return nil, err
		}
		version = fmt.Sprintf("%d.%d.%d", major, minor, patch+1)
	}
	document, err := YAMLOrJSON([]byte(fmt.Sprintf(`apiVersion: localmodelworks/v1alpha1
kind: Recipe
metadata:
  name: same-revision-demo
  version: %s
  description: Same-revision recompile fixture.
  license: Apache-2.0
  source:
    url: %s
    revision: "%s"
    path: .
compatibility:
  nodeCount: 1
artifacts: []
workloads:
  - image:
      reference: ghcr.io/localmodelworks/same-revision:1.0.0
      digest: sha256:2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a
    command: [/lmw/assets/serve.sh]
    args: [%s]
    resources: {pids: 64}
assets:
  - serve.sh
`, version, sameRevisionRemote, source.CommitSHA, c.args)))
	if err != nil {
		return nil, err
	}
	return PackManifest(document, map[string][]byte{"serve.sh": []byte("#!/bin/sh\nexec sleep 3600\n")}, map[string]string{
		"localmodelworks.repository.commit": source.CommitSHA,
		"localmodelworks.repository.tree":   source.TreeSHA,
	})
}

// TestCompileRepositoryUpdateRecompilesSameRevision proves that a compiler
// change is offered as an update while upstream stays at the installed
// revision, and that an unchanged compile stays Current even though the
// compiler bumps every version and the installed package has annotations.
func TestCompileRepositoryUpdateRecompilesSameRevision(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	ctx := context.Background()
	root := t.TempDir()
	upstream := filepath.Join(root, "upstream")
	git := func(args ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", upstream}, args...)...)
		command.Env = append(os.Environ(), "GIT_AUTHOR_NAME=lmw", "GIT_AUTHOR_EMAIL=lmw@example.invalid", "GIT_COMMITTER_NAME=lmw", "GIT_COMMITTER_EMAIL=lmw@example.invalid")
		out, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(upstream, 0o755); err != nil {
		t.Fatal(err)
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(upstream, "serve.sh"), []byte("upstream\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "fixture")
	commit, tree := git("rev-parse", "HEAD"), git("rev-parse", "HEAD^{tree}")
	// The clone of the GitHub remote reads the local fixture repository.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+upstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", sameRevisionRemote)

	database, err := db.Open(ctx, filepath.Join(root, "lmw.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	queries := db.New(database)
	validator, err := NewValidator()
	if err != nil {
		t.Fatal(err)
	}
	packageRoot := filepath.Join(root, "packages")
	t.Cleanup(func() { _ = RemovePackage(packageRoot) })
	service, err := New(database, queries, events.NewEventBus(queries), validator, filepath.Join(root, "catalog"), packageRoot)
	if err != nil {
		t.Fatal(err)
	}
	service.resolveGitHead = func(context.Context, string) (string, string, error) { return "main", commit, nil }
	compiler := &sameRevisionCompiler{args: "--flag=one"}
	service.SetRepositoryCompilerRegistry(compiler)

	source := RepositorySource{URL: sameRevisionRemote, Path: ".", CommitSHA: commit, TreeSHA: tree}
	installedPack, err := compiler.Compile(ctx, source, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := service.storeReviewedPack(ctx, installedPack, RecipeSource{Type: "git", Remote: sameRevisionRemote, Path: ".", Revision: commit, Tree: tree}, nil)
	if err != nil {
		t.Fatal(err)
	}
	repositoryID, _, _, err := RepositoryIdentity(Source{URL: sameRevisionRemote, Path: "."})
	if err != nil {
		t.Fatal(err)
	}

	unchanged, err := service.CompileRepositoryUpdate(ctx, repositoryID)
	if err != nil {
		t.Fatal(err)
	}
	if !unchanged.Current || unchanged.Digest != installed.Digest {
		t.Fatalf("unchanged compile = current %v digest %s, want current %s", unchanged.Current, unchanged.Digest, installed.Digest)
	}

	compiler.args = "--flag=two"
	changed, err := service.CompileRepositoryUpdate(ctx, repositoryID)
	if err != nil {
		t.Fatal(err)
	}
	if changed.Current || changed.Digest == installed.Digest || changed.PreviousDigest != installed.Digest {
		t.Fatalf("changed compile = current %v digest %s previous %s, want a candidate after %s", changed.Current, changed.Digest, changed.PreviousDigest, installed.Digest)
	}
	if args := changed.Manifest.Workloads[0].Args; len(args) != 1 || args[0] != "--flag=two" {
		t.Fatalf("candidate args = %v, want the new compiler output", args)
	}
	if changed.Manifest.Metadata.Version != "1.0.1" || !strings.EqualFold(changed.Manifest.Metadata.Source.Revision, commit) {
		t.Fatalf("candidate is %s at %s, want 1.0.1 at %s", changed.Manifest.Metadata.Version, changed.Manifest.Metadata.Source.Revision, commit)
	}
	saved, err := service.SaveRepositoryUpdate(ctx, changed)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Digest != changed.Digest {
		t.Fatalf("saved %s, want %s", saved.Digest, changed.Digest)
	}

	// The saved recompile is what the compiler produces now: no further update.
	again, err := service.CompileRepositoryUpdate(ctx, repositoryID)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Current || again.Digest != changed.Digest {
		t.Fatalf("after save = current %v digest %s, want current %s", again.Current, again.Digest, changed.Digest)
	}
}
