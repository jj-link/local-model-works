package repositorycompiler

import (
	"context"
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
	return recipe.RepositorySource{URL: GLM53GR8RepositoryURL, Path: ".", CommitSHA: "e5a193b54eeba9facacbf2467fe11fd8b1d8fcf1", RepositoryID: repositoryID(t, GLM53GR8RepositoryURL)}
}

// The fixture holds the pinned commit's compose.yaml, .env.example and LICENSE.
func glm53GR8Fixture(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("testdata", glm53GR8Family, name))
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
		"GR8_MODEL":      "glm53",
		"MODEL":          "https://huggingface.co/kindlingai/glm-5.3-exlr8-k2-k3-k4@a36ae4680871ffa6412061d5daf66c4d4ad5802c",
		"DRAFTER":        "https://huggingface.co/incoai/GLM-5.3-DFlash2@425aa615ce320caac34400208b30808c8f14f76c",
		"PEERS":          "${cluster.node.0.fabric.node_addr},${cluster.node.1.fabric.node_addr},${cluster.node.2.fabric.node_addr},${cluster.node.3.fabric.node_addr}",
		"PORT":           "8888",
		"GR8_CACHE":      "${setting.gr8_cache}",
		"GR8_HOME":       "${setting.gr8_home}",
		"KV_STORE":       "",
		"GR8_STOP_GRACE": "150s",
		"GR8_IMAGE":      "ghcr.io/kindlingai/gr8:v1.0.1",
		"EXTRA_ENV":      "${setting.extra_env}",
		"VARIANT":        "${setting.variant}",
		"KV_FORMAT":      "${setting.kv_format}",
		"HF_TOKEN":       "${setting.hf_token}",
		"MAX_MODEL_LEN":  "${setting.max_model_len}",
	}
	if !reflect.DeepEqual(workload.Env, wantEnv) {
		t.Fatalf("environment bindings = %v, want %v", workload.Env, wantEnv)
	}
	for _, name := range []string{"gr8_cache", "gr8_home"} {
		if p := manifest.ParameterByName(name); p == nil || p.Optional || p.Default != nil || p.Format != "path" {
			t.Fatalf("operator cache path %s must be a required path setting: %+v", name, p)
		}
	}
	if p := manifest.ParameterByName("extra_env"); p == nil || p.Optional ||
		p.Default != "GR8_GEN_CACHE=/var/lib/gr8/cache/gen-cache GR8_QUIT_FAST=1 GR8_LOAD_COMPACT=/var/lib/gr8/cache/compact-tp4 GR8_LOAD_MERGE_KB=1" {
		t.Fatalf("EXTRA_ENV must default to the measured fast-restart settings: %+v", p)
	}
	for _, name := range []string{"variant", "kv_format", "hf_token"} {
		if p := manifest.ParameterByName(name); p == nil || !p.Optional || p.Default != nil {
			t.Fatalf("%s must be an optional setting that keeps gr8's default: %+v", name, p)
		}
	}
	if p := manifest.ParameterByName("hf_token"); !p.Sensitive {
		t.Fatal("HF_TOKEN must be sensitive")
	}
	if p := manifest.ParameterByName("max_model_len"); p == nil || !p.Optional || p.Default != nil || p.Type != "int" {
		t.Fatalf("max_model_len must be an optional int setting that keeps gr8's default: %+v", p)
	}
	if len(manifest.Parameters) != 7 {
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

func TestGLM53GR8ComposeLifecycleRejectsUnreviewedProjects(t *testing.T) {
	source := glm53GR8Source(t)
	compiler, _ := NewRegistry(mustValidator(t)).LookupUpstream(source)
	const image = "${GR8_IMAGE:-ghcr.io/kindlingai/gr8:v1.0.1@sha256:02e44b9fc971f2acffe117df50de1be829462453287aab2c1d61a31a55738c0b}"
	for name, reader := range map[string]func(string) ([]byte, error){
		"unpinned image":         glm53GR8Mutated(t, image, "${GR8_IMAGE:-ghcr.io/kindlingai/gr8:v1.0.1}"),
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
	manifest.Workloads[0].Env["GR8_IMAGE"] = "ghcr.io/kindlingai/gr8:v1.0.1@sha256:02e44b9fc971f2acffe117df50de1be829462453287aab2c1d61a31a55738c0b"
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
