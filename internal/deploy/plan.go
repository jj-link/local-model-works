// Package deploy owns the serving deployment domain: inventory-based
// planning (placement, artifacts, ports, risks, conflicts), transactional
// creation with exact-resource leases, per-rank sequential workload
// dispatch, stop/verify, and crash/reconnect convergence.
package deploy

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/jj-link/local-model-works/internal/cjson"
	"github.com/jj-link/local-model-works/internal/db"
	"github.com/jj-link/local-model-works/internal/diag"
	"github.com/jj-link/local-model-works/internal/downloads"
	"github.com/jj-link/local-model-works/internal/inventory"
	"github.com/jj-link/local-model-works/internal/nodes"
	"github.com/jj-link/local-model-works/internal/recipe"
)

// Sentinel errors; the API layer maps these to status codes.
var (
	ErrUnknown   = errors.New("unknown deployment")
	ErrRecipe    = errors.New("unknown recipe")
	ErrProfile   = errors.New("unknown profile")
	ErrNoTarget  = errors.New("no suitable nodes")
	ErrConflict  = errors.New("resource conflict")
	ErrPlanStale = errors.New("plan digest mismatch")
	ErrNotReady  = errors.New("plan not ready")
	ErrState     = errors.New("invalid state for operation")
)

// Placement is one rank assignment (openapi placements item).
type Placement struct {
	NodeID           string   `json:"node_id"`
	NodeName         string   `json:"node_name,omitempty"`
	Rank             int32    `json:"rank"`
	AcceleratorIndex int32    `json:"accelerator_index"`
	AcceleratorUUID  string   `json:"accelerator_uuid,omitempty"`
	Accelerators     []string `json:"accelerators,omitempty"` // full set for multi-GPU ranks
	Container        string   `json:"container,omitempty"`
	// Port is the host port this rank serves the workload's first declared
	// port on, frozen at plan time. Zero for rows planned before it existed.
	Port int32 `json:"port,omitempty"`
}

// declaredServingPort is the host port the workload's first port declares.
func declaredServingPort(w *recipe.Workload) int32 {
	if len(w.Ports) == 0 {
		return 0
	}
	if w.Ports[0].Host != 0 {
		return int32(w.Ports[0].Host)
	}
	return int32(w.Ports[0].Container)
}

// defaultServingPort is the recipe's own rule: native ranks offset the
// declared port by rank; source-owned procedures publish it unchanged.
func defaultServingPort(w *recipe.Workload, rank int32) int32 {
	base := declaredServingPort(w)
	if base == 0 || w.Upstream != nil {
		return base
	}
	return base + rank
}

// plannedServingPort selects the port a plan freezes for one rank. Only a
// single-node workload follows its node's serve-port label, and a source-owned
// procedure only when it binds ${node.port}. A replan of an existing
// deployment passes its frozen ports; rows frozen before ports existed keep
// the recipe rule rather than adopting a later label.
func plannedServingPort(w *recipe.Workload, nodeCount int, rank int32, nodeLabels string, frozen map[int32]int32) int32 {
	if len(w.Ports) == 0 {
		return 0
	}
	if frozen != nil {
		if port := frozen[rank]; port != 0 {
			return port
		}
	} else if nodeCount == 1 && (w.Upstream == nil || w.BindsNodePort()) {
		if port, ok := nodes.LabelServePort(nodeLabels); ok {
			return port
		}
	}
	return defaultServingPort(w, rank)
}

// servingPort is the frozen serving host port, or the recipe rule for rows
// planned before ports were frozen.
func (p *Placement) servingPort(w *recipe.Workload) int32 {
	if p.Port != 0 {
		return p.Port
	}
	return defaultServingPort(w, p.Rank)
}

// frozenPorts maps an existing deployment's ranks to their frozen serving
// ports. The map is never nil, so a replan cannot adopt a node label.
func frozenPorts(placements []Placement) map[int32]int32 {
	ports := make(map[int32]int32, len(placements))
	for _, placement := range placements {
		ports[placement.Rank] = placement.Port
	}
	return ports
}

// probeAddress resolves a recipe probe against the recorded endpoint. A probe
// of the declared serving port targets the deployment's frozen serving port;
// any other probe port is used as declared.
func probeAddress(endpoint string, probePort int, w *recipe.Workload, placement string) string {
	if probePort == 0 {
		return endpoint
	}
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return endpoint
	}
	port := int32(probePort)
	if head := ParsePlacementSet(placement).EntryFor(0); head != nil && port == declaredServingPort(w) {
		port = head.servingPort(w)
	}
	return net.JoinHostPort(host, strconv.Itoa(int(port)))
}

