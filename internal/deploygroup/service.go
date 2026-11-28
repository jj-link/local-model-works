// Package deploygroup owns replica groups: several running deployments of one
// recipe served behind one LMW-managed router container. Members keep their
// own lifecycle; the group owns the router, its port lease, and the combined
// view the console renders as one row.
package deploygroup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jj-link/local-model-works/internal/commands"
	"github.com/jj-link/local-model-works/internal/db"
	"github.com/jj-link/local-model-works/internal/deploy"
	"github.com/jj-link/local-model-works/internal/events"
	"github.com/jj-link/local-model-works/internal/fabric"
	"github.com/jj-link/local-model-works/internal/id"
	"github.com/jj-link/local-model-works/internal/nodes"
	"github.com/jj-link/local-model-works/internal/runs"
	"github.com/jj-link/local-model-works/internal/workload"
	nodev1 "github.com/jj-link/local-model-works/proto/node/v1"
)

// OwnerKind owns a group's router port lease.
const OwnerKind = "deployment-group"

// DefaultCapacityPerMember is the concurrent streams the router sends to one
// member before overflowing a conversation to another member.
const DefaultCapacityPerMember = 4

// healthPath is the router's health route, advertised as the group endpoint path.
const healthPath = "/health"

// Sentinel errors; the API layer maps these to status codes.
var (
	ErrUnknown  = errors.New("unknown deployment group")
	ErrInvalid  = errors.New("invalid deployment group")
	ErrConflict = errors.New("deployment group conflict")
)

// Deployments is the member lifecycle the group drives (deploy.Service).
type Deployments interface {
	Get(ctx context.Context, id string) (*deploy.Deployment, error)
	Start(ctx context.Context, id string) (*deploy.Deployment, error)
	Stop(ctx context.Context, id string) (*deploy.Deployment, error)
}

// Containers dispatches acknowledged router container operations to nodes.
type Containers interface {
	Online(nodeID string) bool
	Do(ctx context.Context, nodeID, runID string, op nodev1.WorkloadOp, spec []byte, timeout time.Duration) (*nodev1.CommandResult, error)
}

// WorkloadContainers runs router operations through internal/workload, the
// same ad-hoc container path the benchmark grader uses.
type WorkloadContainers struct {
	Nodes    *nodes.Registry
	Commands *commands.Broker
}

// Online reports whether nodeID has a live agent session.
func (w WorkloadContainers) Online(nodeID string) bool { return w.Nodes.Online(nodeID) }

// Do sends one workload operation for the run-scoped router identity.
func (w WorkloadContainers) Do(ctx context.Context, nodeID, runID string, op nodev1.WorkloadOp, spec []byte, timeout time.Duration) (*nodev1.CommandResult, error) {
	return workload.New(w.Nodes, w.Commands, nodeID, "", runID, 0).Do(ctx, op, spec, timeout)
}

// Router is the group's router view.
type Router struct {
	NodeID            string `json:"node_id"`
	NodeName          string `json:"node_name,omitempty"`
	Port              int    `json:"port"`
	CapacityPerMember int    `json:"capacity_per_member"`
	State             string `json:"state"`
	Diagnostic        string `json:"diagnostic,omitempty"`
}

// Group is the API view (openapi DeploymentGroup).
type Group struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	MemberIDs     []string            `json:"member_ids"`
	Members       []deploy.Deployment `json:"members"`
	RecipeDigest  string              `json:"recipe_digest,omitempty"`
	RecipeName    string              `json:"recipe_name,omitempty"`
	RecipeVersion string              `json:"recipe_version,omitempty"`
	Engine        string              `json:"engine,omitempty"`
	Endpoint      *deploy.Endpoint    `json:"endpoint,omitempty"`
	Router        Router              `json:"router"`
	DesiredState  string              `json:"desired_state"`
	ObservedState string              `json:"observed_state"`
	CreatedAt     string              `json:"created_at"`
	UpdatedAt     string              `json:"updated_at"`
}

