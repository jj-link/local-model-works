package deploy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jj-link/local-model-works/internal/artifactidentity"
	"github.com/jj-link/local-model-works/internal/commands"
	"github.com/jj-link/local-model-works/internal/db"
	"github.com/jj-link/local-model-works/internal/diag"
	"github.com/jj-link/local-model-works/internal/downloads"
	"github.com/jj-link/local-model-works/internal/events"
	fabriccfg "github.com/jj-link/local-model-works/internal/fabric"
	"github.com/jj-link/local-model-works/internal/id"
	"github.com/jj-link/local-model-works/internal/inventory"
	"github.com/jj-link/local-model-works/internal/recipe"
	"github.com/jj-link/local-model-works/internal/runs"
	"github.com/jj-link/local-model-works/internal/runtime"
	telemetrystore "github.com/jj-link/local-model-works/internal/telemetry"
	nodev1 "github.com/jj-link/local-model-works/proto/node/v1"
)

// NodeSender delivers commands to one node and reports liveness.
type NodeSender interface {
	Send(nodeID string, m *nodev1.ServerMessage) bool
	Online(nodeID string) bool
}

// inflightCmd correlates a command_id to its deployment/rank/operation.
type inflightCmd struct {
	DepID string
	Rank  int32
	Op    string
}

// Service is the deployment domain service.
type Service struct {
	db               *sql.DB
	q                *db.Queries
	bus              *events.EventBus
	runs             *runs.Service
	nodes            NodeSender
	commands         *commands.Broker
	downloads        acquisitionService
	acquisitionLive  map[string]bool
	acquisitionLocks map[string]*sync.Mutex
	transferMu       sync.Mutex

	mu       sync.Mutex
	inflight map[string]*inflightCmd
	// transferInflight keys dep|node|artifact to active preparation commands.
	transferInflight   map[string]string
	rankStates         map[string]map[int32]string
	dispatchMu         sync.Mutex
	progressMu         sync.Mutex
	updateMu           sync.Mutex
	updateLive         map[string]bool
	updateFetchWaiters map[string]chan error
	readinessProbe     func(context.Context, db.GetDeploymentRow) (bool, string)
}

func New(dbh *sql.DB, q *db.Queries, bus *events.EventBus, runsSvc *runs.Service, nodes NodeSender) *Service {
	service := &Service{
		db:                 dbh,
		q:                  q,
		bus:                bus,
		runs:               runsSvc,
		nodes:              nodes,
		inflight:           map[string]*inflightCmd{},
		transferInflight:   map[string]string{},
		rankStates:         map[string]map[int32]string{},
		updateLive:         map[string]bool{},
		updateFetchWaiters: map[string]chan error{},
		acquisitionLive:    map[string]bool{},
		acquisitionLocks:   map[string]*sync.Mutex{},
	}
	service.readinessProbe = service.readinessPassed
	return service
}

// ---------------------------------------------------------------- planning

// Plan previews a deployment from the current fleet state.
func (s *Service) Plan(ctx context.Context, req PlanRequest) (*Plan, error) {
	return s.plan(ctx, req, nil, false)
}

func (s *Service) plan(ctx context.Context, req PlanRequest, ignoredDeployments map[string]bool, frozenSettings bool) (*Plan, error) {
	policy, err := acquisitionPolicy(req.AcquisitionPolicy)
	if err != nil {
		return nil, err
	}
	row, err := s.q.GetRecipe(ctx, req.RecipeDigest)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrRecipe, req.RecipeDigest)
	}
	m, err := recipe.Parse([]byte(row.Manifest))
	if err != nil {
		return nil, fmt.Errorf("recipe manifest: %w", err)
	}
	variants, values, err := resolveSettings(ctx, s, m, req.RecipeDigest, req, frozenSettings)
	if err != nil {
		var sshErr *workerSSHError
		if errors.As(err, &sshErr) {
			plan := &Plan{RecipeDigest: req.RecipeDigest, RecipeName: row.Name, RecipeVersion: row.Version, AcquisitionPolicy: policy,
				Diagnostics: []diag.Diagnostic{diag.Error("upstream.worker_ssh_unavailable", err.Error())}}
			plan.Digest = plan.PlanDigest()
			return plan, nil
		}
		return nil, err
	}
	plan := &Plan{
		RecipeDigest:      req.RecipeDigest,
		RecipeName:        row.Name,
		RecipeVersion:     row.Version,
		Parameters:        values,
		AcquisitionPolicy: policy,
		Variants:          variants,
	}

	nodes, err := s.q.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	leased := map[string]db.ActiveLeasesWithOwnersRow{}
	leases, err := s.q.ActiveLeasesWithOwners(ctx)
	if err != nil {
		return nil, err
	}
	for _, lease := range leases {
		if lease.OwnerKind == "deployment" && ignoredDeployments[lease.OwnerID] {
			continue
		}
		leased[lease.Resource] = lease
	}

	reqAcc := s.accelRequirement(m)

	// Try workload variants in order; the first one the fleet can satisfy wins.
	var (
		wi  int
		w   *recipe.Workload
		try bool
	)
	if req.WorkloadIndex != nil {
		if *req.WorkloadIndex < 0 || *req.WorkloadIndex >= len(m.Workloads) {
			return nil, fmt.Errorf("%w: workload index is outside the recipe", ErrNoTarget)
		}
		wi, w, try = *req.WorkloadIndex, &m.Workloads[*req.WorkloadIndex], true
	}
	if !try && len(nodes) == 0 && len(m.Workloads) > 0 {
		wi, w, try = 0, &m.Workloads[0], true
	}
	for i := range m.Workloads {
		if try {
			break
		}
		variant := &m.Workloads[i]
		nodeCount := s.workloadNodeCount(m, variant)
		ok, err := variantMatchesNodes(variant, nodeCount, nodes, req.Placements)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		wi, w, try = i, variant, true
		break
	}
	if !try {
		return nil, fmt.Errorf("%w: no workload variant matches the fleet", ErrNoTarget)
	}
	plan.WorkloadIndex = wi
	devAll := false
	devIndices := []int{}
	if dev := w.Devices; dev != nil && dev.Accelerator != nil {
		devAll = dev.Accelerator.All
		devIndices = dev.Accelerator.Indices
	}

	// Candidates: online nodes with enough free accelerators.
	type candidate struct {
		nodeID   string
		nodeName string
		addr     string
		inv      *inventory.Inventory
		free     []inventory.Accelerator
	}
	blockedAccelerators := map[string]Conflict{}
	var candidates []candidate
	for _, n := range nodes {
		if n.Status != "online" {
			continue
		}
		var inv *inventory.Inventory
		if n.Inventory.Valid && n.Inventory.String != "" {
			if perr := json.Unmarshal([]byte(n.Inventory.String), &inv); perr != nil || inv == nil {
				inv = nil
			}
		}
		if reqAcc.Required && inv == nil {
			continue
		}
		c := candidate{
			nodeID:   n.ID,
			nodeName: n.DisplayName,
			addr:     firstNonLoopback(inv),
			inv:      inv,
		}
		if c.addr == "" {
			c.addr = c.nodeName
		}
		if reqAcc.Required {
			for _, a := range inv.Accelerators {
				if !matchesAcc(reqAcc, a) {
					continue
				}
				if w.Match != nil && w.Match.Accelerator != nil &&
					!matchesWorkloadAccelerator(w, s.workloadNodeCount(m, w), a) {
					continue
				}
				resource := "gpu:" + n.ID + ":" + a.UUID
				if owner, occupied := leased[resource]; occupied {
					relevant := len(devIndices) == 0
					for _, index := range devIndices {
						if index == int(a.Index) {
							relevant = true
							break
						}
					}
					if relevant {
						conflict := Conflict{Resource: resource, OccupiedBy: owner.OwnerID}
						if owner.OwnerKind == "deployment" {
							conflict.DeploymentID = owner.OwnerID
						}
						blockedAccelerators[resource] = conflict
					}
					continue
				}
				c.free = append(c.free, a)
			}
			needed := reqAcc.Count
			if devAll {
				needed = 1
			}
			if len(c.free) < needed {
				continue
			}
			if len(devIndices) > 0 {
				ok := true
				for _, idx := range devIndices {
					has := false
					for _, a := range c.free {
						if int(a.Index) == idx {
							has = true
						}
					}
					if !has {
						ok = false
					}
				}
				if !ok {
					continue
				}
			}
		}
		candidates = append(candidates, c)
	}

	nodeCount := s.workloadNodeCount(m, w)
	var rankList []int32
	if len(w.Ranks) > 0 {
		for _, r := range w.Ranks {
			rankList = append(rankList, int32(r))
		}
	} else {
		for r := 0; r < nodeCount; r++ {
			rankList = append(rankList, int32(r))
		}
	}
	sort.Slice(rankList, func(i, j int) bool { return rankList[i] < rankList[j] })

	byID := map[string]*candidate{}
	for i := range candidates {
		c := &candidates[i]
		byID[c.nodeID] = c
	}
	nodeStatus := map[string]string{}
	nodeLabels := map[string]string{}
	for _, n := range nodes {
		nodeStatus[n.ID] = n.Status
		nodeLabels[n.ID] = n.Labels
	}
	// Accelerator allocation within this plan: UUIDs per node, plus the
	// set of nodes a devAll rank has consumed (no second rank there).
	allocUUID := map[string]map[string]bool{}
	usedAll := map[string]bool{}
	placements := []Placement{}
	markAlloc := func(nodeID string, uuids []string) {
		if allocUUID[nodeID] == nil {
			allocUUID[nodeID] = map[string]bool{}
		}
		for _, u := range uuids {
			allocUUID[nodeID][u] = true
		}
	}
	freeAfter := func(c *candidate) []inventory.Accelerator {
		taken := allocUUID[c.nodeID]
		if len(taken) == 0 {
			return c.free
		}
		var out []inventory.Accelerator
		for _, a := range c.free {
			if !taken[a.UUID] {
				out = append(out, a)
			}
		}
		return out
	}
	allocOne := func(c *candidate, rank int32) (Placement, error) {
		pl := Placement{NodeID: c.nodeID, NodeName: c.nodeName, Rank: rank}
		if !reqAcc.Required {
			return pl, nil
		}
		avail := freeAfter(c)
		switch {
		case devAll:
			if usedAll[c.nodeID] {
				return pl, fmt.Errorf("node already hosts an all-accelerators rank in this plan")
			}
			if len(avail) == 0 {
				return pl, fmt.Errorf("no free accelerators")
			}
			for _, a := range avail {
				pl.Accelerators = append(pl.Accelerators, a.UUID)
			}
			pl.AcceleratorIndex = avail[0].Index
			pl.AcceleratorUUID = avail[0].UUID
			usedAll[c.nodeID] = true
		case len(devIndices) > 0:
			taken := allocUUID[c.nodeID]
			for _, idx := range devIndices {
				got := false
				for _, a := range c.free {
					if int(a.Index) == idx && !taken[a.UUID] {
						pl.Accelerators = append(pl.Accelerators, a.UUID)
						if !got {
							pl.AcceleratorIndex = int32(idx)
							pl.AcceleratorUUID = a.UUID
							got = true
						}
					}
				}
				if !got {
					return pl, fmt.Errorf("accelerator index %d not free on node", idx)
				}
			}
		default:
			need := reqAcc.Count
			if len(avail) < need {
				return pl, fmt.Errorf("only %d of %d requested accelerators free", len(avail), need)
			}
			for _, a := range avail[:need] {
				pl.Accelerators = append(pl.Accelerators, a.UUID)
			}
			pl.AcceleratorIndex = avail[0].Index
			pl.AcceleratorUUID = avail[0].UUID
		}
		markAlloc(c.nodeID, pl.Accelerators)
		return pl, nil
	}

	if len(req.Placements) > 0 {
		covered := map[int32]bool{}
		for _, ov := range req.Placements {
			if covered[ov.Rank] {
				plan.Diagnostics = append(plan.Diagnostics, diag.Error("placement.duplicate_rank",
					fmt.Sprintf("rank %d appears more than once", ov.Rank)))
				continue
			}
			inSet := false
			for _, r := range rankList {
				if r == ov.Rank {
					inSet = true
				}
			}
			if !inSet {
				plan.Diagnostics = append(plan.Diagnostics, diag.Error("placement.unknown_rank",
					fmt.Sprintf("rank %d is not in the recipe rank set", ov.Rank)))
				continue
			}
			covered[ov.Rank] = true
			c, okc := byID[ov.NodeID]
			if !okc {
				code, msg := "placement.node_unavailable",
					fmt.Sprintf("node %s is not an eligible candidate", ov.NodeID)
				if st, known := nodeStatus[ov.NodeID]; known && st == "online" {
					// The node is known and online but was filtered out:
					// name the real reason (no free compatible accelerators)
					// instead of the generic ineligibility.
					code, msg = "placement.accelerator_unavailable",
						fmt.Sprintf("node %s cannot host rank %d: no free compatible accelerators", ov.NodeID, ov.Rank)
				}
				plan.Diagnostics = append(plan.Diagnostics, diag.Error(code, msg))
				continue
			}
			pl, err := allocOne(c, ov.Rank)
			if err != nil {
				delete(covered, ov.Rank)
				plan.Diagnostics = append(plan.Diagnostics, diag.Error("placement.accelerator_unavailable",
					fmt.Sprintf("node %s cannot host rank %d: %v", ov.NodeID, ov.Rank, err)))
				continue
			}
			placements = append(placements, pl)
		}
		for _, r := range rankList {
			if !covered[r] {
				plan.Diagnostics = append(plan.Diagnostics, diag.Error("placement.rank_missing",
					fmt.Sprintf("no placement override for rank %d", r)))
			}
		}
	} else {
		sorted := append([]candidate{}, candidates...)
		sort.SliceStable(sorted, func(i, j int) bool {
			return len(sorted[i].free) > len(sorted[j].free)
		})
		for _, r := range rankList {
			var best *candidate
			for i := range sorted {
				c := &sorted[i]
				if reqAcc.Required {
					if devAll {
						if usedAll[c.nodeID] {
							continue
						}
					} else if len(freeAfter(c)) < reqAcc.Count {
						continue
					}
				}
				if best == nil {
					best = c
				}
			}
			if best == nil {
				plan.Diagnostics = append(plan.Diagnostics, diag.Error("placement.no_capacity",
					fmt.Sprintf("no eligible node for rank %d", r)))
				continue
			}
			pl, err := allocOne(best, r)
			if err != nil {
				plan.Diagnostics = append(plan.Diagnostics, diag.Error("placement.accelerator_unavailable",
					fmt.Sprintf("no node can host rank %d: %v", r, err)))
				continue
			}
			placements = append(placements, pl)
		}
	}
	sort.Slice(placements, func(i, j int) bool { return placements[i].Rank < placements[j].Rank })
	for i := range placements {
		placements[i].Port = plannedServingPort(w, nodeCount, placements[i].Rank, nodeLabels[placements[i].NodeID], req.frozenPorts)
	}
	plan.Placements = placements
	if len(placements) < len(rankList) {
		plan.Ready = false
	}
	if len(placements) < len(rankList) {
		resources := make([]string, 0, len(blockedAccelerators))
		for resource := range blockedAccelerators {
			resources = append(resources, resource)
		}
		sort.Strings(resources)
		for _, resource := range resources {
			plan.Conflicts = append(plan.Conflicts, blockedAccelerators[resource])
		}
	}

	// Fabric.
	if m.HasFabricRequirement() {
		fabs, err := s.q.ListFabrics(ctx)
		if err != nil {
			return nil, err
		}
		nodeSet := map[string]bool{}
		for _, pl := range placements {
			nodeSet[pl.NodeID] = true
		}
		for _, f := range fabs {
			if f.State != "ok" {
				continue
			}
			if m.Compatibility.Fabric != nil && m.Compatibility.Fabric.Transport != "" &&
				f.Transport != m.Compatibility.Fabric.Transport {
				continue
			}
			var members []string
			if merr := json.Unmarshal([]byte(f.Members), &members); merr != nil {
				plan.Diagnostics = append(plan.Diagnostics, diag.Warning("fabric.members_malformed",
					fmt.Sprintf("fabric %s has unparseable members", f.ID)))
				continue
			}
			memberSet := map[string]bool{}
			for _, mem := range members {
				memberSet[mem] = true
			}
			okc := true
			for n := range nodeSet {
				if !memberSet[n] {
					okc = false
				}
			}
			if !okc {
				continue
			}
			if m.Compatibility.Fabric != nil && m.Compatibility.Fabric.SharedGIDIndex {
				gid, matched := int32(-1), 0
				for _, binding := range fabriccfg.ParseBindings(f.Bindings) {
					if !nodeSet[binding.NodeID] || binding.GIDIndex == nil {
						continue
					}
					if gid >= 0 && gid != *binding.GIDIndex {
						okc = false
					}
					gid = *binding.GIDIndex
					matched++
				}
				if !okc || matched != len(nodeSet) {
					continue
				}
			}
			plan.Fabric = &f.ID
			break
		}
		if plan.Fabric == nil {
			plan.Diagnostics = append(plan.Diagnostics, diag.Error("fabric.unavailable",
				"no fabric matching the recipe requirement covers the placed nodes"))
		}
	}

	// Container ports retain rank offsets; authored coordinator APIs listen only on the head.
	nodeByID := map[string]*candidate{}
	for i := range candidates {
		nodeByID[candidates[i].nodeID] = &candidates[i]
	}
	payloads := map[string]*telemetrystore.NodePayload{}
	payloadKnown := map[string]bool{}
	loadPayload := func(nodeID string) (*telemetrystore.NodePayload, bool) {
		if payload, seen := payloads[nodeID]; seen || payloadKnown[nodeID] {
			return payload, payloadKnown[nodeID]
		}
		payload, known := s.latestNodePayload(ctx, nodeID)
		payloads[nodeID] = payload
		payloadKnown[nodeID] = known
		return payload, known
	}
	previewedNodes := map[string]bool{}
	for _, placement := range placements {
		if previewedNodes[placement.NodeID] {
			continue
		}
		previewedNodes[placement.NodeID] = true
		if w.Upstream == nil {
			plan.Images = append(plan.Images, ImagePreview{
				NodeID: placement.NodeID, NodeName: placement.NodeName,
				Reference: w.Image.Reference, Digest: w.Image.Digest, Action: "verify-or-pull",
			})
		}
		if w.HostPreparation == nil {
			continue
		}
		host := HostPreparationPreview{
			NodeID: placement.NodeID, NodeName: placement.NodeName,
			RequireSwap:      w.HostPreparation.RequireSwap,
			SwappinessTarget: w.HostPreparation.Swappiness,
			DropPageCache:    w.HostPreparation.DropPageCache,
			HelperImage:      downloads.HostPreparationImage,
		}
		payload, known := loadPayload(placement.NodeID)
		if !known || payload.Memory == nil {
			plan.Diagnostics = append(plan.Diagnostics, diag.Error(
				"host.telemetry_unavailable",
				fmt.Sprintf("node %s has no fresh memory telemetry; wait for its agent before launching", placement.NodeName),
			).Res("node:"+placement.NodeID))
		} else {
			host.SwapTotalBytes = int64(payload.Memory.SwapTotalBytes)
			host.SwappinessCurrent = payload.Memory.Swappiness
			if host.RequireSwap && host.SwapTotalBytes == 0 {
				plan.Diagnostics = append(plan.Diagnostics, diag.Error(
					"host.swap_disabled",
					fmt.Sprintf("node %s has swap disabled; this recipe requires enabled swap with vm.swappiness=0", placement.NodeName),
				).Res("node:"+placement.NodeID))
			}
		}
		plan.HostPreparation = append(plan.HostPreparation, host)
	}
	if len(w.Ports) > 0 {
		type portKey struct {
			addr string
			port int
		}
		planPorts := map[portKey][]string{} // -> placement node ids
		for _, pl := range placements {
			if w.Upstream != nil && w.Upstream.CoordinatorRank != nil && int(pl.Rank) != *w.Upstream.CoordinatorRank {
				continue
			}
			c := nodeByID[pl.NodeID]
			addr := pl.NodeName
			if c != nil {
				addr = c.addr
			}
			for i, p := range w.Ports {
				base := p.Host
				if base == 0 {
					base = p.Container
				}
				hostPort := base + int(pl.Rank)
				if w.Upstream != nil {
					hostPort = base
				}
				if i == 0 {
					hostPort = int(pl.Port)
				}
				proto := p.Protocol
				if proto == "" {
					proto = "tcp"
				}
				plan.Ports = append(plan.Ports, PortPreview{
					NodeID:        pl.NodeID,
					NodeName:      pl.NodeName,
					HostPort:      int32(hostPort),
					ContainerPort: int32(p.Container),
					Protocol:      proto,
				})
				k := portKey{addr: addr, port: hostPort}
				planPorts[k] = append(planPorts[k], pl.NodeID)
				resource := fmt.Sprintf("port:%s:%d", pl.NodeID, hostPort)
				if owner, occupied := leased[resource]; occupied {
					conflict := Conflict{Resource: resource, OccupiedBy: owner.OwnerID}
					if owner.OwnerKind == "deployment" {
						conflict.DeploymentID = owner.OwnerID
					}
					plan.Conflicts = append(plan.Conflicts, conflict)
				}
			}
		}
		// Active-deployment endpoint conflicts.
		active, err := s.q.ListActiveDeployments(ctx)
		if err != nil {
			return nil, err
		}
		for _, d := range active {
			if ignoredDeployments[d.ID] {
				continue
			}
			if !d.Endpoint.Valid || d.Endpoint.String == "" {
				continue
			}
			otherAddr, otherPortText, splitErr := net.SplitHostPort(d.Endpoint.String)
			if splitErr != nil {
				continue
			}
			otherPort, parseErr := strconv.Atoi(otherPortText)
			if parseErr != nil {
				continue
			}
			if nodeIDs, hit := planPorts[portKey{addr: otherAddr, port: otherPort}]; hit {
				for _, nID := range nodeIDs {
					plan.Conflicts = append(plan.Conflicts, Conflict{
						Resource:     fmt.Sprintf("port:%s:%d", nID, otherPort),
						DeploymentID: d.ID,
						OccupiedBy:   d.ID,
					})
				}
			}
		}
		// A deployment row carries the actionable owner for its lease. Remove
		// the generic lease duplicate for the same resource.
		owned := map[string]bool{}
		for _, conflict := range plan.Conflicts {
			if conflict.DeploymentID != "" {
				owned[conflict.Resource] = true
			}
		}
		filtered := plan.Conflicts[:0]
		for _, conflict := range plan.Conflicts {
			if conflict.DeploymentID == "" && owned[conflict.Resource] {
				continue
			}
			filtered = append(filtered, conflict)
		}
		plan.Conflicts = filtered
		if len(placements) > 0 {
			r0 := placements[0]
			addr := r0.NodeName
			if c := nodeByID[r0.NodeID]; c != nil {
				addr = c.addr
			}
			model := settingString(values, "model")
			if model == "" {
				if defaults, err := m.EffectiveSettings(nil); err == nil {
					model = settingString(defaults, "model")
				}
			}
			if model == "" {
				model = m.Metadata.Model
			}
			ep := Endpoint{
				Host:  addr,
				Port:  r0.Port,
				Model: model,
			}
			if w.Readiness != nil && w.Readiness.HTTPGet != nil && w.Readiness.HTTPGet.Path != "" {
				ep.Path = w.Readiness.HTTPGet.Path
			} else if w.Verify != nil && w.Verify.HTTPGet != nil {
				ep.Path = w.Verify.HTTPGet.Path
			}
			plan.Endpoint = ep
		}
	}
	if len(placements) == len(rankList) {
		if err := s.planAcquisition(ctx, plan); err != nil {
			return nil, err
		}
	}

	plan.Risks = append(plan.Risks, m.HighRiskPermissions()...)
	if w.Upstream != nil && len(placements) == len(rankList) {
		upstreamNodes := make(map[int]recipe.RenderNode, len(placements))
		for _, placement := range placements {
			node := recipe.RenderNode{NodeID: placement.NodeID}
			candidate := nodeByID[placement.NodeID]
			if candidate != nil {
				node.NodeAddress = firstNonLoopback(candidate.inv)
			}
			if candidate == nil || candidate.inv == nil || !slices.Contains(candidate.inv.ProtocolFeatures, runtime.UpstreamProtocolFeature) {
				plan.Diagnostics = append(plan.Diagnostics, diag.Error("upstream.authority_unavailable",
					fmt.Sprintf("node %s must advertise upstream-execution-v1 with node-administrator host execution authority explicitly enabled", placement.NodeName)))
			}
			upstreamNodes[int(placement.Rank)] = node
		}
		if err := s.previewUpstream(ctx, plan, m, w, upstreamNodes); err != nil {
			plan.Diagnostics = append(plan.Diagnostics, diag.Error("upstream.review_incomplete", err.Error()))
		}
		s.previewWorkerSSH(ctx, plan)
		for _, preview := range plan.Upstream {
			if len(preview.Configuration) == 0 {
				continue
			}
			candidate := nodeByID[preview.NodeID]
			if candidate == nil || candidate.inv == nil || !slices.Contains(candidate.inv.ProtocolFeatures, runtime.UpstreamConfigurationProtocolFeature) {
				plan.Diagnostics = append(plan.Diagnostics, diag.Error("upstream.configuration_unavailable",
					fmt.Sprintf("node %s needs an updated agent supporting upstream-configuration-v1 before runtime overrides can be applied", preview.NodeName)))
			}
		}
		if len(w.Upstream.Status) != 0 {
			for _, placement := range placements {
				candidate := nodeByID[placement.NodeID]
				if candidate == nil || candidate.inv == nil || !slices.Contains(candidate.inv.ProtocolFeatures, runtime.UpstreamStatusProtocolFeature) {
					plan.Diagnostics = append(plan.Diagnostics, diag.Error("upstream.status_unavailable",
						fmt.Sprintf("node %s needs an updated agent supporting upstream-status-v1 to observe this source-owned service through its status command", placement.NodeName)))
				}
			}
		}
		if w.Upstream.StopTimeoutSeconds != 0 {
			for _, placement := range placements {
				candidate := nodeByID[placement.NodeID]
				if candidate == nil || candidate.inv == nil || !slices.Contains(candidate.inv.ProtocolFeatures, runtime.UpstreamStopTimeoutProtocolFeature) {
					plan.Diagnostics = append(plan.Diagnostics, diag.Error("upstream.stop_timeout_unavailable",
						fmt.Sprintf("node %s needs an updated agent supporting upstream-stop-timeout-v1 to wait %d seconds for this source's orderly stop", placement.NodeName, w.Upstream.StopTimeoutSeconds)))
				}
			}
		}
	}
	for _, placement := range placements {
		nodeLease := "upstream-node:" + placement.NodeID
		for resource, owner := range leased {
			if resource != nodeLease && (w.Upstream == nil || !runs.ResourcesConflict(nodeLease, resource)) {
				continue
			}
			if owner.OwnerKind == "deployment-group" {
				related := false
				for deploymentID := range ignoredDeployments {
					conflict, err := runs.LeasesConflict(ctx, s.q, db.ActiveLeasesWithOwnersRow{
						Resource: nodeLease, OwnerKind: "deployment", OwnerID: deploymentID,
					}, owner)
					if err != nil {
						return nil, err
					}
					if !conflict {
						related = true
						break
					}
				}
				if related {
					continue
				}
			}
			conflict := Conflict{Resource: resource, OccupiedBy: owner.OwnerID}
			if owner.OwnerKind == "deployment" {
				conflict.DeploymentID = owner.OwnerID
			}
			plan.Conflicts = append(plan.Conflicts, conflict)
		}
	}

	plan.Ready = len(placements) == len(rankList) && len(plan.Conflicts) == 0 &&
		!diag.HasError(plan.Diagnostics)
	plan.Digest = plan.PlanDigest()
	return plan, nil
}