// acceleratorBinding preserves the reviewed group's order and never substitutes
// a partial group or host enumeration index for missing UUIDs.
func (p *Placement) acceleratorBinding() string {
	if len(p.Accelerators) == 0 {
		if strings.TrimSpace(p.AcceleratorUUID) == "" {
			return ""
		}
		return p.AcceleratorUUID
	}
	for _, uuid := range p.Accelerators {
		if strings.TrimSpace(uuid) == "" {
			return ""
		}
	}
	return strings.Join(p.Accelerators, ",")
}

// PlacementOverride is an operator-pinned rank->node (create request).
type PlacementOverride struct {
	NodeID string `json:"node_id"`
	Rank   int32  `json:"rank"`
}

// PortPreview is one published port (openapi plan ports item).
type PortPreview struct {
	NodeID        string `json:"node_id"`
	NodeName      string `json:"node_name,omitempty"`
	HostPort      int32  `json:"host_port"`
	ContainerPort int32  `json:"container_port"`
	Protocol      string `json:"protocol,omitempty"`
}

// Endpoint is the serving endpoint (rank 0).
type Endpoint struct {
	Host  string `json:"host,omitempty"`
	Port  int32  `json:"port,omitempty"`
	Path  string `json:"path,omitempty"`
	Model string `json:"model,omitempty"`
}

// Conflict is one blocking resource conflict.
type Conflict struct {
	Resource     string `json:"resource"`
	OccupiedBy   string `json:"occupied_by,omitempty"`
	DeploymentID string `json:"deployment_id,omitempty"`
}

// Preparation actions are explicit so clients never infer reconciliation,
// downloads, or peer copies from byte counts or source-node sentinels.
const (
	PreparationReconcileLocal = "reconcile-local"
	PreparationDownloadOrigin = "download-origin"
	PreparationPeerCopy       = "peer-copy"
)

// TransferPreview previews one artifact preparation operation (openapi).
type TransferPreview struct {
	ArtifactID string `json:"artifact_id"`
	Identity   string `json:"identity,omitempty"`
	Action     string `json:"action"`
	SourceNode string `json:"source_node,omitempty"`
	SourcePath string `json:"source_path,omitempty"`
	DestNode   string `json:"dest_node"`
	DestPath   string `json:"dest_path"`
	Bytes      int64  `json:"bytes,omitempty"`
	Network    string `json:"network,omitempty"`
}

// ImagePreview is the immutable image each selected node will verify/pull.
type ImagePreview struct {
	NodeID    string `json:"node_id"`
	NodeName  string `json:"node_name,omitempty"`
	Reference string `json:"reference"`
	Digest    string `json:"digest"`
	Action    string `json:"action"`
}

// StoragePreview compares missing artifact bytes with the live filesystem
// that owns the node's configured cache root.
type StoragePreview struct {
	NodeID         string `json:"node_id"`
	NodeName       string `json:"node_name,omitempty"`
	CacheRoot      string `json:"cache_root,omitempty"`
	RequiredBytes  int64  `json:"required_bytes"`
	AvailableBytes int64  `json:"available_bytes,omitempty"`
	TotalBytes     int64  `json:"total_bytes,omitempty"`
	Known          bool   `json:"known"`
	Sufficient     bool   `json:"sufficient"`
}

// HostPreparationPreview makes privileged-but-bounded memory preparation
// explicit before launch.
type HostPreparationPreview struct {
	NodeID            string `json:"node_id"`
	NodeName          string `json:"node_name,omitempty"`
	RequireSwap       bool   `json:"require_swap"`
	SwapTotalBytes    int64  `json:"swap_total_bytes,omitempty"`
	SwappinessCurrent uint32 `json:"swappiness_current"`
	SwappinessTarget  *int   `json:"swappiness_target,omitempty"`
	DropPageCache     bool   `json:"drop_page_cache"`
	HelperImage       string `json:"helper_image"`
}

const (
	AcquisitionRequireExisting = "require-existing"
	AcquisitionDownloadMissing = "download-missing"
)

// Plan is the previewed deployment (openapi DeploymentPlan).
type Plan struct {
	RecipeDigest      string                   `json:"recipe_digest"`
	RecipeName        string                   `json:"recipe_name,omitempty"`
	RecipeVersion     string                   `json:"recipe_version,omitempty"`
	Parameters        map[string]any           `json:"parameters,omitempty"`
	Variants          map[string]string        `json:"variants,omitempty"`
	WorkloadIndex     int                      `json:"workload_index"`
	AcquisitionPolicy string                   `json:"acquisition_policy"`
	Acquisition       *downloads.Plan          `json:"acquisition,omitempty"`
	MissingResources  []downloads.Resource     `json:"missing_resources,omitempty"`
	Placements        []Placement              `json:"placements"`
	Fabric            *string                  `json:"fabric,omitempty"`
	Transfers         []TransferPreview        `json:"transfers,omitempty"`
	Images            []ImagePreview           `json:"images,omitempty"`
	Storage           []StoragePreview         `json:"storage,omitempty"`
	HostPreparation   []HostPreparationPreview `json:"host_preparation,omitempty"`
	Upstream          []UpstreamPreview        `json:"upstream,omitempty"`
	Ports             []PortPreview            `json:"ports,omitempty"`
	Endpoint          Endpoint                 `json:"endpoint,omitempty"`
	Risks             []string                 `json:"risks,omitempty"`
	Conflicts         []Conflict               `json:"conflicts,omitempty"`
	Diagnostics       []diag.Diagnostic        `json:"diagnostics,omitempty"`
	Ready             bool                     `json:"ready"`
	Digest            string                   `json:"plan_digest,omitempty"`
}

