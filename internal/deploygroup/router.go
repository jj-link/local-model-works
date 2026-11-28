package deploygroup

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jj-link/local-model-works/internal/runtime"
)

// routerScript is the stdlib-only OpenAI-compatible router. It runs inline in
// a digest-pinned stock Python image, like the benchmark grader.
//
//go:embed router.py
var routerScript string

var routerScriptB64 = base64.StdEncoding.EncodeToString([]byte(routerScript))

// routerImage is the multi-arch python:3.12-slim index, pinned by digest.
const routerImage = "python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016"

// routerBootstrap decodes the script from argv[1], drops it from argv so the
// router's own argument parser sees only its flags, and runs it as __main__.
const routerBootstrap = "import base64,sys;src=base64.b64decode(sys.argv.pop(1)).decode();exec(compile(src,'router.py','exec'),{'__name__':'__main__'})"

// LabelGroup marks a router container with the group it serves.
const LabelGroup = "dev.localmodelworks.deployment-group"

// routerModule is the owning module recorded on the router container.
const routerModule = "serving"

// routerRunID is the stable workload identity of a group's router. The node
// derives the container name from it, so a restarted controller finds and
// adopts the same container instead of creating a second one.
func routerRunID(groupID string) string { return "deployment-group-" + groupID }

// routerConfig is everything that shapes one router container.
type routerConfig struct {
	GroupID  string
	Port     int
	Capacity int
	Backends []string
}

// routerSpec builds the hardened router container and its JSON encoding. The
// digest identifies the exact spec so a changed member set or setting
// replaces the running router.
func routerSpec(cfg routerConfig) (*runtime.ContainerSpec, []byte, string, error) {
	if len(cfg.Backends) == 0 {
		return nil, nil, "", fmt.Errorf("router has no backends")
	}
	image, digest, _ := strings.Cut(routerImage, "@")
	cmd := []string{"python3", "-c", routerBootstrap, routerScriptB64,
		"--listen", fmt.Sprintf("0.0.0.0:%d", cfg.Port)}
	for _, backend := range cfg.Backends {
		cmd = append(cmd, "--backend", backend)
	}
	cmd = append(cmd, "--capacity", fmt.Sprint(cfg.Capacity))
	labels := runtime.ManagedLabels("", routerRunID(cfg.GroupID), "", "", 0, routerModule)
	labels[LabelGroup] = cfg.GroupID
	spec := &runtime.ContainerSpec{
		Image:           image,
		ImageDigest:     digest,
		Cmd:             cmd,
		Env:             []string{"PYTHONDONTWRITEBYTECODE=1"},
		NetworkMode:     "host",
		ReadonlyRootfs:  true,
		NoNewPrivileges: true,
		CapDrop:         []string{"ALL"},
		// One thread per client connection: allow a deep request queue.
		PidsLimit:   1024,
		MemoryBytes: 512 << 20,
		Labels:      labels,
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return nil, nil, "", err
	}
	sum := sha256.Sum256(b)
	return spec, b, "sha256:" + hex.EncodeToString(sum[:]), nil
}