func (s *Service) accelRequirement(m *recipe.Manifest) *planAccRequirement {
	req := &planAccRequirement{Count: 1}
	required := false
	if m.Compatibility.Accelerator != nil {
		required = true
		req.Vendor = m.Compatibility.Accelerator.Vendor
		req.Architectures = m.Compatibility.Accelerator.Architectures
		req.MinMemory = m.Compatibility.Accelerator.MinMemoryBytes
		req.Features = m.Compatibility.Accelerator.Features
		if m.Compatibility.Accelerator.Count > 0 {
			req.Count = m.Compatibility.Accelerator.Count
		}
	}
	for _, w := range m.Workloads {
		if w.Devices != nil && w.Devices.Accelerator != nil {
			required = true
		}
	}
	req.Required = required
	return req
}

func (s *Service) workloadNodeCount(m *recipe.Manifest, w *recipe.Workload) int {
	if len(w.Ranks) > 0 {
		return len(w.Ranks)
	}
	if m.Compatibility.NodeCount > 0 {
		return m.Compatibility.NodeCount
	}
	return 1
}

func variantMatchesNodes(workload *recipe.Workload, nodeCount int, nodes []db.Node, overrides []PlacementOverride) (bool, error) {
	required := map[string]bool{}
	for _, override := range overrides {
		required[override.NodeID] = true
	}
	matches := 0
	for _, node := range nodes {
		if node.Status != "online" || (len(required) > 0 && !required[node.ID]) {
			continue
		}
		if workload.Match == nil {
			matches++
			continue
		}
		if workload.Match.Accelerator == nil {
			ok, _ := workload.Match.SatisfiedBy(recipe.Target{NodeCount: nodeCount})
			if ok {
				matches++
			}
			continue
		}
		if !node.Inventory.Valid {
			continue
		}
		var inv inventory.Inventory
		if err := json.Unmarshal([]byte(node.Inventory.String), &inv); err != nil {
			continue
		}
		if variantMatchesInventory(workload, nodeCount, &inv) {
			matches++
		}
	}
	if len(required) > 0 {
		return matches == len(required), nil
	}
	return matches >= nodeCount, nil
}

func variantMatchesInventory(workload *recipe.Workload, nodeCount int, inv *inventory.Inventory) bool {
	if workload.Match == nil {
		return true
	}
	if workload.Match.Accelerator == nil {
		ok, _ := workload.Match.SatisfiedBy(recipe.Target{NodeCount: nodeCount})
		return ok
	}
	accelerators := inv.Accelerators
	requireAll := false
	if workload.Devices != nil && workload.Devices.Accelerator != nil {
		device := workload.Devices.Accelerator
		requireAll = device.All
		if len(device.Indices) > 0 {
			accelerators = nil
			for _, index := range device.Indices {
				for _, accelerator := range inv.Accelerators {
					if int(accelerator.Index) == index {
						accelerators = append(accelerators, accelerator)
					}
				}
			}
			if len(accelerators) != len(device.Indices) {
				return false
			}
			requireAll = true
		}
	}
	if len(accelerators) == 0 {
		return false
	}
	matched := 0
	for _, accelerator := range accelerators {
		if matchesWorkloadAccelerator(workload, nodeCount, accelerator) {
			matched++
		} else if requireAll {
			return false
		}
	}
	return matched > 0
}

func matchesWorkloadAccelerator(workload *recipe.Workload, nodeCount int, accelerator inventory.Accelerator) bool {
	target := recipe.Target{
		NodeCount: nodeCount, Vendor: accelerator.Vendor,
		Architecture: accelerator.Architecture, Features: accelerator.Features,
	}
	ok, err := workload.Match.SatisfiedBy(target)
	return err == nil && ok
}

func (s *Service) latestNodePayload(ctx context.Context, nodeID string) (*telemetrystore.NodePayload, bool) {
	row, err := s.q.LatestTelemetry5s(ctx, nodeID)
	if err != nil || time.Now().Unix()-row.Ts > 30 {
		return nil, false
	}
	var payload telemetrystore.NodePayload
	if err := json.Unmarshal([]byte(row.Payload), &payload); err != nil {
		return nil, false
	}
	return &payload, true
}

func settingString(values map[string]any, key string) string {
	if v, ok := values[key]; ok {
		if str, ok := v.(string); ok {
			return str
		}
	}
	return ""
}

// ---------------------------------------------------------------- placement storage

// placementSet is the deployments.placement JSON document.
type placementSet struct {
	Ranks   map[string]int `json:"ranks"`
	Entries []Placement    `json:"entries"`
	// Workload is the manifest workload-variant index the plan selected;
	// render/verify execute exactly this variant. Nil for rows created
	// before the field existed (fleet-based reselection).
	Workload *int `json:"workload,omitempty"`
	// Variants maps artifact name -> selected model variant, captured at plan
	// time so render re-resolves the exact artifact identity the plan used.
	Variants             map[string]string    `json:"variants,omitempty"`
	AcquisitionPolicy    string               `json:"acquisition_policy"`
	AcquisitionTargets   []downloads.Target   `json:"acquisition_targets,omitempty"`
	AcquisitionResources []downloads.Resource `json:"acquisition_resources,omitempty"`
	Upstream             []UpstreamPreview    `json:"upstream,omitempty"`
}

// ParsePlacementSet decodes a stored placement document; it tolerates the
// legacy map[nodeID]rank shape.
func ParsePlacementSet(raw string) placementSet {
	var ps placementSet
	if err := json.Unmarshal([]byte(raw), &ps); err == nil {
		return ps
	}
	var legacy map[string]int
	if err := json.Unmarshal([]byte(raw), &legacy); err == nil {
		ps.Ranks = legacy
	}
	return ps
}

func (ps placementSet) Marshal() string {
	if ps.Ranks == nil {
		ps.Ranks = map[string]int{}
	}
	b, _ := json.Marshal(ps)
	return string(b)
}

func placementSetFromPlan(plan *Plan) placementSet {
	workload := plan.WorkloadIndex
	placements := placementSet{
		Ranks:             make(map[string]int, len(plan.Placements)),
		Entries:           plan.Placements,
		Workload:          &workload,
		Variants:          plan.Variants,
		AcquisitionPolicy: plan.AcquisitionPolicy,
		Upstream:          plan.Upstream,
	}
	if plan.Acquisition != nil {
		placements.AcquisitionTargets = plan.Acquisition.Targets
		placements.AcquisitionResources = plan.Acquisition.Resources
	}
	for _, placement := range plan.Placements {
		placements.Ranks[placement.NodeID] = int(placement.Rank)
	}
	return placements
}

