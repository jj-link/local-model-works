package repositorycompiler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jj-link/local-model-works/internal/recipe"
	"github.com/jj-link/local-model-works/internal/sourceconfig"
)

const dsgb10Family = "deepseek-v41-flash-dsgb10-spark-tp4"

func dsgb10Source(t *testing.T) recipe.RepositorySource {
	t.Helper()
	id, _, _, err := recipe.RepositoryIdentity(recipe.Source{URL: DSGB10RepositoryURL, Path: DSGB10SourcePath})
	if err != nil {
		t.Fatal(err)
	}
	return recipe.RepositorySource{URL: DSGB10RepositoryURL, Path: DSGB10SourcePath, CommitSHA: "79e83a7462cd6cbad55f8abe1056ed5a49d80525", RepositoryID: id}
}

// The fixture mirrors the pinned source directory at 79e83a74; LICENSE and
// NOTICE come from the repository root.
func dsgb10Fixture(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("testdata", dsgb10Family, name))
}

// dsgb10LegacyFamily is the same procedure at the revision 2.2.0 was compiled
// from. Its server.rs has the 16-image layout.
const dsgb10LegacyFamily = "deepseek-v41-flash-dsgb10-spark-tp4-f2117916"

func dsgb10LegacySource(t *testing.T) recipe.RepositorySource {
	t.Helper()
	source := dsgb10Source(t)
	source.CommitSHA = "f2117916f2a4cac0f79fa41680ebd39bf5d42b51"
	return source
}

func dsgb10LegacyFixture(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("testdata", dsgb10LegacyFamily, name))
}

// dsgb10V231Family holds what differs at 3a862a4f, where 2.3.1 was compiled
// from: serve.cpp before 147a984a's DSGB10_END_EARLY. Every other file of the
// source directory is the same bytes as at 79e83a74.
const dsgb10V231Family = "deepseek-v41-flash-dsgb10-spark-tp4-3a862a4f"

func dsgb10V231Source(t *testing.T) recipe.RepositorySource {
	t.Helper()
	source := dsgb10Source(t)
	source.CommitSHA = "3a862a4fdc373c04cb69c9d3a50e91833be06f7e"
	return source
}

func dsgb10V231Fixture(name string) ([]byte, error) {
	content, err := os.ReadFile(filepath.Join("testdata", dsgb10V231Family, name))
	if errors.Is(err, os.ErrNotExist) {
		return dsgb10Fixture(name)
	}
	return content, err
}

