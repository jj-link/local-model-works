package deploygroup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jj-link/local-model-works/internal/db"
	"github.com/jj-link/local-model-works/internal/deploy"
	"github.com/jj-link/local-model-works/internal/events"
	"github.com/jj-link/local-model-works/internal/inventory"
	"github.com/jj-link/local-model-works/internal/runs"
	"github.com/jj-link/local-model-works/internal/runtime"
	nodev1 "github.com/jj-link/local-model-works/proto/node/v1"
)

const testManifest = `{
	"apiVersion": "lmw.dev/v1",
	"kind": "Recipe",
	"metadata": {"name": "test-serve", "version": "1", "model": "glm-test"},
	"workloads": [{
		"image": {"reference": "test-serve:latest"},
		"command": ["serve"],
		"resources": {"pids": 64},
		"ports": [{"container": 8888}],
		"readiness": {"httpGet": {"path": "/health", "port": 8888}}
	}]
}`

// fakeNodes satisfies deploy.NodeSender; group tests never dispatch members.
type fakeNodes struct{}

func (fakeNodes) Send(string, *nodev1.ServerMessage) bool { return true }
func (fakeNodes) Online(string) bool                      { return true }

// fakeContainers simulates one node runtime for run-scoped router containers.
type fakeContainers struct {
	mu      sync.Mutex
	offline map[string]bool
	state   map[string]string // node|run -> docker state; absent = missing
	ops     []nodev1.WorkloadOp
	specs   [][]byte
}

func newFakeContainers() *fakeContainers {
	return &fakeContainers{offline: map[string]bool{}, state: map[string]string{}}
}

func (f *fakeContainers) Online(nodeID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.offline[nodeID]
}

func (f *fakeContainers) Do(_ context.Context, nodeID, runID string, op nodev1.WorkloadOp, spec []byte, _ time.Duration) (*nodev1.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offline[nodeID] {
		return nil, fmt.Errorf("node %s offline", nodeID)
	}
	f.ops = append(f.ops, op)
	key := nodeID + "|" + runID
	state, exists := f.state[key]
	missing := &nodev1.CommandResult{Ok: false, Error: "container.missing: lmw-x"}
	switch op {
	case nodev1.WorkloadOp_WORKLOAD_OP_PULL:
		return &nodev1.CommandResult{Ok: true}, nil
	case nodev1.WorkloadOp_WORKLOAD_OP_CREATE:
		if exists {
			return &nodev1.CommandResult{Ok: false, Error: "container.exists: lmw-x"}, nil
		}
		f.specs = append(f.specs, spec)
		f.state[key] = "created"
	case nodev1.WorkloadOp_WORKLOAD_OP_START:
		if !exists {
			return missing, nil
		}
		f.state[key] = "running"
	case nodev1.WorkloadOp_WORKLOAD_OP_STOP:
		if !exists {
			return missing, nil
		}
		f.state[key] = "exited"
	case nodev1.WorkloadOp_WORKLOAD_OP_REMOVE:
		if !exists {
			return missing, nil
		}
		delete(f.state, key)
	case nodev1.WorkloadOp_WORKLOAD_OP_INSPECT:
		if !exists {
			return missing, nil
		}
		return &nodev1.CommandResult{Ok: true, ContainerState: state, ExitCode: 137}, nil
	}
	return &nodev1.CommandResult{Ok: true}, nil
}

func (f *fakeContainers) set(nodeID, groupID, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state[nodeID+"|"+routerRunID(groupID)] = state
}

func (f *fakeContainers) get(nodeID, groupID string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state, ok := f.state[nodeID+"|"+routerRunID(groupID)]
	return state, ok
}

func (f *fakeContainers) takeOps() []nodev1.WorkloadOp {
	f.mu.Lock()
	defer f.mu.Unlock()
	ops := f.ops
	f.ops = nil
	return ops
}

