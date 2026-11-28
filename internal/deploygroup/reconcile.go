package deploygroup

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jj-link/local-model-works/internal/db"
	"github.com/jj-link/local-model-works/internal/deploy"
	nodev1 "github.com/jj-link/local-model-works/proto/node/v1"
)

// ReconcileInterval is how often the controller re-checks every router.
// Docker's restart policy on nodes is "no", so this loop is what brings an
// exited router back.
const ReconcileInterval = 15 * time.Second

const (
	pullTimeout    = 10 * time.Minute
	createTimeout  = 2 * time.Minute
	startTimeout   = 2 * time.Minute
	inspectTimeout = 10 * time.Second
	stopTimeout    = 30 * time.Second
	removeTimeout  = time.Minute
	probeTimeout   = 2 * time.Second
	// failedProbes is how many consecutive unanswered health probes of a
	// running router container mark the router failed.
	failedProbes = 3
)

// Run reconciles every group now, then every ReconcileInterval and whenever
// a lifecycle call asks for it, until ctx ends.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(ReconcileInterval)
	defer ticker.Stop()
	for {
		s.Reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.kick:
		}
	}
}

// Reconcile drives every group's router toward its desired state: a running
// group's router is adopted when present, re-created when missing, exited or
// stale, and health-probed; a stopped group's leftover router is removed.
func (s *Service) Reconcile(ctx context.Context) {
	rows, err := s.q.ListDeploymentGroups(ctx)
	if err != nil {
		log.Printf("deployment groups: list: %v", err)
		return
	}
	var wg sync.WaitGroup
	for _, row := range rows {
		wg.Add(1)
		go func(groupID string) {
			defer wg.Done()
			s.reconcileGroup(ctx, groupID)
		}(row.ID)
	}
	wg.Wait()
}

func (s *Service) reconcileGroup(ctx context.Context, groupID string) {
	unlock := s.lock(groupID)
	defer unlock()
	// Re-read under the lock: a lifecycle call may have changed the group.
	row, err := s.q.GetDeploymentGroup(ctx, groupID)
	if err != nil {
		return
	}
	if row.DesiredState == "running" {
		s.ensureRouter(ctx, row)
		return
	}
	if row.RouterState != "stopped" {
		if err := s.teardownRouter(ctx, row); err != nil {
			s.setRouter(ctx, row, row.RouterState, "router removal pending: "+err.Error())
		}
	}
}

