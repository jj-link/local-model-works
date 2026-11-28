package repositorycompiler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jj-link/local-model-works/internal/recipe"
	"mvdan.cc/sh/v3/syntax"
)

const (
	glm1104TP4Family   = "glm53-flash-1104-tensorfold-spark-tp4"
	glm1104TP4Revision = "6c55c20da31a02d6d381a268fa42f8a9ebe0c5d2"
)

func glm1104TP4Source(t *testing.T) recipe.RepositorySource {
	t.Helper()
	id, _, _, err := recipe.RepositoryIdentity(recipe.Source{URL: GLM1104TensorFoldRepositoryURL, Path: ".", Procedure: GLM1104TP4Procedure})
	if err != nil {
		t.Fatal(err)
	}
	return recipe.RepositorySource{URL: GLM1104TensorFoldRepositoryURL, Path: ".", Procedure: GLM1104TP4Procedure, CommitSHA: glm1104TP4Revision, RepositoryID: id}
}

func glm1104TP4Fixture(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("testdata", glm1104TP4Family, name))
}

func TestGLM1104TensorFoldTP4PinnedCompiler(t *testing.T) {
	source := glm1104TP4Source(t)
	if source.RepositoryID == repositoryID(t, GLM1104TensorFoldRepositoryURL) {
		t.Fatal("four-Spark procedure shares the two-Spark repository identity")
	}
	registry := NewRegistry(mustValidator(t))
	compiler, ok := registry.LookupUpstream(source)
	if !ok {
		t.Fatal("GLM 1104 TensorFold tp4 procedure is unsupported")
	}
	if tp2, ok := registry.LookupUpstream(glm1104TensorFoldSource(t)); !ok || tp2 == compiler {
		t.Fatal("two-Spark and four-Spark procedures must resolve to distinct compilers")
	}
	first, err := compiler.CompileRetained(context.Background(), source, glm1104TP4Fixture, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := compiler.CompileRetained(context.Background(), source, glm1104TP4Fixture, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.ManifestDigest != second.ManifestDigest || string(first.ConfigJSON) != string(second.ConfigJSON) {
		t.Fatal("pinned source compilation is not deterministic")
	}
	manifest, err := recipe.Parse(first.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if got := manifest.Metadata.Source; got == nil || got.Procedure != GLM1104TP4Procedure || got.Revision != glm1104TP4Revision || got.Path != "." {
		t.Fatalf("compiled source lost its procedure identity: %#v", got)
	}
	if id, _, _, err := recipe.RepositoryIdentity(*manifest.Metadata.Source); err != nil || id != source.RepositoryID {
		t.Fatalf("compiled package attaches to %q, want %q (%v)", id, source.RepositoryID, err)
	}
	if manifest.Compatibility.NodeCount != 4 || len(manifest.Workloads) != 1 {
		t.Fatal("maintained GLM 1104 tp4 binding no longer selects exactly four nodes")
	}
	workload := manifest.Workloads[0]
	upstream := workload.Upstream
	if !reflect.DeepEqual(workload.Ranks, []int{0, 1, 2, 3}) || upstream == nil ||
		!reflect.DeepEqual(upstream.Start, []string{"./start-tp4.sh"}) || !reflect.DeepEqual(upstream.Stop, []string{"./stop-tp4.sh"}) ||
		upstream.CoordinatorRank == nil || *upstream.CoordinatorRank != 0 ||
		!reflect.DeepEqual(upstream.Containers, []string{"glm53-spark"}) ||
		!reflect.DeepEqual(upstream.ContainersByRank, map[int][]string{1: {"glm53-spark"}, 2: {"glm53-spark"}, 3: {"glm53-spark"}}) ||
		upstream.EnvFile != ".env" || upstream.EnvFormat != "literal" {
		t.Fatal("compilation changed source-owned entrypoints or rank observation")
	}
	for name, want := range map[string]string{
		"WORKER": "${setting.worker_ssh}", "WORKER2": "${setting.worker2_ssh}", "WORKER3": "${setting.worker3_ssh}",
		"MASTER_ADDR": "${cluster.node.0.fabric.node_addr}", "SOCKET_IFNAME": "${cluster.node.0.fabric.interface}",
		"NFS_SERVER1": "${cluster.node.0.fabric.node_addr}", "NFS_SERVER2": "${cluster.node.0.fabric.node_addr}",
		"NFS_SERVER3": "${cluster.node.0.fabric.node_addr}", "WORKER_WEIGHTS": "${setting.worker_weights}",
		"PORT": "8888", "HOST": "0.0.0.0",
	} {
		if workload.Env[name] != want {
			t.Fatalf("env %s = %q, want %q", name, workload.Env[name], want)
		}
	}
	if _, bound := workload.Env["TP"]; bound {
		t.Fatal("start-tp4.sh sets TP=4 itself; the binding must not override it")
	}
	// start-tp4.sh exports FABRIC_EXPECT=mesh and start-tp4-switchless.sh fixes
	// GLM_TP4=1 and ROCE=off: a setting for any of them would never take effect.
	for _, name := range []string{"fabric_expect", "glm_tp4", "roce", "tp"} {
		if manifest.ParameterByName(name) != nil {
			t.Fatalf("procedure-fixed %s must not be a setting", name)
		}
	}
	if parameter := manifest.ParameterByName("worker_weights"); parameter == nil || parameter.Default != "nfs" ||
		!reflect.DeepEqual(parameter.Enum, []any{"nfs", "check"}) {
		t.Fatalf("worker_weights must default to nfs and allow only nfs or check: %#v", parameter)
	}
	for name, want := range map[string]any{"context": "auto", "parallel": float64(4)} {
		parameter := manifest.ParameterByName(name)
		if parameter == nil || parameter.Default != want || workload.Env[strings.ToUpper(name)] != "${setting."+name+"}" {
			t.Fatalf("template setting %s must carry upstream's default %v: %#v", name, want, parameter)
		}
	}
}

func TestGLM1104TensorFoldTP4RejectsOtherIdentities(t *testing.T) {
	registry := NewRegistry(mustValidator(t))
	tp4 := glm1104TP4Source(t)
	compiler, _ := registry.LookupUpstream(tp4)
	tp2 := glm1104TensorFoldSource(t)
	tp2.CommitSHA = glm1104TP4Revision
	_, err := compiler.CompileRetained(context.Background(), tp2, glm1104TP4Fixture, nil)
	var packed *recipe.PackError
	if !errors.As(err, &packed) || packed.Code != "recipe.repository_layout_changed" {
		t.Fatalf("tp4 procedure compiled for the procedure-less identity: %v", err)
	}
	tp2Compiler, _ := registry.LookupUpstream(glm1104TensorFoldSource(t))
	if _, err := tp2Compiler.CompileRetained(context.Background(), tp4, glm1104TensorFoldFixture, nil); !errors.As(err, &packed) || packed.Code != "recipe.repository_layout_changed" {
		t.Fatalf("tp2 procedure compiled for the tp4 identity: %v", err)
	}
}

func TestGLM1104TensorFoldTP4RejectsBrokenAuthoredLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		edits      [][2]string
	}{
		{"switch launcher disconnected", "start-tp4.sh", [][2]string{{`exec "$(dirname -- "$(readlink -f -- "$0")")/start-tp4-switchless.sh" "$@"`, `echo start-tp4-switchless.sh`}}},
		{"local array not executed", "start-tp4-switchless.sh", [][2]string{{`"${cmd[@]}" >/dev/null ||`, `"${unrelated[@]}" >/dev/null ||`}}},
		{"remote launch disconnected", "start-tp4-switchless.sh", [][2]string{{`wssh_n "$i" "${wcmd[@]}" >/dev/null`, `echo "$i" "${wcmd[@]}" >/dev/null`}}},
		{"ranked transport removed", "scripts/tp4.sh", [][2]string{{`ssh $SSH_OPTS -- "$(wtarget "$i")" "$remote"`, `echo $SSH_OPTS -- "$(wtarget "$i")" "$remote"`}}},
		{"remote teardown removed", "stop-tp4.sh", [][2]string{{`wssh_n "$i" docker`, `echo docker`}}},
		{"literal file no longer read", "scripts/config.sh", [][2]string{{`done < "$REPO_ROOT/.env"`, `done < /dev/null`}}},
		{"bound endpoint overwritten", "scripts/config.sh", [][2]string{{`PORT="${PORT:-8020}"`, `PORT=9999`}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := glm1104TP4Source(t)
			compiler, _ := NewRegistry(mustValidator(t)).LookupUpstream(source)
			reader := func(name string) ([]byte, error) {
				content, err := glm1104TP4Fixture(name)
				if err == nil && name == tc.file {
					for _, edit := range tc.edits {
						if !strings.Contains(string(content), edit[0]) {
							t.Fatalf("fixture lacks mutation target %q", edit[0])
						}
						content = []byte(strings.ReplaceAll(string(content), edit[0], edit[1]))
					}
				}
				return content, err
			}
			_, err := compiler.CompileRetained(context.Background(), source, reader, nil)
			var packed *recipe.PackError
			if !errors.As(err, &packed) || packed.Code != "recipe.repository_layout_changed" {
				t.Fatalf("broken authored lifecycle was not rejected: %v", err)
			}
		})
	}
}

// Bash expands an associative-array subscript as a word; the static parser
// must accept it without moving any byte offset of the original source.
func TestParseShellAcceptsWordSubscripts(t *testing.T) {
	content := []byte("declare -A TOWARD\nlog \"${TOWARD[$r $a]:-?}\"\nx=${TOWARD[$r $(( (r + 3) % 4 ))]:-}\ny=$PORT\n")
	file, err := parseShell(content, "word-subscripts.sh")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	syntax.Walk(file, func(node syntax.Node) bool {
		if p, ok := node.(*syntax.ParamExp); ok && p.Param.Value == "PORT" {
			found = string(content[p.Pos().Offset():p.End().Offset()]) == "$PORT"
		}
		return true
	})
	if !found {
		t.Fatal("parsed positions no longer address the original bytes")
	}
	if _, err := parseShell([]byte("x=${A[$r\n"), "broken.sh"); err == nil {
		t.Fatal("an unterminated subscript was accepted")
	}
}
