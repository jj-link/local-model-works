//go:build linux

package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jj-link/local-model-works/internal/recipe"
	"github.com/jj-link/local-model-works/internal/recipe/repositorycompiler"
)

// glm53WorkingEnv is the .env every Spark runs the pinned GLM-5.3 Compose
// project with today, outside LMW.
const glm53WorkingEnv = `GR8_MODEL=glm53
MODEL=https://huggingface.co/kindlingai/glm-5.3-exlr8-k2-k3-k4@a36ae4680871ffa6412061d5daf66c4d4ad5802c
DRAFTER=https://huggingface.co/incoai/GLM-5.3-DFlash2@425aa615ce320caac34400208b30808c8f14f76c
PEERS=10.10.0.14,10.10.0.11,10.10.0.12,10.10.0.13
PORT=8888
GR8_CACHE=/home/jjlink/gr8/cache
GR8_HOME=/home/jjlink/gr8/home
EXTRA_ENV="GR8_GEN_CACHE=/var/lib/gr8/cache/gen-cache GR8_QUIT_FAST=1 GR8_LOAD_COMPACT=/var/lib/gr8/cache/compact-tp4 GR8_LOAD_MERGE_KB=1"
GR8_STOP_GRACE=150s
GR8_IMAGE=ghcr.io/kindlingai/gr8:v1.0.1
`

// composeDotenv reads a .env the way Compose does for the values used here:
// single quotes are literal, double quotes are stripped, and an unquoted
// value ends at an inline comment.
func composeDotenv(t *testing.T, content string) map[string]string {
	t.Helper()
	values := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			t.Fatalf("not a dotenv assignment: %q", line)
		}
		if quote := value[:min(1, len(value))]; quote == "'" || quote == `"` {
			end := strings.Index(value[1:], quote)
			if end < 0 || strings.TrimSpace(value[end+2:]) != "" {
				t.Fatalf("Compose cannot read %q", line)
			}
			value = value[1 : end+1]
		} else {
			value, _, _ = strings.Cut(value, " #")
			value = strings.TrimSpace(value)
		}
		values[key] = value
	}
	return values
}

