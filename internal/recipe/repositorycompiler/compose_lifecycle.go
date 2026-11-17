package repositorycompiler

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jj-link/local-model-works/internal/recipe"
	"gopkg.in/yaml.v3"
	"mvdan.cc/sh/v3/syntax"
)

// A reviewed Compose lifecycle runs the source's own project, unchanged, on
// every rank: up from images already on the host, and down again. LMW renders
// the project's .env, which Compose reads both for interpolation and as the
// service's env_file. No shell script of the source is involved.
var (
	composeUp   = []string{"docker", "compose", "up", "-d", "--pull", "never"}
	composeDown = []string{"docker", "compose", "down"}
)

const (
	// composeFile is the file `docker compose` selects first in its working directory.
	composeFile = "compose.yaml"
	// composeEnvFile is the file Compose reads for interpolation by default.
	composeEnvFile = ".env"
	// composeDefaultStopGrace is Docker's stop grace when a service sets none.
	composeDefaultStopGrace = 10 * time.Second
	// composeStopMargin is left for Compose to remove the project after the
	// longest stop_grace_period has elapsed.
	composeStopMargin = 15 * time.Second
	// defaultUpstreamStopTimeout is the agent's stop limit without stopTimeoutSeconds.
	defaultUpstreamStopTimeout = 15 * time.Second
)

// Compose merges an override file into compose.yaml without being asked to.
var composeOverrides = []string{"compose.override.yaml", "compose.override.yml", "docker-compose.override.yaml", "docker-compose.override.yml"}

// pinnedImage is NAME:TAG@sha256:DIGEST; group 1 is NAME:TAG.
var pinnedImage = regexp.MustCompile(`^([^\s@:/]+(?::[0-9]+)?(?:/[^\s@:/]+)*:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})@sha256:[0-9a-f]{64}$`)

// composeLifecycle reports a workload whose lifecycle is Docker Compose, not
// source scripts.
func composeLifecycle(u *recipe.UpstreamExecution) bool {
	return u != nil && len(u.Start) != 0 && u.Start[0] == "docker"
}

// composeReference is one ${NAME[op argument]} or $NAME interpolation.
type composeReference struct {
	name     string
	operator string // "", "-", ":-", "?", ":?", "+" or ":+"
	argument string // the default, error or alternate text
	whole    bool   // the reference is the entire scalar
}

// composeReferences parses Compose interpolation in one scalar, including
// references nested in a default. $$ is a literal dollar sign.
func composeReferences(value string) ([]composeReference, error) {
	var references []composeReference
	for i := 0; i < len(value); i++ {
		if value[i] != '$' {
			continue
		}
		if i+1 < len(value) && value[i+1] == '$' {
			i++
			continue
		}
		if i+1 < len(value) && value[i+1] == '{' {
			end := composeBraceEnd(value, i+1)
			if end < 0 {
				return nil, fmt.Errorf("unterminated interpolation in %q", value)
			}
			body := value[i+2 : end]
			name := composeName(body)
			if name == "" {
				return nil, fmt.Errorf("invalid interpolation in %q", value)
			}
			reference := composeReference{name: name, whole: i == 0 && end == len(value)-1}
			if rest := body[len(name):]; rest != "" {
				for _, operator := range []string{":-", ":?", ":+", "-", "?", "+"} {
					if strings.HasPrefix(rest, operator) {
						reference.operator, reference.argument = operator, rest[len(operator):]
						break
					}
				}
				if reference.operator == "" {
					return nil, fmt.Errorf("invalid interpolation in %q", value)
				}
			}
			references = append(references, reference)
			nested, err := composeReferences(reference.argument)
			if err != nil {
				return nil, err
			}
			for _, inner := range nested {
				inner.whole = false
				references = append(references, inner)
			}
			i = end
			continue
		}
		name := composeName(value[i+1:])
		if name == "" {
			return nil, fmt.Errorf("invalid interpolation in %q", value)
		}
		references = append(references, composeReference{name: name, whole: i == 0 && len(name) == len(value)-1})
		i += len(name)
	}
	return references, nil
}

