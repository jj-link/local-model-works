package repositorycompiler

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// The single-node source invokes Docker directly, unlike the ranked array/SSH
// procedure. Prove its actual listener and serving arguments, not the separate
// parser-check container or an unrelated reference to HOST/PORT in a URL.
// With forwarded entrypoint arguments, also prove they reach the option array.
// The installed 20e15e41 revision and the b956dba8 update both compile: the
// update inserts an optional reviewed CMD_PREFIX word before tensorfold-native.
func verifySingleTensorFoldLaunch(name string, forwarded bool, readSource func(string) ([]byte, error)) error {
	content, err := readSource(strings.TrimPrefix(name, "./"))
	if err != nil {
		return layoutError(name, err)
	}
	file, err := parseShell(content, name)
	if err != nil {
		return layoutError(name, err)
	}
	arguments, forwards := false, false
	// The native-engine source keeps --name beside the endpoint, forwards the
	// entrypoint's arguments through USER_ARGS and runs Docker from an array.
	// The b956dba8 update may add one reviewed CMD_PREFIX word before the
	// serving command; every assignment to it must be one of the reviewed forms.
	native, userForwards, snapshot, model := false, false, false, false
	prefix := cmdPrefixReviewed(file)
	launches := map[string]bool{}
	for _, stmt := range file.Stmts {
		call, ok := stmt.Cmd.(*syntax.CallExpr)
		if !ok {
			continue
		}
		if len(call.Args) > 0 && call.Args[0].Lit() == "unset" {
			for _, word := range call.Args[1:] {
				name, literal := constantWord(word)
				if !literal {
					continue
				}
				name, _, _ = strings.Cut(name, "[")
				switch name {
				case "SERVE_ARGS":
					arguments, forwards, native = false, false, false
				case "USER_ARGS":
					userForwards = false
				case "sub":
					snapshot = false
				case "MODEL_ARG":
					model = false
				}
				delete(launches, name)
			}
		}
		if len(call.Args) == 1 && arrayExpansion(call.Args[0]) && launches[simpleExpansion(call.Args[0]).Param.Value] {
			return nil
		}
		for _, assignment := range call.Assigns {
			if assignment.Name == nil {
				continue
			}
			switch assignment.Name.Value {
			case "SERVE_ARGS":
			case "USER_ARGS":
				// USER_ARGS=("$@") is the only reviewed content of that array.
				userForwards = !assignment.Append && assignment.Index == nil && assignment.Array != nil &&
					len(assignment.Array.Elems) == 1 && forwardedPosition(assignment.Array.Elems[0].Value) == 1
				continue
			case "sub":
				snapshot = !assignment.Append && assignment.Index == nil && modelSnapshotCall(assignment.Value)
				continue
			case "MODEL_ARG":
				// The served folder is the prepared snapshot under the mounted cache.
				model = snapshot && !assignment.Append && assignment.Index == nil && onlyExpands(assignment.Value, "sub")
				continue
			default:
				delete(launches, assignment.Name.Value)
				if !assignment.Append && assignment.Index == nil && assignment.Array != nil {
					words := make([]*syntax.Word, 0, len(assignment.Array.Elems))
					for _, elem := range assignment.Array.Elems {
						words = append(words, elem.Value)
					}
					if native && userForwards && model && nativeTensorFoldLaunch(words, prefix) {
						launches[assignment.Name.Value] = true
					}
				}
				continue
			}
			if assignment.Append && assignment.Index == nil {
				// SERVE_ARGS+=("$@") appends the entrypoint's own arguments last.
				if assignment.Array != nil && len(assignment.Array.Elems) == 1 && forwardedPosition(assignment.Array.Elems[0].Value) == 1 {
					forwards = arguments
				}
				continue
			}
			arguments, forwards, native = false, false, false
			if assignment.Array != nil && len(assignment.Array.Elems) >= 6 {
				words := assignment.Array.Elems
				arguments = words[0].Value.Lit() == "--name" && simpleVariable(words[1].Value) == "SERVED_NAME" &&
					words[2].Value.Lit() == "--parallel" && simpleVariable(words[3].Value) == "PARALLEL" &&
					words[4].Value.Lit() == "--context" && simpleVariable(words[5].Value) == "CONTEXT"
			}
			if assignment.Index == nil && assignment.Array != nil && len(assignment.Array.Elems) >= 4 {
				words := assignment.Array.Elems
				native = words[0].Value.Lit() == "--context" && simpleVariable(words[1].Value) == "CONTEXT" &&
					words[2].Value.Lit() == "--parallel" && simpleVariable(words[3].Value) == "PARALLEL"
			}
		}
		if len(call.Args) < 3 || call.Args[0].Lit() != "docker" || call.Args[1].Lit() != "run" {
			continue
		}
		named := false
		for i := 2; i+1 < len(call.Args); i++ {
			if call.Args[i].Lit() == "--name" && simpleVariable(call.Args[i+1]) == "CONTAINER_NAME" {
				named = true
			}
		}
		if !named {
			continue
		}
		// This exact direct suffix couples the named container, selected image,
		// original model, fixed endpoint and the source-owned option array.
		args := call.Args
		if len(args) >= 9 {
			args = args[len(args)-9:]
			p := simpleExpansion(args[8])
			if arguments && (forwards || !forwarded) && simpleVariable(args[0]) == "IMAGE" && args[1].Lit() == "tensorfold" && args[2].Lit() == "serve" &&
				simpleVariable(args[3]) == "MODEL_ID" && args[4].Lit() == "--host" && simpleVariable(args[5]) == "HOST" &&
				args[6].Lit() == "--port" && simpleVariable(args[7]) == "PORT" &&
				p != nil && p.Param.Value == "SERVE_ARGS" && arrayExpansion(args[8]) {
				return nil
			}
		}
	}
	return layoutError(name, fmt.Errorf("authored single-node TensorFold launch no longer couples its named container, endpoint and serving settings"))
}

