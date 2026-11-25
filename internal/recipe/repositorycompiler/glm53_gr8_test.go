package repositorycompiler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jj-link/local-model-works/internal/recipe"
)

const glm53GR8Family = "glm53-exlr8-gr8-spark-tp4"

func glm53GR8Source(t *testing.T) recipe.RepositorySource {
	t.Helper()
	return recipe.RepositorySource{URL: GLM53GR8RepositoryURL, Path: ".", CommitSHA: "1e1ca7ee8ac4fd6b3756b6969109449c2d6ec8cd", RepositoryID: repositoryID(t, GLM53GR8RepositoryURL)}
}

// The fixture holds the pinned commit's compose.yaml, .env.example and LICENSE.
func glm53GR8Fixture(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("testdata", glm53GR8Family, name))
}

// glm53GR8LegacyFamily is the same project at e5a193b5, which the installed
// 2.2.0 was compiled from: gr8 v1.0.1 and the a36ae468 release. It also holds
// that installed manifest, read from the controller's library.
const glm53GR8LegacyFamily = "glm53-exlr8-gr8-spark-tp4-e5a193b5"

func glm53GR8LegacySource(t *testing.T) recipe.RepositorySource {
	t.Helper()
	source := glm53GR8Source(t)
	source.CommitSHA = "e5a193b54eeba9facacbf2467fe11fd8b1d8fcf1"
	return source
}

func glm53GR8LegacyFixture(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("testdata", glm53GR8LegacyFamily, name))
}

// glm53GR8Mutated serves the fixture with one replacement in compose.yaml.
func glm53GR8Mutated(t *testing.T, old, replacement string) func(string) ([]byte, error) {
	t.Helper()
	original, err := glm53GR8Fixture(composeFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(original), old) {
		t.Fatalf("fixture lacks %q", old)
	}
	mutated := []byte(strings.Replace(string(original), old, replacement, 1))
	return func(name string) ([]byte, error) {
		if name == composeFile {
			return mutated, nil
		}
		return glm53GR8Fixture(name)
	}
}