// RanksOnNode lists the ranks this node hosts; Entries is authoritative
// (multiple ranks may share one node), the legacy Ranks map is fallback.
func (ps placementSet) RanksOnNode(nodeID string) []int32 {
	var out []int32
	if len(ps.Entries) > 0 {
		for _, e := range ps.Entries {
			if e.NodeID == nodeID {
				out = append(out, e.Rank)
			}
		}
	} else {
		for n, r := range ps.Ranks {
			if n == nodeID {
				out = append(out, int32(r))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (ps placementSet) EntryFor(rank int32) *Placement {
	for i := range ps.Entries {
		if ps.Entries[i].Rank == rank {
			return &ps.Entries[i]
		}
	}
	return nil
}

// ---------------------------------------------------------------- create

// Create validates the plan digest, commits the deployment with its exact
// resource leases, and starts the dispatch sequence.
func (s *Service) Create(ctx context.Context, req CreateRequest) (*Deployment, error) {
	if strings.TrimSpace(req.PlanDigest) == "" {
		return nil, fmt.Errorf("%w: an explicitly reviewed plan_digest is required", ErrPlanStale)
	}
	plan, err := s.Plan(ctx, PlanRequest{
		RecipeDigest:      req.RecipeDigest,
		Placements:        req.Placements,
		LaunchProfileID:   req.LaunchProfileID,
		Variants:          req.Variants,
		Parameters:        req.Parameters,
		AcquisitionPolicy: req.AcquisitionPolicy,
		WorkloadIndex:     req.WorkloadIndex,
	})
	if err != nil {
		return nil, err
	}
	if req.PlanDigest != plan.Digest {
		return nil, fmt.Errorf("%w: %s != %s", ErrPlanStale, req.PlanDigest, plan.Digest)
	}
	if !plan.Ready {
		return nil, fmt.Errorf("%w: %v", ErrNotReady, diag.Decode(diag.Encode(plan.Diagnostics)))
	}
	if dep, err := s.relaunchStopped(ctx, plan); dep != nil || err != nil {
		return dep, err
	}
	return s.createPlanned(ctx, plan)
}

// relaunchStopped starts the newest stopped deployment of the plan's recipe on
// the same ranks, nodes and accelerators, saved with the plan's settings, so a
// launch does not add another copy. It returns nil when there is none.
func (s *Service) relaunchStopped(ctx context.Context, plan *Plan) (*Deployment, error) {
	rows, err := s.q.ListStoppedDeploymentsByRecipe(ctx, plan.RecipeDigest)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		entries := ParsePlacementSet(row.Placement).Entries
		if len(entries) == 0 || preservedPlacementMismatch(entries, plan.Placements) != "" {
			continue
		}
		if err := s.acquirePlan(ctx, plan, true); err != nil {
			return nil, err
		}
		var fabric sql.NullString
		if plan.Fabric != nil {
			fabric = sql.NullString{String: *plan.Fabric, Valid: true}
		}
		updated, err := s.q.UpdateStoppedDeploymentConfiguration(ctx, db.UpdateStoppedDeploymentConfigurationParams{
			Parameters: marshalParameters(plan.Parameters), Placement: placementSetFromPlan(plan).Marshal(), Fabric: fabric, ID: row.ID,
		})
		if err != nil {
			return nil, err
		}
		if updated == 0 {
			continue // started or removed since it was listed
		}
		return s.Start(ctx, row.ID)
	}
	return nil, nil
}

func (s *Service) createPlanned(ctx context.Context, plan *Plan) (*Deployment, error) {
	if err := s.acquirePlan(ctx, plan, true); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	qtx := db.New(tx)

	depID, _ := id.New()
	runIDStr, _ := id.New()
	ps := placementSetFromPlan(plan)
	var fabric sql.NullString
	if plan.Fabric != nil {
		fabric = sql.NullString{String: *plan.Fabric, Valid: true}
	}
	// The deployment row must exist before the run: runs.deployment_id is
	// a foreign key. run_id is linked in a second statement.
	if err := qtx.CreateDeployment(ctx, db.CreateDeploymentParams{
		ID:           depID,
		RecipeDigest: plan.RecipeDigest,
		Parameters:   marshalParameters(plan.Parameters),
		Placement:    ps.Marshal(),
		Fabric:       fabric,
	}); err != nil {
		tx.Rollback()
		return nil, err
	}
	input, _ := json.Marshal(map[string]any{
		"recipe_digest":      plan.RecipeDigest,
		"parameters":         plan.Parameters,
		"acquisition_policy": plan.AcquisitionPolicy,
		"plan_digest":        plan.Digest,
	})
	if err := qtx.CreateRun(ctx, db.CreateRunParams{
		ID:           runIDStr,
		Module:       "serving",
		Kind:         "serve",
		State:        "queued",
		Resources:    "[]",
		Input:        string(input),
		DeploymentID: sql.NullString{String: depID, Valid: true},
	}); err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := qtx.UpdateDeploymentRunID(ctx, db.UpdateDeploymentRunIDParams{
		RunID: sql.NullString{String: runIDStr, Valid: true},
		ID:    depID,
	}); err != nil {
		tx.Rollback()
		return nil, err
	}
	endpoint := ""
	if plan.Endpoint.Host != "" {
		endpoint = net.JoinHostPort(plan.Endpoint.Host, strconv.Itoa(int(plan.Endpoint.Port)))
	}
	if endpoint != "" {
		if err := qtx.UpdateDeploymentObserved(ctx, db.UpdateDeploymentObservedParams{
			ObservedState: "unknown",
			Endpoint:      sql.NullString{String: endpoint, Valid: true},
			ID:            depID,
		}); err != nil {
			tx.Rollback()
			return nil, err
		}
	}
	if endpoint != "" {
		if err := qtx.UpdateDeploymentEndpointMetadata(ctx, db.UpdateDeploymentEndpointMetadataParams{
			EndpointModel: sql.NullString{String: plan.Endpoint.Model, Valid: plan.Endpoint.Model != ""},
			EndpointPath:  sql.NullString{String: plan.Endpoint.Path, Valid: plan.Endpoint.Path != ""},
			ID:            depID,
		}); err != nil {
			tx.Rollback()
			return nil, err
		}
	}
	if err := s.runs.AcquireLeases(ctx, qtx, "deployment", depID, plan.LeaseResources()); err != nil {
		tx.Rollback()
		return nil, fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	s.bus.Publish(ctx, "run.created", runIDStr, mustJSON(map[string]any{"run_id": runIDStr, "module": "serving"}))
	s.bus.Publish(ctx, "deployment.created", depID, mustJSON(map[string]any{
		"deployment_id": depID, "run_id": runIDStr, "recipe": plan.RecipeName,
	}))
	_ = s.runs.SetState(ctx, runIDStr, runs.Planning, "", "")
	_ = s.runs.SetState(ctx, runIDStr, runs.Waiting, "", "")
	s.initializeServeProgress(ctx, runIDStr, plan.Placements)
	for _, pl := range plan.Placements {
		s.dispatchNext(ctx, depID, pl.Rank, runIDStr, pl)
	}

	return s.Get(ctx, depID)
}

// ---------------------------------------------------------------- dispatch

func (s *Service) inflightMark(commandID, depID string, rank int32, op string) {
	s.mu.Lock()
	s.inflight[commandID] = &inflightCmd{DepID: depID, Rank: rank, Op: op}
	s.mu.Unlock()
}

func (s *Service) inflightTake(commandID string) (*inflightCmd, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.inflight[commandID]
	delete(s.inflight, commandID)
	return c, ok
}

func (s *Service) inflightPeek(commandID string) (*inflightCmd, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	command, ok := s.inflight[commandID]
	if !ok {
		return nil, false
	}
	copy := *command
	return &copy, true
}

func (s *Service) cancelArtifactFetches(depID string, rank int32, nodeID string) {
	var targets []string
	s.mu.Lock()
	for commandID, command := range s.inflight {
		if command.DepID == depID && command.Rank == rank && command.Op == "artifact-fetch" {
			targets = append(targets, commandID)
			delete(s.inflight, commandID)
		}
	}
	prefix := depID + "|" + nodeID + "|"
	for key := range s.transferInflight {
		if strings.HasPrefix(key, prefix) {
			delete(s.transferInflight, key)
		}
	}
	s.mu.Unlock()
	for _, target := range targets {
		commandID, _ := id.New()
		s.nodes.Send(nodeID, &nodev1.ServerMessage{Body: &nodev1.ServerMessage_ArtifactCommand{
			ArtifactCommand: &nodev1.ArtifactCommand{
				CommandId: commandID, Op: nodev1.ArtifactOp_ARTIFACT_OP_CANCEL, TargetCommandId: target,
			},
		}})
	}
}

// OnArtifactProgress persists resumable origin-download progress on the
// owning serve run. Command results remain the terminal authority.
func (s *Service) OnArtifactProgress(ctx context.Context, progress *nodev1.ArtifactProgress) {
	command, ok := s.inflightPeek(progress.GetCommandId())
	if !ok || command.Op != "artifact-fetch" {
		return
	}
	// A placement report is sent before the artifact command's terminal
	// progress/result. Once it has unblocked a later rank operation, that
	// trailing artifact progress must not regress the visible launch phase.
	if s.inflightHas(command.DepID, command.Rank, "prepare", "pull", "create", "start", "inspect", "verify") {
		return
	}
	deployment, err := s.q.GetDeployment(ctx, command.DepID)
	if err != nil || !deployment.RunID.Valid {
		return
	}
	s.setServeRankProgress(ctx, deployment.RunID.String, command.Rank, map[string]any{
		"phase": progress.GetPhase(), "artifact": progress.GetArtifactIdentity(),
		"current_file": progress.GetCurrentFile(), "bytes_done": progress.GetBytesDone(),
		"bytes_total": progress.GetBytesTotal(), "files_done": progress.GetFilesDone(),
		"files_total": progress.GetFilesTotal(),
	})
}

// OnTransferProgress projects a peer cache copy onto the destination rank's
// durable serve progress instead of leaving the launch UI at "queued".
func (s *Service) OnTransferProgress(ctx context.Context, progress *nodev1.TransferProgress) {
	var transferKey string
	s.mu.Lock()
	for key, transferID := range s.transferInflight {
		if transferID == progress.GetTransferId() {
			transferKey = key
			break
		}
	}
	s.mu.Unlock()
	if transferKey == "" {
		return
	}
	deploymentID, nodeID, artifactIdentity, ok := parseTransferKey(transferKey)
	if !ok {
		return
	}
	deployment, err := s.q.GetDeployment(ctx, deploymentID)
	if err != nil || !deployment.RunID.Valid {
		return
	}
	for _, placement := range ParsePlacementSet(deployment.Placement).Entries {
		if placement.NodeID != nodeID {
			continue
		}
		s.setServeRankProgress(ctx, deployment.RunID.String, placement.Rank, map[string]any{
			"phase": "downloading", "artifact": artifactIdentity,
			"bytes_done": progress.GetBytesDone(), "bytes_total": progress.GetBytesTotal(),
			"message": "copying verified cache from another fleet node",
		})
		return
	}
}

func (s *Service) initializeServeProgress(ctx context.Context, runID string, placements []Placement) {
	ranks := make([]any, 0, len(placements))
	for _, placement := range placements {
		role := "worker"
		if placement.Rank == 0 {
			role = "head"
		}
		ranks = append(ranks, map[string]any{
			"rank": placement.Rank, "role": role, "node_id": placement.NodeID,
			"node_name": placement.NodeName, "phase": "queued",
		})
	}
	_ = s.runs.SetProgress(ctx, runID, map[string]any{"phase": "preparing", "ranks": ranks})
}

func (s *Service) setServeRankProgress(ctx context.Context, runID string, rank int32, updates map[string]any) {
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	run, err := s.runs.Get(ctx, runID)
	if err != nil {
		return
	}
	progress := run.Progress
	if progress == nil {
		progress = map[string]any{}
	}
	rows, _ := progress["ranks"].([]any)
	found := false
	for _, raw := range rows {
		row, ok := raw.(map[string]any)
		if !ok || progressRank(row["rank"]) != rank {
			continue
		}
		for key, value := range updates {
			row[key] = value
		}
		found = true
		break
	}
	if !found {
		row := map[string]any{"rank": rank}
		for key, value := range updates {
			row[key] = value
		}
		rows = append(rows, row)
	}
	progress["ranks"] = rows
	overall := "preparing"
	allHealthy := len(rows) > 0
	allStopped := len(rows) > 0
	anyFailed := false
	anyStarting := false
	anyWaiting := false
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		phase, _ := row["phase"].(string)
		allHealthy = allHealthy && phase == "healthy"
		allStopped = allStopped && phase == "stopped"
		anyFailed = anyFailed || phase == "failed"
		anyWaiting = anyWaiting || strings.HasPrefix(phase, "waiting")
		anyStarting = anyStarting || phase == "pulling_image" || phase == "creating_container" ||
			phase == "starting_container" || phase == "health_check"
	}
	switch {
	case anyFailed:
		overall = "failed"
	case allHealthy:
		overall = "healthy"
	case allStopped:
		overall = "stopped"
	case anyWaiting:
		overall = "waiting"
	case anyStarting:
		overall = "starting"
	}
	progress["phase"] = overall
	_ = s.runs.SetProgress(ctx, runID, progress)
}

func progressRank(value any) int32 {
	switch rank := value.(type) {
	case float64:
		return int32(rank)
	case int32:
		return rank
	case int:
		return int32(rank)
	case json.Number:
		value, _ := rank.Int64()
		return int32(value)
	default:
		return -1
	}
}

func (s *Service) inflightHas(depID string, rank int32, operations ...string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, command := range s.inflight {
		for _, operation := range operations {
			if command.DepID == depID && command.Rank == rank && command.Op == operation {
				return true
			}
		}
	}
	return false
}

func (s *Service) inflightDrop(depID string, rank int32, operations ...string) {
	drop := map[string]bool{}
	for _, operation := range operations {
		drop[operation] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for commandID, command := range s.inflight {
		if command.DepID == depID && command.Rank == rank && drop[command.Op] {
			delete(s.inflight, commandID)
		}
	}
}

func (s *Service) sendWorkload(nodeID, cmdID string, op nodev1.WorkloadOp, depID, runID string, rank int32, spec *runtime.ContainerSpec) bool {
	var specBytes []byte
	if spec != nil {
		if b, err := json.Marshal(spec); err == nil {
			specBytes = b
		}
	}
	return s.nodes.Send(nodeID, &nodev1.ServerMessage{Body: &nodev1.ServerMessage_WorkloadCommand{
		WorkloadCommand: &nodev1.WorkloadCommand{
			CommandId:     cmdID,
			Op:            op,
			DeploymentId:  depID,
			RunId:         runID,
			Rank:          rank,
			ContainerSpec: specBytes,
		},
	}})
}

func (s *Service) sendExtension(ctx context.Context, row db.GetDeploymentRow, placement Placement, rank int32, runID, phase string, extension *recipe.Extension) error {
	if s.inflightHas(row.ID, rank, phase) {
		return nil
	}
	spec, err := s.renderExtensionSpec(ctx, row, placement, rank, runID, extension)
	if err != nil {
		return err
	}
	specBytes, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	commandID, _ := id.New()
	s.inflightMark(commandID, row.ID, rank, phase)
	if phase == "prepare" {
		s.setPhase(ctx, row.ID, rank, PhasePreparing)
	} else {
		s.setPhase(ctx, row.ID, rank, PhaseVerifying)
	}
	timeout := extension.TimeoutSeconds
	if timeout == 0 {
		timeout = 900
	}
	outputLimit := extension.OutputLimitBytes
	if outputLimit == 0 {
		outputLimit = 1 << 20
	}
	outputSchema, err := json.Marshal(extension.OutputSchema)
	if err != nil {
		return err
	}
	if phase == "verify" && runID != "" {
		_ = s.runs.SetState(ctx, runID, runs.Verifying, "", "")
	}
	if !s.nodes.Send(placement.NodeID, &nodev1.ServerMessage{Body: &nodev1.ServerMessage_ExtensionCommand{
		ExtensionCommand: &nodev1.ExtensionCommand{
			CommandId: commandID, Phase: phase, DeploymentId: row.ID, RunId: runID, Rank: rank,
			ContainerSpec: specBytes, TimeoutSeconds: uint32(timeout), OutputLimitBytes: uint32(outputLimit),
			OutputSchema: outputSchema,
		},
	}}) {
		return fmt.Errorf("node %s is offline", placement.NodeID)
	}
	return nil
}

func (s *Service) stopExtension(ctx context.Context, row db.GetDeploymentRow, placement Placement, rank int32, runID, op string) {
	if s.inflightHas(row.ID, rank, op) {
		return
	}
	s.inflightDrop(row.ID, rank, "prepare", "verify")
	commandID, _ := id.New()
	s.inflightMark(commandID, row.ID, rank, op)
	if !s.nodes.Send(placement.NodeID, &nodev1.ServerMessage{Body: &nodev1.ServerMessage_ExtensionCommand{
		ExtensionCommand: &nodev1.ExtensionCommand{
			CommandId: commandID, Phase: "stop", DeploymentId: row.ID, RunId: runID, Rank: rank,
		},
	}}) {
		s.noteDispatch(ctx, row.ID, diag.Error("workload.node_offline", fmt.Sprintf("node %s offline; extension stop paused", placement.NodeID)))
	}
}

func (s *Service) renderExtensionSpec(ctx context.Context, row db.GetDeploymentRow, placement Placement, rank int32, runID string, extension *recipe.Extension) (*runtime.ContainerSpec, error) {
	manifest, err := s.manifestFor(ctx, row.RecipeDigest)
	if err != nil {
		return nil, err
	}
	base, err := s.renderSpec(ctx, row.ID, rank, runID, &placement)
	if err != nil {
		return nil, err
	}
	values := parametersFor(row)
	renderContext := recipe.RenderContext{
		NodeID: placement.NodeID, NodeRank: int(rank), Artifacts: map[string]string{}, Settings: values,
	}
	for _, artifact := range manifest.Artifacts {
		dest := artifact.Mount
		if dest == "" {
			dest = "/var/lib/lmw/artifacts/" + artifact.Name
		}
		identity, err := canonicalArtifactIdentity(artifact, variantsFor(row)[artifact.Name])
		if err != nil {
			return nil, err
		}
		if parsed, err := artifactidentity.Parse(identity); err == nil && parsed.Revision != "" {
			dest = filepath.ToSlash(filepath.Join(dest, "snapshots", parsed.Revision))
		}
		renderContext.Artifacts[artifact.Name] = dest
	}
	spec := &runtime.ContainerSpec{
		Image: extension.Image.Reference, ImageDigest: extension.Image.Digest,
		AcquisitionPolicy: AcquisitionRequireExisting,
		Entrypoint:        extension.Command, NetworkMode: "none", ReadonlyRootfs: true,
		NoNewPrivileges: true, CapDrop: []string{"ALL"},
		CPU: 1, MemoryBytes: 1 << 30, PidsLimit: 256, TmpfsBytes: 64 << 20,
		Mounts: append([]runtime.MountSpec(nil), base.Mounts...),
		Labels: runtime.ManagedLabels(row.ID, runID, row.RecipeDigest, recipeVersion(row.RecipeDigest), int(rank), "extension"),
	}
	if extension.Network == "egress" {
		spec.NetworkMode = "bridge"
	}
	for _, argument := range extension.Args {
		rendered, err := manifest.Render(argument, renderContext)
		if err != nil {
			return nil, err
		}
		spec.Cmd = append(spec.Cmd, rendered)
	}
	for key, value := range extension.Env {
		rendered, err := manifest.Render(value, renderContext)
		if err != nil {
			return nil, err
		}
		spec.Env = append(spec.Env, key+"="+rendered)
	}
	sort.Strings(spec.Env)
	if err := applyAcquisitionSpec(spec, ParsePlacementSet(row.Placement), placement.NodeID); err != nil {
		return nil, err
	}
	return spec, nil
}

// dispatchReady advances one rank only after the shared acquisition gate has
// inspected its frozen resource set. Container and extension specs prohibit
// implicit pulls. CREATE/START tolerate existing containers; STOP is idempotent.
//
//	desired=running:
//	  none          -> optional prepare extension
//	  prepared      -> mark images inspected, then recheck acquisition
//	  pulled        -> CREATE without pulling
//	  created       -> optional HOST_PREPARE
//	  host_prepared -> START (rank 0 waits for workers when requested)
//	  started       -> INSPECT (running confirmation)
//	desired=stopped:
//	  started  -> phase stopping, then STOP
//	  stopping -> STOP re-drive
//	  stopped  -> nothing
func (s *Service) dispatchReady(ctx context.Context, depID string, rank int32, runID string, pl Placement) {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return
	}
	ph := ParseDispatch(row.Dispatch)
	phase := ph.Get(rank)
	nodeID := pl.NodeID

	switch row.DesiredState {
	case "running":
		switch phase {
		case PhaseNone:
			// The shared acquisition gate inspected every required resource.
			manifest, manifestErr := s.manifestFor(ctx, row.RecipeDigest)
			if manifestErr != nil {
				s.failDispatch(ctx, depID, rank, runID, "recipe.manifest", manifestErr.Error())
				return
			}
			if manifest.Prepare != nil {
				if err := s.sendExtension(ctx, row, pl, rank, runID, "prepare", manifest.Prepare); err != nil {
					s.failDispatch(ctx, depID, rank, runID, "extension.prepare_failed", err.Error())
				}
				return
			}
			s.setPhase(ctx, depID, rank, PhasePrepared)
			s.dispatchNext(ctx, depID, rank, runID, pl)
			return
		case PhasePreparing:
			manifest, manifestErr := s.manifestFor(ctx, row.RecipeDigest)
			if manifestErr != nil || manifest.Prepare == nil {
				s.failDispatch(ctx, depID, rank, runID, "extension.prepare_failed", "prepare extension is unavailable")
				return
			}
			if err := s.sendExtension(ctx, row, pl, rank, runID, "prepare", manifest.Prepare); err != nil {
				s.noteDispatch(ctx, depID, diag.Error("extension.prepare_failed", err.Error()))
			}
		case PhasePrepared:
			s.setPhase(ctx, depID, rank, PhasePulled)
			s.dispatchNext(ctx, depID, rank, runID, pl)
			return
		case PhasePulled:
			spec, err := s.renderSpec(ctx, depID, rank, runID, &pl)
			if err != nil {
				s.noteDispatch(ctx, depID, diag.Error("artifact.mount_missing", err.Error()))
				return
			}
			s.setServeRankProgress(ctx, runID, rank, map[string]any{"phase": "creating_container"})
			cmdID, _ := id.New()
			s.inflightMark(cmdID, depID, rank, "create")
			_ = s.sendWorkload(nodeID, cmdID, nodev1.WorkloadOp_WORKLOAD_OP_CREATE, depID, runID, rank, spec)
		case PhaseCreated, PhaseHostPreparing:
			if s.inflightHas(depID, rank, "host-prepare") {
				return
			}
			spec, err := s.renderSpec(ctx, depID, rank, runID, &pl)
			if err != nil {
				s.failDispatch(ctx, depID, rank, runID, "host.prepare_spec", err.Error())
				return
			}
			if spec.HostPreparation == nil {
				s.setPhase(ctx, depID, rank, PhaseHostPrepared)
				s.dispatchNext(ctx, depID, rank, runID, pl)
				return
			}
			s.setServeRankProgress(ctx, runID, rank, map[string]any{"phase": "preparing_host"})
			s.setPhase(ctx, depID, rank, PhaseHostPreparing)
			cmdID, _ := id.New()
			s.inflightMark(cmdID, depID, rank, "host-prepare")
			if !s.sendWorkload(nodeID, cmdID, nodev1.WorkloadOp_WORKLOAD_OP_HOST_PREPARE, depID, runID, rank, spec) {
				s.setServeRankProgress(ctx, runID, rank, map[string]any{"phase": "waiting_for_node"})
				s.noteDispatch(ctx, depID, diag.Error("workload.node_offline",
					fmt.Sprintf("node %s offline; host preparation paused until reconnect", nodeID)))
			}
		case PhaseHostPrepared:
			ready, readyErr := s.workerStartReady(ctx, row, rank)
			if readyErr != nil {
				s.failDispatch(ctx, depID, rank, runID, "workload.start_order", readyErr.Error())
				return
			}
			if !ready {
				s.setServeRankProgress(ctx, runID, rank, map[string]any{
					"phase": "waiting_for_workers", "message": "worker containers start before the API head",
				})
				return
			}
			spec, err := s.renderSpec(ctx, depID, rank, runID, &pl)
			if err != nil {
				s.failDispatch(ctx, depID, rank, runID, "workload.start_spec", err.Error())
				return
			}
			s.setServeRankProgress(ctx, runID, rank, map[string]any{"phase": "starting_container"})
			cmdID, _ := id.New()
			s.inflightMark(cmdID, depID, rank, "start")
			_ = s.sendWorkload(nodeID, cmdID, nodev1.WorkloadOp_WORKLOAD_OP_START, depID, runID, rank, spec)
		case PhaseStarted:
			s.setServeRankProgress(ctx, runID, rank, map[string]any{"phase": "health_check"})
			cmdID, _ := id.New()
			s.inflightMark(cmdID, depID, rank, "inspect")
			_ = s.sendWorkload(nodeID, cmdID, nodev1.WorkloadOp_WORKLOAD_OP_INSPECT, depID, runID, rank, nil)
		case PhaseVerifying:
			manifest, manifestErr := s.manifestFor(ctx, row.RecipeDigest)
			if manifestErr != nil || manifest.Verify == nil {
				s.failDispatch(ctx, depID, rank, runID, "extension.verify_failed", "verify extension is unavailable")
				return
			}
			if err := s.sendExtension(ctx, row, pl, rank, runID, "verify", manifest.Verify); err != nil {
				s.noteDispatch(ctx, depID, diag.Error("extension.verify_failed", err.Error()))
			}
		}
	case "stopped":
		switch phase {
		case PhasePreparing:
			s.stopExtension(ctx, row, pl, rank, runID, "stop-prepare")
		case PhasePrepared:
			s.cancelArtifactFetches(depID, rank, nodeID)
			s.setPhase(ctx, depID, rank, PhaseStopped)
			s.checkStopComplete(ctx, depID, runID)
		case PhaseVerifying:
			s.stopExtension(ctx, row, pl, rank, runID, "stop-verify")
		case PhaseNone:
			// PULL never acked: CREATE/START never sent, no container can
			// exist. Confirm stopped directly.
			s.cancelArtifactFetches(depID, rank, nodeID)
			s.setPhase(ctx, depID, rank, PhaseStopped)
			s.checkStopComplete(ctx, depID, runID)
		case PhaseHostPreparing:
			if s.inflightHas(depID, rank, "host-prepare") {
				return
			}
			fallthrough
		case PhasePulled, PhaseCreated, PhaseHostPrepared, PhaseStarted, PhaseStopping:
			if phase == PhaseStarted {
				s.setPhase(ctx, depID, rank, PhaseStopping)
			}
			cmdID, _ := id.New()
			s.inflightMark(cmdID, depID, rank, "stop")
			_ = s.sendWorkload(nodeID, cmdID, nodev1.WorkloadOp_WORKLOAD_OP_STOP, depID, runID, rank, nil)
		}
	}
}

func (s *Service) workerStartReady(ctx context.Context, row db.GetDeploymentRow, rank int32) (bool, error) {
	// A source-owned coordinator starts only after every observer has armed.
	manifest, err := s.manifestFor(ctx, row.RecipeDigest)
	if err != nil {
		return false, err
	}
	_, workload, err := s.selectWorkload(ctx, row, manifest)
	if err != nil {
		return false, err
	}
	if workload.Upstream != nil && workload.Upstream.CoordinatorRank != nil {
		if int(rank) != *workload.Upstream.CoordinatorRank {
			return true, nil
		}
		phases := ParseDispatch(row.Dispatch)
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, placement := range ParsePlacementSet(row.Placement).Entries {
			if placement.Rank == rank {
				continue
			}
			state := s.rankStates[row.ID][placement.Rank]
			if phases.Get(placement.Rank) != PhaseStarted || (state != "observing" && state != "running" && state != "ready") {
				return false, nil
			}
		}
		return true, nil
	}
	if rank != 0 {
		return true, nil
	}
	if workload.StartOrder != "workers-first" {
		return true, nil
	}
	phases := ParseDispatch(row.Dispatch)
	for _, placement := range ParsePlacementSet(row.Placement).Entries {
		if placement.Rank > 0 && phases.Get(placement.Rank) != PhaseStarted {
			return false, nil
		}
	}
	return true, nil
}

func (s *Service) setPhase(ctx context.Context, depID string, rank int32, to string) {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return
	}
	ph := ParseDispatch(row.Dispatch)
	ph[rank] = to
	b, _ := json.Marshal(ph)
	_ = s.q.SetDeploymentDispatch(ctx, db.SetDeploymentDispatchParams{Dispatch: string(b), ID: depID})
}

func (s *Service) setPlacementContainer(ctx context.Context, depID string, rank int32, containerID string) {
	if containerID == "" {
		return
	}
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return
	}
	placements := ParsePlacementSet(row.Placement)
	placement := placements.EntryFor(rank)
	if placement == nil || placement.Container == containerID {
		return
	}
	placement.Container = containerID
	_ = s.q.UpdateDeploymentPlacement(ctx, db.UpdateDeploymentPlacementParams{
		Placement: placements.Marshal(),
		ID:        depID,
	})
}

// OnCommandResult advances the dispatch state machine for one rank.
func (s *Service) OnCommandResult(ctx context.Context, cr *nodev1.CommandResult) {
	c, ok := s.inflightTake(cr.CommandId)
	if !ok {
		return // not ours (library/peers) or already processed
	}
	if c.Op == "repository-update-fetch" {
		s.completeRepositoryUpdateFetch(cr.CommandId, cr.Ok, cr.Error)
		return
	}
	depID, rank := c.DepID, c.Rank
	runID := s.runIDFor(ctx, depID)
	pl := s.placementFor(ctx, depID, rank)
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return
	}
	desired := row.DesiredState
	ph := ParseDispatch(row.Dispatch)
	if ph.Get(rank) == PhaseStopped && desired == "stopped" {
		return // late ack after stop already confirmed
	}

	switch c.Op {
	case "prepare":
		if !cr.Ok {
			s.failDispatch(ctx, depID, rank, runID, "extension.prepare_failed", cr.Error)
			return
		}
		s.setPhase(ctx, depID, rank, PhasePrepared)
		s.dispatchNext(ctx, depID, rank, runID, pl)
	case "stop-prepare":
		if !cr.Ok {
			s.failDispatch(ctx, depID, rank, runID, "extension.stop_failed", cr.Error)
			return
		}
		s.setPhase(ctx, depID, rank, PhaseStopped)
		s.checkStopComplete(ctx, depID, runID)
	case "stop-verify":
		if !cr.Ok {
			s.failDispatch(ctx, depID, rank, runID, "extension.stop_failed", cr.Error)
			return
		}
		s.setPhase(ctx, depID, rank, PhaseStarted)
		s.dispatchNext(ctx, depID, rank, runID, pl)
	case "verify":
		if !cr.Ok {
			s.failDispatch(ctx, depID, rank, runID, "extension.verify_failed", cr.Error)
			return
		}
		s.setPhase(ctx, depID, rank, PhaseStarted)
		if runID != "" {
			_ = s.runs.SetState(ctx, runID, runs.Running, "", "")
		}
		s.dispatchNext(ctx, depID, rank, runID, pl)
		s.wakeWorkerFirstHead(ctx, depID, runID)
	case "artifact-fetch":
		if cr.Ok {
			return // placement report precedes the success result on the agent stream
		}
		s.clearTransferCommand(cr.CommandId)
		s.failDispatch(ctx, depID, rank, runID, "artifact.fetch_failed", cr.Error)
		return
	case "pull":
		if !cr.Ok {
			if desired == "stopped" {
				// No container can exist (CREATE only follows a PULL ack).
				s.setPhase(ctx, depID, rank, PhaseStopped)
				s.checkStopComplete(ctx, depID, runID)
				return
			}
			s.failDispatch(ctx, depID, rank, runID, "workload.pull_failed", cr.Error)
			return
		}
		if desired == "stopped" {
			s.setPhase(ctx, depID, rank, PhaseStopped)
			s.checkStopComplete(ctx, depID, runID)
			return
		}
		s.setPhase(ctx, depID, rank, PhasePulled)
		s.dispatchNext(ctx, depID, rank, runID, pl)
	case "create":
		exists := isContainerExists(cr.Error)
		if !cr.Ok && !exists {
			if desired == "stopped" {
				// Container never materialized: nothing to stop.
				s.setPhase(ctx, depID, rank, PhaseStopped)
				s.checkStopComplete(ctx, depID, runID)
				return
			}
			s.failDispatch(ctx, depID, rank, runID, "workload.create_failed", cr.Error)
			return
		}
		if desired == "stopped" {
			// Container now exists (created or stopped): drive it to stopped.
			s.setPhase(ctx, depID, rank, PhaseStopping)
			s.dispatchNext(ctx, depID, rank, runID, pl)
			return
		}
		s.setPhase(ctx, depID, rank, PhaseCreated)
		s.dispatchNext(ctx, depID, rank, runID, pl)
	case "host-prepare":
		if !cr.Ok {
			if desired == "stopped" {
				s.setPhase(ctx, depID, rank, PhaseStopping)
				s.dispatchNext(ctx, depID, rank, runID, pl)
				return
			}
			s.failDispatch(ctx, depID, rank, runID, "host.prepare_failed", cr.Error)
			return
		}
		if desired == "stopped" {
			s.setPhase(ctx, depID, rank, PhaseStopping)
			s.dispatchNext(ctx, depID, rank, runID, pl)
			return
		}
		s.setPhase(ctx, depID, rank, PhaseHostPrepared)
		s.dispatchNext(ctx, depID, rank, runID, pl)
	case "start":
		if !cr.Ok && !isContainerExists(cr.Error) && !isAlreadyRunning(cr.Error) {
			if desired == "stopped" {
				// Container exists but did not start: STOP still applies.
				s.setPhase(ctx, depID, rank, PhaseStopping)
				s.dispatchNext(ctx, depID, rank, runID, pl)
				return
			}
			s.failDispatch(ctx, depID, rank, runID, "workload.start_failed", cr.Error)
			return
		}
		if desired == "stopped" {
			s.setPhase(ctx, depID, rank, PhaseStopping)
			s.dispatchNext(ctx, depID, rank, runID, pl)
			return
		}
		manifest, manifestErr := s.manifestFor(ctx, row.RecipeDigest)
		if manifestErr != nil {
			s.failDispatch(ctx, depID, rank, runID, "recipe.manifest", manifestErr.Error())
			return
		}
		if manifest.Verify != nil {
			s.setPhase(ctx, depID, rank, PhaseVerifying)
			s.dispatchNext(ctx, depID, rank, runID, pl)
			return
		}
		s.setPhase(ctx, depID, rank, PhaseStarted)
		if runID != "" && len(ParsePlacementSet(row.Placement).Upstream) == 0 {
			_ = s.runs.SetState(ctx, runID, runs.Running, "", "")
		}
		s.dispatchNext(ctx, depID, rank, runID, pl)
		s.wakeWorkerFirstHead(ctx, depID, runID)
	case "inspect":
		if cr.Ok {
			s.OnStateUpdate(ctx, pl.NodeID, &nodev1.StateUpdate{
				DeploymentId:      depID,
				RunId:             runID,
				ContainerId:       cr.ContainerId,
				State:             cr.ContainerState,
				Rank:              rank,
				DiagnosticMessage: cr.Error,
				ExitCode:          cr.ExitCode,
				OomKilled:         cr.OomKilled,
			})
		} else if isContainerMissing(cr.Error) {
			s.OnStateUpdate(ctx, pl.NodeID, &nodev1.StateUpdate{
				DeploymentId:      depID,
				RunId:             runID,
				State:             "missing",
				Rank:              rank,
				DiagnosticCode:    "container.missing",
				DiagnosticMessage: cr.Error,
			})
		}
	case "stop":
		missing := !cr.Ok && isContainerMissing(cr.Error)
		if cr.Ok || missing {
			s.setPhase(ctx, depID, rank, PhaseStopped)
			s.checkStopComplete(ctx, depID, runID)
		} else {
			// A rejected stop does not confirm that resources are free.
			// Keep stopping until an explicit retry or reconnect succeeds.
			s.noteDispatch(ctx, depID, diag.Error("workload.stop_failed",
				fmt.Sprintf("rank %d: %s", rank, cr.Error)).Res(fmt.Sprintf("rank:%d", rank)))
		}
	}
}

