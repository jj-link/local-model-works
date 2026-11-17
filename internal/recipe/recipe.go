// Package recipe is the canonical, content-addressed unit of installable
// local-AI capability. A recipe is strict localmodelworks/v1alpha1 YAML/JSON,
// validated against the embedded schema plus semantic rules, canonicalized
// to sorted-key JSON, and digested. Packaging produces a deterministic OCI
// layout; installation pulls from catalogs, OCI references, or pinned Git.
package recipe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jj-link/local-model-works/internal/sourceconfig"
	"gopkg.in/yaml.v3"
)

// APIVersion is the recipe API version for this release.
const APIVersion = "localmodelworks/v1alpha1"

// MountPath is the fixed in-container mount for read-only package assets.
const MountPath = "/lmw/assets"

// Template variables allowed in workload/extension args and env.
const (
	TemplNodeID           = "${node.id}"
	TemplNodeRank         = "${node.rank}"
	TemplNodeAddress      = "${node.address}"
	TemplNodeAccelerators = "${node.accelerators}"
	TemplNodePort         = "${node.port}"
	TemplFabricAddr       = "${fabric.address}"
	TemplFabricNodeAddr   = "${fabric.node_address}"
	TemplFabricInterface  = "${fabric.interface}"
	TemplFabricRDMADevice = "${fabric.rdma_device}"
	TemplFabricGIDIndex   = "${fabric.gid_index}"
	TemplArtifact         = "${artifact." // + <name> + ".path}"
	TemplSetting          = "${setting."  // + <name> + "}"
)

// Manifest is the typed view of a validated recipe document. Field names
// mirror the JSON Schema (camelCase on the wire).
type Manifest struct {
	APIVersion    string        `json:"apiVersion"`
	Kind          string        `json:"kind"`
	Metadata      Metadata      `json:"metadata"`
	Compatibility Compatibility `json:"compatibility"`
	Artifacts     []Artifact    `json:"artifacts"`
	Parameters    []Parameter   `json:"parameters,omitempty"`
	Workloads     []Workload    `json:"workloads"`
	Assets        []string      `json:"assets,omitempty"`
	Prepare       *Extension    `json:"prepare,omitempty"`
	Verify        *Extension    `json:"verify,omitempty"`
}

type Metadata struct {
	Name        string  `json:"name"`
	Version     string  `json:"version"`
	Model       string  `json:"model,omitempty"`
	Engine      string  `json:"engine,omitempty"`
	Description string  `json:"description,omitempty"`
	License     string  `json:"license,omitempty"`
	Source      *Source `json:"source,omitempty"`
}

type Source struct {
	URL       string `json:"url"`
	Revision  string `json:"revision,omitempty"`
	Path      string `json:"path,omitempty"`
	Procedure string `json:"procedure,omitempty"`
}

// RepositoryIdentity returns the stable identity of a repository-backed
// recipe. Commits are versions and are deliberately excluded from identity.
func RepositoryIdentity(source Source) (id, normalizedURL, normalizedPath string, err error) {
	rawURL := strings.TrimSpace(source.URL)
	if rawURL == "" {
		return "", "", "", fmt.Errorf("recipe repository: source URL is required")
	}

	normalizedURL = strings.TrimRight(rawURL, "/")
	parsed, parseErr := url.Parse(rawURL)
	if parseErr == nil && strings.EqualFold(parsed.Scheme, "https") && strings.EqualFold(parsed.Hostname(), "github.com") {
		if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", "", "", fmt.Errorf("recipe repository: GitHub URL must not contain credentials, query, or fragment")
		}
		parsed.Scheme = "https"
		parsed.Host = "github.com"
		parsed.Path = strings.TrimRight(parsed.Path, "/")
		if strings.HasSuffix(strings.ToLower(parsed.Path), ".git") {
			parsed.Path = parsed.Path[:len(parsed.Path)-4]
		}
		normalizedURL = parsed.String()
	}
	if normalizedURL == "" {
		return "", "", "", fmt.Errorf("recipe repository: source URL is required")
	}

	rawPath := strings.ReplaceAll(strings.TrimSpace(source.Path), "\\", "/")
	normalizedPath = path.Clean(rawPath)
	if rawPath == "" {
		normalizedPath = "."
	}
	if normalizedPath == ".." || strings.HasPrefix(normalizedPath, "../") || path.IsAbs(normalizedPath) {
		return "", "", "", fmt.Errorf("recipe repository: source path %q escapes the repository", source.Path)
	}
	id = "repo-" + hex.EncodeToString([]byte(normalizedURL+"\n"+normalizedPath))
	if source.Procedure != "" {
		if strings.TrimSpace(source.Procedure) != source.Procedure || strings.ContainsAny(source.Procedure, "\r\n\x00") {
			return "", "", "", fmt.Errorf("recipe repository: procedure must be a nonblank single-line identifier")
		}
		id += "-" + hex.EncodeToString([]byte(source.Procedure))
	}
	return id, normalizedURL, normalizedPath, nil
}