type harness struct {
	svc        *Service
	q          *db.Queries
	dbh        *sql.DB
	bus        *events.EventBus
	runs       *runs.Service
	deploys    *deploy.Service
	containers *fakeContainers
	health     int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	sqlDB, err := db.Open(ctx, filepath.Join(t.TempDir(), "lmw-test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	q := db.New(sqlDB)
	bus := events.NewEventBus(q)
	runsSvc := runs.New(sqlDB, q, bus, t.TempDir())
	deploys := deploy.New(sqlDB, q, bus, runsSvc, fakeNodes{})
	h := &harness{q: q, dbh: sqlDB, bus: bus, runs: runsSvc, deploys: deploys, containers: newFakeContainers(), health: 200}
	h.svc = h.newService()
	return h
}

// newService builds a fresh service over the same database and node runtime,
// as a restarted controller would.
func (h *harness) newService() *Service {
	svc := New(h.dbh, h.q, h.bus, h.runs, h.deploys, h.containers)
	svc.probe = func(context.Context, string) (int, error) {
		if h.health == 0 {
			return 0, errors.New("connection refused")
		}
		return h.health, nil
	}
	return svc
}

func (h *harness) seedNode(t *testing.T, nodeID, address string) {
	t.Helper()
	ctx := context.Background()
	if err := h.q.CreateNode(ctx, db.CreateNodeParams{ID: nodeID, DisplayName: nodeID, Labels: "{}"}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	inv, _ := json.Marshal(inventory.Inventory{Interfaces: []inventory.Interface{{Name: "tailscale0", Addresses: []string{address}}}})
	if err := h.q.SetNodeInventory(ctx, db.SetNodeInventoryParams{ID: nodeID, Inventory: sql.NullString{String: string(inv), Valid: true}}); err != nil {
		t.Fatalf("inventory: %v", err)
	}
}

func (h *harness) seedRecipe(t *testing.T, digest string) {
	t.Helper()
	if err := h.q.CreateRecipe(context.Background(), db.CreateRecipeParams{
		Digest: digest, Name: "test", Version: "1", Source: "{}", Manifest: testManifest,
	}); err != nil {
		t.Fatalf("create recipe: %v", err)
	}
}

// seedDeployment records a healthy deployment whose rank 0 serves on port 8888.
func (h *harness) seedDeployment(t *testing.T, depID, digest, nodeID, host, fabricID string) {
	t.Helper()
	ctx := context.Background()
	placement, _ := json.Marshal(map[string]any{
		"ranks":   map[string]int{nodeID: 0},
		"entries": []deploy.Placement{{NodeID: nodeID, Rank: 0, Port: 8888}},
	})
	if err := h.q.CreateDeployment(ctx, db.CreateDeploymentParams{
		ID: depID, RecipeDigest: digest, Parameters: fmt.Sprintf(`{"id":%q}`, depID), Placement: string(placement),
		Fabric: sql.NullString{String: fabricID, Valid: fabricID != ""},
	}); err != nil {
		t.Fatalf("create deployment: %v", err)
	}
	if _, err := h.dbh.ExecContext(ctx,
		"UPDATE deployments SET observed_state='healthy', endpoint=?, endpoint_model='glm-test' WHERE id=?",
		host+":8888", depID); err != nil {
		t.Fatalf("seed endpoint: %v", err)
	}
}

func (h *harness) seedFabric(t *testing.T, fabricID string, bindings map[string]string) {
	t.Helper()
	var list []map[string]string
	var members []string
	for node, address := range bindings {
		list = append(list, map[string]string{"node_id": node, "interface_name": "enp1", "address": address})
		members = append(members, node)
	}
	b, _ := json.Marshal(list)
	m, _ := json.Marshal(members)
	if err := h.q.CreateFabric(context.Background(), db.CreateFabricParams{
		ID: fabricID, Name: fabricID, Transport: "roce", Members: string(m), Bindings: string(b), Version: "1",
	}); err != nil {
		t.Fatalf("create fabric: %v", err)
	}
}

// seedPair records two healthy deployments of one recipe on node-b and node-c.
func (h *harness) seedPair(t *testing.T) {
	t.Helper()
	h.seedNode(t, "node-a", "100.64.0.1")
	h.seedNode(t, "node-b", "100.64.0.2")
	h.seedNode(t, "node-c", "100.64.0.3")
	h.seedRecipe(t, "sha256:aaa")
	h.seedDeployment(t, "dep-1", "sha256:aaa", "node-b", "100.64.0.2", "")
	h.seedDeployment(t, "dep-2", "sha256:aaa", "node-c", "100.64.0.3", "")
}

func (h *harness) create(t *testing.T) *Group {
	t.Helper()
	g, err := h.svc.Create(context.Background(), CreateRequest{
		Name: "glm", DeploymentIDs: []string{"dep-1", "dep-2"}, RouterNodeID: "node-a", RouterPort: 8890,
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	return g
}

func TestCreateValidatesMembersAndPort(t *testing.T) {
	h := newHarness(t)
	h.seedPair(t)
	ctx := context.Background()
	h.seedRecipe(t, "sha256:bbb")
	h.seedDeployment(t, "dep-other", "sha256:bbb", "node-c", "100.64.0.3", "")

	cases := []struct {
		name string
		req  CreateRequest
		want error
	}{
		{"one member", CreateRequest{Name: "g", DeploymentIDs: []string{"dep-1"}, RouterNodeID: "node-a", RouterPort: 8890}, ErrInvalid},
		{"unknown member", CreateRequest{Name: "g", DeploymentIDs: []string{"dep-1", "nope"}, RouterNodeID: "node-a", RouterPort: 8890}, ErrInvalid},
		{"different recipe", CreateRequest{Name: "g", DeploymentIDs: []string{"dep-1", "dep-other"}, RouterNodeID: "node-a", RouterPort: 8890}, ErrInvalid},
		{"unknown router node", CreateRequest{Name: "g", DeploymentIDs: []string{"dep-1", "dep-2"}, RouterNodeID: "nope", RouterPort: 8890}, ErrInvalid},
	}
	for _, tc := range cases {
		if _, err := h.svc.Create(ctx, tc.req); !errors.Is(err, tc.want) {
			t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}

	// A port held by a deployment lease conflicts.
	if _, err := h.dbh.ExecContext(ctx,
		"INSERT INTO leases(resource, owner_kind, owner_id) VALUES('port:node-a:8890', 'deployment', 'dep-x')"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Create(ctx, CreateRequest{Name: "g", DeploymentIDs: []string{"dep-1", "dep-2"}, RouterNodeID: "node-a", RouterPort: 8890}); !errors.Is(err, ErrConflict) {
		t.Fatalf("port conflict err = %v, want ErrConflict", err)
	}
	var groups int
	if err := h.dbh.QueryRowContext(ctx, "SELECT COUNT(*) FROM deployment_groups").Scan(&groups); err != nil || groups != 0 {
		t.Fatalf("groups after failed create = %d (%v), want 0", groups, err)
	}

	g, err := h.svc.Create(ctx, CreateRequest{Name: "glm", DeploymentIDs: []string{"dep-1", "dep-2"}, RouterNodeID: "node-a", RouterPort: 8891})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !slices.Equal(g.MemberIDs, []string{"dep-1", "dep-2"}) || len(g.Members) != 2 || g.DesiredState != "running" {
		t.Fatalf("group = %+v", g)
	}
	if g.Endpoint == nil || g.Endpoint.Host != "100.64.0.1" || g.Endpoint.Port != 8891 || g.Endpoint.Path != "/health" || g.Endpoint.Model != "glm-test" {
		t.Fatalf("endpoint = %+v", g.Endpoint)
	}
	if g.Router.CapacityPerMember != DefaultCapacityPerMember || g.Router.NodeName != "node-a" {
		t.Fatalf("router = %+v", g.Router)
	}
	if g.Members[0].GroupID == nil || *g.Members[0].GroupID != g.ID {
		t.Fatalf("member group_id = %v, want %s", g.Members[0].GroupID, g.ID)
	}
	var owner string
	if err := h.dbh.QueryRowContext(ctx,
		"SELECT owner_kind FROM leases WHERE resource='port:node-a:8891' AND state='active'").Scan(&owner); err != nil || owner != OwnerKind {
		t.Fatalf("router lease owner = %q (%v), want %s", owner, err, OwnerKind)
	}

	// Members cannot join a second group.
	if _, err := h.svc.Create(ctx, CreateRequest{Name: "again", DeploymentIDs: []string{"dep-2", "dep-1"}, RouterNodeID: "node-a", RouterPort: 8892}); !errors.Is(err, ErrConflict) {
		t.Fatalf("already grouped err = %v, want ErrConflict", err)
	}
	// Grouped deployments cannot be deleted.
	if err := h.deploys.Delete(ctx, "dep-1"); !errors.Is(err, deploy.ErrConflict) || !strings.Contains(err.Error(), `"glm"`) {
		t.Fatalf("delete grouped deployment err = %v, want conflict naming the group", err)
	}
}

func TestObservedState(t *testing.T) {
	cases := []struct {
		desired, router string
		members         []string
		want            string
	}{
		{"running", "running", []string{"healthy", "healthy"}, "healthy"},
		{"running", "running", []string{"healthy", "failed"}, "degraded"},
		{"running", "running", []string{"starting", "failed"}, "starting"},
		{"running", "running", []string{"failed", "stopped"}, "failed"},
		{"running", "starting", []string{"healthy", "healthy"}, "starting"},
		{"running", "unknown", []string{"healthy", "healthy"}, "starting"},
		{"running", "failed", []string{"healthy", "healthy"}, "failed"},
		{"running", "stopped", []string{"stopped", "stopped"}, "stopped"},
		{"stopped", "stopped", []string{"stopped", "stopped"}, "stopped"},
		{"stopped", "stopped", []string{"stopping", "stopped"}, "stopping"},
		{"stopped", "running", []string{"stopped", "stopped"}, "stopping"},
	}
	for _, tc := range cases {
		if got := observedState(tc.desired, tc.router, tc.members); got != tc.want {
			t.Errorf("observedState(%s, %s, %v) = %s, want %s", tc.desired, tc.router, tc.members, got, tc.want)
		}
	}
}

func TestMemberBackendUsesRankZeroFabricAddress(t *testing.T) {
	h := newHarness(t)
	h.seedNode(t, "node-b", "100.64.0.2")
	h.seedNode(t, "node-c", "100.64.0.3")
	h.seedRecipe(t, "sha256:aaa")
	h.seedFabric(t, "fab-1", map[string]string{"node-b": "10.10.0.12/24", "node-c": "10.10.0.13"})
	h.seedDeployment(t, "dep-fabric", "sha256:aaa", "node-b", "100.64.0.2", "fab-1")
	h.seedDeployment(t, "dep-plain", "sha256:aaa", "node-c", "100.64.0.3", "")
	ctx := context.Background()

	for depID, want := range map[string]string{
		"dep-fabric": "http://10.10.0.12:8888",
		"dep-plain":  "http://100.64.0.3:8888",
	} {
		member, err := h.deploys.Get(ctx, depID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := h.svc.memberBackend(ctx, member)
		if err != nil || got != want {
			t.Fatalf("%s backend = %q (%v), want %s", depID, got, err, want)
		}
	}

	// A stopped member without fabric keeps its rank-0 node address.
	if _, err := h.dbh.ExecContext(ctx, "UPDATE deployments SET endpoint=NULL WHERE id='dep-plain'"); err != nil {
		t.Fatal(err)
	}
	member, _ := h.deploys.Get(ctx, "dep-plain")
	if got, err := h.svc.memberBackend(ctx, member); err != nil || got != "http://100.64.0.3:8888" {
		t.Fatalf("stopped backend = %q (%v)", got, err)
	}
}

func TestRouterSpecIsHardenedHostNetworkRouter(t *testing.T) {
	spec, specJSON, digest, err := routerSpec(routerConfig{
		GroupID: "g1", Port: 8890, Capacity: 3,
		Backends: []string{"http://10.10.0.12:8888", "http://10.10.0.11:8888"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if spec.NetworkMode != "host" || !spec.ReadonlyRootfs || !spec.NoNewPrivileges ||
		!slices.Equal(spec.CapDrop, []string{"ALL"}) || spec.PidsLimit == 0 || spec.MemoryBytes == 0 {
		t.Fatalf("spec not hardened: %+v", spec)
	}
	if runtime.ImageRef(spec) != routerImage || spec.ImageDigest == "" || spec.Image != "python:3.12-slim" {
		t.Fatalf("image = %s", runtime.ImageRef(spec))
	}
	wantArgs := []string{"--listen", "0.0.0.0:8890", "--backend", "http://10.10.0.12:8888",
		"--backend", "http://10.10.0.11:8888", "--capacity", "3"}
	if len(spec.Cmd) != 4+len(wantArgs) || spec.Cmd[0] != "python3" || spec.Cmd[3] != routerScriptB64 ||
		!slices.Equal(spec.Cmd[4:], wantArgs) {
		t.Fatalf("cmd = %q", spec.Cmd)
	}
	if err := runtime.ValidateManagedSpec(spec); err != nil {
		t.Fatalf("managed spec: %v", err)
	}
	if spec.Labels[runtime.LabelRun] != "deployment-group-g1" || spec.Labels[runtime.LabelDeployment] != "" ||
		spec.Labels[runtime.LabelRank] != "0" || spec.Labels[LabelGroup] != "g1" {
		t.Fatalf("labels = %v", spec.Labels)
	}
	if !strings.Contains(routerScript, "request_queue_size = 1024") || !strings.Contains(routerScript, "X-Routed-To") {
		t.Fatalf("embedded router script is not the replica router")
	}
	// The digest is stable and changes with the backend set.
	_, again, digestAgain, _ := routerSpec(routerConfig{GroupID: "g1", Port: 8890, Capacity: 3,
		Backends: []string{"http://10.10.0.12:8888", "http://10.10.0.11:8888"}})
	_, _, otherDigest, _ := routerSpec(routerConfig{GroupID: "g1", Port: 8890, Capacity: 3,
		Backends: []string{"http://10.10.0.12:8888"}})
	if digest != digestAgain || string(specJSON) != string(again) || digest == otherDigest {
		t.Fatalf("digest stability: %s %s %s", digest, digestAgain, otherDigest)
	}
}

func routerRow(t *testing.T, h *harness, groupID string) db.DeploymentGroup {
	t.Helper()
	row, err := h.q.GetDeploymentGroup(context.Background(), groupID)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestReconcileCreatesAdoptsAndRecreatesExitedRouter(t *testing.T) {
	h := newHarness(t)
	h.seedPair(t)
	ctx := context.Background()
	g := h.create(t)

	h.svc.Reconcile(ctx)
	if ops := h.containers.takeOps(); !slices.Equal(ops, []nodev1.WorkloadOp{
		nodev1.WorkloadOp_WORKLOAD_OP_INSPECT, nodev1.WorkloadOp_WORKLOAD_OP_PULL,
		nodev1.WorkloadOp_WORKLOAD_OP_CREATE, nodev1.WorkloadOp_WORKLOAD_OP_START,
	}) {
		t.Fatalf("first pass ops = %v", ops)
	}
	if state, _ := h.containers.get("node-a", g.ID); state != "running" {
		t.Fatalf("router container = %s, want running", state)
	}
	var created runtime.ContainerSpec
	if err := json.Unmarshal(h.containers.specs[0], &created); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(created.Cmd, "http://100.64.0.2:8888") || !slices.Contains(created.Cmd, "http://100.64.0.3:8888") {
		t.Fatalf("router backends = %q", created.Cmd)
	}
	if row := routerRow(t, h, g.ID); row.RouterState != "starting" || !row.RouterSpecDigest.Valid {
		t.Fatalf("router after create = %s digest %v", row.RouterState, row.RouterSpecDigest)
	}

	// Healthy probe of the running router: running, no re-create.
	h.svc.Reconcile(ctx)
	if ops := h.containers.takeOps(); !slices.Equal(ops, []nodev1.WorkloadOp{nodev1.WorkloadOp_WORKLOAD_OP_INSPECT}) {
		t.Fatalf("steady ops = %v", ops)
	}
	view, _ := h.svc.Get(ctx, g.ID)
	if view.Router.State != "running" || view.ObservedState != "healthy" {
		t.Fatalf("group = router %s observed %s", view.Router.State, view.ObservedState)
	}

	// A restarted controller adopts the running router instead of duplicating it.
	restarted := h.newService()
	restarted.Reconcile(ctx)
	if ops := h.containers.takeOps(); !slices.Equal(ops, []nodev1.WorkloadOp{nodev1.WorkloadOp_WORKLOAD_OP_INSPECT}) {
		t.Fatalf("adopt ops = %v", ops)
	}

	// The router exited (Docker restart policy is "no"): re-created.
	h.containers.set("node-a", g.ID, "exited")
	restarted.Reconcile(ctx)
	ops := h.containers.takeOps()
	if !slices.Contains(ops, nodev1.WorkloadOp_WORKLOAD_OP_REMOVE) || ops[len(ops)-1] != nodev1.WorkloadOp_WORKLOAD_OP_START {
		t.Fatalf("recreate ops = %v", ops)
	}
	if state, _ := h.containers.get("node-a", g.ID); state != "running" {
		t.Fatalf("router container after recreate = %s", state)
	}
	if row := routerRow(t, h, g.ID); row.RouterState != "starting" || !strings.Contains(row.RouterDiagnostic.String, "exited") {
		t.Fatalf("router after recreate = %s %q", row.RouterState, row.RouterDiagnostic.String)
	}

	// Unanswered probes of a running router eventually mark it failed.
	h.health = 0
	for range failedProbes {
		restarted.Reconcile(ctx)
	}
	if row := routerRow(t, h, g.ID); row.RouterState != "failed" {
		t.Fatalf("router after failed probes = %s", row.RouterState)
	}

	// An offline router node is reported, not acted on.
	h.containers.mu.Lock()
	h.containers.offline["node-a"] = true
	h.containers.mu.Unlock()
	restarted.Reconcile(ctx)
	if row := routerRow(t, h, g.ID); row.RouterState != "failed" || !strings.Contains(row.RouterDiagnostic.String, "offline") {
		t.Fatalf("router with offline node = %s %q", row.RouterState, row.RouterDiagnostic.String)
	}
}

func TestDeleteRemovesRouterReleasesLeaseKeepsMembers(t *testing.T) {
	h := newHarness(t)
	h.seedPair(t)
	ctx := context.Background()
	g := h.create(t)
	h.svc.Reconcile(ctx)

	if err := h.svc.Delete(ctx, g.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := h.containers.get("node-a", g.ID); ok {
		t.Fatalf("router container still present")
	}
	var active int
	if err := h.dbh.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM leases WHERE owner_kind=? AND owner_id=? AND state='active'", OwnerKind, g.ID).Scan(&active); err != nil || active != 0 {
		t.Fatalf("active group leases = %d (%v)", active, err)
	}
	if _, err := h.svc.Get(ctx, g.ID); !errors.Is(err, ErrUnknown) {
		t.Fatalf("get after delete = %v", err)
	}
	member, err := h.deploys.Get(ctx, "dep-1")
	if err != nil || member.GroupID != nil || member.DesiredState != "running" {
		t.Fatalf("member after group delete = %+v (%v)", member, err)
	}
}
