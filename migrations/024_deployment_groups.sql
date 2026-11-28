-- Replica groups: several deployments of one recipe served behind one
-- LMW-managed router container. Members keep their own lifecycle; the group
-- owns only the router and its port lease.
CREATE TABLE deployment_groups (
    id                 TEXT PRIMARY KEY,
    name               TEXT NOT NULL UNIQUE,
    router_node_id     TEXT NOT NULL,
    router_port        INTEGER NOT NULL CHECK (router_port BETWEEN 1 AND 65535),
    capacity_per_member INTEGER NOT NULL DEFAULT 4 CHECK (capacity_per_member >= 1),
    desired_state      TEXT NOT NULL CHECK (desired_state IN ('running', 'stopped')),
    router_state       TEXT NOT NULL DEFAULT 'unknown'
                       CHECK (router_state IN ('running', 'starting', 'stopped', 'failed', 'unknown')),
    router_diagnostic  TEXT,
    -- Digest of the router container spec last created on the node, so the
    -- reconciler adopts a matching running router after a controller restart
    -- and replaces one whose backends or settings changed.
    router_spec_digest TEXT,
    created_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE deployment_group_members (
    group_id      TEXT NOT NULL REFERENCES deployment_groups(id) ON DELETE CASCADE,
    deployment_id TEXT NOT NULL UNIQUE,
    position      INTEGER NOT NULL,
    PRIMARY KEY (group_id, position)
);

-- A group holds its router port lease under its own owner kind.
CREATE TABLE leases_next (
    resource    TEXT NOT NULL,
    owner_kind  TEXT NOT NULL CHECK (owner_kind IN ('deployment', 'run', 'deployment-group')),
    owner_id    TEXT NOT NULL,
    state       TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'released')),
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    released_at TEXT
);
INSERT INTO leases_next (resource, owner_kind, owner_id, state, created_at, released_at)
SELECT resource, owner_kind, owner_id, state, created_at, released_at FROM leases;
DROP TABLE leases;
ALTER TABLE leases_next RENAME TO leases;
CREATE UNIQUE INDEX idx_leases_active ON leases(resource) WHERE state = 'active';
CREATE INDEX idx_leases_owner ON leases(owner_kind, owner_id);
