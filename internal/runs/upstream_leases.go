package runs

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/jj-link/local-model-works/internal/db"
)

// ResourcesConflict preserves ordinary resource sharing, but a source-owned
// lifecycle cannot share a node's managed compute/port leases: its authored
// commands, not the controller, select Docker devices and host resources.
func ResourcesConflict(left, right string) bool {
	if left == right {
		return true
	}
	return upstreamNodeConflict(left, right) || upstreamNodeConflict(right, left)
}

func upstreamNodeConflict(upstream, resource string) bool {
	node, ok := strings.CutPrefix(upstream, "upstream-node:")
	if !ok || node == "" {
		return false
	}
	kind, rest, ok := strings.Cut(resource, ":")
	if !ok {
		return false
	}
	switch kind {
	case "node", "upstream-node":
		return rest == node
	case "gpu", "port":
		resourceNode, _, _ := strings.Cut(rest, ":")
		return resourceNode == node
	default:
		return false
	}
}

// LeasesConflict permits a group's CPU-only router to share a member's
// source-owned node reservation. Exact port collisions remain exclusive.
func LeasesConflict(ctx context.Context, q *db.Queries, left, right db.ActiveLeasesWithOwnersRow) (bool, error) {
	if !ResourcesConflict(left.Resource, right.Resource) {
		return false, nil
	}
	if left.Resource == right.Resource {
		return true, nil
	}
	group, member := left, right
	if group.OwnerKind != "deployment-group" {
		group, member = right, left
	}
	if group.OwnerKind != "deployment-group" || member.OwnerKind != "deployment" ||
		!strings.HasPrefix(group.Resource, "port:") || !strings.HasPrefix(member.Resource, "upstream-node:") {
		return true, nil
	}
	membership, err := q.DeploymentGroupForDeployment(ctx, member.OwnerID)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	return membership.ID != group.OwnerID, nil
}