type Compatibility struct {
	NodeCount   int           `json:"nodeCount"`
	Accelerator *AccCompat    `json:"accelerator,omitempty"`
	Fabric      *FabricCompat `json:"fabric,omitempty"`
}

type AccCompat struct {
	Vendor         string   `json:"vendor,omitempty"`
	Architectures  []string `json:"architectures,omitempty"`
	Count          int      `json:"count,omitempty"`
	MinMemoryBytes int64    `json:"minMemoryBytes,omitempty"`
	Features       []string `json:"features,omitempty"`
}

type FabricCompat struct {
	Transport        string `json:"transport,omitempty"`
	MinBandwidthGbps int    `json:"minBandwidthGbps,omitempty"`
	SharedGIDIndex   bool   `json:"sharedGIDIndex,omitempty"`
}

type Artifact struct {
	Name           string       `json:"name"`
	Kind           string       `json:"kind"`
	SizeBytes      int64        `json:"sizeBytes,omitempty"`
	Source         *ArtSource   `json:"source,omitempty"`
	DefaultVariant string       `json:"defaultVariant,omitempty"`
	Variants       []ArtVariant `json:"variants,omitempty"`
	Mount          string       `json:"mount"`
	Validation     string       `json:"validation,omitempty"`
}

// ArtVariant is one selectable model variant of an artifact. Exactly one of
// Artifact.Source or Artifact.Variants is present (schema oneOf).
type ArtVariant struct {
	Name        string    `json:"name"`
	Label       string    `json:"label,omitempty"`
	Description string    `json:"description,omitempty"`
	Source      ArtSource `json:"source"`
}

// EffectiveSource resolves the artifact's source for a deployment: the
// static source when the artifact has no variants, otherwise the named
// variant's source (defaultVariant when variant is empty). Returns an error
// for a missing source or an unknown variant so the wrong model is never
// silently deployed.
func (a *Artifact) EffectiveSource(variant string) (*ArtSource, error) {
	if len(a.Variants) == 0 {
		if a.Source == nil {
			return nil, fmt.Errorf("artifact %q has no source or variants", a.Name)
		}
		return a.Source, nil
	}
	name := variant
	if name == "" {
		name = a.DefaultVariant
	}
	if name == "" {
		return nil, fmt.Errorf("artifact %q declares variants but no defaultVariant", a.Name)
	}
	for _, v := range a.Variants {
		if v.Name == name {
			return &v.Source, nil
		}
	}
	return nil, fmt.Errorf("artifact %q has no variant %q", a.Name, name)
}

type ArtSource struct {
	Type     string `json:"type"`
	Identity string `json:"identity"`
	Revision string `json:"revision,omitempty"`
	Digest   string `json:"digest,omitempty"`
}

type Parameter struct {
	Name          string   `json:"name"`
	Type          string   `json:"type"`
	Default       any      `json:"default,omitempty"`
	Description   string   `json:"description,omitempty"`
	Label         string   `json:"label,omitempty"`
	Group         string   `json:"group,omitempty"`
	Format        string   `json:"format,omitempty"`
	Optional      bool     `json:"optional,omitempty"`
	ForbiddenArgs []string `json:"forbiddenArgs,omitempty"`
	ArgvPolicy    string   `json:"argvPolicy,omitempty"`
	ForbiddenEnv  []string `json:"forbiddenEnv,omitempty"`
	Sensitive     bool     `json:"sensitive,omitempty"`
	Min           *float64 `json:"min,omitempty"`
	Max           *float64 `json:"max,omitempty"`
	MinLength     *int     `json:"minLength,omitempty"`
	MaxLength     *int     `json:"maxLength,omitempty"`
	Enum          []any    `json:"enum,omitempty"`
}