func (s *Service) wakeWorkerFirstHead(ctx context.Context, depID, runID string) {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil || ParseDispatch(row.Dispatch).Get(0) != PhaseHostPrepared {
		return
	}
	if head := ParsePlacementSet(row.Placement).EntryFor(0); head != nil {
		s.dispatchNext(ctx, depID, 0, runID, *head)
	}
}

func (s *Service) placementFor(ctx context.Context, depID string, rank int32) Placement {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return Placement{}
	}
	if e := ParsePlacementSet(row.Placement).EntryFor(rank); e != nil {
		return *e
	}
	return Placement{}
}

func (s *Service) runIDFor(ctx context.Context, depID string) string {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil || !row.RunID.Valid {
		return ""
	}
	return row.RunID.String
}

func isContainerExists(msg string) bool {
	return strings.Contains(msg, "exists")
}

func isAlreadyRunning(msg string) bool {
	return strings.Contains(msg, "already running") || strings.Contains(msg, "already started")
}

func isContainerMissing(msg string) bool {
	return strings.Contains(msg, "missing") || strings.Contains(msg, "no such")
}

// ---------------------------------------------------------------- artifact transfers

// parseTransferKey splits "depID|nodeID|artifactIdentity" (identities and
// node/deployment ids contain no "|").
func parseTransferKey(key string) (depID, nodeID, artifactID string, ok bool) {
	depID, rest, f1 := strings.Cut(key, "|")
	nodeID, artifactID, f2 := strings.Cut(rest, "|")
	return depID, nodeID, artifactID, f1 && f2
}