// The controller renders the compiled recipe for each rank and the agent
// writes it over the pinned .env.example: every Spark must get the .env the
// fleet runs today, with the KV store off instead of absent.
func TestGLM53ComposeEnvironmentMatchesFleet(t *testing.T) {
	validator, err := recipe.NewValidator()
	if err != nil {
		t.Fatal(err)
	}
	id, _, _, err := recipe.RepositoryIdentity(recipe.Source{URL: repositorycompiler.GLM53GR8RepositoryURL, Path: "."})
	if err != nil {
		t.Fatal(err)
	}
	source := recipe.RepositorySource{URL: repositorycompiler.GLM53GR8RepositoryURL, Path: ".", CommitSHA: "e5a193b54eeba9facacbf2467fe11fd8b1d8fcf1", RepositoryID: id}
	compiler, ok := repositorycompiler.NewRegistry(validator).LookupUpstream(source)
	if !ok {
		t.Fatal("GLM-5.3 Compose project is not registered")
	}
	fixture := filepath.Join("..", "recipe", "repositorycompiler", "testdata", "glm53-exlr8-gr8-spark-tp4")
	packed, err := compiler.CompileRetained(context.Background(), source, func(name string) ([]byte, error) {
		return os.ReadFile(filepath.Join(fixture, name))
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := recipe.Parse(packed.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	template, err := os.ReadFile(filepath.Join(fixture, ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	nodes := map[int]recipe.RenderNode{}
	for rank, address := range []string{"10.10.0.14", "10.10.0.11", "10.10.0.12", "10.10.0.13"} {
		nodes[rank] = recipe.RenderNode{NodeID: "spark" + address, FabricNodeAddr: address}
	}
	for _, tc := range []struct {
		name     string
		settings map[string]any
		added    map[string]string
	}{
		{name: "defaults"},
		// MAX_MODEL_LEN is not in .env.example: a set value is appended for gr8's launcher.
		{name: "max_model_len", settings: map[string]any{"max_model_len": 262144}, added: map[string]string{"MAX_MODEL_LEN": "262144"}},
	} {
		supplied := map[string]any{"gr8_cache": "/home/jjlink/gr8/cache", "gr8_home": "/home/jjlink/gr8/home"}
		for key, value := range tc.settings {
			supplied[key] = value
		}
		settings, err := manifest.EffectiveSettings(supplied)
		if err != nil {
			t.Fatal(err)
		}
		want := composeDotenv(t, glm53WorkingEnv)
		for key, value := range tc.added {
			want[key] = value
		}
		var first []byte
		for rank := range 4 {
			workload := manifest.Workloads[0]
			renderContext := recipe.RenderContext{NodeRank: rank, FabricNodeAddr: nodes[rank].FabricNodeAddr, Settings: settings, Nodes: nodes}
			spec := &ContainerSpec{Upstream: &UpstreamSpec{EnvFile: workload.Upstream.EnvFile, EnvTemplate: workload.Upstream.EnvTemplate, EnvFormat: workload.Upstream.EnvFormat}}
			for key, value := range workload.Env {
				name := strings.TrimSuffix(strings.TrimPrefix(value, recipe.TemplSetting), "}")
				if parameter := manifest.ParameterByName(name); strings.HasPrefix(value, recipe.TemplSetting) && parameter != nil && parameter.Optional && settings[name] == nil {
					continue // unset optional settings keep the template's line
				}
				rendered, err := manifest.Render(value, renderContext)
				if err != nil {
					t.Fatal(err)
				}
				spec.Env = append(spec.Env, key+"="+rendered)
			}
			slices.Sort(spec.Env)
			working := t.TempDir()
			if err := os.WriteFile(filepath.Join(working, ".env.example"), template, 0600); err != nil {
				t.Fatal(err)
			}
			if err := configureUpstreamEnv(spec, working, filepath.Join(t.TempDir(), "env-state.json")); err != nil {
				t.Fatal(err)
			}
			rendered, err := os.ReadFile(filepath.Join(working, ".env"))
			if err != nil {
				t.Fatal(err)
			}
			if first == nil {
				first = rendered
			} else if string(rendered) != string(first) {
				t.Fatalf("%s: rank %d .env differs from rank 0's; every Spark must read the same file", tc.name, rank)
			}
			got := composeDotenv(t, string(rendered))
			if value, set := got["KV_STORE"]; !set || value != "" {
				t.Fatalf("%s: KV_STORE = %q (set %v), want empty: gr8 reads an empty option as unset", tc.name, value, set)
			}
			for key, value := range got {
				if value == "" {
					delete(got, key)
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: rank %d .env as Compose reads it:\n%v\nwant:\n%v", tc.name, rank, got, want)
			}
		}
	}
}

func TestUpstreamStopTimeoutExtendsCallerLimit(t *testing.T) {
	for _, tc := range []struct{ recipe, requested, want int }{
		{0, 15, 15}, {0, 0, 15}, {180, 15, 180}, {5, 15, 15}, {180, 0, 180},
	} {
		if got := upstreamStopSeconds(&UpstreamSpec{StopTimeoutSeconds: tc.recipe}, tc.requested); got != tc.want {
			t.Fatalf("recipe %d, caller %d: stop limit %d, want %d", tc.recipe, tc.requested, got, tc.want)
		}
	}
	spec := upstreamTestSpec()
	spec.Upstream.StopTimeoutSeconds = 180
	if err := validateUpstream(spec); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(spec.Upstream)
	if err != nil || !strings.Contains(string(encoded), `"stopTimeoutSeconds":180`) {
		t.Fatalf("stop timeout does not reach the agent: %s %v", encoded, err)
	}
	for _, invalid := range []int{-1, maxUpstreamStopTimeoutSeconds + 1} {
		spec.Upstream.StopTimeoutSeconds = invalid
		if err := validateUpstream(spec); err == nil || !strings.Contains(err.Error(), "upstream.stop_timeout_invalid") {
			t.Fatalf("stop timeout %d accepted: %v", invalid, err)
		}
	}
}