// backends derives the router's member URLs in position order.
func (s *Service) backends(ctx context.Context, groupID string) ([]string, error) {
	members, err := s.memberIDs(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, depID := range members[groupID] {
		member, err := s.deploys.Get(ctx, depID)
		if err != nil {
			return nil, fmt.Errorf("deployment %s: %w", depID, err)
		}
		url, err := s.memberBackend(ctx, member)
		if err != nil {
			return nil, err
		}
		out = append(out, url)
	}
	return out, nil
}

func (s *Service) ensureRouter(ctx context.Context, row db.DeploymentGroup) {
	backends, err := s.backends(ctx, row.ID)
	if err != nil {
		s.setRouter(ctx, row, "failed", "router backends: "+err.Error())
		return
	}
	_, specJSON, digest, err := routerSpec(routerConfig{
		GroupID: row.ID, Port: int(row.RouterPort), Capacity: int(row.CapacityPerMember), Backends: backends,
	})
	if err != nil {
		s.setRouter(ctx, row, "failed", "router spec: "+err.Error())
		return
	}
	nodeID, runID := row.RouterNodeID, routerRunID(row.ID)
	if !s.containers.Online(nodeID) {
		s.setRouter(ctx, row, "failed", fmt.Sprintf("router node %s is offline", nodeID))
		return
	}
	cr, err := s.containers.Do(ctx, nodeID, runID, nodev1.WorkloadOp_WORKLOAD_OP_INSPECT, nil, inspectTimeout)
	if err != nil {
		s.setRouter(ctx, row, "failed", "inspect router: "+err.Error())
		return
	}
	replaced := ""
	switch {
	case !cr.Ok && isMissing(cr.Error):
		if row.RouterState == "running" || row.RouterState == "starting" {
			replaced = "router container disappeared; re-created"
		}
	case !cr.Ok:
		s.setRouter(ctx, row, "failed", "inspect router: "+cr.Error)
		return
	case cr.ContainerState == "running" && row.RouterSpecDigest.Valid && row.RouterSpecDigest.String == digest:
		s.probeRouter(ctx, row)
		return
	case cr.ContainerState == "running":
		replaced = "router configuration changed; re-created"
		if err := s.removeRouter(ctx, nodeID, runID); err != nil {
			s.setRouter(ctx, row, "failed", "replace router: "+err.Error())
			return
		}
	default:
		replaced = fmt.Sprintf("router container was %s (exit code %d); re-created", cr.ContainerState, cr.ExitCode)
		if err := s.removeRouter(ctx, nodeID, runID); err != nil {
			s.setRouter(ctx, row, "failed", "replace router: "+err.Error())
			return
		}
	}
	s.clearProbeFailures(row.ID)
	if err := s.createRouter(ctx, nodeID, runID, specJSON); err != nil {
		s.setRouter(ctx, row, "failed", err.Error())
		return
	}
	if err := s.q.SetDeploymentGroupRouterSpec(ctx, db.SetDeploymentGroupRouterSpecParams{
		RouterSpecDigest: sql.NullString{String: digest, Valid: true}, ID: row.ID,
	}); err != nil {
		log.Printf("deployment group %s: record router spec: %v", row.ID, err)
	}
	s.setRouter(ctx, row, "starting", replaced)
}

// createRouter acquires the image and creates and starts the router.
func (s *Service) createRouter(ctx context.Context, nodeID, runID string, specJSON []byte) error {
	cr, err := s.containers.Do(ctx, nodeID, runID, nodev1.WorkloadOp_WORKLOAD_OP_PULL, specJSON, pullTimeout)
	if err != nil {
		return fmt.Errorf("pull router image: %w", err)
	}
	if !cr.Ok {
		return fmt.Errorf("pull router image: %s", cr.Error)
	}
	if cr, err = s.containers.Do(ctx, nodeID, runID, nodev1.WorkloadOp_WORKLOAD_OP_CREATE, specJSON, createTimeout); err != nil {
		return fmt.Errorf("create router: %w", err)
	}
	if !cr.Ok && !strings.Contains(cr.Error, "exists") {
		return fmt.Errorf("create router: %s", cr.Error)
	}
	if cr, err = s.containers.Do(ctx, nodeID, runID, nodev1.WorkloadOp_WORKLOAD_OP_START, nil, startTimeout); err != nil {
		return fmt.Errorf("start router: %w", err)
	}
	if !cr.Ok && !strings.Contains(cr.Error, "already running") {
		return fmt.Errorf("start router: %s", cr.Error)
	}
	return nil
}

// removeRouter stops and removes the router container; a missing container
// is already removed.
func (s *Service) removeRouter(ctx context.Context, nodeID, runID string) error {
	cr, err := s.containers.Do(ctx, nodeID, runID, nodev1.WorkloadOp_WORKLOAD_OP_STOP, nil, stopTimeout)
	if err != nil {
		return fmt.Errorf("stop router: %w", err)
	}
	if !cr.Ok && isMissing(cr.Error) {
		return nil
	}
	cr, err = s.containers.Do(ctx, nodeID, runID, nodev1.WorkloadOp_WORKLOAD_OP_REMOVE, nil, removeTimeout)
	if err != nil {
		return fmt.Errorf("remove router: %w", err)
	}
	if !cr.Ok && !isMissing(cr.Error) {
		return fmt.Errorf("remove router: %s", cr.Error)
	}
	return nil
}

// teardownRouter removes the router and records it stopped.
func (s *Service) teardownRouter(ctx context.Context, row db.DeploymentGroup) error {
	if !s.containers.Online(row.RouterNodeID) {
		return fmt.Errorf("router node %s is offline", row.RouterNodeID)
	}
	if err := s.removeRouter(ctx, row.RouterNodeID, routerRunID(row.ID)); err != nil {
		return err
	}
	if err := s.q.SetDeploymentGroupRouterSpec(ctx, db.SetDeploymentGroupRouterSpecParams{ID: row.ID}); err != nil {
		return err
	}
	if err := s.runs.ReleaseLeasesFor(ctx, OwnerKind, row.ID); err != nil {
		return err
	}
	s.clearProbeFailures(row.ID)
	s.setRouter(ctx, row, "stopped", "")
	return nil
}

// probeRouter records the health of a running, current router container.
func (s *Service) probeRouter(ctx context.Context, row db.DeploymentGroup) {
	node, err := s.q.GetNode(ctx, row.RouterNodeID)
	if err != nil {
		s.setRouter(ctx, row, "failed", "router node: "+err.Error())
		return
	}
	url := "http://" + net.JoinHostPort(deploy.NodeAddress(node), strconv.Itoa(int(row.RouterPort))) + healthPath
	status, err := s.probe(ctx, url)
	if err != nil {
		s.mu.Lock()
		s.probeFailures[row.ID]++
		failures := s.probeFailures[row.ID]
		s.mu.Unlock()
		state := "starting"
		if failures >= failedProbes {
			state = "failed"
		}
		s.setRouter(ctx, row, state, fmt.Sprintf("router does not answer %s: %v", url, err))
		return
	}
	s.clearProbeFailures(row.ID)
	switch status {
	case 200:
		s.setRouter(ctx, row, "running", "")
	case 503:
		if s.memberStarting(ctx, row.ID) {
			s.setRouter(ctx, row, "starting", "router is waiting for a member to become healthy")
		} else {
			s.setRouter(ctx, row, "failed", "router reports no healthy member")
		}
	default:
		s.setRouter(ctx, row, "failed", fmt.Sprintf("router health returned HTTP %d", status))
	}
}

// memberStarting reports whether any member of the group is still on its way
// up, so a router with no healthy member yet is waiting rather than failed.
func (s *Service) memberStarting(ctx context.Context, groupID string) bool {
	members, err := s.memberIDs(ctx)
	if err != nil {
		return false
	}
	for _, depID := range members[groupID] {
		member, err := s.deploys.Get(ctx, depID)
		if err != nil {
			continue
		}
		switch member.ObservedState {
		case "preparing", "starting", "unknown":
			return true
		}
	}
	return false
}

func (s *Service) clearProbeFailures(groupID string) {
	s.mu.Lock()
	delete(s.probeFailures, groupID)
	s.mu.Unlock()
}

// setRouter persists the router state when it changed.
func (s *Service) setRouter(ctx context.Context, row db.DeploymentGroup, state, diagnostic string) {
	if row.RouterState == state && row.RouterDiagnostic.String == diagnostic {
		return
	}
	if err := s.q.UpdateDeploymentGroupRouter(ctx, db.UpdateDeploymentGroupRouterParams{
		RouterState:      state,
		RouterDiagnostic: sql.NullString{String: diagnostic, Valid: diagnostic != ""},
		ID:               row.ID,
	}); err != nil {
		log.Printf("deployment group %s: record router state: %v", row.ID, err)
		return
	}
	s.publish(ctx, "deployment_group.router", row.ID, map[string]any{"state": state, "diagnostic": diagnostic})
}

func isMissing(msg string) bool {
	return strings.Contains(msg, "container.missing") || strings.Contains(msg, "No such container") || strings.Contains(msg, "no such container")
}
