package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestDeleteRefusesDeploymentGroupMember(t *testing.T) {
	h := newHarness(t)
	h.seedNode(t, "node-a", gpuAccs("a"), "100.86.3.45:4433")
	h.seedRecipe(t, "recipe-gpu", gpuManifest)
	dep := h.createDeployment(t, "recipe-gpu")
	ctx := context.Background()
	if _, err := h.dbh.ExecContext(ctx,
		"UPDATE deployments SET desired_state='stopped', observed_state='stopped' WHERE id=?", dep.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.dbh.ExecContext(ctx,
		"INSERT INTO deployment_groups(id, name, router_node_id, router_port, desired_state) VALUES('group-1', 'glm', 'node-a', 8890, 'stopped')"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.dbh.ExecContext(ctx,
		"INSERT INTO deployment_group_members(group_id, deployment_id, position) VALUES('group-1', ?, 0)", dep.ID); err != nil {
		t.Fatal(err)
	}

	view, err := h.svc.Get(ctx, dep.ID)
	if err != nil || view.GroupID == nil || *view.GroupID != "group-1" {
		t.Fatalf("view group_id = %v (%v), want group-1", view.GroupID, err)
	}
	err = h.svc.Delete(ctx, dep.ID)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), `"glm"`) {
		t.Fatalf("delete err = %v, want conflict naming the group", err)
	}
	if _, err := h.svc.Get(ctx, dep.ID); err != nil {
		t.Fatalf("deployment removed despite group membership: %v", err)
	}

	if _, err := h.dbh.ExecContext(ctx, "DELETE FROM deployment_groups WHERE id='group-1'"); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Delete(ctx, dep.ID); err != nil {
		t.Fatalf("delete after group removal: %v", err)
	}
}