func TestGLM53GR8PinnedCompiler(t *testing.T) {
	source := glm53GR8Source(t)
	compiler, ok := NewRegistry(mustValidator(t)).LookupUpstream(source)
	if !ok {
		t.Fatal("kindlingai GLM-5.3 Compose project is unsupported")
	}
	first, err := compiler.CompileRetained(context.Background(), source, glm53GR8Fixture, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := compiler.CompileRetained(context.Background(), source, glm53GR8Fixture, nil)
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
	if manifest.Compatibility.NodeCount != 4 || len(manifest.Workloads) != 1 || manifest.Metadata.Source.Revision != source.CommitSHA ||
		manifest.Compatibility.Fabric == nil || manifest.Compatibility.Fabric.Transport != "roce" {
		t.Fatalf("four-Spark roce binding changed: %+v %+v", manifest.Compatibility, manifest.Metadata.Source)
	}
	workload := manifest.Workloads[0]
	upstream := workload.Upstream
	if !reflect.DeepEqual(workload.Ranks, []int{0, 1, 2, 3}) || upstream == nil || upstream.CoordinatorRank != nil ||
		!reflect.DeepEqual(upstream.Start, []string{"docker", "compose", "up", "-d", "--pull", "never"}) ||
		!reflect.DeepEqual(upstream.Stop, []string{"docker", "compose", "down"}) ||
		!reflect.DeepEqual(upstream.Containers, []string{"glm53-4x-spark"}) || len(upstream.Status) != 0 || len(upstream.Install) != 0 ||
		len(upstream.Configuration) != 0 || upstream.EnvFile != ".env" || upstream.EnvTemplate != ".env.example" || upstream.EnvFormat != "shell" {
		t.Fatalf("every rank must run the unchanged Compose project: %+v", upstream)
	}
	if upstream.StopTimeoutSeconds != 180 {
		t.Fatalf("stop timeout = %d, want 180 (GR8_STOP_GRACE 150s plus Compose)", upstream.StopTimeoutSeconds)
	}
	for rank := range 4 {
		if upstream.PlacementHolder(rank) {
			t.Fatalf("rank %d must run the project itself", rank)
		}
	}
	wantEnv := map[string]string{
		"GR8_MODEL":          "glm53",
		"MODEL":              "https://huggingface.co/kindlingai/glm-5.3-exlr8-k2-k3-k4@3e388b45b26ca4558351d22994afcfc85b99af74",
		"DRAFTER":            "https://huggingface.co/incoai/GLM-5.3-DFlash2@425aa615ce320caac34400208b30808c8f14f76c",
		"PEERS":              "${cluster.node.0.fabric.node_addr},${cluster.node.1.fabric.node_addr},${cluster.node.2.fabric.node_addr},${cluster.node.3.fabric.node_addr}",
		"PORT":               "8888",
		"GR8_CACHE":          "${setting.gr8_cache}",
		"GR8_HOME":           "${setting.gr8_home}",
		"KV_STORE":           "",
		"GR8_STOP_GRACE":     "150s",
		"GR8_IMAGE":          "ghcr.io/kindlingai/gr8:v1.1.1",
		"MAX_MODEL_LEN":      "${setting.max_model_len}",
		"DEFAULT_MAX_TOKENS": "${setting.default_max_tokens}",
		"VARIANT":            "${setting.variant}",
		"HF_TOKEN":           "${setting.hf_token}",
	}
	// Every other active .env.example line is a setting whose default is
	// upstream's measured 1M-context serve, as JSON.
	measured := map[string]string{
		"KV_FORMAT": `"int4"`, "KVB": `"bf16"`, "CAP": "1130496", "SHARE_LIMIT": "32768", "SESS": "8",
		"MTP": "2", "MTP_LASTROW": "1", "DRAFT_HEAD2": "1", "L2PF": "31", "MTP_L2PF": "3", "PF_GEMMF32": "1",
		"DFL_REUSE_MIN": "0", "MOE_UNION_CAP": "48",
		"EXTRA_ENV": `"GR8_KV_SHARE_PAGES=1 GR8_GEN_CACHE=/var/lib/gr8/cache/gen-cache GR8_QUIT_FAST=1 GR8_LOAD_COMPACT=/var/lib/gr8/cache/compact-tp4 GR8_LOAD_MERGE_KB=1"`,
	}
	for name := range measured {
		wantEnv[name] = "${setting." + strings.ToLower(name) + "}"
	}
	if !reflect.DeepEqual(workload.Env, wantEnv) {
		t.Fatalf("environment bindings = %v, want %v", workload.Env, wantEnv)
	}
	for name, want := range measured {
		p := manifest.ParameterByName(strings.ToLower(name))
		if p == nil || p.Optional {
			t.Fatalf("%s must be a setting with upstream's default: %+v", name, p)
		}
		if got, err := json.Marshal(p.Default); err != nil || string(got) != want {
			t.Fatalf("%s default = %s, want upstream's %s", name, got, want)
		}
	}
	for _, name := range []string{"gr8_cache", "gr8_home"} {
		if p := manifest.ParameterByName(name); p == nil || p.Optional || p.Default != nil || p.Format != "path" {
			t.Fatalf("operator cache path %s must be a required path setting: %+v", name, p)
		}
	}
	for _, name := range []string{"variant", "hf_token"} {
		if p := manifest.ParameterByName(name); p == nil || !p.Optional || p.Default != nil {
			t.Fatalf("%s must be an optional setting that keeps gr8's default: %+v", name, p)
		}
	}
	if p := manifest.ParameterByName("hf_token"); !p.Sensitive {
		t.Fatal("HF_TOKEN must be sensitive")
	}
	// Unset, the agent keeps upstream's MAX_MODEL_LEN=1048576 line.
	if p := manifest.ParameterByName("max_model_len"); p == nil || !p.Optional || p.Default != nil || p.Type != "int" {
		t.Fatalf("max_model_len must be an optional int setting that keeps upstream's line: %+v", p)
	}
	// Unset, gr8 keeps its own default max_tokens; set, it is appended to .env.
	if p := manifest.ParameterByName("default_max_tokens"); p == nil || !p.Optional || p.Default != nil || p.Type != "int" {
		t.Fatalf("default_max_tokens must be an optional int setting that keeps gr8's default: %+v", p)
	}
	if len(manifest.Parameters) != 3+len(measured)+3 {
		t.Fatalf("unexpected settings: %+v", manifest.Parameters)
	}
	// The cache paths are bind-mount sources: never relative, ~ or named volumes.
	for _, bad := range []string{"cache", "~/gr8/cache", "/home/jjlink/gr8/../cache", "/home/jjlink/gr8 cache", "/a:/b"} {
		if _, err := manifest.EffectiveSettings(map[string]any{"gr8_cache": bad, "gr8_home": "/home/jjlink/gr8/home"}); err == nil {
			t.Fatalf("cache path %q accepted", bad)
		}
	}
	if _, err := manifest.EffectiveSettings(map[string]any{"gr8_cache": "/home/jjlink/gr8/cache", "gr8_home": "/home/jjlink/gr8/home"}); err != nil {
		t.Fatal(err)
	}
	if len(workload.Ports) != 1 || workload.Ports[0].Host != 8888 || workload.Readiness == nil || workload.Readiness.HTTPGet == nil ||
		workload.Readiness.HTTPGet.Path != "/health" || workload.Readiness.HTTPGet.Port != 8888 {
		t.Fatalf("head endpoint changed: %+v %+v", workload.Ports, workload.Readiness)
	}
}

// TestGLM53GR8CompilesUpdateAcrossRevisions is the compile
// CompileRepositoryUpdate runs for the installed 2.2.0: e5a193b5 as the
// saved-override baseline, then the target, both with this compiler. The
// baseline must reproduce the installed manifest, or preserveSavedPackage reads
// its v1.0.1 pins as saved changes and keeps them over the target's.
func TestGLM53GR8CompilesUpdateAcrossRevisions(t *testing.T) {
	installed := glm53GR8LegacySource(t)
	compiler, ok := NewRegistry(mustValidator(t)).LookupUpstream(installed)
	if !ok {
		t.Fatal("kindlingai GLM-5.3 Compose project is unsupported")
	}
	base, err := compiler.CompileRetained(context.Background(), installed, glm53GR8LegacyFixture, nil)
	if err != nil {
		t.Fatalf("compile installed revision %s: %v", installed.CommitSHA, err)
	}
	savedRaw, err := glm53GR8LegacyFixture("saved-manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := recipe.Parse(savedRaw)
	if err != nil {
		t.Fatal(err)
	}
	baseManifest, err := recipe.Parse(base.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(baseManifest.Parameters, saved.Parameters) || !reflect.DeepEqual(baseManifest.Workloads, saved.Workloads) {
		t.Fatalf("the installed revision compiles to different settings or bindings than the saved %s package:\n%s", saved.Metadata.Version, base.ConfigJSON)
	}
	// The update overwrites provenance, version and the authored description;
	// every other field must match.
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
	if !reflect.DeepEqual(normalized(base.ConfigJSON), normalized(savedRaw)) {
		t.Fatalf("the installed revision compiles to a manifest that differs from the saved %s package beyond provenance, version and description", saved.Metadata.Version)
	}
	previous := &recipe.RecipeDetail{Recipe: recipe.Recipe{Version: saved.Metadata.Version}}
	target, err := compiler.CompileRetained(context.Background(), glm53GR8Source(t), glm53GR8Fixture, previous)
	if err != nil {
		t.Fatalf("compile target revision: %v", err)
	}
	targetManifest, err := recipe.Parse(target.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if targetManifest.Metadata.Version != "2.4.0" || targetManifest.Metadata.Source.Revision != "1e1ca7ee8ac4fd6b3756b6969109449c2d6ec8cd" {
		t.Fatalf("target is %s at %s, want 2.4.0 at 1e1ca7ee", targetManifest.Metadata.Version, targetManifest.Metadata.Source.Revision)
	}
	env := targetManifest.Workloads[0].Env
	if env["GR8_IMAGE"] != "ghcr.io/kindlingai/gr8:v1.1.1" ||
		env["MODEL"] != "https://huggingface.co/kindlingai/glm-5.3-exlr8-k2-k3-k4@3e388b45b26ca4558351d22994afcfc85b99af74" {
		t.Fatalf("the target must pin gr8 v1.1.1 and the 3e388b45 release: %v", env)
	}
	if targetManifest.ParameterByName("max_model_len").Description == glm53GR8MaxModelLenLegacy {
		t.Fatal("the target kept the 2.2.0 max_model_len text, which describes gr8's default instead of upstream's 1M line")
	}
	if targetManifest.ParameterByName("default_max_tokens") == nil || env["DEFAULT_MAX_TOKENS"] != "${setting.default_max_tokens}" {
		t.Fatal("the target must offer default_max_tokens")
	}
	// The installed 2.3.0 has not moved upstream: its recompile is offered as
	// 2.4.0 with the new setting.
	recompiled, err := compiler.CompileRetained(context.Background(), glm53GR8Source(t), glm53GR8Fixture, &recipe.RecipeDetail{Recipe: recipe.Recipe{Version: "2.3.0"}})
	if err != nil {
		t.Fatal(err)
	}
	recompiledManifest, err := recipe.Parse(recompiled.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if recompiledManifest.Metadata.Version != "2.4.0" || recompiledManifest.ParameterByName("default_max_tokens") == nil {
		t.Fatalf("the 2.3.0 recompile is %s, want 2.4.0 with default_max_tokens", recompiledManifest.Metadata.Version)
	}
}

func TestGLM53GR8ComposeLifecycleRejectsUnreviewedProjects(t *testing.T) {
	source := glm53GR8Source(t)
	compiler, _ := NewRegistry(mustValidator(t)).LookupUpstream(source)
	const image = "${GR8_IMAGE:-ghcr.io/kindlingai/gr8:v1.1.1@sha256:fa5c9f66fbfa55d162782578b3262893b782e6365a76562bcab951b54acc6d96}"
	for name, reader := range map[string]func(string) ([]byte, error){
		"unpinned image":         glm53GR8Mutated(t, image, "${GR8_IMAGE:-ghcr.io/kindlingai/gr8:v1.1.1}"),
		"legacy tag, new digest": glm53GR8Mutated(t, image, "${GR8_IMAGE:-ghcr.io/kindlingai/gr8:v1.0.1@sha256:"+strings.Repeat("0", 64)+"}"),
		"other pinned image":     glm53GR8Mutated(t, image, "${GR8_IMAGE:-ghcr.io/kindlingai/gr8:v1.0.2@sha256:"+strings.Repeat("0", 64)+"}"),
		"missing container_name": glm53GR8Mutated(t, "    container_name: glm53-4x-spark\n", ""),
		"renamed container":      glm53GR8Mutated(t, "container_name: glm53-4x-spark", "container_name: glm53-other"),
		"missing env_file":       glm53GR8Mutated(t, "      - path: .env\n", "      - path: other.env\n"),
		"bridge network":         glm53GR8Mutated(t, "network_mode: host", "network_mode: bridge"),
		"missing project name":   glm53GR8Mutated(t, "name: glm53-4x-spark\n", ""),
		"named cache volume":     glm53GR8Mutated(t, "${GR8_CACHE:-cache}:/var/lib/gr8/cache", "cache:/var/lib/gr8/cache"),
		"unbound volume":         glm53GR8Mutated(t, "${GR8_CACHE:-cache}:/var/lib/gr8/cache", "${GR8_DATA:-data}:/var/lib/gr8/cache"),
		"clobbered input":        glm53GR8Mutated(t, "      - PY=/usr/bin/python3\n", "      - PY=/usr/bin/python3\n      - PEERS=127.0.0.1\n"),
		"longer stop grace":      glm53GR8Mutated(t, "${GR8_STOP_GRACE:-30s}", "300s"),
		"source build":           glm53GR8Mutated(t, "    container_name: glm53-4x-spark\n", "    container_name: glm53-4x-spark\n    build: .\n"),
		"override file": func(name string) ([]byte, error) {
			if name == "compose.override.yaml" {
				return []byte("services: {}\n"), nil
			}
			return glm53GR8Fixture(name)
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := compiler.CompileRetained(context.Background(), source, reader, nil)
			var packErr *recipe.PackError
			if !errors.As(err, &packErr) || packErr.Code != "recipe.repository_layout_changed" {
				t.Fatalf("unreviewed Compose project accepted: %v", err)
			}
			t.Log(err)
		})
	}
}

func TestGLM53GR8ComposeLifecycleRequiresReviewedCommands(t *testing.T) {
	for name, mutate := range map[string]func(*recipe.UpstreamExecution){
		"pull allowed":        func(u *recipe.UpstreamExecution) { u.Start = []string{"docker", "compose", "up", "-d"} },
		"pull always":         func(u *recipe.UpstreamExecution) { u.Start = slices.Replace(slices.Clone(u.Start), 5, 6, "always") },
		"foreground start":    func(u *recipe.UpstreamExecution) { u.Start = []string{"docker", "compose", "up", "--pull", "never"} },
		"stop keeps project":  func(u *recipe.UpstreamExecution) { u.Stop = []string{"docker", "compose", "stop"} },
		"coordinator only":    func(u *recipe.UpstreamExecution) { zero := 0; u.CoordinatorRank = &zero },
		"default stop limit":  func(u *recipe.UpstreamExecution) { u.StopTimeoutSeconds = 0 },
		"short stop limit":    func(u *recipe.UpstreamExecution) { u.StopTimeoutSeconds = 160 },
		"literal environment": func(u *recipe.UpstreamExecution) { u.EnvFormat = "literal" },
		"undeclared container": func(u *recipe.UpstreamExecution) {
			u.Containers = append(slices.Clone(u.Containers), "glm53-extra")
		},
	} {
		t.Run(name, func(t *testing.T) {
			manifest := configurationTemplate(t, glm53GR8Family)
			mutate(manifest.Workloads[0].Upstream)
			err := verifyLifecycle(manifest, glm53GR8Fixture)
			if err == nil {
				t.Fatal("unreviewed Compose lifecycle accepted")
			}
			t.Log(err)
		})
	}
	manifest := configurationTemplate(t, glm53GR8Family)
	manifest.Workloads[0].Env["GR8_IMAGE"] = "ghcr.io/kindlingai/gr8:v1.1.1@sha256:fa5c9f66fbfa55d162782578b3262893b782e6365a76562bcab951b54acc6d96"
	if err := verifyLifecycle(manifest, glm53GR8Fixture); err != nil {
		t.Fatalf("the full pinned reference must stay accepted: %v", err)
	}
	for _, binding := range []string{"ghcr.io/kindlingai/gr8:latest", "${setting.gr8_cache}"} {
		manifest.Workloads[0].Env["GR8_IMAGE"] = binding
		if err := verifyLifecycle(manifest, glm53GR8Fixture); err == nil {
			t.Fatalf("image binding %q accepted", binding)
		}
	}
	manifest = configurationTemplate(t, glm53GR8Family)
	manifest.Workloads[0].Env["COMPOSE_FILE"] = "other.yaml"
	if err := verifyLifecycle(manifest, glm53GR8Fixture); err == nil {
		t.Fatal("a binding that reconfigures Compose was accepted")
	}
}

func TestComposeReferences(t *testing.T) {
	references, err := composeReferences("${A:-x}/$B-${C:-${D}} $$E ${F?missing}")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, reference := range references {
		names = append(names, reference.name+reference.operator+reference.argument)
	}
	if want := []string{"A:-x", "B", "C:-${D}", "D", "F?missing"}; !slices.Equal(names, want) {
		t.Fatalf("references = %v, want %v", names, want)
	}
	whole, err := composeReferences("${GR8_STOP_GRACE:-30s}")
	if err != nil || len(whole) != 1 || !whole[0].whole {
		t.Fatalf("whole reference = %+v, %v", whole, err)
	}
	for _, bad := range []string{"${", "${1A}", "${A!x}", "$ x"} {
		if _, err := composeReferences(bad); err == nil {
			t.Fatalf("invalid interpolation %q accepted", bad)
		}
	}
}