type Workload struct {
	Match           *Match             `json:"match,omitempty"`
	Image           Image              `json:"image,omitzero"`
	Command         []string           `json:"command,omitzero"`
	Args            []string           `json:"args,omitzero"`
	Env             map[string]string  `json:"env,omitempty"`
	Ports           []Port             `json:"ports,omitempty"`
	Resources       Resources          `json:"resources,omitzero"`
	Devices         *Devices           `json:"devices,omitempty"`
	NetworkMode     string             `json:"networkMode,omitempty"`
	Readiness       *Probe             `json:"readiness,omitempty"`
	Verify          *Probe             `json:"verify,omitempty"`
	Ranks           []int              `json:"ranks,omitempty"`
	StartOrder      string             `json:"startOrder,omitempty"`
	HostPreparation *HostPreparation   `json:"hostPreparation,omitempty"`
	Permissions     []string           `json:"permissions,omitempty"`
	Upstream        *UpstreamExecution `json:"upstream,omitempty"`
}

// UpstreamExecution preserves the repository's authored lifecycle commands.
// Commands run with host authority, not in an LMW-managed container sandbox.
// Status, when present, is the authored liveness query (exit 0: serving);
// runtime state then comes from it instead of Docker, and Containers may be
// empty for processes the source runs outside containers.
type UpstreamExecution struct {
	Install             [][]string          `json:"install,omitempty"`
	InstallByRank       map[int][][]string  `json:"installByRank,omitempty"`
	Start               []string            `json:"start"`
	Stop                []string            `json:"stop"`
	Status              []string            `json:"status,omitempty"`
	Containers          []string            `json:"containers"`
	CoordinatorRank     *int                `json:"coordinatorRank,omitempty"`
	ContainersByRank    map[int][]string    `json:"containersByRank,omitempty"`
	AuxiliaryContainers []string            `json:"auxiliaryContainers,omitempty"`
	EnvFile             string              `json:"envFile,omitempty"`
	EnvTemplate         string              `json:"envTemplate,omitempty"`
	EnvFormat           string              `json:"envFormat,omitempty"`
	LogFile             string              `json:"logFile,omitempty"`
	Configuration       []sourceconfig.File `json:"configuration,omitempty"`
	// Telemetry names how the coordinator's agent reads serving statistics
	// when the source exposes no metrics endpoint the controller can probe.
	Telemetry *UpstreamTelemetry `json:"telemetry,omitempty"`
	// StopTimeoutSeconds is how long the authored stop may take before the
	// agent reports upstream.stop_timeout; zero keeps the default 15 seconds.
	StopTimeoutSeconds int `json:"stopTimeoutSeconds,omitempty"`
}

// UpstreamTelemetry selects an agent-side serving statistics reader.
type UpstreamTelemetry struct {
	// Format is the source's statistics format. "dsgb10": the DSGB10 engine's
	// rank 0 log and dsfront's admin socket under the service directory.
	Format string `json:"format"`
}

// TelemetryFormat is the agent-side statistics reader, or "" for none.
func (u *UpstreamExecution) TelemetryFormat() string {
	if u.Telemetry == nil {
		return ""
	}
	return u.Telemetry.Format
}

// PlacementHolder reports whether rank only holds placement and leases for its
// coordinator: a non-coordinator rank with no authored containers to observe.
// The coordinator's source drives that host remotely; LMW runs nothing there.
func (u *UpstreamExecution) PlacementHolder(rank int) bool {
	if u.CoordinatorRank == nil || *u.CoordinatorRank == rank {
		return false
	}
	names := u.Containers
	if byRank, ok := u.ContainersByRank[rank]; ok {
		names = byRank
	}
	return len(names) == 0
}

// RestrictToRankRole drops execution a resolved rank never performs. Only the
// coordinator queries status; a placement holder also runs no setup and needs
// no source edits. Call after ContainersByRank and InstallByRank resolution.
func (u *UpstreamExecution) RestrictToRankRole(rank int) {
	if u.CoordinatorRank == nil || *u.CoordinatorRank == rank {
		return
	}
	u.Status, u.Telemetry = nil, nil
	if len(u.Containers) == 0 {
		u.Install, u.Configuration = nil, nil
	}
}

// BindsNodePort reports whether the workload hands ${node.port} to its
// listener. Host-networked upstream scripts can only move their port through
// that binding; managed containers are remapped when published.
func (w *Workload) BindsNodePort() bool {
	values := append([]string{}, w.Args...)
	for _, value := range w.Env {
		values = append(values, value)
	}
	if u := w.Upstream; u != nil {
		values = append(append(append(values, u.Start...), u.Stop...), u.Status...)
		for _, command := range u.Install {
			values = append(values, command...)
		}
		for _, commands := range u.InstallByRank {
			for _, command := range commands {
				values = append(values, command...)
			}
		}
		for _, file := range u.Configuration {
			for _, edit := range file.Edits {
				values = append(values, edit.Template)
			}
		}
	}
	return slices.Contains(TemplateVars(values...), TemplNodePort)
}