func composeBraceEnd(value string, open int) int {
	depth := 0
	for i := open; i < len(value); i++ {
		switch value[i] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

func composeName(text string) string {
	for i, r := range text {
		if !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || i > 0 && r >= '0' && r <= '9') {
			return text[:i]
		}
	}
	return text
}

// composeScalar is a field that must be one literal or one whole reference.
type composeScalar struct {
	literal   string
	reference *composeReference
}

func parseComposeScalar(node *yaml.Node, field string) (composeScalar, error) {
	if node.Kind != yaml.ScalarNode {
		return composeScalar{}, fmt.Errorf("%s must be a scalar", field)
	}
	references, err := composeReferences(node.Value)
	if err != nil {
		return composeScalar{}, err
	}
	switch {
	case len(references) == 0:
		return composeScalar{literal: node.Value}, nil
	case references[0].whole && !strings.Contains(references[0].argument, "$"):
		return composeScalar{reference: &references[0]}, nil
	}
	return composeScalar{}, fmt.Errorf("%s must be a literal or one ${NAME:-default} interpolation", field)
}

type composeService struct {
	name, container string
	image           composeScalar
	stopGrace       *composeScalar
	volumes         []composeScalar
	envFiles        []string
	clobbers        []string
}

type composeProject struct {
	name     string
	services []composeService
	// references lists every interpolation in the document, in order.
	references []composeReference
}

// parseComposeProject reads the reviewed subset of the Compose file format.
// Anything that would let the project differ from these bytes, build an
// image, or leave a service unobservable is refused.
func parseComposeProject(content []byte) (*composeProject, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(content, &document); err != nil {
		return nil, err
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected one Compose mapping")
	}
	root := document.Content[0]
	if yamlField(root, "include") != nil {
		return nil, fmt.Errorf("Compose include is not reviewed")
	}
	project := &composeProject{}
	name := yamlField(root, "name")
	if name == nil || name.Kind != yaml.ScalarNode || name.Value == "" || strings.Contains(name.Value, "$") {
		return nil, fmt.Errorf("the project needs a literal name, which down uses to find it")
	}
	project.name = name.Value
	services := yamlField(root, "services")
	if services == nil || services.Kind != yaml.MappingNode || len(services.Content) == 0 {
		return nil, fmt.Errorf("the project defines no services")
	}
	for i := 0; i+1 < len(services.Content); i += 2 {
		service, err := parseComposeService(services.Content[i].Value, services.Content[i+1])
		if err != nil {
			return nil, err
		}
		project.services = append(project.services, service)
	}
	// Compose interpolates values, not keys. An alias repeats its anchor,
	// which is already walked.
	var walk func(*yaml.Node) error
	walk = func(node *yaml.Node) error {
		switch node.Kind {
		case yaml.ScalarNode:
			references, err := composeReferences(node.Value)
			if err != nil {
				return err
			}
			project.references = append(project.references, references...)
		case yaml.MappingNode:
			for i := 1; i < len(node.Content); i += 2 {
				if err := walk(node.Content[i]); err != nil {
					return err
				}
			}
		case yaml.SequenceNode:
			for _, child := range node.Content {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	return project, nil
}

func parseComposeService(name string, node *yaml.Node) (composeService, error) {
	service := composeService{name: name}
	if node.Kind != yaml.MappingNode {
		return service, fmt.Errorf("service %s is not a mapping", name)
	}
	for _, key := range []string{"build", "extends", "profiles"} {
		if yamlField(node, key) != nil {
			return service, fmt.Errorf("service %s: %s is not reviewed", name, key)
		}
	}
	container := yamlField(node, "container_name")
	if container == nil || container.Kind != yaml.ScalarNode || container.Value == "" || strings.Contains(container.Value, "$") {
		return service, fmt.Errorf("service %s needs a literal container_name for LMW to observe", name)
	}
	service.container = container.Value
	if network := yamlField(node, "network_mode"); network == nil || network.Kind != yaml.ScalarNode || network.Value != "host" {
		return service, fmt.Errorf("service %s must use network_mode: host, so it serves on its node's address", name)
	}
	image := yamlField(node, "image")
	if image == nil {
		return service, fmt.Errorf("service %s has no image", name)
	}
	var err error
	if service.image, err = parseComposeScalar(image, "service "+name+" image"); err != nil {
		return service, err
	}
	if grace := yamlField(node, "stop_grace_period"); grace != nil {
		scalar, err := parseComposeScalar(grace, "service "+name+" stop_grace_period")
		if err != nil {
			return service, err
		}
		service.stopGrace = &scalar
	}
	if volumes := yamlField(node, "volumes"); volumes != nil {
		if volumes.Kind != yaml.SequenceNode {
			return service, fmt.Errorf("service %s volumes must be a list", name)
		}
		for _, volume := range volumes.Content {
			source, err := composeVolumeSource(volume)
			if err != nil {
				return service, fmt.Errorf("service %s: %w", name, err)
			}
			service.volumes = append(service.volumes, source)
		}
	}
	switch files := yamlField(node, "env_file"); {
	case files == nil:
	case files.Kind == yaml.ScalarNode:
		service.envFiles = append(service.envFiles, files.Value)
	case files.Kind == yaml.SequenceNode:
		for _, file := range files.Content {
			if file.Kind == yaml.MappingNode {
				file = yamlField(file, "path")
			}
			if file == nil || file.Kind != yaml.ScalarNode {
				return service, fmt.Errorf("service %s has an unreadable env_file entry", name)
			}
			service.envFiles = append(service.envFiles, file.Value)
		}
	default:
		return service, fmt.Errorf("service %s has an unreadable env_file", name)
	}
	// Values set here override the env_file, so a binding of the same name
	// would never reach the container. A bare name only passes one through.
	switch environment := yamlField(node, "environment"); {
	case environment == nil:
	case environment.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(environment.Content); i += 2 {
			if environment.Content[i+1].Tag != "!!null" {
				service.clobbers = append(service.clobbers, environment.Content[i].Value)
			}
		}
	case environment.Kind == yaml.SequenceNode:
		for _, entry := range environment.Content {
			if key, _, set := strings.Cut(entry.Value, "="); set {
				service.clobbers = append(service.clobbers, key)
			}
		}
	default:
		return service, fmt.Errorf("service %s has an unreadable environment", name)
	}
	return service, nil
}

// composeVolumeSource returns the host side of a short-syntax volume.
func composeVolumeSource(node *yaml.Node) (composeScalar, error) {
	if node.Kind != yaml.ScalarNode {
		return composeScalar{}, fmt.Errorf("only the short volume syntax is reviewed")
	}
	end := strings.IndexByte(node.Value, ':')
	if strings.HasPrefix(node.Value, "${") {
		if close := composeBraceEnd(node.Value, 1); close >= 0 && close+1 < len(node.Value) && node.Value[close+1] == ':' {
			end = close + 1
		}
	}
	if end <= 0 {
		return composeScalar{}, fmt.Errorf("volume %q mounts no host source", node.Value)
	}
	return parseComposeScalar(&yaml.Node{Kind: yaml.ScalarNode, Value: node.Value[:end]}, "volume source")
}

// reserved lists the variables that choose the image or the stop grace. They
// stay as reviewed and are never offered as operator settings.
func (p *composeProject) reserved() map[string]bool {
	names := map[string]bool{}
	for _, service := range p.services {
		for _, scalar := range []*composeScalar{&service.image, service.stopGrace} {
			if scalar != nil && scalar.reference != nil {
				names[scalar.reference.name] = true
			}
		}
	}
	return names
}

// composeProjectInputs offers the project's inputs as settings: the .env
// template's keys, then every Compose interpolation. Unset interpolations
// keep Compose's default; the image and stop grace stay as reviewed.
func (c *configurationCollector) composeProjectInputs(readSource func(string) ([]byte, error)) error {
	content, err := readSource(composeFile)
	if err != nil {
		return layoutError(composeFile, err)
	}
	project, err := parseComposeProject(content)
	if err != nil {
		return layoutError(composeFile, err)
	}
	c.reserved = project.reserved()
	upstream := c.workload.Upstream
	if upstream.EnvTemplate != "" {
		template, err := readSource(upstream.EnvTemplate)
		if err != nil {
			return layoutError(upstream.EnvTemplate, err)
		}
		if err := c.environment(template, upstream.EnvTemplate, upstream.EnvFormat); err != nil {
			return layoutError(upstream.EnvTemplate, err)
		}
	}
	for _, reference := range project.references {
		fallback := ""
		if reference.operator == ":-" || reference.operator == "-" {
			fallback = reference.argument
		}
		if strings.Contains(fallback, "$") {
			fallback = ""
		}
		c.bindEnvironment(reference.name, fallback, "Interpolated by Compose.", composeFile, true, false)
	}
	return nil
}

// composeInputs is what Compose interpolates from: LMW's bindings, which also
// reach its process environment, else the rendered .env's template lines.
type composeInputs struct {
	bound    map[string]string
	template map[string]*string // nil: not a constant
}

// resolve returns a scalar's value and whether it is fixed by the recipe.
// An operator setting or a computed template line is not.
func (in composeInputs) resolve(scalar composeScalar) (string, bool) {
	ref := scalar.reference
	if ref == nil {
		return scalar.literal, true
	}
	value, set := "", false
	if binding, ok := in.bound[ref.name]; ok {
		if len(recipe.TemplateVars(binding)) != 0 {
			return "", false
		}
		value, set = binding, true
	} else if line, ok := in.template[ref.name]; ok {
		if line == nil {
			return "", false
		}
		value, set = *line, true
	}
	switch ref.operator {
	case ":-":
		if value == "" {
			value = ref.argument
		}
	case "-":
		if !set {
			value = ref.argument
		}
	case "+", ":+":
		return "", false
	}
	return value, true
}

// templateAssignments reads a shell .env template: the constant value of each
// active assignment (nil when computed) and every assigned or documented name.
func templateAssignments(content []byte, source string) (map[string]*string, []string, error) {
	active := map[string]*string{}
	var names []string
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		name, _, ok := assignmentText(strings.TrimSpace(strings.TrimPrefix(line, "#")))
		if !ok {
			continue
		}
		names = append(names, name)
		if strings.HasPrefix(line, "#") {
			continue
		}
		parsed, err := parseShell([]byte(line), source)
		if err != nil {
			return nil, nil, err
		}
		active[name] = nil
		if len(parsed.Stmts) != 1 {
			continue
		}
		if call, ok := parsed.Stmts[0].Cmd.(*syntax.CallExpr); ok && len(call.Args) == 0 && len(call.Assigns) == 1 && call.Assigns[0].Array == nil {
			if value, known := constantWord(call.Assigns[0].Value); known {
				active[name] = &value
			}
		}
	}
	return active, names, nil
}

// verifyComposeLifecycle proves statically that the reviewed Compose project
// runs the pinned image without pulling or building, writes model data only
// to bound host paths, is observable through its container names, receives
// every bound input and stops within the agent's stop limit.
func verifyComposeLifecycle(workload *recipe.Workload, parameters func(string) *recipe.Parameter, readSource func(string) ([]byte, error)) error {
	u := workload.Upstream
	if !slices.Equal(u.Start, composeUp) {
		return layoutError(u.Start[0], fmt.Errorf("a Compose lifecycle starts with exactly %q", strings.Join(composeUp, " ")))
	}
	if !slices.Equal(u.Stop, composeDown) {
		return layoutError(u.Stop[0], fmt.Errorf("a Compose lifecycle stops with exactly %q", strings.Join(composeDown, " ")))
	}
	if len(u.Install) != 0 || len(u.InstallByRank) != 0 || len(u.Status) != 0 || u.CoordinatorRank != nil ||
		len(u.ContainersByRank) != 0 || len(u.AuxiliaryContainers) != 0 || len(u.Configuration) != 0 {
		return layoutError(composeFile, fmt.Errorf("a Compose lifecycle runs the same project on every rank, with no setup, status query, coordinator, per-rank or auxiliary containers, or source edits"))
	}
	if u.EnvFile != composeEnvFile || u.EnvFormat != "shell" {
		return layoutError(composeFile, fmt.Errorf("a Compose lifecycle renders %s with shell quoting, which Compose reads for interpolation", composeEnvFile))
	}
	for _, name := range composeOverrides {
		if _, err := readSource(name); err == nil {
			return layoutError(name, fmt.Errorf("Compose would merge this override into the reviewed project"))
		}
	}
	content, err := readSource(composeFile)
	if err != nil {
		return layoutError(composeFile, err)
	}
	project, err := parseComposeProject(content)
	if err != nil {
		return layoutError(composeFile, err)
	}
	inputs := composeInputs{bound: workload.Env, template: map[string]*string{}}
	if u.EnvTemplate != "" {
		template, err := readSource(u.EnvTemplate)
		if err != nil {
			return layoutError(u.EnvTemplate, err)
		}
		var names []string
		if inputs.template, names, err = templateAssignments(template, u.EnvTemplate); err != nil {
			return layoutError(u.EnvTemplate, err)
		}
		for _, name := range names {
			if strings.HasPrefix(name, "COMPOSE_") {
				return layoutError(u.EnvTemplate, fmt.Errorf("%s in the project's .env would reconfigure Compose itself", name))
			}
		}
	}
	containers := make([]string, 0, len(project.services))
	clobbered := map[string]bool{}
	grace := time.Duration(0)
	for _, service := range project.services {
		containers = append(containers, service.container)
		for _, name := range service.clobbers {
			clobbered[name] = true
		}
		if !slices.Contains(service.envFiles, u.EnvFile) {
			return layoutError(composeFile, fmt.Errorf("service %s does not read %s as its env_file, so bound inputs would not reach it", service.name, u.EnvFile))
		}
		if err := verifyComposeImage(service, inputs); err != nil {
			return layoutError(composeFile, err)
		}
		for _, volume := range service.volumes {
			if err := verifyComposeVolume(service.name, volume, inputs, parameters); err != nil {
				return layoutError(composeFile, err)
			}
		}
		serviceGrace := composeDefaultStopGrace
		if service.stopGrace != nil {
			value, fixed := inputs.resolve(*service.stopGrace)
			if !fixed {
				return layoutError(composeFile, fmt.Errorf("service %s stop_grace_period must be fixed by the recipe, not an operator setting", service.name))
			}
			if serviceGrace, err = time.ParseDuration(value); err != nil || serviceGrace < 0 {
				return layoutError(composeFile, fmt.Errorf("service %s stop_grace_period %q is not a duration", service.name, value))
			}
		}
		grace = max(grace, serviceGrace)
	}
	declared := slices.Clone(u.Containers)
	slices.Sort(declared)
	slices.Sort(containers)
	if !slices.Equal(declared, containers) || len(slices.Compact(slices.Clone(containers))) != len(containers) {
		return layoutError(composeFile, fmt.Errorf("observed containers %v must be exactly the project's container names %v", u.Containers, containers))
	}
	limit := defaultUpstreamStopTimeout
	if u.StopTimeoutSeconds != 0 {
		limit = time.Duration(u.StopTimeoutSeconds) * time.Second
	}
	if grace+composeStopMargin > limit {
		return layoutError(composeFile, fmt.Errorf("stop_grace_period %s plus %s for Compose exceeds the %s stop limit; set upstream.stopTimeoutSeconds to at least %d", grace, composeStopMargin, limit, int((grace+composeStopMargin)/time.Second)))
	}
	for name := range workload.Env {
		if strings.HasPrefix(name, "COMPOSE_") || strings.HasPrefix(name, "DOCKER_") {
			return layoutError(composeFile, fmt.Errorf("bound input %s would reconfigure Compose or Docker itself", name))
		}
		if clobbered[name] {
			return layoutError(composeFile, fmt.Errorf("the project's environment overrides bound input %s, so it would never reach the service", name))
		}
	}
	return nil
}

// verifyComposeImage requires an image pinned by tag and digest. The recipe
// may bind its interpolation to that reference, or to the same tag alone for
// hosts whose image store dropped the repository digest on load.
func verifyComposeImage(service composeService, inputs composeInputs) error {
	pinned := service.image.literal
	if ref := service.image.reference; ref != nil {
		if ref.operator != ":-" && ref.operator != "-" {
			return fmt.Errorf("service %s image ${%s} has no pinned default", service.name, ref.name)
		}
		pinned = ref.argument
	}
	match := pinnedImage.FindStringSubmatch(pinned)
	if match == nil {
		return fmt.Errorf("service %s image %q is not pinned by tag and sha256 digest", service.name, pinned)
	}
	value, fixed := inputs.resolve(service.image)
	if !fixed || value != pinned && value != match[1] {
		return fmt.Errorf("service %s must run its pinned image %s (or its tag %s), not %q", service.name, pinned, match[1], value)
	}
	return nil
}

// verifyComposeVolume requires a host path for every mount source. A named
// volume would be created empty and filled by the engine, which downloads.
func verifyComposeVolume(service string, source composeScalar, inputs composeInputs, parameters func(string) *recipe.Parameter) error {
	if ref := source.reference; ref != nil {
		if binding, ok := inputs.bound[ref.name]; ok && strings.HasPrefix(binding, recipe.TemplSetting) && strings.HasSuffix(binding, "}") {
			name := strings.TrimSuffix(strings.TrimPrefix(binding, recipe.TemplSetting), "}")
			if parameter := parameters(name); parameter != nil && parameter.Format == "path" && !parameter.Optional {
				return nil
			}
			return fmt.Errorf("service %s volume source ${%s} must be bound to a required path setting", service, ref.name)
		}
	}
	value, fixed := inputs.resolve(source)
	if !fixed || !strings.HasPrefix(value, "/") {
		return fmt.Errorf("service %s volume source %q is not a host path; Compose would create an empty named volume", service, value)
	}
	return nil
}