// CreateRequest is the openapi DeploymentGroupCreateRequest.
type CreateRequest struct {
	Name              string   `json:"name"`
	DeploymentIDs     []string `json:"deployment_ids"`
	RouterNodeID      string   `json:"router_node_id"`
	RouterPort        int      `json:"router_port"`
	CapacityPerMember *int     `json:"capacity_per_member,omitempty"`
}

// Service is the deployment group domain service.
type Service struct {
	db         *sql.DB
	q          *db.Queries
	bus        *events.EventBus
	runs       *runs.Service
	deploys    Deployments
	containers Containers
	// probe GETs a router URL and returns its HTTP status.
	probe func(ctx context.Context, url string) (int, error)
	kick  chan struct{}

	mu            sync.Mutex
	locks         map[string]*sync.Mutex
	probeFailures map[string]int
}

// New builds the service. Run starts its reconcile loop.
func New(dbh *sql.DB, q *db.Queries, bus *events.EventBus, runsSvc *runs.Service, deploys Deployments, containers Containers) *Service {
	return &Service{
		db: dbh, q: q, bus: bus, runs: runsSvc, deploys: deploys, containers: containers,
		probe:         probeHTTP,
		kick:          make(chan struct{}, 1),
		locks:         map[string]*sync.Mutex{},
		probeFailures: map[string]int{},
	}
}