// HostPreparation declares the narrow host-memory controls LMW applies after
// image pull and container creation, immediately before model loading.
type HostPreparation struct {
	RequireSwap   bool `json:"requireSwap,omitempty"`
	Swappiness    *int `json:"swappiness,omitempty"`
	DropPageCache bool `json:"dropPageCache,omitempty"`
}

type Match struct {
	Accelerator *MatchAcc `json:"accelerator,omitempty"`
	NodeCount   int       `json:"nodeCount,omitempty"`
}

type MatchAcc struct {
	Vendor        string   `json:"vendor,omitempty"`
	Architectures []string `json:"architectures,omitempty"`
	Features      []string `json:"features,omitempty"`
}

type Image struct {
	Reference string `json:"reference"`
	Digest    string `json:"digest"`
}

type Port struct {
	Container int    `json:"container"`
	Host      int    `json:"host,omitempty"`
	Protocol  string `json:"protocol,omitempty"`
}

type Resources struct {
	ShmBytes   int64 `json:"shmBytes,omitempty"`
	TmpfsBytes int64 `json:"tmpfsBytes,omitempty"`
	Pids       int   `json:"pids,omitempty"`
}

type Devices struct {
	Accelerator *DevAcc  `json:"accelerator,omitempty"`
	RDMA        *DevRdma `json:"rdma,omitempty"`
}

type DevAcc struct {
	All     bool  `json:"all,omitempty"`
	Indices []int `json:"indices,omitempty"`
}

type DevRdma struct {
	All     bool     `json:"all,omitempty"`
	Devices []string `json:"devices,omitempty"`
}

type Probe struct {
	HTTPGet          *HTTPGet `json:"httpGet,omitempty"`
	Exec             []string `json:"exec,omitempty"`
	IntervalSeconds  int      `json:"intervalSeconds,omitempty"`
	TimeoutSeconds   int      `json:"timeoutSeconds,omitempty"`
	FailureThreshold int      `json:"failureThreshold,omitempty"`
	Expect           *Expect  `json:"expect,omitempty"`
}

type HTTPGet struct {
	Path   string `json:"path"`
	Port   int    `json:"port"`
	Method string `json:"method,omitempty"`
	Body   string `json:"body,omitempty"`
}

type Expect struct {
	StatusCode   *int           `json:"statusCode,omitempty"`
	BodyContains string         `json:"bodyContains,omitempty"`
	JSON         map[string]any `json:"json,omitempty"`
}

type Extension struct {
	Image            Image             `json:"image"`
	Command          []string          `json:"command"`
	Args             []string          `json:"args"`
	Env              map[string]string `json:"env,omitempty"`
	Network          string            `json:"network,omitempty"`
	TimeoutSeconds   int               `json:"timeoutSeconds,omitempty"`
	OutputLimitBytes int               `json:"outputLimitBytes,omitempty"`
	OutputSchema     map[string]any    `json:"outputSchema"`
}

// YAMLOrJSON converts a recipe document (YAML preferred, JSON accepted) to
// raw JSON bytes.
func YAMLOrJSON(data []byte) ([]byte, error) {
	var v any
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "{") {
		if err := json.Unmarshal(data, &v); err != nil {
			return nil, fmt.Errorf("recipe JSON: %w", err)
		}
	} else {
		if err := yaml.Unmarshal(data, &v); err != nil {
			return nil, fmt.Errorf("recipe YAML: %w", err)
		}
	}
	return json.Marshal(v)
}