// PlanRequest previews a deployment (openapi DeploymentPlanRequest).
type PlanRequest struct {
	RecipeDigest      string              `json:"recipe_digest"`
	AcquisitionPolicy string              `json:"acquisition_policy,omitempty"`
	WorkloadIndex     *int                `json:"workload_index,omitempty"`
	Placements        []PlacementOverride `json:"placements,omitempty"`
	// LaunchProfileID selects a saved profile. Mutually exclusive with
	// explicit Variants/Parameters.
	LaunchProfileID string            `json:"launch_profile_id,omitempty"`
	Variants        map[string]string `json:"variants,omitempty"`
	Parameters      map[string]any    `json:"parameters,omitempty"`
	// frozenPorts carries an existing deployment's rank -> serving port into
	// a restart replan; nil plans fresh ports. Never decoded from requests.
	frozenPorts map[int32]int32
}

// CreateRequest creates from a validated plan (openapi).
type CreateRequest struct {
	RecipeDigest      string              `json:"recipe_digest"`
	AcquisitionPolicy string              `json:"acquisition_policy,omitempty"`
	WorkloadIndex     *int                `json:"workload_index,omitempty"`
	Placements        []PlacementOverride `json:"placements,omitempty"`
	LaunchProfileID   string              `json:"launch_profile_id,omitempty"`
	Variants          map[string]string   `json:"variants,omitempty"`
	Parameters        map[string]any      `json:"parameters,omitempty"`
	PlanDigest        string              `json:"plan_digest"`
}

// dispatchPhase is one rank's completed dispatch step.
type dispatchPhases map[int32]string

const (
	PhaseNone          = "none"
	PhasePreparing     = "preparing"
	PhasePrepared      = "prepared"
	PhasePulled        = "pulled"
	PhaseCreated       = "created"
	PhaseHostPreparing = "host_preparing"
	PhaseHostPrepared  = "host_prepared"
	PhaseVerifying     = "verifying"
	PhaseStarted       = "started"
	PhaseStopping      = "stopping"
	PhaseStopped       = "stopped"
)

func (d dispatchPhases) Get(rank int32) string {
	if p, ok := d[rank]; ok && p != "" {
		return p
	}
	return PhaseNone
}