func probeHTTP(ctx context.Context, url string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// lock serializes every router operation of one group.
func (s *Service) lock(groupID string) func() {
	s.mu.Lock()
	l, ok := s.locks[groupID]
	if !ok {
		l = &sync.Mutex{}
		s.locks[groupID] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// wake asks the reconcile loop for an immediate pass.
func (s *Service) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// ---------------------------------------------------------------- create

// Create validates the members and router port, records the group with its
// port lease, and asks the reconciler to start the router when the members
// are running.
func (s *Service) Create(ctx context.Context, req CreateRequest) (*Group, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, fmt.Errorf("%w: name is required", ErrInvalid)
	}
	if len(req.DeploymentIDs) < 2 {
		return nil, fmt.Errorf("%w: a group needs at least two deployments", ErrInvalid)
	}
	if req.RouterPort < 1 || req.RouterPort > 65535 {
		return nil, fmt.Errorf("%w: router_port must be 1-65535", ErrInvalid)
	}
	capacity := DefaultCapacityPerMember
	if req.CapacityPerMember != nil {
		capacity = *req.CapacityPerMember
	}
	if capacity < 1 {
		return nil, fmt.Errorf("%w: capacity_per_member must be at least 1", ErrInvalid)
	}
	if _, err := s.q.GetNode(ctx, req.RouterNodeID); err != nil {
		return nil, fmt.Errorf("%w: unknown router node %q", ErrInvalid, req.RouterNodeID)
	}
	seen := map[string]bool{}
	desired := "running"
	var digest string
	for _, depID := range req.DeploymentIDs {
		if seen[depID] {
			return nil, fmt.Errorf("%w: deployment %s is listed twice", ErrInvalid, depID)
		}
		seen[depID] = true
		member, err := s.deploys.Get(ctx, depID)
		if err != nil {
			if errors.Is(err, deploy.ErrUnknown) {
				return nil, fmt.Errorf("%w: unknown deployment %s", ErrInvalid, depID)
			}
			return nil, err
		}
		if member.GroupID != nil {
			return nil, fmt.Errorf("%w: deployment %s is already in deployment group %s", ErrConflict, depID, *member.GroupID)
		}
		if digest == "" {
			digest = member.RecipeDigest
		} else if member.RecipeDigest != digest {
			return nil, fmt.Errorf("%w: deployment %s runs recipe %s, not %s; members must share one recipe", ErrInvalid, depID, member.RecipeDigest, digest)
		}
		if _, err := s.memberBackend(ctx, member); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if member.DesiredState != "running" {
			desired = "stopped"
		}
	}
	groupID, err := id.New()
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	qtx := s.q.WithTx(tx)
	if err := qtx.CreateDeploymentGroup(ctx, db.CreateDeploymentGroupParams{
		ID: groupID, Name: name, RouterNodeID: req.RouterNodeID, RouterPort: int64(req.RouterPort),
		CapacityPerMember: int64(capacity), DesiredState: desired,
	}); err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("%w: a deployment group named %q already exists", ErrConflict, name)
		}
		return nil, err
	}
	for position, depID := range req.DeploymentIDs {
		if err := qtx.AddDeploymentGroupMember(ctx, db.AddDeploymentGroupMemberParams{
			GroupID: groupID, DeploymentID: depID, Position: int64(position),
		}); err != nil {
			if isUniqueViolation(err) {
				return nil, fmt.Errorf("%w: deployment %s is already in a deployment group", ErrConflict, depID)
			}
			return nil, err
		}
	}
	if desired == "stopped" {
		if err := qtx.UpdateDeploymentGroupRouter(ctx, db.UpdateDeploymentGroupRouterParams{RouterState: "stopped", ID: groupID}); err != nil {
			return nil, err
		}
	}
	if desired == "running" {
		if err := s.runs.AcquireLeases(ctx, qtx, OwnerKind, groupID, []string{portResource(req.RouterNodeID, req.RouterPort)}); err != nil {
			return nil, fmt.Errorf("%w: router port: %v", ErrConflict, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.publish(ctx, "deployment_group.created", groupID, map[string]any{"name": name})
	s.wake()
	return s.Get(ctx, groupID)
}

func portResource(nodeID string, port int) string {
	return fmt.Sprintf("port:%s:%d", nodeID, port)
}

func isUniqueViolation(err error) bool {
	return strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// ---------------------------------------------------------------- views

// Get returns one group view.
func (s *Service) Get(ctx context.Context, groupID string) (*Group, error) {
	row, err := s.q.GetDeploymentGroup(ctx, groupID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUnknown
		}
		return nil, err
	}
	members, err := s.memberIDs(ctx)
	if err != nil {
		return nil, err
	}
	return s.view(ctx, row, members[groupID])
}

// List returns every group view, newest first.
func (s *Service) List(ctx context.Context) ([]Group, error) {
	rows, err := s.q.ListDeploymentGroups(ctx)
	if err != nil {
		return nil, err
	}
	members, err := s.memberIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Group, 0, len(rows))
	for _, row := range rows {
		g, err := s.view(ctx, row, members[row.ID])
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	return out, nil
}

// memberIDs maps group id to member deployment ids in position order.
func (s *Service) memberIDs(ctx context.Context) (map[string][]string, error) {
	rows, err := s.q.ListDeploymentGroupMembers(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, row := range rows {
		out[row.GroupID] = append(out[row.GroupID], row.DeploymentID)
	}
	return out, nil
}

func (s *Service) view(ctx context.Context, row db.DeploymentGroup, memberIDs []string) (*Group, error) {
	g := &Group{
		ID: row.ID, Name: row.Name, MemberIDs: memberIDs, Members: []deploy.Deployment{},
		Router: Router{
			NodeID: row.RouterNodeID, Port: int(row.RouterPort),
			CapacityPerMember: int(row.CapacityPerMember), State: row.RouterState,
			Diagnostic: row.RouterDiagnostic.String,
		},
		DesiredState: row.DesiredState, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	if g.MemberIDs == nil {
		g.MemberIDs = []string{}
	}
	states := make([]string, 0, len(memberIDs))
	model := ""
	for _, depID := range memberIDs {
		member, err := s.deploys.Get(ctx, depID)
		if err != nil {
			if errors.Is(err, deploy.ErrUnknown) {
				states = append(states, "unknown")
				continue
			}
			return nil, err
		}
		g.Members = append(g.Members, *member)
		states = append(states, member.ObservedState)
		if g.RecipeDigest == "" {
			g.RecipeDigest, g.RecipeName, g.RecipeVersion, g.Engine = member.RecipeDigest, member.RecipeName, member.RecipeVersion, member.Engine
		}
		if model == "" && member.Endpoint != nil {
			model = member.Endpoint.Model
		}
	}
	g.Endpoint = &deploy.Endpoint{Port: int32(row.RouterPort), Path: healthPath, Model: model}
	if node, err := s.q.GetNode(ctx, row.RouterNodeID); err == nil {
		g.Router.NodeName = node.DisplayName
		g.Endpoint.Host = deploy.NodeAddress(node)
	}
	g.ObservedState = observedState(row.DesiredState, row.RouterState, states)
	return g, nil
}

// observedState combines the router and member states into one group state.
func observedState(desired, router string, members []string) string {
	healthy, stopped, starting := 0, 0, 0
	for _, state := range members {
		switch state {
		case "healthy":
			healthy++
		case "stopped":
			stopped++
		case "preparing", "starting", "unknown":
			starting++
		}
	}
	allStopped := stopped == len(members)
	if desired == "stopped" {
		if router == "stopped" && allStopped {
			return "stopped"
		}
		return "stopping"
	}
	switch router {
	case "running":
		switch {
		case healthy == len(members):
			return "healthy"
		case healthy > 0:
			return "degraded"
		case starting > 0:
			return "starting"
		default:
			return "failed"
		}
	case "failed":
		return "failed"
	case "stopped":
		if allStopped {
			return "stopped"
		}
	}
	return "starting"
}

// memberBackend is the URL the router uses for one member: the fabric binding
// address of its rank-0 node plus its serving port, else its endpoint host.
func (s *Service) memberBackend(ctx context.Context, member *deploy.Deployment) (string, error) {
	var rank0 *deploy.Placement
	for i := range member.Placements {
		if member.Placements[i].Rank == 0 {
			rank0 = &member.Placements[i]
			break
		}
	}
	port := int32(0)
	if rank0 != nil {
		port = rank0.Port
	}
	if port == 0 && member.Endpoint != nil {
		port = member.Endpoint.Port
	}
	if port == 0 {
		return "", fmt.Errorf("deployment %s has no serving port", member.ID)
	}
	host := ""
	if member.Fabric != nil && rank0 != nil {
		row, err := s.q.GetFabric(ctx, *member.Fabric)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if err == nil {
			for _, binding := range fabric.ParseBindings(row.Bindings) {
				if binding.NodeID == rank0.NodeID {
					host, _, _ = strings.Cut(strings.TrimSpace(binding.Address), "/")
					break
				}
			}
		}
	}
	if host == "" && member.Endpoint != nil {
		host = member.Endpoint.Host
	}
	if host == "" && rank0 != nil {
		// A stopped member has no endpoint; its rank-0 node address is the
		// host the planner gives it again on start.
		if node, err := s.q.GetNode(ctx, rank0.NodeID); err == nil {
			host = deploy.NodeAddress(node)
		}
	}
	if host == "" {
		return "", fmt.Errorf("deployment %s has no serving address", member.ID)
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(int(port))), nil
}

// ---------------------------------------------------------------- lifecycle

// Start starts stopped members through the deploy service, then the router.
func (s *Service) Start(ctx context.Context, groupID string) (*Group, error) {
	unlock := s.lock(groupID)
	defer unlock()
	row, err := s.q.GetDeploymentGroup(ctx, groupID)
	if err != nil {
		return nil, ErrUnknown
	}
	members, err := s.memberIDs(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	qtx := s.q.WithTx(tx)
	resource := portResource(row.RouterNodeID, int(row.RouterPort))
	owners, err := qtx.ActiveLeaseOwners(ctx, resource)
	if err != nil {
		return nil, err
	}
	owned := false
	for _, owner := range owners {
		if owner.OwnerKind == OwnerKind && owner.OwnerID == groupID {
			owned = true
			break
		}
	}
	if !owned {
		if err := s.runs.AcquireLeases(ctx, qtx, OwnerKind, groupID, []string{resource}); err != nil {
			return nil, fmt.Errorf("%w: router port: %v", ErrConflict, err)
		}
	}
	if err := qtx.SetDeploymentGroupDesiredState(ctx, db.SetDeploymentGroupDesiredStateParams{DesiredState: "running", ID: groupID}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	var errs []error
	for _, depID := range members[groupID] {
		member, err := s.deploys.Get(ctx, depID)
		if err != nil {
			errs = append(errs, fmt.Errorf("deployment %s: %w", depID, err))
			continue
		}
		if member.DesiredState == "running" {
			continue
		}
		if _, err := s.deploys.Start(ctx, depID); err != nil {
			errs = append(errs, fmt.Errorf("deployment %s: %w", depID, err))
		}
	}
	s.publish(ctx, "deployment_group.started", groupID, nil)
	s.wake()
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return s.Get(ctx, groupID)
}

// Stop stops and removes the router, then stops every running member.
func (s *Service) Stop(ctx context.Context, groupID string) (*Group, error) {
	unlock := s.lock(groupID)
	defer unlock()
	row, err := s.q.GetDeploymentGroup(ctx, groupID)
	if err != nil {
		return nil, ErrUnknown
	}
	members, err := s.memberIDs(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.q.SetDeploymentGroupDesiredState(ctx, db.SetDeploymentGroupDesiredStateParams{DesiredState: "stopped", ID: groupID}); err != nil {
		return nil, err
	}
	var errs []error
	if err := s.teardownRouter(ctx, row); err != nil {
		// The reconciler retries the teardown while the group is stopped.
		errs = append(errs, fmt.Errorf("%w: router: %v", ErrConflict, err))
	}
	for _, depID := range members[groupID] {
		member, err := s.deploys.Get(ctx, depID)
		if err != nil {
			errs = append(errs, fmt.Errorf("deployment %s: %w", depID, err))
			continue
		}
		if member.DesiredState == "stopped" {
			continue
		}
		if _, err := s.deploys.Stop(ctx, depID); err != nil {
			errs = append(errs, fmt.Errorf("deployment %s: %w", depID, err))
		}
	}
	s.publish(ctx, "deployment_group.stopped", groupID, nil)
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return s.Get(ctx, groupID)
}

// Delete stops and removes the router, releases its port lease, and deletes
// the group. Members are untouched.
func (s *Service) Delete(ctx context.Context, groupID string) error {
	unlock := s.lock(groupID)
	defer unlock()
	row, err := s.q.GetDeploymentGroup(ctx, groupID)
	if err != nil {
		return ErrUnknown
	}
	if row.RouterState != "stopped" {
		if err := s.teardownRouter(ctx, row); err != nil {
			return fmt.Errorf("%w: the router container could not be removed: %v", ErrConflict, err)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	qtx := s.q.WithTx(tx)
	if err := qtx.ReleaseLeases(ctx, db.ReleaseLeasesParams{OwnerKind: OwnerKind, OwnerID: groupID}); err != nil {
		return err
	}
	if err := qtx.DeleteDeploymentGroup(ctx, groupID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.locks, groupID)
	delete(s.probeFailures, groupID)
	s.mu.Unlock()
	s.publish(ctx, "deployment_group.deleted", groupID, nil)
	return nil
}

func (s *Service) publish(ctx context.Context, typ, groupID string, extra map[string]any) {
	payload := map[string]any{"group_id": groupID}
	for k, v := range extra {
		payload[k] = v
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = s.bus.Publish(ctx, typ, groupID, b)
}