// nativeTensorFoldLaunch recognizes the Docker command the native-engine source
// builds as an array: the named container, selected image, optionally the
// reviewed CMD_PREFIX wrapper, the prepared snapshot, model alias, fixed
// endpoint, then the source-owned and forwarded options.
func nativeTensorFoldLaunch(words []*syntax.Word, prefix bool) bool {
	if len(words) < 15 || words[0].Lit() != "docker" || words[1].Lit() != "run" {
		return false
	}
	args := words[len(words)-11:]
	p, u := simpleExpansion(args[9]), simpleExpansion(args[10])
	if !(args[0].Lit() == "tensorfold-native" && args[1].Lit() == "serve" &&
		simpleVariable(args[2]) == "MODEL_ARG" && args[3].Lit() == "--name" && simpleVariable(args[4]) == "SERVED_NAME" &&
		args[5].Lit() == "--host" && simpleVariable(args[6]) == "HOST" && args[7].Lit() == "--port" && simpleVariable(args[8]) == "PORT" &&
		p != nil && p.Param.Value == "SERVE_ARGS" && arrayExpansion(args[9]) &&
		u != nil && u.Param.Value == "USER_ARGS" && arrayExpansion(args[10])) {
		return false
	}
	// The word before tensorfold-native is the selected image, or the update's
	// optional reviewed CMD_PREFIX wrapper with the image before it.
	offset := 12
	switch {
	case simpleVariable(words[len(words)-12]) == "IMAGE":
	case cmdPrefixExpansion(words[len(words)-12]) && simpleVariable(words[len(words)-13]) == "IMAGE" && prefix:
		// The update's VIDEO=1 wrapper: only a source that assigns CMD_PREFIX
		// one of the reviewed values may place it before the serving command.
		offset = 13
	default:
		return false
	}
	named := false
	for i := 2; i+1 < len(words)-offset; i++ {
		if words[i].Lit() == "--name" && simpleVariable(words[i+1]) == "CONTAINER_NAME" {
			named = true
		}
	}
	return named
}

// qwenTensorFoldVideoPrefix is b956dba8's only non-empty CMD_PREFIX value: it
// puts the image's libtfvideo.so on the loader's path and runs the reviewed
// serving command unchanged. VIDEO=0 keeps the empty default.
const qwenTensorFoldVideoPrefix = `export LD_LIBRARY_PATH="${LD_LIBRARY_PATH:+$LD_LIBRARY_PATH:}/opt/tensorfold/libexec/tfvideo"; exec "$@"`

