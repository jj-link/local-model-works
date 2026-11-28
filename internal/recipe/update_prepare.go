package recipe

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/jj-link/local-model-works/internal/sourceconfig"
)

// RepositoryUpdateCandidate is a compiled upstream update that has not been
// saved. Previewing an update never writes the library; only SaveRepositoryUpdate
// stores and selects the candidate.
type RepositoryUpdateCandidate struct {
	RepositoryID   string
	PreviousDigest string
	Digest         string
	Manifest       *Manifest
	// Current is true when upstream has no newer revision: Digest is the
	// already-saved selection and there is nothing to store.
	Current bool
	packed  *PackResult
	source  RecipeSource
}

// CompileRepositoryUpdate checks upstream and compiles the successor package
// without contacting devices or writing the library. The selected saved
// manifest, not a shipped default, is the customization baseline.
//
// When upstream has not moved, the revision is still recompiled: a changed
// compiler (a new reviewed source edit) is an update of its own. The compiler
// that produced the saved package no longer exists, so the saved package is the
// baseline of that recompile and the new compiler output replaces it whole; a
// saved customization of the same revision is not carried. A recompile whose
// content equals the saved package, apart from the bumped version, is Current.
func (s *Service) CompileRepositoryUpdate(ctx context.Context, repositoryID string) (*RepositoryUpdateCandidate, error) {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	status, err := s.checkRepositoryUpdates(ctx, repositoryID, make(map[string]gitHead))
	if err != nil {
		return nil, err
	}
	if status.State == "error" {
		return nil, &PackError{Code: "recipe.update_check_failed", Message: status.Error}
	}
	if !sha40.MatchString(status.CandidateRevision) {
		return nil, &PackError{Code: "recipe.update_check_failed", Message: "upstream did not provide an immutable target revision"}
	}
	repository, err := s.q.GetRecipeRepository(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	previous, err := s.Get(ctx, repository.CurrentDigest.String)
	if err != nil {
		return nil, err
	}
	currentVersion, err := s.q.GetRecipeRepositoryVersionByDigest(ctx, previous.Digest)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(currentVersion.CommitSha, status.InstalledRevision) {
		return nil, &PackError{Code: "recipe.update_stale", Message: "saved source changed during the upstream check"}
	}
	sameRevision := strings.EqualFold(status.InstalledRevision, status.CandidateRevision)
	current := func() (*RepositoryUpdateCandidate, error) {
		manifest, err := Parse(previous.Manifest)
		if err != nil {
			return nil, err
		}
		return &RepositoryUpdateCandidate{
			RepositoryID: repositoryID, PreviousDigest: previous.Digest, Digest: previous.Digest,
			Manifest: manifest, Current: true,
		}, nil
	}
	if s.repositoryCompilers == nil {
		if sameRevision {
			return current()
		}
		return nil, &PackError{Code: RepositoryUnsupportedCode, Message: "no deterministic repository compiler is configured"}
	}
	if err := os.MkdirAll(s.packageRoot, 0o755); err != nil {
		return nil, err
	}
	checkout, err := os.MkdirTemp(s.packageRoot, ".update-source-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(checkout)
	if err := runGit(ctx, checkout, "clone", "--no-checkout", "--", repository.SourceUrl, checkout); err != nil {
		return nil, fmt.Errorf("update source checkout: %w", err)
	}
	compile := func(commit string, baseline *RecipeDetail) (*PackResult, string, error) {
		if err := runGit(ctx, checkout, "checkout", "--detach", "--force", commit); err != nil {
			return nil, "", err
		}
		actual, err := runGitOutput(ctx, checkout, "rev-parse", "HEAD")
		if err != nil || actual != commit {
			return nil, "", fmt.Errorf("update source revision mismatch: got %s, expected %s: %v", actual, commit, err)
		}
		tree, err := runGitOutput(ctx, checkout, "rev-parse", "HEAD^{tree}")
		if err != nil {
			return nil, "", err
		}
		source := RepositorySource{RepositoryID: repositoryID, URL: repository.SourceUrl, Path: repository.SourcePath, Procedure: repository.Procedure, CommitSHA: commit, TreeSHA: tree}
		compiler, ok := s.repositoryCompilers.Lookup(source, checkout)
		if !ok {
			return nil, "", &PackError{Code: RepositoryUnsupportedCode, Message: "the source has no native recipe bundle or supported deterministic compiler"}
		}
		packed, err := compiler.Compile(ctx, source, checkout, baseline)
		return packed, tree, err
	}
	saved, err := ReadLayout(filepath.Join(s.packageRoot, strings.TrimPrefix(previous.Digest, "sha256:")))
	if err != nil {
		return nil, err
	}
	base := saved
	if !sameRevision {
		if base, _, err = compile(status.InstalledRevision, nil); err != nil {
			return nil, fmt.Errorf("saved source baseline: %w", err)
		}
	}
	target, tree, err := compile(status.CandidateRevision, &previous)
	var unsupported *PackError
	if sameRevision && errors.As(err, &unsupported) && unsupported.Code == RepositoryUnsupportedCode {
		return current()
	}
	if err != nil {
		return nil, err
	}
	var savedDocument, recordDocument any
	if err := json.Unmarshal(saved.ConfigJSON, &savedDocument); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(previous.Manifest, &recordDocument); err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(savedDocument, recordDocument) {
		return nil, &PackError{Code: "recipe.update_stale", Message: "saved recipe manifest differs from its immutable package"}
	}
	packed, err := preserveSavedPackage(ctx, checkout, base, saved, target)
	if err != nil {
		return nil, err
	}
	if sameRevision {
		unchanged, err := samePackageContent(packed, saved)
		if err != nil {
			return nil, err
		}
		if unchanged {
			return current()
		}
	}
	manifest, vds, err := s.validator.ValidateStrict(packed.ConfigJSON)
	if err != nil {
		return nil, err
	}
	for _, d := range vds {
		if d.Severity == "error" {
			return nil, fmt.Errorf("recipe validation: %s", d.Message)
		}
	}
	return &RepositoryUpdateCandidate{
		RepositoryID: repositoryID, PreviousDigest: previous.Digest, Digest: packed.ManifestDigest,
		Manifest: manifest, packed: packed,
		source: RecipeSource{Type: "git", Remote: repository.SourceUrl, Path: repository.SourcePath, Procedure: repository.Procedure,
			Revision: status.CandidateRevision, Tree: tree, TrackingRef: repository.TrackingRef},
	}, nil
}

// samePackageContent reports whether a same-revision recompile reproduces the
// saved package. The compiler bumps the version of every recompile, and an
// installed package carries compiler annotations that a re-packed update does
// not, so neither the version nor the digest decides it: the manifest without
// its version and the asset bytes do.
func samePackageContent(compiled, saved *PackResult) (bool, error) {
	documents := [2]map[string]any{}
	for i, raw := range [][]byte{compiled.ConfigJSON, saved.ConfigJSON} {
		if err := json.Unmarshal(raw, &documents[i]); err != nil {
			return false, err
		}
		if metadata, ok := documents[i]["metadata"].(map[string]any); ok {
			delete(metadata, "version")
		}
	}
	if !reflect.DeepEqual(documents[0], documents[1]) {
		return false, nil
	}
	compiledAssets, err := updatePackageAssets(compiled)
	if err != nil {
		return false, err
	}
	savedAssets, err := updatePackageAssets(saved)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(compiledAssets, savedAssets), nil
}

// SaveRepositoryUpdate stores the compiled candidate and selects it as the
// repository's current version through the compare-and-select transaction.
// It fails as stale if another version was selected after compilation.
func (s *Service) SaveRepositoryUpdate(ctx context.Context, candidate *RepositoryUpdateCandidate) (Recipe, error) {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	if candidate.Current {
		repository, err := s.q.GetRecipeRepository(ctx, candidate.RepositoryID)
		if err != nil {
			return Recipe{}, err
		}
		if repository.CurrentDigest.String != candidate.Digest {
			return Recipe{}, &PackError{Code: "recipe.update_stale", Message: "the saved recipe changed; review the current version before saving"}
		}
		detail, err := s.Get(ctx, candidate.Digest)
		if err != nil {
			return Recipe{}, err
		}
		return detail.Recipe, nil
	}
	return s.storeReviewedPack(ctx, candidate.packed, candidate.source,
		&reviewedSelection{repositoryID: candidate.RepositoryID, expectedDigest: candidate.PreviousDigest})
}

// preserveSavedValue reapplies only saved differences from the original source.
// Explicit local values win conflicts; unchanged fields follow the new source.
func preserveSavedValue(ctx context.Context, staging string, base, saved, target any) (any, error) {
	if reflect.DeepEqual(base, saved) {
		return target, nil
	}
	baseMap, baseOK := base.(map[string]any)
	savedMap, savedOK := saved.(map[string]any)
	targetMap, targetOK := target.(map[string]any)
	if baseOK && savedOK && targetOK {
		for key, baseValue := range baseMap {
			savedValue, exists := savedMap[key]
			if !exists {
				delete(targetMap, key)
				continue
			}
			if !reflect.DeepEqual(baseValue, savedValue) {
				value, err := preserveSavedValue(ctx, staging, baseValue, savedValue, targetMap[key])
				if err != nil {
					return nil, err
				}
				targetMap[key] = value
			}
		}
		for key, savedValue := range savedMap {
			if _, exists := baseMap[key]; !exists {
				targetMap[key] = savedValue
			}
		}
		return targetMap, nil
	}
	baseArray, baseOK := base.([]any)
	savedArray, savedOK := saved.([]any)
	targetArray, targetOK := target.([]any)
	if baseOK && savedOK && targetOK {
		// Named recipe entries retain their identity when upstream inserts or
		// reorders parameters, artifacts, variants, or source files.
		for _, key := range []string{"name", "path"} {
			indexes := [3]map[string]any{}
			valid := true
			for i, values := range [][]any{baseArray, savedArray, targetArray} {
				indexes[i] = make(map[string]any, len(values))
				for _, value := range values {
					entry, ok := value.(map[string]any)
					name, named := entry[key].(string)
					if !ok || !named || name == "" {
						valid = false
						break
					}
					if _, duplicate := indexes[i][name]; duplicate {
						valid = false
						break
					}
					indexes[i][name] = value
				}
			}
			if !valid {
				continue
			}
			merged, err := preserveSavedValue(ctx, staging, indexes[0], indexes[1], indexes[2])
			if err != nil {
				return nil, err
			}
			remaining := merged.(map[string]any)
			result := make([]any, 0, len(remaining))
			for _, values := range [][]any{targetArray, savedArray} {
				for _, value := range values {
					name := value.(map[string]any)[key].(string)
					if entry, exists := remaining[name]; exists {
						result = append(result, entry)
						delete(remaining, name)
					}
				}
			}
			return result, nil
		}
		if len(baseArray) == len(savedArray) && len(baseArray) == len(targetArray) {
			for index := range baseArray {
				value, err := preserveSavedValue(ctx, staging, baseArray[index], savedArray[index], targetArray[index])
				if err != nil {
					return nil, err
				}
				targetArray[index] = value
			}
			return targetArray, nil
		}
		var encoded [3][]byte
		for i, values := range [][]any{baseArray, savedArray, targetArray} {
			for _, value := range values {
				line, err := json.Marshal(value)
				if err != nil {
					return nil, err
				}
				encoded[i] = append(encoded[i], line...)
				encoded[i] = append(encoded[i], '\n')
			}
		}
		merged, err := sourceconfig.MergeLocalChanges(ctx, staging, encoded[0], encoded[1], encoded[2])
		if err != nil {
			return nil, fmt.Errorf("preserve saved recipe entries: %w", err)
		}
		result := make([]any, 0)
		decoder := json.NewDecoder(bytes.NewReader(merged))
		for {
			var value any
			if err := decoder.Decode(&value); err == io.EOF {
				return result, nil
			} else if err != nil {
				return nil, err
			}
			result = append(result, value)
		}
	}
	return saved, nil
}

func preserveSavedPackage(ctx context.Context, staging string, base, saved, target *PackResult) (*PackResult, error) {
	var baseDoc, savedDoc, targetDoc map[string]any
	for _, input := range []struct {
		raw []byte
		out *map[string]any
	}{
		{base.ConfigJSON, &baseDoc}, {saved.ConfigJSON, &savedDoc}, {target.ConfigJSON, &targetDoc},
	} {
		if err := json.Unmarshal(input.raw, input.out); err != nil {
			return nil, err
		}
	}
	// Provenance, version and the authored description belong to the newly
	// compiled immutable source. A description that differs only because the
	// recipe text changed must not be kept as a saved customization.
	targetMetadata, ok := targetDoc["metadata"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("compiled recipe has no metadata")
	}
	source, err := json.Marshal(targetMetadata["source"])
	if err != nil {
		return nil, err
	}
	version := targetMetadata["version"]
	description, hasDescription := targetMetadata["description"]
	value, err := preserveSavedValue(ctx, staging, baseDoc, savedDoc, targetDoc)
	if err != nil {
		return nil, err
	}
	merged := value.(map[string]any)
	metadata, ok := merged["metadata"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("saved recipe has no metadata")
	}
	var immutableSource any
	if err := json.Unmarshal(source, &immutableSource); err != nil {
		return nil, err
	}
	metadata["source"], metadata["version"] = immutableSource, version
	if hasDescription {
		metadata["description"] = description
	} else {
		delete(metadata, "description")
	}
	document, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	baseAssets, err := updatePackageAssets(base)
	if err != nil {
		return nil, err
	}
	savedAssets, err := updatePackageAssets(saved)
	if err != nil {
		return nil, err
	}
	targetAssets, err := updatePackageAssets(target)
	if err != nil {
		return nil, err
	}
	for name, content := range baseAssets {
		local, exists := savedAssets[name]
		if !exists {
			delete(targetAssets, name)
		} else if !bytes.Equal(content, local) {
			merged, err := sourceconfig.MergeLocalChanges(ctx, staging, content, local, targetAssets[name])
			if err != nil {
				return nil, fmt.Errorf("preserve saved asset %s: %w", name, err)
			}
			targetAssets[name] = merged
		}
	}
	for name, content := range savedAssets {
		if _, exists := baseAssets[name]; !exists {
			targetAssets[name] = content
		}
	}
	manifest, err := Parse(document)
	if err != nil {
		return nil, err
	}
	assets := make(map[string][]byte, len(manifest.Assets))
	for _, name := range manifest.Assets {
		content, exists := targetAssets[name]
		if !exists {
			return nil, fmt.Errorf("saved recipe asset %s is unavailable in updated package", name)
		}
		assets[name] = content
	}
	return PackManifest(document, assets, nil)
}

func updatePackageAssets(packed *PackResult) (map[string][]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(packed.layerBytes))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	archive := tar.NewReader(reader)
	assets := map[string][]byte{}
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return assets, nil
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		content, err := io.ReadAll(io.LimitReader(archive, MaxAssetFileBytes+1))
		if err != nil {
			return nil, err
		}
		if len(content) > MaxAssetFileBytes {
			return nil, fmt.Errorf("recipe asset exceeds package size limit")
		}
		assets[header.Name] = content
	}
}
