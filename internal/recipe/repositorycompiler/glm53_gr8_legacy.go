package repositorycompiler

import (
	"maps"
	"slices"

	"github.com/jj-link/local-model-works/internal/recipe"
)

// The GLM-5.3 gr8 compiler also serves recipe updates: CompileRepositoryUpdate
// compiles the installed revision and the target with the same compiler, and
// the installed manifest is the baseline that distinguishes saved overrides.
// The 2.2.0 recipe was compiled from glm-5.3-exlr8-4x-spark e5a193b5, which
// pinned gr8 v1.0.1 and the a36ae468 release and had no MAX_MODEL_LEN line in
// its .env.example and no default_max_tokens setting. Its reviewed pins and
// text are kept so that the baseline compile reproduces the installed manifest
// exactly.

// glm53GR8Template is the recipe the legacy pins belong to.
const glm53GR8Template = "glm53-exlr8-gr8-spark-tp4"

// glm53GR8ImageLegacy is the image e5a193b5's compose.yaml pins.
const glm53GR8ImageLegacy = "ghcr.io/kindlingai/gr8:v1.0.1@sha256:02e44b9fc971f2acffe117df50de1be829462453287aab2c1d61a31a55738c0b"

// glm53GR8EnvLegacy are the 2.2.0 bindings that differ from the template: the
// image's tag and the release the caches held.
var glm53GR8EnvLegacy = map[string]string{
	"GR8_IMAGE": "ghcr.io/kindlingai/gr8:v1.0.1",
	"MODEL":     "https://huggingface.co/kindlingai/glm-5.3-exlr8-k2-k3-k4@a36ae4680871ffa6412061d5daf66c4d4ad5802c",
}

// glm53GR8MaxModelLenLegacy is the 2.2.0 max_model_len description: unset
// kept gr8's default.
const glm53GR8MaxModelLenLegacy = "gr8 MAX_MODEL_LEN, the longest single request (prompt + max_tokens) the API accepts. The shared KV pool (CAP) is unchanged, so a lower value keeps one session from reserving the whole pool. Unset keeps gr8's default, CAP less the guard rows (485,362 with KV_FORMAT=fp8, 513,522 with int4)."

// glm53GR8Legacy binds the 2.2.0 pins when compose.yaml pins e5a193b5's image.
// Any other image keeps the template's bindings, and verifyComposeImage then
// rejects a source that does not pin the template's image.
func glm53GR8Legacy(manifest *recipe.Manifest, readSource func(string) ([]byte, error)) error {
	content, err := readSource(composeFile)
	if err != nil {
		return layoutError(composeFile, err)
	}
	project, err := parseComposeProject(content)
	if err != nil {
		return layoutError(composeFile, err)
	}
	for _, service := range project.services {
		if ref := service.image.reference; ref == nil || ref.argument != glm53GR8ImageLegacy {
			return nil
		}
	}
	for i := range manifest.Workloads {
		maps.Copy(manifest.Workloads[i].Env, glm53GR8EnvLegacy)
	}
	if parameter := manifest.ParameterByName("max_model_len"); parameter != nil {
		parameter.Description = glm53GR8MaxModelLenLegacy
	}
	manifest.Parameters = slices.DeleteFunc(manifest.Parameters, func(parameter recipe.Parameter) bool {
		return parameter.Name == "default_max_tokens"
	})
	for i := range manifest.Workloads {
		delete(manifest.Workloads[i].Env, "DEFAULT_MAX_TOKENS")
	}
	return nil
}
