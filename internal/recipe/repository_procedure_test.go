package recipe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jj-link/local-model-works/internal/db"
	"github.com/jj-link/local-model-works/internal/events"
)

const procedureRemote = "https://github.com/lmw-fixtures/procedures"

// procedureCompiler compiles every procedure of one source and records the
// repository sources it was given.
type procedureCompiler struct{ sources []RepositorySource }

func (c *procedureCompiler) Lookup(RepositorySource, string) (RepositoryCompiler, bool) {
	return c, true
}

func (c *procedureCompiler) Compile(_ context.Context, source RepositorySource, _ string, previous *RecipeDetail) (*PackResult, error) {
	c.sources = append(c.sources, source)
	version := "1.0.0"
	if previous != nil {
		version = "1.0.1"
	}
	name, procedure := "procedure-demo", ""
	if source.Procedure != "" {
		name += "-" + source.Procedure
		procedure = "\n    procedure: " + source.Procedure
	}
	document, err := YAMLOrJSON([]byte(fmt.Sprintf(`apiVersion: localmodelworks/v1alpha1
kind: Recipe
metadata:
  name: procedure-demo%s
  version: %s
  description: Procedure identity fixture.
  license: Apache-2.0
  source:
    url: %s
    revision: "%s"
    path: .%s
compatibility:
  nodeCount: 1
artifacts: []
workloads:
  - image:
      reference: ghcr.io/localmodelworks/procedure:1.0.0
      digest: sha256:2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a
    command: [/lmw/assets/serve.sh]
    args: [serve]
    resources: {pids: 64}
assets:
  - serve.sh
`, name, version, source.URL, source.CommitSHA, procedure)))
	if err != nil {
		return nil, err
	}
	return PackManifest(document, map[string][]byte{"serve.sh": []byte("#!/bin/sh\nexec sleep 3600\n")}, nil)
}

// TestAttachProcedureVersionKeepsSiblingRepositoryCurrent proves that a
// package of a second procedure in the same source directory attaches to its
// own repository and never becomes a version or the current of the first.
func TestAttachProcedureVersionKeepsSiblingRepositoryCurrent(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "lmw.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	queries := db.New(database)
	const remote = "https://github.com/MiaAI-Lab/GLM-5.3-Flash-DGX-Sparks-1104"
	tp2Digest := createProcedureRecipe(t, ctx, queries, "glm-tp2", strings.Repeat("a", 40), remote, "")
	tp2ID, _, _, err := RepositoryIdentity(Source{URL: remote, Path: "."})
	if err != nil {
		t.Fatal(err)
	}
	tp4Digest := createProcedureRecipe(t, ctx, queries, "glm-tp4", strings.Repeat("b", 40), remote, "tp4")
	tp4ID, _, _, err := RepositoryIdentity(Source{URL: remote, Path: ".", Procedure: "tp4"})
	if err != nil {
		t.Fatal(err)
	}
	if tp4ID == tp2ID || !strings.HasPrefix(tp4ID, tp2ID+"-") {
		t.Fatalf("tp4 identity %q must extend, not equal, the procedure-less %q", tp4ID, tp2ID)
	}
	tp2, err := queries.GetRecipeRepository(ctx, tp2ID)
	if err != nil {
		t.Fatal(err)
	}
	if tp2.CurrentDigest.String != tp2Digest || tp2.Procedure != "" {
		t.Fatalf("tp2 repository current = %q procedure %q, want %q without procedure", tp2.CurrentDigest.String, tp2.Procedure, tp2Digest)
	}
	versions, err := queries.ListRecipeRepositoryVersions(ctx, tp2ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0].RecipeDigest != tp2Digest {
		t.Fatalf("tp2 repository versions = %+v, want only %s", versions, tp2Digest)
	}
	tp4, err := queries.GetRecipeRepository(ctx, tp4ID)
	if err != nil {
		t.Fatal(err)
	}
	if tp4.CurrentDigest.String != tp4Digest || tp4.Procedure != "tp4" {
		t.Fatalf("tp4 repository current = %q procedure %q, want %q procedure tp4", tp4.CurrentDigest.String, tp4.Procedure, tp4Digest)
	}
}

func createProcedureRecipe(t *testing.T, ctx context.Context, queries *db.Queries, name, revision, remote, procedure string) string {
	t.Helper()
	manifest := &Manifest{
		APIVersion: APIVersion,
		Kind:       "Recipe",
		Metadata: Metadata{
			Name: name, Version: "1.0.0", Description: "procedure fixture", License: "MIT",
			Source: &Source{URL: remote, Revision: revision, Path: ".", Procedure: procedure},
		},
		Artifacts: []Artifact{},
		Workloads: []Workload{},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(name))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if err := queries.CreateRecipe(ctx, db.CreateRecipeParams{
		Digest: digest, Name: name, Version: "1.0.0", Source: `{"type":"local","path":"fixture"}`,
		Manifest: string(manifestJSON),
	}); err != nil {
		t.Fatal(err)
	}
	row, err := queries.GetRecipe(ctx, digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := attachRepositoryVersion(ctx, queries, manifest, digest, "", row.InstalledAt, "HEAD"); err != nil {
		t.Fatal(err)
	}
	return digest
}

// TestGitImportAndUpdateCarryProcedure proves a git import with a procedure
// compiles and saves under the procedure's identity, and that repository
// updates compile with that same procedure.
func TestGitImportAndUpdateCarryProcedure(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(upstream, "start.sh"), []byte("upstream\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "fixture")
	commit := git("rev-parse", "HEAD")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+upstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", procedureRemote)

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
	compiler := &procedureCompiler{}
	service.SetRepositoryCompilerRegistry(compiler)

	base, err := service.Import(ctx, RecipeSource{Type: "git", Remote: procedureRemote, Revision: commit})
	if err != nil {
		t.Fatal(err)
	}
	baseID, _, _, err := RepositoryIdentity(Source{URL: procedureRemote, Path: "."})
	if err != nil {
		t.Fatal(err)
	}
	imported, err := service.Import(ctx, RecipeSource{Type: "git", Remote: procedureRemote, Revision: commit, Procedure: "tp4"})
	if err != nil {
		t.Fatal(err)
	}
	tp4ID, _, _, err := RepositoryIdentity(Source{URL: procedureRemote, Path: ".", Procedure: "tp4"})
	if err != nil {
		t.Fatal(err)
	}
	if got := compiler.sources[len(compiler.sources)-1]; got.Procedure != "tp4" || got.RepositoryID != tp4ID {
		t.Fatalf("import compiled %+v, want procedure tp4 at %s", got, tp4ID)
	}
	for id, digest := range map[string]string{baseID: base.Digest, tp4ID: imported.Digest} {
		repository, err := queries.GetRecipeRepository(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if repository.CurrentDigest.String != digest {
			t.Fatalf("repository %s current = %s, want %s", id, repository.CurrentDigest.String, digest)
		}
	}
	if _, err := service.Import(ctx, RecipeSource{Type: "local", Path: root, Procedure: "tp4"}); err == nil {
		t.Fatal("a procedure was accepted for a non-git source")
	}

	if _, err := service.CompileRepositoryUpdate(ctx, tp4ID); err != nil {
		t.Fatal(err)
	}
	if len(compiler.sources) <= 2 {
		t.Fatal("the update did not compile the repository source")
	}
	for _, source := range compiler.sources[2:] {
		if source.Procedure != "tp4" || source.RepositoryID != tp4ID {
			t.Fatalf("update compiled %+v, want procedure tp4 at %s", source, tp4ID)
		}
	}
}