// ParseDispatch decodes the deployments.dispatch column.
func ParseDispatch(raw string) dispatchPhases {
	out := dispatchPhases{}
	if raw == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// PlanDigest binds the reviewed launch and acquisition permissions, immutable
// resource identities, destinations, actions, peer sources, and credential IDs.
// Live free-space readings, verification timestamps and diagnostics are excluded.
func (p *Plan) PlanDigest() string {
	type resourceContract struct {
		NodeID       string                 `json:"node_id"`
		Required     bool                   `json:"required"`
		Action       downloads.Action       `json:"action"`
		SourceNode   string                 `json:"source_node,omitempty"`
		SourcePath   string                 `json:"source_path,omitempty"`
		CredentialID string                 `json:"credential_id,omitempty"`
		Spec         downloads.ResourceSpec `json:"spec"`
	}
	contract := struct {
		RecipeDigest         string             `json:"recipe_digest"`
		RecipeName           string             `json:"name,omitempty"`
		Variants             map[string]string  `json:"variants,omitempty"`
		Parameters           map[string]any     `json:"parameters,omitempty"`
		AcquisitionPolicy    string             `json:"acquisition_policy"`
		AcquisitionResources []resourceContract `json:"acquisition_resources,omitempty"`
		AcquisitionTargets   []downloads.Target `json:"acquisition_targets,omitempty"`
		WorkloadIndex        int                `json:"workload_index"`
		Placements           []Placement        `json:"placements"`
		Fabric               *string            `json:"fabric,omitempty"`
		Ports                []PortPreview      `json:"ports,omitempty"`
		Endpoint             Endpoint           `json:"endpoint,omitempty"`
		Upstream             []UpstreamPreview  `json:"upstream,omitempty"`
		Risks                []string           `json:"risks,omitempty"`
	}{
		RecipeDigest: p.RecipeDigest, RecipeName: p.RecipeName, Variants: p.Variants,
		Parameters: p.Parameters, WorkloadIndex: p.WorkloadIndex, Placements: p.Placements,
		AcquisitionPolicy: p.AcquisitionPolicy,
		Fabric:            p.Fabric, Ports: p.Ports, Endpoint: p.Endpoint,
		Upstream: p.Upstream, Risks: p.Risks,
	}
	if p.Acquisition != nil {
		contract.AcquisitionTargets = p.Acquisition.Targets
		for _, resource := range p.Acquisition.Resources {
			spec := resource.ResourceSpec
			spec.SizeBytes = nil
			contract.AcquisitionResources = append(contract.AcquisitionResources, resourceContract{NodeID: resource.NodeID, Required: resource.Required, Spec: spec, Action: resource.Action, SourceNode: resource.SourceNode, SourcePath: resource.SourcePath, CredentialID: resource.CredentialID})
		}
	}
	b, err := cjson.Marshal(contract)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// LeaseResources renders the exact resource identities a deployment holds.
// A fabric is leased per placed member node (fabric:<fabric_id>:<node_id>):
// deployments on disjoint nodes of one switched fabric use separate ports and
// may run together, while any shared member node still conflicts.
func (p *Plan) LeaseResources() []string {
	var out []string
	seen := map[string]bool{}
	add := func(r string) {
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	for _, upstream := range p.Upstream {
		add("upstream-node:" + upstream.NodeID)
	}
	for _, pl := range p.Placements {
		if len(pl.Accelerators) > 0 {
			for _, u := range pl.Accelerators {
				add("gpu:" + pl.NodeID + ":" + u)
			}
		} else if pl.AcceleratorUUID != "" {
			add("gpu:" + pl.NodeID + ":" + pl.AcceleratorUUID)
		}
	}
	if p.Fabric != nil && *p.Fabric != "" {
		for _, pl := range p.Placements {
			add("fabric:" + *p.Fabric + ":" + pl.NodeID)
		}
	}
	for _, port := range p.Ports {
		add(fmt.Sprintf("port:%s:%d", port.NodeID, port.HostPort))
	}
	sort.Strings(out)
	return out
}

// nodeCandidate is one schedulable node with its evaluated inventory.
type nodeCandidate struct {
	NodeID   string
	NodeName string
	Status   string
	Inv      *inventory.Inventory
	// free accelerators matching the requirement, index order.
	Free []inventory.Accelerator
	// total matching (leased or not), for capacity reporting.
	Matching int
}

// planAccRequirement is the accelerator predicate for one plan.
type planAccRequirement struct {
	Required      bool
	Vendor        string
	Architectures []string
	MinMemory     int64
	Features      []string
	Count         int
	All           bool
}

func matchesAcc(req *planAccRequirement, a inventory.Accelerator) bool {
	if req.Vendor != "" && a.Vendor != req.Vendor {
		return false
	}
	if len(req.Architectures) > 0 {
		ok := false
		for _, arch := range req.Architectures {
			if a.Architecture == arch {
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	if req.MinMemory > 0 && int64(a.MemoryBytes) < req.MinMemory {
		return false
	}
	for _, f := range req.Features {
		has := false
		for _, af := range a.Features {
			if af == f {
				has = true
			}
		}
		if !has {
			return false
		}
	}
	return true
}

// nodeInfo is the planning view of one nodes row.
type nodeInfo struct {
	ID          string
	DisplayName string
	Status      string
	Inventory   sql.NullString
}

// NodeAddress is the host clients use for endpoints on node, exactly as the
// planner derives a deployment endpoint host: the advertised or first usable
// non-loopback address, else the node's display name.
func NodeAddress(node db.Node) string {
	var inv *inventory.Inventory
	if node.Inventory.Valid && node.Inventory.String != "" {
		if err := json.Unmarshal([]byte(node.Inventory.String), &inv); err != nil {
			inv = nil
		}
	}
	if addr := firstNonLoopback(inv); addr != "" {
		return addr
	}
	return node.DisplayName
}

// firstNonLoopback returns the configured serving address, or discovers a
// usable controller-facing address. Tailscale CGNAT addresses are preferred
// over fabric-only and container bridge addresses when no override is set.
func firstNonLoopback(inv *inventory.Inventory) string {
	if inv == nil {
		return ""
	}
	if inv.AdvertiseAddress != "" {
		return inv.AdvertiseAddress
	}
	var fallback string
	for _, iface := range inv.Interfaces {
		for _, address := range iface.Addresses {
			host := strings.Split(address, "/")[0]
			ip := net.ParseIP(host)
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			v4 := ip.To4()
			if v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
				return host
			}
			if fallback == "" {
				fallback = host
			}
		}
	}
	return fallback
}