func (s *Service) clearTransferCommand(commandID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, activeID := range s.transferInflight {
		if activeID == commandID {
			delete(s.transferInflight, key)
		}
	}
}

// validPlacement returns the stored path of a valid placement of the
// artifact on the node.
func (s *Service) validPlacement(ctx context.Context, artifactID, nodeID string) (string, bool) {
	rows, err := s.q.ListPlacements(ctx, artifactID)
	if err != nil {
		return "", false
	}
	for _, r := range rows {
		if r.NodeID == nodeID && r.State == "valid" {
			return r.Path, true
		}
	}
	return "", false
}

// variantsFor parses the deployment's placement JSON and returns the
// artifact->variant map captured at plan time (empty map when none).
func variantsFor(row db.GetDeploymentRow) map[string]string {
	out := map[string]string{}
	if row.Placement == "" {
		return out
	}
	var ps placementSet
	if json.Unmarshal([]byte(row.Placement), &ps) != nil {
		return out
	}
	if ps.Variants != nil {
		return ps.Variants
	}
	return out
}

// parametersFor decodes the deployment's persisted launch settings JSON
// (empty map when absent). These are the resolved operator overrides from
// plan time; the manifest was validated at plan and create.
func parametersFor(row db.GetDeploymentRow) map[string]any {
	out := map[string]any{}
	if row.Parameters == "" {
		return out
	}
	_ = json.Unmarshal([]byte(row.Parameters), &out)
	return out
}

// marshalParameters serializes plan settings for the deployments.parameters
// column; an empty map stores {}.
func marshalParameters(values map[string]any) string {
	return marshalJSONOrEmpty(values)
}

func canonicalArtifactIdentity(artifact recipe.Artifact, variant string) (string, error) {
	src, err := artifact.EffectiveSource(variant)
	if err != nil {
		return "", err
	}
	return artifactidentity.Canonical(
		src.Type, src.Identity, src.Revision, src.Digest,
	)
}

// parametersForValue decodes persisted parameters JSON by value.
func parametersForValue(raw string) map[string]any {
	return parametersFor(db.GetDeploymentRow{Parameters: raw})
}

// decodeParameters decodes persisted parameters JSON for API views.
func decodeParameters(raw string) map[string]any {
	out := map[string]any{}
	if raw == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// StartTransfer plans and dispatches a peer transfer of art from an
// explicit source node to destNodeID. Empty destPath selects the canonical
// identity-derived destination. An explicit path must be relative to the first
// configured cache root and match an allowed canonical resource destination.
func (s *Service) StartTransfer(ctx context.Context, art db.Artifact, sourceNodeID, destNodeID, destPath string) (string, error) {
	return s.startTransfer(ctx, art, sourceNodeID, destNodeID, destPath, "", "")
}

// safeRelPath normalizes a requested destination path: relative, slash-
// separated, no ".." components; the base name survives for a bare file.
func safeRelPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	p = path.Clean(strings.TrimSpace(p))
	if p == "." {
		return "", errors.New("dest_path must name a file or directory")
	}
	if strings.Contains(p, "\\") {
		return "", errors.New("dest_path must be slash-separated")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", errors.New("dest_path may not contain ..")
		}
	}
	return p, nil
}

func peerTransferAddress(listen, sourceNodeID string, bindings []fabriccfg.MemberBinding) (string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return "", fmt.Errorf("invalid peer address %q: %w", listen, err)
	}
	if host != "" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsUnspecified() {
			return listen, nil
		}
	}
	for _, binding := range bindings {
		if binding.NodeID == sourceNodeID && strings.TrimSpace(binding.Address) != "" {
			return net.JoinHostPort(strings.TrimSpace(binding.Address), port), nil
		}
	}
	return "", errors.New("peer address is wildcard and no source fabric address is configured")
}

// startTransfer prepares an exact inspected, signed peer tree through downloads,
// holds its actual destination lock, and dispatches the prepared START command.
// An empty sourceNodeID selects any online node holding a valid placement
// (fabric-prefixed); a non-empty sourceNodeID requires that exact node.
func (s *Service) startTransfer(ctx context.Context, art db.Artifact, sourceNodeID, destNodeID, destPath, fabric, runID string) (string, error) {
	s.transferMu.Lock()
	defer s.transferMu.Unlock()
	destRel, err := safeRelPath(destPath)
	if err != nil {
		return "", err
	}
	destNode, err := s.q.GetNode(ctx, destNodeID)
	if err != nil {
		return "", err
	}
	destination := ""
	if destRel != "" {
		destInventory, parseErr := inventory.Parse(destNode.Inventory.String)
		if parseErr != nil || len(destInventory.CacheRoots) == 0 || !path.IsAbs(destInventory.CacheRoots[0].Path) || !destInventory.CacheRoots[0].Writable {
			return "", fmt.Errorf("destination node has no configured writable cache root")
		}
		destination = path.Join(destInventory.CacheRoots[0].Path, destRel)
	}
	if s.downloads == nil {
		return "", fmt.Errorf("shared downloads service is unavailable")
	}
	if !s.downloads.SupportsNode(ctx, destNodeID) {
		return "", fmt.Errorf("destination node does not support safe transfer operations")
	}
	if !s.nodes.Online(destNodeID) {
		return "", fmt.Errorf("destination node %s is offline", destNodeID)
	}
	rows, err := s.q.ListPlacements(ctx, art.ID)
	if err != nil {
		return "", err
	}
	type cand struct {
		pl   db.ArtifactPlacement
		node db.Node
	}
	var src cand
	haveSrc := false
	if sourceNodeID != "" {
		if sourceNodeID == destNodeID {
			return "", errors.New("source and dest node must differ")
		}
		plrows, perr := s.q.ListPlacementsOnNode(ctx, sourceNodeID)
		if perr != nil {
			return "", perr
		}
		var pl db.ArtifactPlacement
		found := false
		for _, p := range plrows {
			if p.ArtifactID == art.ID && p.State == "valid" {
				pl, found = p, true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("node %s holds no valid copy of %s", sourceNodeID, art.Identity)
		}
		n, nerr := s.q.GetNode(ctx, sourceNodeID)
		if nerr != nil {
			return "", nerr
		}
		if !s.nodes.Online(sourceNodeID) {
			return "", fmt.Errorf("source node %s is offline", sourceNodeID)
		}
		src, haveSrc = cand{pl: pl, node: n}, true
	} else {
		var cands []cand
		for _, p := range rows {
			if p.State != "valid" || p.NodeID == destNodeID {
				continue
			}
			n, nerr := s.q.GetNode(ctx, p.NodeID)
			if nerr != nil || !s.nodes.Online(n.ID) {
				continue
			}
			cands = append(cands, cand{pl: p, node: n})
		}
		if len(cands) == 0 {
			return "", errors.New("no online node holds a valid copy of " + art.Identity)
		}
		// Prefer a node in the deployment's fabric (p2p path), else any source.
		src, haveSrc = cands[0], true
		if fabric != "" {
			if f, ferr := s.q.GetFabric(ctx, fabric); ferr == nil {
				var members []string
				_ = json.Unmarshal([]byte(f.Members), &members)
				for _, c := range cands {
					for _, m := range members {
						if m == c.node.ID {
							src = c
							break
						}
					}
				}
			}
		}
	}
	if !haveSrc {
		return "", errors.New("no source placement available")
	}
	peerAddr := ""
	if src.node.Inventory.Valid {
		if inv, parseErr := inventory.Parse(src.node.Inventory.String); parseErr == nil && inv.PeerListen != "" {
			var bindings []fabriccfg.MemberBinding
			if fabric != "" {
				fabricRow, fabricErr := s.q.GetFabric(ctx, fabric)
				if fabricErr != nil {
					return "", fabricErr
				}
				if err := json.Unmarshal([]byte(fabricRow.Bindings), &bindings); err != nil {
					return "", fmt.Errorf("fabric bindings: %w", err)
				}
			}
			peerAddr, err = peerTransferAddress(inv.PeerListen, src.node.ID, bindings)
			if err != nil {
				return "", fmt.Errorf("source node %s peer address: %w", src.node.ID, err)
			}
		}
	}
	if peerAddr == "" {
		return "", fmt.Errorf("source node %s advertises no peer address (set LMW_PEER_ADVERTISE or configure a fabric address)", src.node.ID)
	}
	tid, _ := id.New()
	if runID == "" {
		runID = "transfer:" + tid
	}
	prepared, err := s.downloads.PreparePeer(ctx, downloads.PeerRequest{
		SourceNode: src.node.ID, DestinationNode: destNodeID, Identity: art.Identity,
		SourcePath: src.pl.Path, Destination: destination, PeerAddress: peerAddr,
		RunID: runID, TransferID: tid,
	})
	if err != nil {
		return "", err
	}
	destination = prepared.Command.DestPath
	if err := s.downloads.Lock(ctx, destNodeID, destination, art.Identity, "", downloads.OwnerTransfer, tid, "", ""); err != nil {
		return "", err
	}
	if err := s.q.CreateTransfer(ctx, db.CreateTransferParams{
		ID:             tid,
		ArtifactID:     art.ID,
		SourceNode:     src.node.ID,
		DestNode:       destNodeID,
		DestPath:       destination,
		CredentialHash: prepared.CredentialHash,
	}); err != nil {
		_ = s.downloads.Unlock(ctx, destNodeID, destination, downloads.OwnerTransfer, tid, downloads.QuiescenceNeverDispatched)
		return "", err
	}
	// Destination pulls directly from the source's mTLS Connect service.
	if !s.nodes.Send(destNodeID, &nodev1.ServerMessage{Body: &nodev1.ServerMessage_TransferCommand{
		TransferCommand: prepared.Command,
	}}) {
		_ = s.q.UpdateTransferState(ctx, db.UpdateTransferStateParams{
			State:      "failed",
			Diagnostic: sql.NullString{String: "destination node offline", Valid: true},
			ID:         tid,
		})
		_ = s.downloads.Unlock(ctx, destNodeID, destination, downloads.OwnerTransfer, tid, downloads.QuiescenceNeverDispatched)
		return "", errors.New("destination node offline")
	}
	return tid, nil
}

// OnPlacementReport is invoked by the server on every node placement report.
// A valid report unblocks the gated dispatch; an invalid report fails the
// affected ranks.
func (s *Service) OnPlacementReport(ctx context.Context, nodeID, artifactID, state string) {
	type wake struct {
		depID string
		rank  int32
	}
	var wakes []wake
	s.mu.Lock()
	for key, tid := range s.transferInflight {
		depID, plNode, art, ok := parseTransferKey(key)
		if !ok || art != artifactID || plNode != nodeID {
			continue
		}
		delete(s.transferInflight, key)
		tState, tDiag := "succeeded", sql.NullString{}
		if state != "valid" {
			tState = "failed"
			tDiag = sql.NullString{String: "destination reported invalid placement", Valid: true}
		}
		_ = s.q.UpdateTransferState(ctx, db.UpdateTransferStateParams{
			State: tState, Diagnostic: tDiag, ID: tid,
		})
		row, err := s.q.GetDeployment(ctx, depID)
		if err != nil {
			continue
		}
		for _, r := range ParsePlacementSet(row.Placement).RanksOnNode(nodeID) {
			wakes = append(wakes, wake{depID: depID, rank: r})
			if state != "valid" {
				s.failDispatch(ctx, depID, r, s.runIDFor(ctx, depID),
					"artifact.invalid_placement", artifactID+" reported invalid on "+nodeID)
			}
		}
	}
	s.mu.Unlock()
	if state != "valid" {
		return
	}
	for _, w := range wakes {
		runID := s.runIDFor(ctx, w.depID)
		s.dispatchNext(ctx, w.depID, w.rank, runID, s.placementFor(ctx, w.depID, w.rank))
	}
}

// OnTransferResult is invoked by the server when a transfer command acks
// with a failure status (the destination's valid placement report is the
// success signal).
func (s *Service) OnTransferResult(ctx context.Context, transferID, msg string) {
	var fails []struct {
		depID string
		rank  int32
	}
	s.mu.Lock()
	for key, tid := range s.transferInflight {
		if tid != transferID {
			continue
		}
		depID, plNode, _, _ := parseTransferKey(key)
		delete(s.transferInflight, key)
		_ = s.q.UpdateTransferState(ctx, db.UpdateTransferStateParams{
			State:      "failed",
			Diagnostic: sql.NullString{String: msg, Valid: msg != ""},
			ID:         tid,
		})
		row, err := s.q.GetDeployment(ctx, depID)
		if err != nil {
			continue
		}
		for _, r := range ParsePlacementSet(row.Placement).RanksOnNode(plNode) {
			fails = append(fails, struct {
				depID string
				rank  int32
			}{depID, r})
		}
	}
	s.mu.Unlock()
	for _, f := range fails {
		s.failDispatch(ctx, f.depID, f.rank, s.runIDFor(ctx, f.depID),
			"artifact.transfer_failed", msg)
	}
}

func (s *Service) failDispatch(ctx context.Context, depID string, rank int32, runID, code, message string) {
	d := diag.Error(code, fmt.Sprintf("rank %d: %s", rank, message)).Res(fmt.Sprintf("rank:%d", rank))
	s.noteDispatch(ctx, depID, d)
	if row, err := s.q.GetDeployment(ctx, depID); err == nil {
		_ = s.q.UpdateDeploymentObserved(ctx, db.UpdateDeploymentObservedParams{
			ObservedState: "failed", Diagnostics: row.Diagnostics, ID: depID,
		})
	}
	if runID != "" {
		_ = s.runs.SetState(ctx, runID, runs.Failed, code, message)
		s.releaseIfTerminal(ctx, depID, runID)
	}
}

func (s *Service) noteDispatch(ctx context.Context, depID string, d diag.Diagnostic) {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return
	}
	existing := diag.Decode(row.Diagnostics)
	existing = diag.Upsert(existing, d)
	_ = s.q.UpdateDeploymentObserved(ctx, db.UpdateDeploymentObservedParams{
		ObservedState: row.ObservedState,
		Diagnostics:   diag.Encode(existing),
		ID:            depID,
	})
}

// releaseIfTerminal frees the deployment's leases once its run is terminal:
// the resources are physically free again.
func (s *Service) releaseIfTerminal(ctx context.Context, depID, runID string) {
	if runID == "" {
		return
	}
	run, err := s.runs.Get(ctx, runID)
	if err != nil || !runs.State(run.State).Terminal() {
		return
	}
	_ = s.runs.ReleaseLeasesFor(ctx, "deployment", depID)
}