// cmdPrefixReviewed reports whether every CMD_PREFIX assignment in the file is
// one of the two reviewed values, and at least one exists. The assignment can
// sit inside a conditional command, so this walks the whole file; an unreviewed
// value could wrap the reviewed launch in arbitrary commands.
func cmdPrefixReviewed(file *syntax.File) bool {
	assignments := 0
	reviewed := true
	syntax.Walk(file, func(node syntax.Node) bool {
		call, ok := node.(*syntax.CallExpr)
		if !ok {
			return true
		}
		for _, assignment := range call.Assigns {
			if assignment.Name == nil || assignment.Name.Value != "CMD_PREFIX" {
				continue
			}
			assignments++
			if assignment.Append || assignment.Index != nil || assignment.Array == nil || !cmdPrefixValue(assignment.Array.Elems) {
				reviewed = false
			}
		}
		return true
	})
	return reviewed && assignments > 0
}

// cmdPrefixValue accepts the empty array and the exact video wrapper words.
func cmdPrefixValue(elems []*syntax.ArrayElem) bool {
	if len(elems) == 0 {
		return true
	}
	if len(elems) != 4 {
		return false
	}
	values := make([]string, len(elems))
	for i, elem := range elems {
		value, ok := constantWord(elem.Value)
		if !ok {
			return false
		}
		values[i] = value
	}
	return values[0] == "sh" && values[1] == "-c" && values[2] == qwenTensorFoldVideoPrefix && values[3] == "tfvideo"
}

// cmdPrefixExpansion recognizes the authored conditional expansion of that
// array, `${CMD_PREFIX[@]+"${CMD_PREFIX[@]}"}`, by its parsed syntax.
func cmdPrefixExpansion(word *syntax.Word) bool {
	if word == nil {
		return false
	}
	var canonical bytes.Buffer
	if err := syntax.NewPrinter().Print(&canonical, word); err != nil {
		return false
	}
	return canonical.String() == `${CMD_PREFIX[@]+"${CMD_PREFIX[@]}"}`
}

// modelSnapshotCall reports whether word is exactly $(model_sub), the source's
// own lookup of the prepared checkpoint folder.
func modelSnapshotCall(word *syntax.Word) bool {
	if word == nil || len(word.Parts) != 1 {
		return false
	}
	subst, ok := word.Parts[0].(*syntax.CmdSubst)
	if !ok || len(subst.Stmts) != 1 {
		return false
	}
	call, ok := subst.Stmts[0].Cmd.(*syntax.CallExpr)
	return ok && len(call.Assigns) == 0 && len(call.Args) == 1 && call.Args[0].Lit() == "model_sub"
}

// onlyExpands reports whether word expands exactly one variable, name, once and
// plainly, among literal text.
func onlyExpands(word *syntax.Word, name string) bool {
	if word == nil {
		return false
	}
	count, plain := 0, true
	syntax.Walk(word, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.ParamExp:
			count++
			if n.Param == nil || n.Param.Value != name || n.Exp != nil || n.Index != nil || n.Excl || n.Length || n.Slice != nil || n.Repl != nil {
				plain = false
			}
		case *syntax.CmdSubst, *syntax.ArithmExp, *syntax.ProcSubst, *syntax.ExtGlob, *syntax.BraceExp:
			plain = false
		}
		return true
	})
	return plain && count == 1
}

// Only reviewed serving options may follow the entrypoint, each with a literal
// value; anything else would reach tensorfold serve unreviewed.
func verifyTensorFoldServeArguments(name string, args []string) error {
	for i := 0; i < len(args); i += 2 {
		if args[i] != "--max-tokens" || i+1 >= len(args) {
			return layoutError(name, fmt.Errorf("serving argument %q is not a supported TensorFold option", args[i]))
		}
		if value, err := strconv.Atoi(args[i+1]); err != nil || value < 1 {
			return layoutError(name, fmt.Errorf("--max-tokens requires a positive integer, got %q", args[i+1]))
		}
	}
	return nil
}