// dsgb10SavedManifest is a manifest the controller installed, read from its
// library before this compiler changed: 2.2.0 from f2117916 or 2.3.1 from
// 3a862a4f.
func dsgb10SavedManifest(t *testing.T, family string) (*recipe.Manifest, []byte) {
	t.Helper()
	document, err := os.ReadFile(filepath.Join("testdata", family, "saved-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := recipe.Parse(document)
	if err != nil {
		t.Fatal(err)
	}
	return manifest, document
}

// dsgb10CompileUpdate is the compile CompileRepositoryUpdate runs: the
// installed revision as the saved-override baseline, then the target, both
// with this compiler. The baseline must reproduce the installed manifest, or
// preserveSavedPackage reads the old layout as a saved change. It returns the
// baseline's and the target's source configuration.
func dsgb10CompileUpdate(t *testing.T, installed recipe.RepositorySource, installedFixture func(string) ([]byte, error), savedFamily string) (base, target []sourceconfig.File) {
	t.Helper()
	compiler, ok := NewRegistry(mustValidator(t)).LookupUpstream(installed)
	if !ok {
		t.Fatal("pico-dgx-ds4 four-Spark procedure is unsupported")
	}
	basePack, err := compiler.CompileRetained(context.Background(), installed, installedFixture, nil)
	if err != nil {
		t.Fatalf("compile installed revision %s: %v", installed.CommitSHA, err)
	}
	saved, savedDocumentRaw := dsgb10SavedManifest(t, savedFamily)
	baseManifest, err := recipe.Parse(basePack.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if len(baseManifest.Workloads) != 1 || len(saved.Workloads) != 1 {
		t.Fatalf("baseline and saved manifests must have one workload: %d and %d", len(baseManifest.Workloads), len(saved.Workloads))
	}
	if !reflect.DeepEqual(baseManifest.Workloads[0].Upstream.Configuration, saved.Workloads[0].Upstream.Configuration) {
		t.Fatalf("the installed revision compiles to different source edits than the saved %s package", saved.Metadata.Version)
	}
	if !reflect.DeepEqual(baseManifest.Parameters, saved.Parameters) ||
		!reflect.DeepEqual(baseManifest.Workloads[0].Env, saved.Workloads[0].Env) {
		t.Fatalf("the installed revision compiles to different settings than the saved %s package", saved.Metadata.Version)
	}
	// The update overwrites provenance, version and the authored description;
	// every other field must match, or preserveSavedPackage reads it as an
	// operator customization.
	normalized := func(raw []byte) map[string]any {
		t.Helper()
		var document map[string]any
		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatal(err)
		}
		metadata := document["metadata"].(map[string]any)
		for _, key := range []string{"version", "description", "source"} {
			delete(metadata, key)
		}
		return document
	}
	if baseDocument, savedDocument := normalized(basePack.ConfigJSON), normalized(savedDocumentRaw); !reflect.DeepEqual(baseDocument, savedDocument) {
		t.Fatalf("the installed revision compiles to a manifest that differs from the saved %s package beyond provenance, version and description", saved.Metadata.Version)
	}
	previous := &recipe.RecipeDetail{Recipe: recipe.Recipe{Version: saved.Metadata.Version}}
	targetPack, err := compiler.CompileRetained(context.Background(), dsgb10Source(t), dsgb10Fixture, previous)
	if err != nil {
		t.Fatalf("compile target revision: %v", err)
	}
	targetManifest, err := recipe.Parse(targetPack.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if targetManifest.Metadata.Version != "2.3.2" || targetManifest.Metadata.Source.Revision != "79e83a7462cd6cbad55f8abe1056ed5a49d80525" {
		t.Fatalf("target is %s at %s, want 2.3.2 at 79e83a74", targetManifest.Metadata.Version, targetManifest.Metadata.Source.Revision)
	}
	target = targetManifest.Workloads[0].Upstream.Configuration
	if len(target) != 7 || target[5].Path != dsgb10FrontendManifest || target[6].Path != dsgb10FrontendMain {
		t.Fatalf("the target must tune accepted client sockets: %+v", target)
	}
	return baseManifest.Workloads[0].Upstream.Configuration, target
}

// TestDSGB10CompilesUpdateAcrossRevisions updates the installed 2.2.0 from
// f2117916, whose server.rs has the 16-image layout.
func TestDSGB10CompilesUpdateAcrossRevisions(t *testing.T) {
	base, target := dsgb10CompileUpdate(t, dsgb10LegacySource(t), dsgb10LegacyFixture, dsgb10LegacyFamily)
	if len(base[2].Edits) != 7 {
		t.Fatalf("the saved 2.2.0 server.rs has %d edits, want 7", len(base[2].Edits))
	}
	if len(target[2].Edits) != 5 {
		t.Fatalf("the target server.rs has %d edits, want 5", len(target[2].Edits))
	}
	if len(base) != 5 {
		t.Fatalf("the installed 2.2.0 baseline must not gain the new edits: %+v", base)
	}
}

// TestDSGB10CompilesUpdateFrom231 updates the installed 2.3.1 from 3a862a4f:
// its baseline keeps the pause rule before DSGB10_END_EARLY and gains neither
// the half-open client tuning nor the re-anchored rule.
func TestDSGB10CompilesUpdateFrom231(t *testing.T) {
	base, target := dsgb10CompileUpdate(t, dsgb10V231Source(t), dsgb10V231Fixture, dsgb10V231Family)
	if len(base) != 5 {
		t.Fatalf("the installed 2.3.1 baseline must not gain the new edits: %+v", base)
	}
	if base[3].Path != dsgb10ServeSource || target[3].Path != dsgb10ServeSource || len(target[3].Edits) != len(base[3].Edits) {
		t.Fatalf("serve.cpp must keep its edits across 147a984a: baseline %+v, target %+v", base[3], target[3])
	}
	installed, err := dsgb10V231Fixture(dsgb10ServeSource)
	if err != nil {
		t.Fatal(err)
	}
	if layout, _, err := dsgb10EngineLayoutFor(installed); err != nil || layout.pauseRule != dsgb10EngineLayouts[1].pauseRule {
		t.Fatalf("3a862a4f's serve.cpp must select the layout before DSGB10_END_EARLY: %v", err)
	}
}

func TestDSGB10PinnedCompiler(t *testing.T) {
	source := dsgb10Source(t)
	registry := NewRegistry(mustValidator(t))
	if _, ok := registry.LookupUpstream(recipe.RepositorySource{URL: DSGB10RepositoryURL, Path: ".", RepositoryID: repositoryID(t, DSGB10RepositoryURL)}); ok {
		t.Fatal("the repository root must not select the four-Spark procedure")
	}
	compiler, ok := registry.LookupUpstream(source)
	if !ok {
		t.Fatal("pico-dgx-ds4 four-Spark procedure is unsupported")
	}
	first, err := compiler.CompileRetained(context.Background(), source, dsgb10Fixture, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := compiler.CompileRetained(context.Background(), source, dsgb10Fixture, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.ManifestDigest != second.ManifestDigest || string(first.ConfigJSON) != string(second.ConfigJSON) {
		t.Fatal("pinned source compilation is not deterministic")
	}
	manifest, err := recipe.Parse(first.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Compatibility.NodeCount != 4 || len(manifest.Workloads) != 1 || manifest.Metadata.Source.Path != DSGB10SourcePath ||
		manifest.Compatibility.Fabric == nil || manifest.Compatibility.Fabric.Transport != "roce" || !manifest.Compatibility.Fabric.SharedGIDIndex {
		t.Fatalf("four-Spark switched binding changed: %+v", manifest.Compatibility)
	}
	workload := manifest.Workloads[0]
	upstream := workload.Upstream
	if !reflect.DeepEqual(workload.Ranks, []int{0, 1, 2, 3}) || upstream == nil || upstream.CoordinatorRank == nil || *upstream.CoordinatorRank != 0 ||
		!reflect.DeepEqual(upstream.Start, []string{"./engine/server/service.sh", "start"}) ||
		!reflect.DeepEqual(upstream.Stop, []string{"./engine/server/service.sh", "stop"}) ||
		!reflect.DeepEqual(upstream.Status, []string{"./engine/server/service.sh", "status"}) ||
		upstream.Containers == nil || len(upstream.Containers) != 0 || len(upstream.ContainersByRank) != 0 {
		t.Fatalf("compilation changed source-owned entrypoints or observation: %+v", upstream)
	}
	for rank := 1; rank < 4; rank++ {
		if !upstream.PlacementHolder(rank) {
			t.Fatalf("rank %d must only hold placement", rank)
		}
	}
	if len(upstream.Install) != 3 || upstream.Install[0][0] != "cmake" || upstream.Install[2][0] != "cargo" {
		t.Fatalf("authored builds changed: %v", upstream.Install)
	}
	for key, want := range map[string]string{
		"FLEET":              "${setting.fleet_file}",
		"DSGB10_PROD":        "1",
		"DSGB10_PORT":        "8888",
		"DSGB10_ADDR":        "127.0.0.1 ${node.address}",
		"DSGB10_FRONT_ARGS":  "--tokenizer ${setting.tokenizer} --encoding 1017 --model-name deepseek-v4.1-flash --max-tokens 65536 --vision-addr ${setting.vision_addr}",
		"DSGB10_ENGINE_ARGS": "--max-ctx 524288 --slots 12 --slice 0 --setenv DSGB10_BUDGET=1 --setenv DSGB10_OEA=4,12,9 --setenv DSGB10_DRAFT1=6 --setenv DSGB10_WIDE=64 --setenv DSGB10_WIDE_COST=24,2.2,57,1.1 --draft-head4 --draft-markov8 --setenv DSGB10_HEAD4_C1=1 --setenv DSGB10_CF_MLP=${setting.cf_mlp} --setenv DSGB10_CF_ALPHA=1.0 --setenv DSGB10_CERT=1 --setenv DSGB10_RING_DIRECT=2",
	} {
		if workload.Env[key] != want {
			t.Fatalf("%s = %q, want %q", key, workload.Env[key], want)
		}
	}
	for _, name := range []string{"fleet_file", "tokenizer", "cf_mlp"} {
		if p := manifest.ParameterByName(name); p == nil || p.Optional || p.Default != nil {
			t.Fatalf("operator path %s must be a required setting: %+v", name, p)
		}
	}
	if p := manifest.ParameterByName("vision_addr"); p == nil || p.Optional || p.Default != "127.0.0.1:18950" {
		t.Fatalf("vision_addr must default to upstream's encoder address: %+v", p)
	}
	if manifest.ParameterByName("dsgb10_key_file") != nil {
		t.Fatal("the removed API-key input is still offered as a setting")
	}
	if len(workload.Ports) != 1 || workload.Ports[0].Host != 8888 || workload.Readiness == nil || workload.Readiness.HTTPGet == nil ||
		workload.Readiness.HTTPGet.Path != "/health" || workload.Readiness.HTTPGet.Port != 8888 {
		t.Fatalf("cluster endpoint changed: %+v %+v", workload.Ports, workload.Readiness)
	}

	if upstream.TelemetryFormat() != "dsgb10" {
		t.Fatalf("telemetry format = %q, want dsgb10", upstream.TelemetryFormat())
	}
	// The reviewed edits remove upstream's key-file requirement, add the
	// front-end's live token counter, cancel abandoned non-streaming requests,
	// reuse kept sessions for requests with images, make an ending request
	// pause its batch, and tune the accepted client sockets against half-open
	// connections, and nothing else.
	if len(upstream.Configuration) != 7 || upstream.Configuration[0].Path != "engine/server/service.sh" ||
		upstream.Configuration[1].Path != dsgb10GateSource || upstream.Configuration[2].Path != dsgb10ServerSource ||
		upstream.Configuration[3].Path != dsgb10ServeSource || upstream.Configuration[4].Path != dsgb10SessionSource ||
		upstream.Configuration[5].Path != dsgb10FrontendManifest || upstream.Configuration[6].Path != dsgb10FrontendMain {
		t.Fatalf("unexpected source configuration: %+v", upstream.Configuration)
	}
	original, err := dsgb10Fixture("engine/server/service.sh")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := sourceconfig.Resolve(upstream.Configuration, nil, func(value string) (string, error) { return value, nil })
	if err != nil {
		t.Fatal(err)
	}
	configured, err := sourceconfig.Apply(original, resolved[0].Edits)
	if err != nil {
		t.Fatal(err)
	}
	text := string(configured)
	for _, removed := range []string{`[ -r "$KEY" ] || die`, `can be read by others`, `--api-key-file`} {
		if !strings.Contains(string(original), removed) || strings.Contains(text, removed) {
			t.Fatalf("API-key requirement %q not removed", removed)
		}
	}
	if !strings.Contains(text, `--engine-socket "$SOCK"`) || !strings.Contains(text, `--admin-socket "$ADMIN"`) ||
		len(original)-len(text) > len(`[ -r "$KEY" ] || die "no API key file $KEY"`)+len(`[ $((8#$(stat -c %a "$KEY") & 8#077)) = 0 ] || die "$KEY can be read by others: chmod 600 it"`)+len(`--api-key-file "$KEY"`) {
		t.Fatal("source edit removed more than the reviewed key requirement")
	}
	if _, err := parseShell(configured, "service.sh"); err != nil {
		t.Fatalf("configured service no longer parses: %v", err)
	}
	encoded, err := json.Marshal(upstream.Configuration)
	if err != nil || strings.Contains(string(encoded), `"parameter"`) {
		t.Fatalf("source edits must be fixed, not operator settings: %s", encoded)
	}
	for i, want := range map[int][]string{
		1: {
			"pub static GENERATED: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);\n",
			"pub fn tokens_per_second() -> f64 {",
			"}\n\nstruct State {",
			`passed {} refused {} generated {}",`,
			"            s.refused,\n            GENERATED.load(std::sync::atomic::Ordering::Relaxed)\n        )",
			"    pub fn in_flight(&self) -> u32 {\n        self.st.lock().unwrap().in_flight\n    }\n\n    pub fn status(&self, connected: bool) -> String {",
		},
		2: {
			"EngineEvent::Tokens(t) => {\n                    crate::gate::record_tokens(t.ids.len() as u64);\n                    self.first_token",
			".route(\"/health\", get(health))\n        .route(\"/metrics\", get(metrics))",
			"dsgb10:requests_running {}\\n\",\n        crate::gate::tokens_per_second(),\n        app.gate.in_flight()",
			"}\n\nasync fn health(",
			dsgb10ReviewedNonStreaming,
			dsgb10ReviewedStartImages,
		},
		4: {
			"pub struct ImageKey {",
			"fn fold_images(ids: &[u32], images: &[ImageKey]) -> Option<Vec<u32>> {",
			"pub fn plan_with_images(",
			"s.next_images = images.to_vec();",
			"s.images = images;",
		},
	} {
		original, err := dsgb10Fixture(upstream.Configuration[i].Path)
		if err != nil {
			t.Fatal(err)
		}
		patched, err := sourceconfig.Apply(original, resolved[i].Edits)
		if err != nil {
			t.Fatal(err)
		}
		added := 0
		for _, snippet := range want {
			if !strings.Contains(string(patched), snippet) {
				t.Fatalf("%s lacks the edit %q", upstream.Configuration[i].Path, snippet)
			}
		}
		// Replacements are the non-streaming answer, the layout's start_images
		// and the image reuse edits; every other edit inserts.
		reviewed := map[string]string{dsgb10NonStreaming: dsgb10ReviewedNonStreaming}
		wantReplaced := 0
		if upstream.Configuration[i].Path == dsgb10ServerSource {
			reviewed[dsgb10StartImages] = dsgb10ReviewedStartImages
			wantReplaced = 2
		}
		for _, edit := range dsgb10ImageReuseEdits {
			if edit.path == upstream.Configuration[i].Path {
				reviewed[edit.pinned] = edit.reviewed
				wantReplaced++
			}
		}
		replaced := 0
		for _, edit := range resolved[i].Edits {
			if edit.Start != edit.End {
				if want, ok := reviewed[string(original[edit.Start:edit.End])]; !ok || edit.Replacement != want {
					t.Fatalf("%s: unexpected replacement of %q", upstream.Configuration[i].Path, original[edit.Start:edit.End])
				}
				replaced++
			}
			added += len(edit.Replacement) - (edit.End - edit.Start)
		}
		if replaced != wantReplaced {
			t.Fatalf("%s: %d replacements, want %d", upstream.Configuration[i].Path, replaced, wantReplaced)
		}
		if len(patched) != len(original)+added {
			t.Fatalf("%s changed more than the reviewed edits", upstream.Configuration[i].Path)
		}
	}
	// The listener sets TCP_USER_TIMEOUT and keepalive on every accepted socket,
	// so a client that vanishes without a FIN or RST cancels its request in
	// about 30 s instead of at the kernel's retransmission limit.
	for i, want := range map[int][]string{
		5: {dsgb10Socket2},
		6: {"    use axum::serve::ListenerExt;\n", "axum::serve(l.tap_io(tune_client), routes.clone())", dsgb10ClientTuning, dsgb10HalfOpenTest},
	} {
		original, err := dsgb10Fixture(upstream.Configuration[i].Path)
		if err != nil {
			t.Fatal(err)
		}
		patched, err := sourceconfig.Apply(original, resolved[i].Edits)
		if err != nil {
			t.Fatal(err)
		}
		for _, snippet := range want {
			if !strings.Contains(string(patched), snippet) {
				t.Fatalf("%s lacks the half-open client edit %q", upstream.Configuration[i].Path, firstLine(snippet))
			}
		}
	}
	// The engine: a request that ends pauses its batch, and sessions with
	// images are reused only up to their first image span that differs.
	original, err = dsgb10Fixture(dsgb10ServeSource)
	if err != nil {
		t.Fatal(err)
	}
	patched, err := sourceconfig.Apply(original, resolved[3].Edits)
	if err != nil {
		t.Fatal(err)
	}
	layout := dsgb10EngineLayouts[0]
	if strings.Contains(string(patched), layout.pauseRule) || !strings.Contains(string(patched), dsgb10PauseNote+"      "+layout.reviewedPauseRule) {
		t.Fatal("the batch pause rule was not replaced by the reviewed one")
	}
	grown := len(dsgb10PauseNote) + len(layout.reviewedPauseRule) - len(layout.pauseRule)
	for _, edit := range dsgb10ImageReuseEdits {
		if edit.path != dsgb10ServeSource {
			continue
		}
		if !strings.Contains(string(patched), edit.reviewed) {
			t.Fatalf("serve.cpp lacks the image reuse edit %q", firstLine(edit.reviewed))
		}
		grown += len(edit.reviewed) - len(edit.pinned)
	}
	if len(patched) != len(original)+grown {
		t.Fatal("serve.cpp changed more than the pause rule and the image reuse edits")
	}
}

func TestDSGB10RejectsChangedLifecycle(t *testing.T) {
	for name, tc := range map[string]struct{ file, old, new string }{
		"status dispatch removed":   {"engine/server/service.sh", "  status) cmd_status ;;\n", ""},
		"key requirement reworded":  {"engine/server/service.sh", `[ -r "$KEY" ] || die "no API key file $KEY"`, `[ -r "$KEY" ] || echo "no API key file $KEY"`},
		"key argument renamed":      {"engine/server/service.sh", `--api-key-file "$KEY"`, `--key-file "$KEY"`},
		"engine input dropped":      {"engine/server/service.sh", "DSGB10_ENGINE_ARGS", "DSGB10_ENGINE_ARGV"},
		"sourced dependency absent": {"engine/server/ringlock.sh", "", ""},
		"token stream renamed":      {"frontend/src/server.rs", "EngineEvent::Tokens(t) => {\n", "EngineEvent::Tokens(tokens) => {\n"},
		"gate status reworded":      {"frontend/src/gate.rs", `refused {}",`, `rejected {}",`},
		"batch pause rule changed":  {"engine/server/serve.cpp", `(ends || gone > 0 || admissible())`, `(admissible() || gone > 0 || ends)`},
		"session matching changed":  {"frontend/src/session.rs", "let n = common_prefix(text.as_bytes(), s.text.as_bytes());", "let n = common_prefix(s.text.as_bytes(), text.as_bytes());"},
		"engine prefix changed":     {"engine/server/serve.cpp", "std::min(lcp(src->hist, prompt), n - 1)", "std::min(lcp(prompt, src->hist), n - 1)"},
		"image start changed":       {"frontend/src/server.rs", "session {session_id} (not kept)", "session {session_id}"},
		"listener tap removed":      {"frontend/src/main.rs", "axum::serve(l, routes.clone())", "axum::serve(l, router.clone())"},
		"socket2 dependency moved":  {"frontend/Cargo.toml", `"rt-multi-thread", "macros"`, `"rt-multi-thread", "macros", "rt"`},
		"client tuning moved":       {"frontend/src/main.rs", "/// 0.0.0.0, ::, and :: with 0.0.0.0 mapped into it: every address of the box", "/// every address of the box"},
	} {
		t.Run(name, func(t *testing.T) {
			source := dsgb10Source(t)
			compiler, _ := NewRegistry(mustValidator(t)).LookupUpstream(source)
			reader := func(path string) ([]byte, error) {
				content, err := dsgb10Fixture(path)
				if err != nil || path != tc.file {
					return content, err
				}
				if tc.old == "" {
					return nil, os.ErrNotExist
				}
				if !strings.Contains(string(content), tc.old) {
					t.Fatalf("fixture lacks %q", tc.old)
				}
				return []byte(strings.ReplaceAll(string(content), tc.old, tc.new)), nil
			}
			_, err := compiler.CompileRetained(context.Background(), source, reader, nil)
			var packed *recipe.PackError
			if !errors.As(err, &packed) || packed.Code != "recipe.repository_layout_changed" {
				t.Fatalf("changed authored lifecycle was not rejected: %v", err)
			}
		})
	}
}