// Converge re-drives every unresolved deployment on a node after
// (re)connect: running deployments resume from the persisted phase
// (started ranks get an INSPECT confirmation); stopping deployments
// re-send STOP for pending ranks. Leases stay held until confirmation.
func (s *Service) Converge(ctx context.Context, nodeID string) {
	s.reconcileTransfers(ctx, nodeID)
	all, err := s.q.ListDeployments(ctx)
	if err != nil {
		return
	}
	for _, d := range all {
		if d.DesiredState != "running" && d.DesiredState != "stopped" {
			continue
		}
		if d.ObservedState == "stopped" && d.DesiredState == "stopped" {
			_ = s.q.ClearStoppedDeploymentEndpoint(ctx, db.ClearStoppedDeploymentEndpointParams{
				Diagnostics: diag.Encode(diag.Compact(diag.Decode(d.Diagnostics))),
				ID:          d.ID,
			})
			continue
		}
		ps := ParsePlacementSet(d.Placement)
		ranks := ps.RanksOnNode(nodeID)
		if len(ranks) == 0 {
			continue
		}
		// The node is back, so its offline finding no longer holds.
		if kept, removed := diag.Remove(diag.Decode(d.Diagnostics), "agent.offline", nodeID); removed {
			_ = s.q.UpdateDeploymentObserved(ctx, db.UpdateDeploymentObservedParams{
				ObservedState: d.ObservedState, Diagnostics: diag.Encode(kept), ID: d.ID,
			})
		}
		runID := ""
		if d.RunID.Valid {
			runID = d.RunID.String
		}
		for _, rank := range ranks {
			if e := ps.EntryFor(rank); e != nil {
				s.dispatchNext(ctx, d.ID, rank, runID, *e)
			}
		}
		if d.DesiredState == "stopped" {
			s.checkStopComplete(ctx, d.ID, runID)
		}
	}
}

// ---------------------------------------------------------------- state updates
// MarkNodeOffline degrades every desired-running deployment placed on node.
// Leases remain held until container reality is reconciled.
func (s *Service) MarkNodeOffline(ctx context.Context, nodeID string) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	qtx := s.q.WithTx(tx)
	deployments, err := qtx.ListDeployments(ctx)
	if err != nil {
		return
	}
	var changed []string
	for _, deployment := range deployments {
		if deployment.DesiredState != "running" {
			continue
		}
		placements := ParsePlacementSet(deployment.Placement)
		ranks := placements.RanksOnNode(nodeID)
		if len(ranks) == 0 {
			continue
		}
		otherOnline := false
		for _, placement := range placements.Entries {
			if placement.NodeID != nodeID && s.nodes.Online(placement.NodeID) {
				otherOnline = true
			}
		}
		observed := "unknown"
		if otherOnline {
			observed = "degraded"
		}
		diagnostics := diag.Decode(deployment.Diagnostics)
		diagnostics = diag.Upsert(diagnostics, diag.Error(
			"agent.offline", fmt.Sprintf("node %s offline; ranks %v unresolved", nodeID, ranks),
		).Res(nodeID))
		endpoint := deployment.Endpoint
		for _, rank := range ranks {
			s.setRankState(deployment.ID, rank, "offline")
			if rank == 0 {
				endpoint = sql.NullString{String: "", Valid: true}
			}
		}
		if err := qtx.UpdateDeploymentObserved(ctx, db.UpdateDeploymentObservedParams{
			ObservedState: observed, Endpoint: endpoint,
			ModelCapabilities: deployment.ModelCapabilities,
			Diagnostics:       diag.Encode(diagnostics), ID: deployment.ID,
		}); err != nil {
			return
		}
		changed = append(changed, deployment.ID)
	}
	if err := tx.Commit(); err != nil {
		return
	}
	for _, deploymentID := range changed {
		s.bus.Publish(ctx, "deployment.state", deploymentID, mustJSON(map[string]any{
			"deployment_id": deploymentID, "reason": "agent.offline",
		}))
	}
}

func (s *Service) setRankState(deploymentID string, rank int32, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	states := s.rankStates[deploymentID]
	if states == nil {
		states = map[int32]string{}
		s.rankStates[deploymentID] = states
	}
	states[rank] = state
}

func (s *Service) aggregateRankState(deploymentID string, placements placementSet) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	states := s.rankStates[deploymentID]
	if len(placements.Entries) == 0 {
		return "unknown"
	}
	running, ready, offline, failed, preparing := 0, 0, 0, 0, 0
	for _, placement := range placements.Entries {
		switch states[placement.Rank] {
		case "running":
			running++
		case "ready":
			ready++
		case "offline":
			offline++
		case "created", "installing", "starting", "observing", "restarting", "":
			preparing++
		case "degraded", "exited", "dead", "missing":
			failed++
		}
	}
	total := len(placements.Entries)
	active := running + ready
	switch {
	case ready > 0 && active == total:
		return "healthy"
	case failed > 0 || (active > 0 && offline > 0):
		return "degraded"
	case active > 0 || preparing > 0:
		return "starting"
	default:
		return "unknown"
	}
}

// mapObserved translates agent container states to deployment observed states.
func mapObserved(state, diagnostic string) (observed string, d diag.Diagnostic) {
	switch state {
	case "running":
		if diagnostic != "" {
			return "degraded", diag.Error("workload.degraded", diagnostic)
		}
		return "healthy", diag.Info("workload.healthy", "container running")
	case "paused":
		return "degraded", diag.Error("workload.paused", "container paused")
	case "exited":
		return "stopped", diag.Error("workload.exited", "container exited")
	case "restarting":
		return "starting", diag.Info("workload.restarting", "container restarting")
	case "installing", "starting", "observing":
		if diagnostic != "" {
			return "starting", diag.Info("upstream.starting", diagnostic)
		}
		return "starting", diag.Info("upstream.starting", "upstream lifecycle is still preparing the service")
	case "created":
		return "preparing", diag.Info("workload.created", "container created, awaiting start")
	case "removing":
		return "stopping", diag.Info("workload.removing", "container removing")
	case "dead":
		return "failed", diag.Error("workload.dead", "container in dead state")
	case "missing":
		return "stopped", diag.Error("workload.missing", "container no longer exists")
	default:
		return "unknown", diag.Info("workload.unknown_state", state)
	}
}

func terminalWorkloadState(state string) bool {
	switch state {
	case "exited", "dead", "missing":
		return true
	default:
		return false
	}
}

func workloadFailure(su *nodev1.StateUpdate) (code, message string) {
	code = "workload." + su.State
	if su.OomKilled {
		code = "workload.oom_killed"
	}
	parts := []string{fmt.Sprintf("rank %d", su.Rank)}
	if su.ContainerId != "" {
		parts = append(parts, fmt.Sprintf("container %s", su.ContainerId))
	}
	parts = append(parts, fmt.Sprintf("state=%s", su.State))
	if su.State == "exited" || su.State == "dead" {
		parts = append(parts, fmt.Sprintf("exit_code=%d", su.ExitCode))
	}
	parts = append(parts, fmt.Sprintf("oom_killed=%t", su.OomKilled))
	if su.DiagnosticMessage != "" {
		parts = append(parts, fmt.Sprintf("error=%s", su.DiagnosticMessage))
	}
	return code, strings.Join(parts, "; ")
}

func (s *Service) readinessPassed(ctx context.Context, row db.GetDeploymentRow) (bool, string) {
	manifest, err := s.manifestFor(ctx, row.RecipeDigest)
	if err != nil {
		return false, err.Error()
	}
	_, workload, err := s.selectWorkload(ctx, row, manifest)
	if err != nil {
		return false, err.Error()
	}
	probe := workload.Readiness
	if probe == nil || probe.HTTPGet == nil {
		return true, ""
	}
	if !row.Endpoint.Valid || row.Endpoint.String == "" {
		return false, "waiting for endpoint"
	}
	hostPort := probeAddress(row.Endpoint.String, probe.HTTPGet.Port, workload, row.Placement)
	probePath := probe.HTTPGet.Path
	if probePath == "" {
		probePath = "/health"
	}
	method := probe.HTTPGet.Method
	if method == "" {
		method = http.MethodGet
	}
	timeout := 2 * time.Second
	if configured := time.Duration(probe.TimeoutSeconds) * time.Second; configured > 0 && configured < timeout {
		timeout = configured
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(probeCtx, method, "http://"+hostPort+probePath, nil)
	if err != nil {
		return false, err.Error()
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return false, err.Error()
	}
	defer response.Body.Close()
	expectedStatus := http.StatusOK
	if probe.Expect != nil && probe.Expect.StatusCode != nil {
		expectedStatus = *probe.Expect.StatusCode
	}
	if response.StatusCode != expectedStatus {
		return false, fmt.Sprintf("readiness %s returned HTTP %d", probePath, response.StatusCode)
	}
	return true, ""
}

func (s *Service) failWorkload(ctx context.Context, row db.GetDeploymentRow, su *nodev1.StateUpdate) {
	code, message := workloadFailure(su)
	resource := fmt.Sprintf("rank:%d", su.Rank)
	diagnostics := diag.Upsert(
		diag.Decode(row.Diagnostics),
		diag.Error(code, message).Res(resource),
	)
	if err := s.q.SetDeploymentStopping(ctx, db.SetDeploymentStoppingParams{
		Diagnostics: diag.Encode(diagnostics),
		ID:          row.ID,
	}); err != nil {
		return
	}

	s.setRankState(row.ID, su.Rank, su.State)
	s.setPhase(ctx, row.ID, su.Rank, PhaseStopped)

	runID := ""
	if row.RunID.Valid {
		runID = row.RunID.String
		if run, err := s.runs.Get(ctx, runID); err == nil && !runs.State(run.State).Terminal() {
			_ = s.runs.SetState(ctx, runID, runs.Failed, code, message)
		}
		s.setServeRankProgress(ctx, runID, su.Rank, map[string]any{"phase": "failed", "message": message})
	}

	placements := ParsePlacementSet(row.Placement)
	for _, rank := range placements.AllRanks() {
		if rank == su.Rank {
			continue
		}
		if placement := placements.EntryFor(rank); placement != nil {
			s.dispatchNext(ctx, row.ID, rank, runID, *placement)
		}
	}
	s.checkStopComplete(ctx, row.ID, runID)
	s.bus.Publish(ctx, "deployment.stopping", row.ID, mustJSON(map[string]any{
		"deployment_id": row.ID,
		"reason":        code,
	}))
}

// OnStateUpdate applies reports only to the deployment's current run.
func (s *Service) OnStateUpdate(ctx context.Context, nodeID string, su *nodev1.StateUpdate) {
	if su.DeploymentId == "" || su.RunId == "" {
		return
	}
	row, err := s.q.GetDeployment(ctx, su.DeploymentId)
	if err != nil || !row.RunID.Valid || row.RunID.String != su.RunId {
		return
	}
	s.setPlacementContainer(ctx, row.ID, su.Rank, su.ContainerId)
	if row.DesiredState == "stopped" {
		runID := ""
		if row.RunID.Valid {
			runID = row.RunID.String
		}
		if terminalWorkloadState(su.State) {
			s.setRankState(row.ID, su.Rank, su.State)
			s.setPhase(ctx, row.ID, su.Rank, PhaseStopped)
			s.checkStopComplete(ctx, row.ID, runID)
			return
		}
		phase := ParseDispatch(row.Dispatch).Get(su.Rank)
		if phase == PhaseStopped && su.State != "running" && su.State != "paused" && su.State != "restarting" {
			return // stale pre-stop observation delivered after STOP was confirmed
		}
		s.setRankState(row.ID, su.Rank, "stopping")
		s.setPhase(ctx, row.ID, su.Rank, PhaseStopping)
		_ = s.q.SetDeploymentStopping(ctx, db.SetDeploymentStoppingParams{
			Diagnostics: row.Diagnostics,
			ID:          row.ID,
		})
		s.dispatchNext(ctx, row.ID, su.Rank, runID, s.placementFor(ctx, row.ID, su.Rank))
		return
	}
	if row.DesiredState == "running" && terminalWorkloadState(su.State) {
		s.failWorkload(ctx, row, su)
		return
	}
	placements := ParsePlacementSet(row.Placement)
	endpoint := row.Endpoint
	if head := placements.EntryFor(0); su.Rank == 0 && head != nil && head.NodeID == nodeID {
		port := int(su.EndpointPort)
		if port == 0 && su.State == "running" && (!endpoint.Valid || endpoint.String == "") {
			// A restarted agent may no longer retain its original container spec.
			// Recover ports from the immutable workload, without launching or acquiring.
			if manifest, err := s.manifestFor(ctx, row.RecipeDigest); err == nil {
				if _, workload, err := s.selectWorkload(ctx, row, manifest); err == nil && len(workload.Ports) > 0 {
					port = int(head.servingPort(workload))
				}
			}
		}
		if port != 0 || (su.State == "running" && endpoint.Valid) {
			if node, err := s.q.GetNode(ctx, nodeID); err == nil && node.Inventory.Valid {
				var inv inventory.Inventory
				if json.Unmarshal([]byte(node.Inventory.String), &inv) == nil {
					if port == 0 && inv.AdvertiseAddress != "" {
						// Explicit address changes retain the actual published port,
						// including dynamic ports absent from later agent reports.
						if _, published, err := net.SplitHostPort(endpoint.String); err == nil {
							port, _ = strconv.Atoi(published)
						}
					}
					if port != 0 {
						if addr := firstNonLoopback(&inv); addr != "" {
							endpoint = sql.NullString{String: net.JoinHostPort(addr, strconv.Itoa(port)), Valid: true}
						}
					}
				}
			}
		}
	}
	row.Endpoint = endpoint
	_, d := mapObserved(su.State, su.DiagnosticMessage)
	rankState := su.State
	if su.DiagnosticMessage != "" {
		rankState = "degraded"
	} else if su.State == "running" && su.Rank == 0 {
		if ready, detail := s.readinessProbe(ctx, row); ready {
			rankState = "ready"
			d = diag.Info("workload.healthy", "readiness probe passed")
		} else {
			rankState = "created"
			d = diag.Info("workload.readiness_pending", detail)
		}
	}
	s.setRankState(row.ID, su.Rank, rankState)
	observed := s.aggregateRankState(row.ID, placements)
	existing := diag.Decode(row.Diagnostics)
	existing = diag.Upsert(existing, d.Res(fmt.Sprintf("rank:%d", su.Rank)))
	_ = s.q.UpdateDeploymentObserved(ctx, db.UpdateDeploymentObservedParams{
		ObservedState:     observed,
		Endpoint:          endpoint,
		ModelCapabilities: row.ModelCapabilities,
		Diagnostics:       diag.Encode(existing),
		ID:                su.DeploymentId,
	})
	s.bus.Publish(ctx, "deployment.state", su.DeploymentId, mustJSON(map[string]any{
		"deployment_id": su.DeploymentId, "state": observed, "rank": su.Rank,
	}))

	runID := ""
	if row.RunID.Valid {
		runID = row.RunID.String
	}
	if su.State == "observing" || su.State == "running" {
		s.wakeWorkerFirstHead(ctx, row.ID, runID)
	}
	if runID != "" {
		phase := su.State
		if observed == "healthy" {
			if len(placements.Upstream) > 0 {
				_ = s.runs.SetState(ctx, runID, runs.Running, "", "")
			}
			for _, rank := range placements.AllRanks() {
				s.setServeRankProgress(ctx, runID, rank, map[string]any{"phase": "healthy"})
			}
		} else {
			if su.State == "running" {
				phase = "health_check"
			} else if su.State == "created" || su.State == "restarting" {
				phase = "starting_container"
			}
			s.setServeRankProgress(ctx, runID, su.Rank, map[string]any{"phase": phase})
		}
	}

}

// checkStopComplete finalizes a stop once every rank is confirmed stopped.
func (s *Service) checkStopComplete(ctx context.Context, depID, runID string) {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return
	}
	ps := ParsePlacementSet(row.Placement)
	ph := ParseDispatch(row.Dispatch)
	for _, rank := range ps.AllRanks() {
		if ph.Get(rank) != PhaseStopped {
			return // one rank not confirmed: keep the lease, stay stopping
		}
	}
	if runID != "" {
		for _, rank := range ps.AllRanks() {
			s.setServeRankProgress(ctx, runID, rank, map[string]any{"phase": "stopped"})
		}
	}
	if runID != "" {
		if run, getErr := s.runs.Get(ctx, runID); getErr == nil && !runs.State(run.State).Terminal() {
			_ = s.runs.SetState(ctx, runID, runs.Cancelled, "", "")
		}
	}
	diagnostics := diag.Encode(diag.Compact(diag.Decode(row.Diagnostics)))
	if err := s.q.SetDeploymentStopping(ctx, db.SetDeploymentStoppingParams{
		Diagnostics: diagnostics,
		ID:          depID,
	}); err != nil {
		return
	}
	_ = s.runs.ReleaseLeasesFor(ctx, "deployment", depID)
	_ = s.q.UpdateDeploymentObserved(ctx, db.UpdateDeploymentObservedParams{
		ObservedState: "stopped",
		Diagnostics:   diagnostics,
		ID:            depID,
	})
	s.bus.Publish(ctx, "deployment.stopped", depID, mustJSON(map[string]any{"deployment_id": depID}))
}

// ---------------------------------------------------------------- stop

