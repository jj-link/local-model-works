package deploy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/jj-link/local-model-works/internal/db"
	"github.com/jj-link/local-model-works/internal/diag"
	"github.com/jj-link/local-model-works/internal/recipe"
	"github.com/jj-link/local-model-works/internal/recipe/repositorycompiler"
	"github.com/jj-link/local-model-works/internal/runtime"
	nodev1 "github.com/jj-link/local-model-works/proto/node/v1"
)

func compileGLM53GR8(t *testing.T) []byte {
	t.Helper()
	validator, err := recipe.NewValidator()
	if err != nil {
		t.Fatal(err)
	}
	id, _, _, err := recipe.RepositoryIdentity(recipe.Source{URL: repositorycompiler.GLM53GR8RepositoryURL, Path: "."})
	if err != nil {
		t.Fatal(err)
	}
	source := recipe.RepositorySource{URL: repositorycompiler.GLM53GR8RepositoryURL, Path: ".", CommitSHA: "1e1ca7ee8ac4fd6b3756b6969109449c2d6ec8cd", RepositoryID: id}
	compiler, ok := repositorycompiler.NewRegistry(validator).LookupUpstream(source)
	if !ok {
		t.Fatal("GLM-5.3 Compose project is not registered")
	}
	packed, err := compiler.CompileRetained(context.Background(), source, func(name string) ([]byte, error) {
		return os.ReadFile(filepath.Join("..", "recipe", "repositorycompiler", "testdata", "glm53-exlr8-gr8-spark-tp4", name))
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return packed.ConfigJSON
}

func glm53GR8Request() PlanRequest {
	request := PlanRequest{RecipeDigest: "recipe-glm53-gr8", Parameters: map[string]any{
		"gr8_cache": "/home/jjlink/gr8/cache",
		"gr8_home":  "/home/jjlink/gr8/home",
	}}
	for rank, spark := range dsgb10Sparks {
		request.Placements = append(request.Placements, PlacementOverride{NodeID: spark.node, Rank: int32(rank)})
	}
	return request
}

func TestGLM53GR8FourSparkPlanStartAndStop(t *testing.T) {
	ctx := context.Background()
	manifest := compileGLM53GR8(t)
	old := newFourSparkHarness(t, "recipe-glm53-gr8", manifest, runtime.UpstreamProtocolFeature, runtime.UpstreamConfigurationProtocolFeature, runtime.UpstreamStatusProtocolFeature)
	blocked, err := old.svc.Plan(ctx, glm53GR8Request())
	if err != nil {
		t.Fatal(err)
	}
	if blocked.Ready || !slices.ContainsFunc(blocked.Diagnostics, func(d diag.Diagnostic) bool { return d.Code == "upstream.stop_timeout_unavailable" }) {
		t.Fatalf("agents that stop after 15 s accepted: %+v", blocked.Diagnostics)
	}

	h := newFourSparkHarness(t, "recipe-glm53-gr8", manifest, runtime.UpstreamProtocolFeature, runtime.UpstreamConfigurationProtocolFeature, runtime.UpstreamStopTimeoutProtocolFeature)
	plan, err := h.svc.Plan(ctx, glm53GR8Request())
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Ready {
		t.Fatalf("four-Spark plan not ready: %+v %+v", plan.Diagnostics, plan.Conflicts)
	}
	if plan.Fabric == nil || *plan.Fabric != "fabric-switch" {
		t.Fatalf("switched four-member fabric not selected: %v", plan.Fabric)
	}
	if plan.Endpoint.Host != "100.64.0.4" || plan.Endpoint.Port != 8888 || plan.Endpoint.Path != "/health" {
		t.Fatalf("endpoint must be the head's port 8888: %+v", plan.Endpoint)
	}
	// Every rank runs the same project with the same .env; PEERS lists the
	// fabric addresses in placement order, so rank 0 is the API head.
	if len(plan.Upstream) != 4 {
		t.Fatalf("upstream previews = %d", len(plan.Upstream))
	}
	var environment map[string]string
	for _, preview := range plan.Upstream {
		execution := preview.Execution
		if execution.StopTimeoutSeconds != 180 || !reflect.DeepEqual(execution.Containers, []string{"glm53-4x-spark"}) ||
			!reflect.DeepEqual(execution.Start, []string{"docker", "compose", "up", "-d", "--pull", "never"}) || len(preview.Configuration) != 0 {
			t.Fatalf("rank %d preview: %+v", preview.Rank, preview)
		}
		if environment == nil {
			environment = preview.Environment
		} else if !reflect.DeepEqual(environment, preview.Environment) {
			t.Fatalf("rank %d environment differs: %v vs %v", preview.Rank, preview.Environment, environment)
		}
	}
	for key, want := range map[string]string{
		"PEERS": "10.10.0.14,10.10.0.11,10.10.0.12,10.10.0.13", "PORT": "8888",
		"GR8_CACHE": "/home/jjlink/gr8/cache", "GR8_HOME": "/home/jjlink/gr8/home",
		"KV_STORE": "", "GR8_STOP_GRACE": "150s", "GR8_IMAGE": "ghcr.io/kindlingai/gr8:v1.1.1",
	} {
		if got, ok := environment[key]; !ok || got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	// The port reservation follows the existing source-owned convention: each
	// placement reserves the serving port on its node. Only rank 0 serves it.
	if len(plan.Ports) != 4 {
		t.Fatalf("ports = %+v", plan.Ports)
	}
	for _, port := range plan.Ports {
		if port.HostPort != 8888 {
			t.Fatalf("port = %+v", port)
		}
	}

	request := glm53GR8Request()
	deployment, err := h.createReviewed(ctx, CreateRequest{RecipeDigest: request.RecipeDigest, Placements: request.Placements, Parameters: request.Parameters})
	if err != nil {
		t.Fatal(err)
	}
	waitAcquisition(t, h.svc)
	h.svc.readinessProbe = func(_ context.Context, row db.GetDeploymentRow) (bool, string) {
		return row.Endpoint.String == "100.64.0.4:8888", "waiting for the head endpoint"
	}
	specs := map[string]runtime.ContainerSpec{}
	for _, sent := range h.nodes.workloadCommands() {
		command := sent.msg.GetWorkloadCommand()
		if command.GetOp() != nodev1.WorkloadOp_WORKLOAD_OP_CREATE {
			continue
		}
		var spec runtime.ContainerSpec
		if err := json.Unmarshal(command.GetContainerSpec(), &spec); err != nil {
			t.Fatal(err)
		}
		specs[sent.nodeID] = spec
		h.svc.OnCommandResult(ctx, &nodev1.CommandResult{CommandId: command.GetCommandId(), Ok: true})
	}
	if len(specs) != 4 {
		t.Fatalf("created %d ranks, want 4", len(specs))
	}
	for node, spec := range specs {
		if spec.Upstream == nil || spec.Upstream.ObserveOnly || spec.Upstream.StopTimeoutSeconds != 180 ||
			!reflect.DeepEqual(spec.Upstream.Containers, []string{"glm53-4x-spark"}) || !slices.Contains(spec.Env, "PEERS=10.10.0.14,10.10.0.11,10.10.0.12,10.10.0.13") {
			t.Fatalf("%s must run the project itself and wait 180 s to stop it: %+v", node, spec.Upstream)
		}
	}
	// No coordinator: every rank starts at once.
	started := 0
	for _, sent := range h.nodes.workloadCommands() {
		command := sent.msg.GetWorkloadCommand()
		if command.GetOp() == nodev1.WorkloadOp_WORKLOAD_OP_START {
			started++
			h.svc.OnCommandResult(ctx, &nodev1.CommandResult{CommandId: command.GetCommandId(), Ok: true})
		}
	}
	if started != 4 {
		t.Fatalf("started %d ranks, want 4", started)
	}
	for rank, spark := range dsgb10Sparks {
		h.svc.OnStateUpdate(ctx, spark.node, &nodev1.StateUpdate{DeploymentId: deployment.ID, RunId: deployment.RunID, Rank: int32(rank), State: "running"})
	}
	row := deploymentRow(t, h, deployment.ID)
	if row.ObservedState != "healthy" || row.Endpoint.String != "100.64.0.4:8888" {
		t.Fatalf("four running ranks: observed %s at %s", row.ObservedState, row.Endpoint.String)
	}

	before := len(h.nodes.workloadCommands())
	if _, err := h.svc.Stop(ctx, deployment.ID); err != nil {
		t.Fatal(err)
	}
	stopped := map[string]bool{}
	for _, sent := range h.nodes.workloadCommands()[before:] {
		if sent.msg.GetWorkloadCommand().GetOp() == nodev1.WorkloadOp_WORKLOAD_OP_STOP {
			stopped[sent.nodeID] = true
		}
	}
	if len(stopped) != 4 {
		t.Fatalf("stop reached %v, want all four Sparks", stopped)
	}
}

// A package update rebuilds each Spark's .env from the installation's frozen
// inputs. PEERS holds every rank's fabric address in one value, so each
// address must be recovered from it, not looked up on the current fabric.
func TestGLM53GR8InstallationUpdateRecoversPeers(t *testing.T) {
	ctx := context.Background()
	manifest := compileGLM53GR8(t)
	h := newFourSparkHarness(t, "recipe-glm53-gr8", manifest, runtime.UpstreamProtocolFeature, runtime.UpstreamConfigurationProtocolFeature, runtime.UpstreamStopTimeoutProtocolFeature)
	request := glm53GR8Request()
	request.Parameters["default_max_tokens"] = 65536
	if _, err := h.createReviewed(ctx, CreateRequest{RecipeDigest: request.RecipeDigest, Placements: request.Placements, Parameters: request.Parameters}); err != nil {
		t.Fatal(err)
	}
	waitAcquisition(t, h.svc)
	target, err := recipe.Parse(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, spark := range dsgb10Sparks {
		inputs, err := h.svc.installationUpdateSpecs(ctx, spark.node, "sha256:target", target)
		if err != nil {
			t.Fatalf("%s: %v", spark.node, err)
		}
		if len(inputs) != 1 {
			t.Fatalf("%s: installations = %d", spark.node, len(inputs))
		}
		var spec runtime.ContainerSpec
		if err := json.Unmarshal(inputs[0].Spec, &spec); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"PEERS=10.10.0.14,10.10.0.11,10.10.0.12,10.10.0.13", "DEFAULT_MAX_TOKENS=65536"} {
			if !slices.Contains(spec.Env, want) {
				t.Fatalf("%s: rebuilt .env lacks %s: %v", spark.node, want, spec.Env)
			}
		}
	}
}