// Canonical returns the canonical (sorted-key, compact) JSON of a document.
func Canonical(doc []byte) ([]byte, error) {
	var v any
	dec := json.NewDecoder(strings.NewReader(string(doc)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("recipe canonical: %w", err)
	}
	return json.Marshal(v)
}

// DigestOf returns sha256:<hex> over the canonical manifest bytes.
func DigestOf(doc []byte) (string, error) {
	canon, err := Canonical(doc)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Parse decodes a canonical document into the typed manifest.
func Parse(doc []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(doc, &m); err != nil {
		return nil, fmt.Errorf("recipe parse: %w", err)
	}
	return &m, nil
}

// HighRiskPermissions returns the permission set implied by the manifest that
// install/launch previews must surface to the operator.
func (m *Manifest) HighRiskPermissions() []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, w := range m.Workloads {
		if w.Upstream != nil {
			add("host.upstream-exec")
		}
		if w.NetworkMode == "host" {
			add("network.host")
		}
		if w.Devices != nil && (w.Devices.RDMA != nil && (w.Devices.RDMA.All || len(w.Devices.RDMA.Devices) > 0)) {
			add("devices.rdma")
		}
		if w.Resources.ShmBytes >= 1024*1024*1024 {
			add("memory.shm-large")
		}
		for _, p := range w.Permissions {
			add(p)
		}
	}
	if m.Prepare != nil && m.Prepare.Network == "egress" {
		add("network.egress")
	}
	if m.Verify != nil && m.Verify.Network == "egress" {
		add("network.egress")
	}
	sort.Strings(out)
	return out
}

var templateVar = regexp.MustCompile(`\$\{([^}]*)\}`)

// TemplateVars lists every ${...} occurrence in the given strings.
func TemplateVars(vals ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range vals {
		for _, m := range templateVar.FindAllStringSubmatch(v, -1) {
			name := "${" + m[1] + "}"
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}

var assetNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,62}$`)

// Render replaces declared template variables with concrete values.
func (m *Manifest) Render(v string, ctx RenderContext) (string, error) {
	var err error
	out := templateVar.ReplaceAllStringFunc(v, func(t string) string {
		got, ok := ctx.Resolve(t)
		if !ok {
			err = fmt.Errorf("unresolved template %s", t)
			return t
		}
		return got
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

// RenderContext resolves template variables for a specific rank/node.
type RenderContext struct {
	NodeID           string
	NodeRank         int
	NodeAddress      string
	NodeAccelerators string // comma-separated UUIDs from this node's reviewed placement
	NodePort         int32  // host port this node's placement serves on
	FabricAddr       string
	FabricNodeAddr   string
	FabricInterface  string
	FabricRDMADevice string
	FabricGIDIndex   string
	Artifacts        map[string]string // artifact name -> node-local path
	Settings         map[string]any
	Nodes            map[int]RenderNode
}

// RenderNode is a peer's exact reviewed placement and fabric configuration.
type RenderNode struct {
	NodeID           string
	NodeAddress      string
	FabricNodeAddr   string
	FabricInterface  string
	FabricRDMADevice string
	FabricGIDIndex   string
}

// Resolve returns the concrete value for a template variable.
func (c RenderContext) Resolve(v string) (string, bool) {
	switch v {
	case TemplNodeID:
		return c.NodeID, true
	case TemplNodeRank:
		return fmt.Sprintf("%d", c.NodeRank), true
	case TemplNodeAddress:
		return c.NodeAddress, true
	case TemplNodeAccelerators:
		return c.NodeAccelerators, c.NodeAccelerators != ""
	case TemplNodePort:
		if c.NodePort <= 0 {
			return "", false
		}
		return strconv.Itoa(int(c.NodePort)), true
	case TemplFabricAddr:
		return c.FabricAddr, true
	case TemplFabricNodeAddr:
		return c.FabricNodeAddr, true
	case TemplFabricInterface:
		return c.FabricInterface, true
	case TemplFabricRDMADevice:
		return c.FabricRDMADevice, true
	case TemplFabricGIDIndex:
		return c.FabricGIDIndex, true
	}
	if rank, field, ok := clusterTemplate(v); ok {
		node, found := c.Nodes[rank]
		if !found {
			return "", false
		}
		var value string
		switch field {
		case "id":
			value = node.NodeID
		case "address":
			value = node.NodeAddress
		case "fabric.node_addr":
			value = node.FabricNodeAddr
		case "fabric.interface":
			value = node.FabricInterface
		case "fabric.rdma_device":
			value = node.FabricRDMADevice
		case "fabric.gid_index":
			value = node.FabricGIDIndex
		}
		return value, value != ""
	}
	if strings.HasPrefix(v, TemplArtifact) && strings.HasSuffix(v, ".path}") {
		name := strings.TrimSuffix(strings.TrimPrefix(v, TemplArtifact), ".path}")
		p, ok := c.Artifacts[name]
		return p, ok
	}
	if strings.HasPrefix(v, TemplSetting) && strings.HasSuffix(v, "}") {
		name := strings.TrimSuffix(strings.TrimPrefix(v, TemplSetting), "}")
		vv, ok := c.Settings[name]
		return formatSettingValue(vv), ok
	}
	return "", false
}

func clusterTemplate(v string) (rank int, field string, ok bool) {
	const prefix = "${cluster.node."
	if !strings.HasPrefix(v, prefix) || !strings.HasSuffix(v, "}") {
		return 0, "", false
	}
	rankText, field, found := strings.Cut(v[len(prefix):len(v)-1], ".")
	if !found {
		return 0, "", false
	}
	rank, err := strconv.Atoi(rankText)
	if err != nil || rank < 0 || strconv.Itoa(rank) != rankText {
		return 0, "", false
	}
	switch field {
	case "id", "address", "fabric.node_addr", "fabric.interface", "fabric.rdma_device", "fabric.gid_index":
		return rank, field, true
	default:
		return 0, "", false
	}
}

func formatSettingValue(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case bool:
		if t {
			return "true"
		}
		return "false"
	case string:
		return t
	case json.Number:
		return t.String()
	case float64:
		// %v switches to exponent form from 1e6 (1048576 -> 1.048576e+06),
		// which shell consumers reject as a count.
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return fmt.Sprintf("%d", t)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// SelectWorkload picks the first variant whose capability predicate is
// satisfied by the target. Predicate semantics are empty-match-everything;
// an empty predicate may only appear on the last variant (validated).
func (m *Manifest) SelectWorkload(target Target) (int, *Workload, error) {
	for i := range m.Workloads {
		w := &m.Workloads[i]
		ok, err := w.Match.SatisfiedBy(target)
		if err != nil {
			return -1, nil, err
		}
		if ok {
			return i, w, nil
		}
	}
	return -1, nil, fmt.Errorf("no workload variant matches target")
}

// Target describes one node's capabilities for variant selection.
type Target struct {
	NodeCount    int
	Vendor       string
	Architecture string
	Features     []string
}

// SatisfiedBy reports whether the variant predicate holds for t.
func (mt *Match) SatisfiedBy(t Target) (bool, error) {
	if mt == nil {
		return true, nil
	}
	if mt.NodeCount != 0 && mt.NodeCount != t.NodeCount {
		return false, nil
	}
	a := mt.Accelerator
	if a == nil {
		return true, nil
	}
	if a.Vendor != "" && a.Vendor != t.Vendor {
		return false, nil
	}
	if len(a.Architectures) > 0 && !contains(a.Architectures, t.Architecture) {
		return false, nil
	}
	for _, f := range a.Features {
		if !contains(t.Features, f) {
			return false, nil
		}
	}
	return true, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// EffectiveSettings returns the effective parameter values: schema defaults
// overridden by the operator's validated explicit overrides. Every override
// must be a declared parameter with an in-range in-enum value; unknown keys
// and malformed values are rejected before any planning happens.
func (m *Manifest) EffectiveSettings(overrides map[string]any) (map[string]any, error) {
	out := map[string]any{}
	for _, p := range m.Parameters {
		if p.Default != nil {
			out[p.Name] = p.Default
		}
	}
	for k, v := range overrides {
		p := m.ParameterByName(k)
		if p == nil {
			return nil, fmt.Errorf("setting %q is not declared by the recipe", k)
		}
		if d := checkParamValue(*p, v); d != "" {
			return nil, fmt.Errorf("setting %q invalid: %s", k, d)
		}
		out[k] = v
	}
	for _, p := range m.Parameters {
		if _, exists := out[p.Name]; !exists && !p.Optional {
			return nil, fmt.Errorf("setting %q is required", p.Name)
		}
	}
	return out, nil
}

// ArtifactByName returns the named artifact definition.
func (m *Manifest) ArtifactByName(name string) *Artifact {
	for i := range m.Artifacts {
		if m.Artifacts[i].Name == name {
			return &m.Artifacts[i]
		}
	}
	return nil
}

// ParameterByName returns the named parameter definition.
func (m *Manifest) ParameterByName(name string) *Parameter {
	for i := range m.Parameters {
		if m.Parameters[i].Name == name {
			return &m.Parameters[i]
		}
	}
	return nil
}

// HasFabricRequirement reports whether the recipe demands a fabric.
func (m *Manifest) HasFabricRequirement() bool {
	return m.Compatibility.Fabric != nil
}

// VariantTable maps artifact name -> declared variant names.
func (m *Manifest) VariantTable() map[string][]string {
	out := map[string][]string{}
	for i := range m.Artifacts {
		names := make([]string, 0, len(m.Artifacts[i].Variants))
		for _, v := range m.Artifacts[i].Variants {
			names = append(names, v.Name)
		}
		out[m.Artifacts[i].Name] = names
	}
	return out
}