// Stop drives every rank toward stopped. Offline ranks keep their leases and
// are re-driven by an explicit retry or reconnect until physically confirmed.
func (s *Service) Stop(ctx context.Context, depID string) (*Deployment, error) {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return nil, ErrUnknown
	}
	switch row.DesiredState {
	case "stopped":
		if row.ObservedState == "stopped" {
			return s.Get(ctx, depID)
		}
	case "running":
	default:
		return nil, fmt.Errorf("%w: deployment is %s", ErrState, row.DesiredState)
	}

	if err := s.q.SetDeploymentStopping(ctx, db.SetDeploymentStoppingParams{
		Diagnostics: row.Diagnostics,
		ID:          depID,
	}); err != nil {
		return nil, err
	}

	runID := ""
	if row.RunID.Valid {
		runID = row.RunID.String
	}
	if row.DesiredState == "running" && runID != "" {
		run, getErr := s.runs.Get(ctx, runID)
		if getErr != nil {
			return nil, getErr
		}
		if !runs.State(run.State).Terminal() {
			if err := s.runs.Cancel(ctx, runID); err != nil {
				return nil, err
			}
		}
	}

	placements := ParsePlacementSet(row.Placement)
	for _, rank := range placements.AllRanks() {
		if placement := placements.EntryFor(rank); placement != nil {
			s.dispatchNext(ctx, depID, rank, runID, *placement)
		}
	}
	s.checkStopComplete(ctx, depID, runID)
	s.bus.Publish(ctx, "deployment.stopping", depID, mustJSON(map[string]any{"deployment_id": depID}))
	return s.Get(ctx, depID)
}

// Start re-drives a fully-stopped deployment back to running, making the
// stop/start lifecycle reversible without losing the deployment's identity.
// It recomputes the live plan from the persisted placement, creates a fresh
// serve run, re-acquires the exact resource leases, resets every rank's
// dispatch phase to the beginning, and re-dispatches PULL->CREATE->START.
// The deployment must be observed `stopped`; a deployment still stopping is
// rejected.
func (s *Service) Start(ctx context.Context, depID string) (*Deployment, error) {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return nil, ErrUnknown
	}
	if row.DesiredState == "running" {
		return nil, fmt.Errorf("%w: deployment is already running", ErrState)
	}
	if row.ObservedState != "stopped" {
		return nil, fmt.Errorf("%w: deployment is %s (start requires observed stopped)", ErrState, row.ObservedState)
	}

	ps := ParsePlacementSet(row.Placement)
	var overrides []PlacementOverride
	for _, e := range ps.Entries {
		overrides = append(overrides, PlacementOverride{NodeID: e.NodeID, Rank: e.Rank})
	}
	plan, err := s.plan(ctx, PlanRequest{
		RecipeDigest:      row.RecipeDigest,
		Placements:        overrides,
		Variants:          ps.Variants,
		Parameters:        parametersFor(row),
		AcquisitionPolicy: ps.AcquisitionPolicy,
		WorkloadIndex:     ps.Workload,
		frozenPorts:       frozenPorts(ps.Entries),
	}, map[string]bool{depID: true}, len(ps.Upstream) > 0)
	if err != nil {
		return nil, err
	}
	if !plan.Ready {
		return nil, fmt.Errorf("%w: %v", ErrNotReady, diag.Decode(diag.Encode(plan.Diagnostics)))
	}
	if len(ps.AcquisitionResources) == 0 {
		return nil, fmt.Errorf("%w: stopped deployment has no reviewed acquisition contract", ErrPlanStale)
	}
	if len(plan.Upstream) > 0 {
		if len(ps.Upstream) != len(plan.Upstream) {
			return nil, fmt.Errorf("%w: stopped deployment has no complete reviewed upstream lifecycle", ErrPlanStale)
		}
		plannedFabric := ""
		if plan.Fabric != nil {
			plannedFabric = *plan.Fabric
		}
		if plannedFabric != row.Fabric.String {
			return nil, fmt.Errorf("%w: the reviewed upstream fabric is no longer applicable", ErrPlanStale)
		}
		for _, placement := range plan.Placements {
			if !slices.ContainsFunc(ps.Upstream, func(preview UpstreamPreview) bool {
				return preview.NodeID == placement.NodeID && preview.Rank == placement.Rank
			}) {
				return nil, fmt.Errorf("%w: upstream restart would change an approved target", ErrPlanStale)
			}
		}
		// Source, argv, observation identities and supported inputs are frozen.
		// Restart and rollback must not substitute freshly observed peer addresses.
		plan.Upstream = ps.Upstream
		s.previewWorkerSSH(ctx, plan)
		if diag.HasError(plan.Diagnostics) {
			return nil, fmt.Errorf("%w: %v", ErrNotReady, diag.Decode(diag.Encode(plan.Diagnostics)))
		}
	}
	// Restart retains the approved acquisition sources and destinations. A new
	// inventory observation cannot silently authorize a different download.
	plan.Acquisition = &downloads.Plan{
		RecipeDigest: row.RecipeDigest, WorkloadIndex: plan.WorkloadIndex,
		Variants: ps.Variants, Targets: ps.AcquisitionTargets, Resources: ps.AcquisitionResources,
	}
	plan.Digest = plan.PlanDigest()
	if err := s.acquirePlan(ctx, plan, true); err != nil {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	qtx := db.New(tx)

	runIDStr, _ := id.New()
	input, _ := json.Marshal(map[string]any{
		"recipe_digest":      plan.RecipeDigest,
		"parameters":         plan.Parameters,
		"acquisition_policy": plan.AcquisitionPolicy,
		"plan_digest":        plan.Digest,
	})
	if err := qtx.CreateRun(ctx, db.CreateRunParams{
		ID: runIDStr, Module: "serving", Kind: "serve", State: "queued",
		Resources: "[]", Input: string(input),
		DeploymentID: sql.NullString{String: depID, Valid: true},
	}); err != nil {
		tx.Rollback()
		return nil, err
	}
	ps = placementSetFromPlan(plan)
	var fabric sql.NullString
	if plan.Fabric != nil {
		fabric = sql.NullString{String: *plan.Fabric, Valid: true}
	}
	var endpoint sql.NullString
	if plan.Endpoint.Host != "" {
		endpoint = sql.NullString{
			String: net.JoinHostPort(plan.Endpoint.Host, strconv.Itoa(int(plan.Endpoint.Port))),
			Valid:  true,
		}
	}
	if err := s.runs.AcquireLeases(ctx, qtx, "deployment", depID, plan.LeaseResources()); err != nil {
		tx.Rollback()
		return nil, fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := qtx.RestartDeployment(ctx, db.RestartDeploymentParams{
		RunID:         sql.NullString{String: runIDStr, Valid: true},
		Placement:     ps.Marshal(),
		Fabric:        fabric,
		Endpoint:      endpoint,
		EndpointModel: sql.NullString{String: plan.Endpoint.Model, Valid: plan.Endpoint.Model != ""},
		EndpointPath:  sql.NullString{String: plan.Endpoint.Path, Valid: plan.Endpoint.Path != ""},
		ID:            depID,
	}); err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	s.bus.Publish(ctx, "deployment.started", depID, mustJSON(map[string]any{
		"deployment_id": depID, "run_id": runIDStr, "recipe": plan.RecipeName,
	}))
	_ = s.runs.SetState(ctx, runIDStr, runs.Planning, "", "")
	_ = s.runs.SetState(ctx, runIDStr, runs.Waiting, "", "")
	s.initializeServeProgress(ctx, runIDStr, plan.Placements)
	for _, pl := range plan.Placements {
		s.dispatchNext(ctx, depID, pl.Rank, runIDStr, pl)
	}
	return s.Get(ctx, depID)
}

// Delete removes a fully-stopped deployment and its runs, freeing the
// recipe/placement slot for a fresh deployment. A deployment that is
// running or still stopping is rejected.
func (s *Service) Delete(ctx context.Context, depID string) error {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return ErrUnknown
	}
	if group, err := s.q.DeploymentGroupForDeployment(ctx, depID); err == nil {
		return fmt.Errorf("%w: deployment is a member of deployment group %q (%s); delete the group first", ErrConflict, group.Name, group.ID)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if row.DesiredState != "stopped" || row.ObservedState != "stopped" {
		return fmt.Errorf("%w: deployment is %s/%s (delete requires stopped/stopped)", ErrState, row.DesiredState, row.ObservedState)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	qtx := db.New(tx)
	if err := qtx.DeleteDeploymentRuns(ctx, sql.NullString{String: depID, Valid: true}); err != nil {
		tx.Rollback()
		return err
	}
	if err := qtx.DeleteDeployment(ctx, depID); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.acquisitionLocks, depID)
	s.mu.Unlock()
	s.bus.Publish(ctx, "deployment.deleted", depID, mustJSON(map[string]any{"deployment_id": depID}))
	return nil
}

// ---------------------------------------------------------------- verify

// Verify runs the workload probe against the live endpoint.
func (s *Service) Verify(ctx context.Context, depID string) (*Deployment, error) {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return nil, ErrUnknown
	}
	if row.ObservedState != "healthy" {
		return nil, fmt.Errorf("%w: observed state is %s", ErrState, row.ObservedState)
	}
	m, err := s.manifestFor(ctx, row.RecipeDigest)
	if err != nil {
		return nil, err
	}
	_, w, err := s.selectWorkload(ctx, row, m)
	if err != nil {
		return nil, err
	}
	probe := w.Verify
	if probe == nil {
		probe = w.Readiness
	}
	if probe == nil || probe.HTTPGet == nil {
		return nil, fmt.Errorf("%w: recipe defines no HTTP probe", ErrState)
	}
	if row.Endpoint.String == "" {
		return nil, fmt.Errorf("%w: no endpoint recorded", ErrState)
	}
	hostPort := probeAddress(row.Endpoint.String, probe.HTTPGet.Port, w, row.Placement)
	path := probe.HTTPGet.Path
	if path == "" {
		path = "/health"
	}
	values := parametersFor(row)
	rctx := recipe.RenderContext{
		NodeID:    depID,
		Artifacts: map[string]string{},
		Settings:  values,
	}
	if strings.Contains(path, "{") {
		if rendered, rerr := m.Render(path, rctx); rerr == nil {
			path = rendered
		}
	}
	timeout := time.Duration(probe.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	method := probe.HTTPGet.Method
	if method == "" {
		method = "GET"
	}
	req, err := http.NewRequestWithContext(pctx, method, "http://"+hostPort+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.setVerifyResult(ctx, depID, false, err.Error(), "")
		return s.Get(ctx, depID)
	}
	defer resp.Body.Close()
	var body []byte
	buf := make([]byte, 8192)
	for len(body) < 1<<20 {
		n, rerr := resp.Body.Read(buf)
		if rerr != nil {
			break
		}
		body = append(body, buf[:n]...)
	}
	ok := true
	var detail string
	if probe.Expect != nil && probe.Expect.StatusCode != nil && resp.StatusCode != *probe.Expect.StatusCode {
		ok = false
		detail = fmt.Sprintf("expected status %d, got %d", *probe.Expect.StatusCode, resp.StatusCode)
	}
	if ok && probe.Expect != nil && probe.Expect.BodyContains != "" &&
		!strings.Contains(string(body), probe.Expect.BodyContains) {
		ok = false
		detail = "response body does not contain expected content"
	}
	capabilities := ""
	if ok && probe.Expect != nil && len(probe.Expect.JSON) > 0 {
		var parsed map[string]any
		if jerr := json.Unmarshal(body, &parsed); jerr == nil {
			capabilities = string(body)
		}
	}
	if !ok {
		detail = fmt.Sprintf("probe %s: %s", path, detail)
	}
	s.setVerifyResult(ctx, depID, ok, detail, capabilities)
	return s.Get(ctx, depID)
}

func (s *Service) setVerifyResult(ctx context.Context, depID string, ok bool, detail, capabilities string) {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return
	}
	var d diag.Diagnostic
	if ok {
		d = diag.Info("verify.passed", "probe ok")
	} else {
		d = diag.Error("verify.failed", detail)
	}
	existing := diag.Decode(row.Diagnostics)
	existing = diag.Upsert(existing, d)
	caps := row.ModelCapabilities
	if capabilities != "" {
		caps = sql.NullString{String: capabilities, Valid: true}
	}
	_ = s.q.UpdateDeploymentObserved(ctx, db.UpdateDeploymentObservedParams{
		ObservedState:     row.ObservedState,
		Diagnostics:       diag.Encode(existing),
		ModelCapabilities: caps,
		ID:                depID,
	})
	s.bus.Publish(ctx, "deployment.verified", depID, mustJSON(map[string]any{
		"deployment_id": depID, "ok": ok,
	}))
}

// ---------------------------------------------------------------- views

// Deployment is the API view (openapi Deployment).
type Deployment struct {
	ID                string            `json:"id"`
	RecipeDigest      string            `json:"recipe_digest"`
	RecipeName        string            `json:"recipe_name,omitempty"`
	RecipeVersion     string            `json:"recipe_version,omitempty"`
	Settings          map[string]any    `json:"parameters,omitempty"`
	Variants          map[string]string `json:"variants,omitempty"`
	WorkloadIndex     *int              `json:"workload_index,omitempty"`
	Engine            string            `json:"engine,omitempty"`
	Placements        []Placement       `json:"placements"`
	Fabric            *string           `json:"fabric,omitempty"`
	DesiredState      string            `json:"desired_state"`
	ObservedState     string            `json:"observed_state"`
	Endpoint          *Endpoint         `json:"endpoint,omitempty"`
	ModelCapabilities string            `json:"model_capabilities,omitempty"`
	Diagnostics       []diag.Diagnostic `json:"diagnostics,omitempty"`
	RunID             string            `json:"run_id,omitempty"`
	// GroupID is the deployment group this deployment is a member of.
	GroupID   *string `json:"group_id,omitempty"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

// Get returns one deployment view.
func (s *Service) Get(ctx context.Context, depID string) (*Deployment, error) {
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return nil, ErrUnknown
	}
	return s.view(ctx, rowToDeployment(row))
}

// List returns all deployment views.
func (s *Service) List(ctx context.Context) ([]Deployment, error) {
	rows, err := s.q.ListDeployments(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Deployment, 0, len(rows))
	for _, r := range rows {
		if v, err := s.view(ctx, listRowToDeployment(r)); err == nil {
			out = append(out, *v)
		}
	}
	return out, nil
}

// MonitorTarget is the narrow view the serving poller consumes: only the
// persisted endpoint metadata needed to probe a running deployment. It avoids
// the recipe re-parsing that Service.List performs for operator rendering.
type MonitorTarget struct {
	ID            string
	DesiredState  string
	ObservedState string
	Endpoint      Endpoint
	// EndpointModel/EndpointPath are the persisted identity; empty for
	// pre-migration rows that fell back to recipe setting/metadata.
	EndpointModel string
	EndpointPath  string
	// Parameters are the deployment's resolved launch settings.
	Parameters map[string]any
}

// ServingReport is what the controller adds to an agent-read serving sample
// from the deployment's own record.
type ServingReport struct {
	Model string
	// Slots and Context are the configured session slots and context length,
	// 0 when the deployment's settings do not state them.
	Slots, Context int32
}

// ServingReporter reports whether nodeID hosts a rank of the desired-running
// deployment, with its persisted endpoint model and configured capacity, so
// serving statistics an agent reads are accepted only from a node the
// deployment runs on.
func (s *Service) ServingReporter(ctx context.Context, deploymentID, nodeID string) (ServingReport, bool, error) {
	row, err := s.q.GetDeployment(ctx, deploymentID)
	if errors.Is(err, sql.ErrNoRows) {
		return ServingReport{}, false, nil
	}
	if err != nil {
		return ServingReport{}, false, err
	}
	placements := ParsePlacementSet(row.Placement)
	if row.DesiredState != "running" || len(placements.RanksOnNode(nodeID)) == 0 {
		return ServingReport{}, false, nil
	}
	report := ServingReport{Model: row.EndpointModel.String}
	for _, preview := range placements.Upstream {
		if preview.NodeID == nodeID && preview.Execution.TelemetryFormat() == "dsgb10" {
			report.Slots, report.Context = dsgb10Capacity(preview.Environment["DSGB10_ENGINE_ARGS"])
		}
	}
	return report, true, nil
}

// dsgb10Capacity reads the engine's session slots and context length from the
// arguments the deployment starts it with. Slots default to the engine's 1;
// an absent --max-ctx leaves the context unknown (0).
func dsgb10Capacity(args string) (slots, context int32) {
	slots = 1
	fields := strings.Fields(args)
	for i := 0; i+1 < len(fields); i++ {
		value, err := strconv.ParseInt(fields[i+1], 10, 32)
		if err != nil || value <= 0 {
			continue
		}
		switch fields[i] {
		case "--slots":
			slots = int32(value)
		case "--max-ctx":
			context = int32(value)
		}
	}
	return slots, context
}

// ListMonitoringTargets returns the desired-running healthy/degraded
// deployments that carry a recorded endpoint, for the serving poller.
func (s *Service) ListMonitoringTargets(ctx context.Context) ([]MonitorTarget, error) {
	rows, err := s.q.ListDeploymentMonitorTargets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]MonitorTarget, 0, len(rows))
	for _, r := range rows {
		t := MonitorTarget{
			ID:            r.ID,
			DesiredState:  r.DesiredState,
			ObservedState: r.ObservedState,
		}
		if r.Endpoint.Valid && r.Endpoint.String != "" {
			parts := strings.SplitN(r.Endpoint.String, ":", 2)
			if len(parts) == 2 {
				var port int32
				if _, err := fmt.Sscanf(parts[1], "%d", &port); err == nil {
					t.Endpoint = Endpoint{Host: parts[0], Port: port}
				}
			}
		}
		if r.EndpointModel.Valid {
			t.EndpointModel = r.EndpointModel.String
		}
		if r.EndpointPath.Valid {
			t.EndpointPath = r.EndpointPath.String
		}
		if r.Parameters != "" {
			_ = json.Unmarshal([]byte(r.Parameters), &t.Parameters)
		}
		out = append(out, t)
	}
	return out, nil
}

// rowToDeployment projects sqlc deployment rows onto the canonical model.
func rowToDeployment(r db.GetDeploymentRow) db.Deployment {
	return db.Deployment{
		ID:                r.ID,
		RecipeDigest:      r.RecipeDigest,
		Parameters:        r.Parameters,
		Placement:         r.Placement,
		Fabric:            r.Fabric,
		DesiredState:      r.DesiredState,
		ObservedState:     r.ObservedState,
		Endpoint:          r.Endpoint,
		EndpointModel:     r.EndpointModel,
		EndpointPath:      r.EndpointPath,
		ModelCapabilities: r.ModelCapabilities,
		Diagnostics:       r.Diagnostics,
		RunID:             r.RunID,
		Dispatch:          r.Dispatch,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
	}
}

func listRowToDeployment(r db.ListDeploymentsRow) db.Deployment {
	return db.Deployment{
		ID:                r.ID,
		RecipeDigest:      r.RecipeDigest,
		Parameters:        r.Parameters,
		Placement:         r.Placement,
		Fabric:            r.Fabric,
		DesiredState:      r.DesiredState,
		ObservedState:     r.ObservedState,
		Endpoint:          r.Endpoint,
		EndpointModel:     r.EndpointModel,
		EndpointPath:      r.EndpointPath,
		ModelCapabilities: r.ModelCapabilities,
		Diagnostics:       r.Diagnostics,
		RunID:             r.RunID,
		Dispatch:          r.Dispatch,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
	}
}

func (s *Service) view(ctx context.Context, row db.Deployment) (*Deployment, error) {
	placement := ParsePlacementSet(row.Placement)
	v := &Deployment{
		ID:            row.ID,
		RecipeDigest:  row.RecipeDigest,
		Settings:      decodeParameters(row.Parameters),
		Placements:    placement.Entries,
		Variants:      placement.Variants,
		WorkloadIndex: placement.Workload,
		DesiredState:  row.DesiredState,
		ObservedState: row.ObservedState,
		Diagnostics:   diag.Decode(row.Diagnostics),
		CreatedAt:     row.CreatedAt,
		UpdatedAt:     row.UpdatedAt,
	}
	var endpointModel string
	if recipeRow, err := s.q.GetRecipe(ctx, row.RecipeDigest); err == nil {
		v.RecipeName = recipeRow.Name
		v.RecipeVersion = recipeRow.Version
		manifest, parseErr := recipe.Parse([]byte(recipeRow.Manifest))
		if parseErr != nil {
			return nil, fmt.Errorf("recipe manifest: %w", parseErr)
		}
		v.Engine = manifest.Metadata.Engine
		endpointModel = endpointModelFor(manifest, parametersForValue(row.Parameters))
	}
	if row.Fabric.Valid {
		v.Fabric = &row.Fabric.String
	}
	if row.RunID.Valid {
		v.RunID = row.RunID.String
	}
	if group, err := s.q.DeploymentGroupForDeployment(ctx, row.ID); err == nil {
		v.GroupID = &group.ID
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("deployment group: %w", err)
	}
	if row.ModelCapabilities.Valid {
		v.ModelCapabilities = row.ModelCapabilities.String
	}
	if row.Endpoint.Valid && row.Endpoint.String != "" {
		parts := strings.SplitN(row.Endpoint.String, ":", 2)
		if len(parts) == 2 {
			var port int32
			if _, err := fmt.Sscanf(parts[1], "%d", &port); err == nil {
				v.Endpoint = &Endpoint{Host: parts[0], Port: port, Model: endpointModel}
			}
		}
	}
	// Endpoint metadata (model/path) is persisted at create so it survives
	// restart; older deployments carry null and fall back at probe time.
	if row.EndpointModel.Valid || row.EndpointPath.Valid {
		if v.Endpoint == nil {
			v.Endpoint = &Endpoint{}
		}
		if row.EndpointModel.Valid {
			v.Endpoint.Model = row.EndpointModel.String
		}
		if row.EndpointPath.Valid {
			v.Endpoint.Path = row.EndpointPath.String
		}
	}
	return v, nil
}

// selectWorkload returns the workload variant the plan persisted in the
// placement document. Legacy rows without an index fall back to fleet-based
// selection.
func (s *Service) selectWorkload(ctx context.Context, row db.GetDeploymentRow, m *recipe.Manifest) (int, *recipe.Workload, error) {
	if wi := ParsePlacementSet(row.Placement).Workload; wi != nil {
		if *wi < 0 || *wi >= len(m.Workloads) {
			return 0, nil, fmt.Errorf("workload index %d out of range for recipe", *wi)
		}
		return *wi, &m.Workloads[*wi], nil
	}
	return m.SelectWorkload(s.targetFor(ctx, row))
}

// ---------------------------------------------------------------- spec rendering

// endpointModelFor resolves the endpoint model for a deployment read-back:
// persisted overrides, then recipe parameter defaults, then manifest metadata.
func endpointModelFor(manifest *recipe.Manifest, parameters map[string]any) string {
	model := settingString(parameters, "model")
	if model == "" {
		if defaults, err := manifest.EffectiveSettings(nil); err == nil {
			model = settingString(defaults, "model")
		}
	}
	if model == "" {
		model = manifest.Metadata.Model
	}
	return model
}

// renderSpec builds the agent container spec for one rank. Artifact mounts
// always resolve to the node's actual valid placement path; a missing
// placement is an error, never a guess.
func (s *Service) renderSpec(ctx context.Context, depID string, rank int32, runID string, pl *Placement) (*runtime.ContainerSpec, error) {
	if pl == nil {
		return nil, fmt.Errorf("no placement for rank %d", rank)
	}
	row, err := s.q.GetDeployment(ctx, depID)
	if err != nil {
		return nil, err
	}
	m, err := s.manifestFor(ctx, row.RecipeDigest)
	if err != nil {
		return nil, err
	}
	_, w, err := s.selectWorkload(ctx, row, m)
	if err != nil {
		return nil, err
	}
	if w.Upstream != nil {
		return frozenUpstreamSpec(row, pl, runID)
	}
	values := parametersFor(row)
	nodeAddress := ""
	if node, nodeErr := s.q.GetNode(ctx, pl.NodeID); nodeErr == nil && node.Inventory.Valid {
		var inv inventory.Inventory
		if json.Unmarshal([]byte(node.Inventory.String), &inv) == nil {
			nodeAddress = firstNonLoopback(&inv)
		}
	}
	fabricAddress := ""
	fabricNodeAddress := ""
	fabricInterface := ""
	fabricRDMADevice := ""
	fabricGIDIndex := ""
	if row.Fabric.Valid {
		fabricRow, fabricErr := s.q.GetFabric(ctx, row.Fabric.String)
		if fabricErr != nil {
			return nil, fmt.Errorf("fabric binding: %w", fabricErr)
		}
		bindings := fabriccfg.ParseBindings(fabricRow.Bindings)
		placements := ParsePlacementSet(row.Placement)
		head := placements.EntryFor(0)
		for _, binding := range bindings {
			if binding.NodeID == pl.NodeID {
				fabricNodeAddress = binding.Address
				fabricInterface = binding.InterfaceName
				fabricRDMADevice = binding.RDMADevice
				if binding.GIDIndex != nil {
					fabricGIDIndex = strconv.Itoa(int(*binding.GIDIndex))
				}
			}
			if head != nil && binding.NodeID == head.NodeID {
				fabricAddress = binding.Address
			}
		}
		if fabricAddress == "" || fabricNodeAddress == "" || fabricInterface == "" {
			return nil, fmt.Errorf("fabric binding is incomplete for rank %d on node %s", rank, pl.NodeID)
		}
		if fabricRow.Transport == fabriccfg.TransportRoCE && (fabricRDMADevice == "" || fabricGIDIndex == "") {
			return nil, fmt.Errorf("RoCE binding is incomplete for rank %d on node %s", rank, pl.NodeID)
		}
	}
	rctx := recipe.RenderContext{
		NodeID: pl.NodeID, NodeRank: int(rank), NodeAddress: nodeAddress,
		NodeAccelerators: pl.acceleratorBinding(), NodePort: pl.servingPort(w),
		FabricAddr: fabricAddress, FabricNodeAddr: fabricNodeAddress,
		FabricInterface: fabricInterface, FabricRDMADevice: fabricRDMADevice,
		FabricGIDIndex: fabricGIDIndex, Artifacts: map[string]string{}, Settings: values,
	}
	for _, artifact := range m.Artifacts {
		dest := artifact.Mount
		if dest == "" {
			dest = "/var/lib/lmw/artifacts/" + artifact.Name
		}
		renderedPath := dest
		identity, identityErr := canonicalArtifactIdentity(artifact, variantsFor(row)[artifact.Name])
		if identityErr != nil {
			return nil, identityErr
		}
		if parsed, parseErr := artifactidentity.Parse(identity); parseErr == nil && parsed.Revision != "" {
			renderedPath = filepath.ToSlash(filepath.Join(dest, "snapshots", parsed.Revision))
		}
		rctx.Artifacts[artifact.Name] = renderedPath
	}

	permissions := map[string]bool{}
	for _, permission := range w.Permissions {
		permissions[permission] = true
	}
	if w.Resources.Pids <= 0 {
		return nil, fmt.Errorf("workload resources must set positive pids")
	}
	networkMode := w.NetworkMode
	if networkMode == "" {
		networkMode = "none"
	}
	if networkMode == "host" && !permissions["network.host"] {
		return nil, fmt.Errorf("host networking requires network.host permission")
	}
	spec := &runtime.ContainerSpec{
		Name: containerName(depID, runID, rank), Image: w.Image.Reference, ImageDigest: w.Image.Digest,
		AcquisitionPolicy: AcquisitionRequireExisting,
		Entrypoint:        w.Command, NetworkMode: networkMode,
		ReadonlyRootfs: !permissions["rootfs.write"], NoNewPrivileges: true, CapDrop: []string{"ALL"},
	}
	if w.HostPreparation != nil {
		if !permissions["host.memory-tuning"] {
			return nil, fmt.Errorf("host memory preparation requires host.memory-tuning permission")
		}
		spec.HostPreparation = &runtime.HostPreparationSpec{
			RequireSwap: w.HostPreparation.RequireSwap, DropPageCache: w.HostPreparation.DropPageCache,
		}
		if w.HostPreparation.Swappiness != nil {
			value := *w.HostPreparation.Swappiness
			spec.HostPreparation.Swappiness = &value
		}
	}
	for _, argument := range w.Args {
		rendered, renderErr := m.Render(argument, rctx)
		if renderErr != nil {
			return nil, renderErr
		}
		spec.Cmd = append(spec.Cmd, rendered)
	}
	if len(pl.Accelerators) > 0 {
		spec.GPUDeviceIDs = append(spec.GPUDeviceIDs, pl.Accelerators...)
	} else if pl.AcceleratorUUID != "" {
		spec.GPUDeviceIDs = append(spec.GPUDeviceIDs, pl.AcceleratorUUID)
	}
	for key, value := range w.Env {
		if key == "CUDA_VISIBLE_DEVICES" && len(spec.GPUDeviceIDs) > 0 {
			continue
		}
		if name, ok := strings.CutPrefix(value, "${setting."); ok && strings.HasSuffix(name, "}") {
			name = strings.TrimSuffix(name, "}")
			if parameter := m.ParameterByName(name); parameter != nil && parameter.Optional {
				if _, supplied := rctx.Settings[name]; !supplied {
					continue
				}
			}
		}
		rendered, renderErr := m.Render(value, rctx)
		if renderErr != nil {
			return nil, renderErr
		}
		spec.Env = append(spec.Env, key+"="+rendered)
	}
	if len(spec.GPUDeviceIDs) > 0 {
		// WSL exposes every adapter even with Docker DeviceIDs; bind CUDA to
		// the assigned UUIDs rather than the host's CUDA enumeration order.
		spec.Env = append(spec.Env, "CUDA_VISIBLE_DEVICES="+strings.Join(spec.GPUDeviceIDs, ","))
	}
	sort.Strings(spec.Env)
	spec.ShmBytes = w.Resources.ShmBytes
	spec.TmpfsBytes = w.Resources.TmpfsBytes
	spec.PidsLimit = w.Resources.Pids
	if w.Devices != nil {
		if w.Devices.Accelerator != nil && w.Devices.Accelerator.All && len(spec.GPUDeviceIDs) == 0 {
			spec.GPUsAll = true
		}
		if w.Devices.RDMA != nil && len(w.Devices.RDMA.Devices) > 0 {
			spec.RDMAPaths = w.Devices.RDMA.Devices
		} else if w.Devices.RDMA != nil && w.Devices.RDMA.All {
			spec.RDMAPaths = []string{"/dev/infiniband"}
		}
	}
	// The workload drops all capabilities (CapDrop ALL), so it has no
	// CAP_IPC_LOCK. RoCE/NCCL registers GPU/IB buffers via ibv_reg_mr, which
	// needs RLIMIT_MEMLOCK; the default 8 KiB hard limit makes
	// ibv_reg_mr_iova2 fail with ENOMEM and aborts NCCL connect. Match the
	// prior Spark launcher: memlock unlimited + 64 MiB stack.
	if len(spec.RDMAPaths) > 0 {
		spec.Ulimits = []runtime.Ulimit{
			{Name: "memlock", Hard: -1, Soft: -1},
			{Name: "stack", Hard: 67108864, Soft: 67108864},
		}
	}
	for i, p := range w.Ports {
		hostPort := p.Host
		if hostPort == 0 {
			hostPort = p.Container
		}
		hostPort += int(rank)
		if i == 0 {
			hostPort = int(pl.servingPort(w))
		}
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		spec.Ports = append(spec.Ports, runtime.PortSpec{
			Host:      hostPort,
			Container: p.Container,
			Protocol:  proto,
		})
	}
	persisted := ParsePlacementSet(row.Placement)
	packagePath, err := acquisitionPath(persisted, pl.NodeID, "recipe://"+row.RecipeDigest)
	if err != nil {
		return nil, err
	}
	spec.Mounts = append(spec.Mounts, runtime.MountSpec{
		Source: filepath.Join(packagePath, "assets"), Dest: "/lmw/assets", ReadOnly: true,
	})
	for _, a := range m.Artifacts {
		identity, err := canonicalArtifactIdentity(a, variantsFor(row)[a.Name])
		if err != nil {
			return nil, fmt.Errorf("artifact %s: %w", a.Name, err)
		}
		dest := a.Mount
		if dest == "" {
			dest = "/var/lib/lmw/artifacts/" + a.Name
		}
		source, err := acquisitionPath(persisted, pl.NodeID, identity)
		if err != nil {
			return nil, err
		}
		spec.Mounts = append(spec.Mounts, runtime.MountSpec{
			Source:   source,
			Dest:     dest,
			ReadOnly: true,
		})
	}
	if spec.ShmBytes > 64<<20 && !permissions["memory.shm-large"] {
		return nil, fmt.Errorf("large shared memory requires memory.shm-large permission")
	}
	if len(spec.RDMAPaths) > 0 && !permissions["devices.rdma"] {
		return nil, fmt.Errorf("RDMA devices require devices.rdma permission")
	}
	spec.Labels = map[string]string{
		runtime.LabelManaged:       "true",
		runtime.LabelDeployment:    depID,
		runtime.LabelRun:           runID,
		runtime.LabelRecipe:        row.RecipeDigest,
		runtime.LabelRecipeVersion: recipeVersion(row.RecipeDigest),
		runtime.LabelRank:          fmt.Sprintf("%d", rank),
		runtime.LabelModule:        "serving",
	}
	if err := applyAcquisitionSpec(spec, persisted, pl.NodeID); err != nil {
		return nil, err
	}
	return spec, nil
}

func containerName(depID, runID string, rank int32) string {
	return fmt.Sprintf("lmw-%s-%s-r%d", shortID(depID), shortID(runID), rank)
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "deployment:")
	id = strings.TrimPrefix(id, "run:")
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func recipeVersion(digest string) string {
	if len(digest) >= 12 {
		return digest[:12]
	}
	return digest
}

func (s *Service) manifestFor(ctx context.Context, digest string) (*recipe.Manifest, error) {
	row, err := s.q.GetRecipe(ctx, digest)
	if err != nil {
		return nil, err
	}
	return recipe.Parse([]byte(row.Manifest))
}

func (s *Service) targetFor(ctx context.Context, row db.GetDeploymentRow) recipe.Target {
	t := recipe.Target{NodeCount: 1}
	ps := ParsePlacementSet(row.Placement)
	var first *Placement
	for _, pl := range ps.Entries {
		first = &pl
		break
	}
	if first == nil {
		return t
	}
	if n, err := s.q.GetNode(ctx, first.NodeID); err == nil && n.Inventory.Valid {
		var inv inventory.Inventory
		if json.Unmarshal([]byte(n.Inventory.String), &inv) == nil && len(inv.Accelerators) > 0 {
			t.Vendor = inv.Accelerators[0].Vendor
			t.Architecture = inv.Accelerators[0].Architecture
			t.Features = inv.Accelerators[0].Features
		}
	}
	return t
}

// AllRanks returns every rank in the placement (Entries authoritative,
// legacy Ranks map fallback), sorted.
func (ps placementSet) AllRanks() []int32 {
	var out []int32
	if len(ps.Entries) > 0 {
		for _, e := range ps.Entries {
			out = append(out, e.Rank)
		}
	} else {
		for _, r := range ps.Ranks {
			out = append(out, int32(r))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// mustJSON renders an event payload; encoding errors fall back to "{}".
func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}
