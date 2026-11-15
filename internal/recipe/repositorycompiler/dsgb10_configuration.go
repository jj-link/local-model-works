package repositorycompiler

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jj-link/local-model-works/internal/recipe"
	"github.com/jj-link/local-model-works/internal/sourceconfig"
	"mvdan.cc/sh/v3/syntax"
)

// dsgb10WithoutKey is the reviewed adaptation of the DSGB10 service: LMW's
// readiness probe and OpenAI-compatible clients send no API key, so upstream's
// two key-file checks in check() and dsfront's --api-key-file argument pair in
// start_front() are deleted. An empty JSON argv template removes exactly those
// parsed words; any other change to them rejects the source.
func (c *configurationCollector) dsgb10WithoutKey(file *syntax.File, content []byte, source string) error {
	var checks []*syntax.Stmt
	var flag [][2]*syntax.Word
	for _, stmt := range file.Stmts {
		fn, ok := stmt.Cmd.(*syntax.FuncDecl)
		if !ok {
			continue
		}
		switch fn.Name.Value {
		case "check":
			block, ok := fn.Body.Cmd.(*syntax.Block)
			if !ok {
				continue
			}
			for _, statement := range block.Stmts {
				if keyFileGuard(statement) {
					checks = append(checks, statement)
				}
			}
		case "start_front":
			syntax.Walk(fn.Body, func(node syntax.Node) bool {
				call, ok := node.(*syntax.CallExpr)
				if !ok {
					return true
				}
				for i := 0; i+1 < len(call.Args); i++ {
					if call.Args[i].Lit() == "--api-key-file" && simpleVariable(call.Args[i+1]) == "KEY" {
						flag = append(flag, [2]*syntax.Word{call.Args[i], call.Args[i+1]})
					}
				}
				return true
			})
		}
	}
	if len(checks) != 2 || len(flag) != 1 {
		return fmt.Errorf("authored API-key requirement changed: found %d key-file checks and %d --api-key-file arguments, want 2 and 1", len(checks), len(flag))
	}
	configuration := c.configurationFile(content, source)
	remove := func(start, end syntax.Pos) {
		configuration.Edits = append(configuration.Edits, sourceconfig.Edit{Start: int(start.Offset()), End: int(end.Offset()), Template: "[]", Format: "argv"})
	}
	for _, check := range checks {
		remove(check.Pos(), check.End())
	}
	remove(flag[0][0].Pos(), flag[0][1].End())
	// The edits remove every consumer of the key file, so its inferred input
	// would be a setting with no effect.
	if c.workload.Env["DSGB10_KEY_FILE"] == "${setting.dsgb10_key_file}" {
		delete(c.workload.Env, "DSGB10_KEY_FILE")
		c.manifest.Parameters = slices.DeleteFunc(c.manifest.Parameters, func(p recipe.Parameter) bool { return p.Name == "dsgb10_key_file" })
	}
	return nil
}

// DSGB10 front-end files the live token counter edits.
const (
	dsgb10GateSource   = "frontend/src/gate.rs"
	dsgb10ServerSource = "frontend/src/server.rs"
)

// dsgb10GateCounter is inserted before gate.rs's State: the process-wide count
// of streamed tokens, the last 5 seconds of them, and the rate over those.
const dsgb10GateCounter = `/// LMW: tokens the engine streamed since the start, for live serving telemetry.
pub static GENERATED: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// LMW: (time, tokens) of what the engine streamed in the last 5 s, for /metrics.
static RECENT: std::sync::Mutex<std::collections::VecDeque<(Instant, u64)>> =
    std::sync::Mutex::new(std::collections::VecDeque::new());
const RECENT_WINDOW: Duration = Duration::from_secs(5);

/// LMW: counts n tokens the engine streamed.
pub fn record_tokens(n: u64) {
    GENERATED.fetch_add(n, std::sync::atomic::Ordering::Relaxed);
    let now = Instant::now();
    let mut recent = RECENT.lock().unwrap();
    recent.push_back((now, n));
    while recent.front().is_some_and(|&(t, _)| now.duration_since(t) > RECENT_WINDOW) {
        recent.pop_front();
    }
}

/// LMW: tokens the engine streamed per second over the last 5 s.
pub fn tokens_per_second() -> f64 {
    let now = Instant::now();
    let mut recent = RECENT.lock().unwrap();
    while recent.front().is_some_and(|&(t, _)| now.duration_since(t) > RECENT_WINDOW) {
        recent.pop_front();
    }
    recent.iter().map(|&(_, n)| n).sum::<u64>() as f64 / RECENT_WINDOW.as_secs_f64()
}

`

// dsgb10MetricsRoute is inserted before server.rs's health handler.
const dsgb10MetricsRoute = `/// LMW: Prometheus text for readers outside LMW.
async fn metrics(State(app): State<Arc<App>>) -> String {
    format!(
        "# HELP dsgb10:generation_tokens_per_second Tokens the engine streamed per second over the last 5 s.\n# TYPE dsgb10:generation_tokens_per_second gauge\ndsgb10:generation_tokens_per_second {:.3}\n# HELP dsgb10:requests_running Requests in progress: past the gate, not yet finished.\n# TYPE dsgb10:requests_running gauge\ndsgb10:requests_running {}\n",
        crate::gate::tokens_per_second(),
        app.gate.in_flight()
    )
}

`

// dsgb10GateInFlight is inserted before Gate::status: the in-flight count.
const dsgb10GateInFlight = `    /// LMW: requests in progress, for /metrics.
    pub fn in_flight(&self) -> u32 {
        self.st.lock().unwrap().in_flight
    }

`

// dsgb10TokenCounter is the reviewed live-telemetry adaptation of dsfront. The
// engine logs a request only when it finishes, so LMW counts the tokens the
// engine streams where dsfront receives them. The total is appended to the
// admin socket's status line as "generated N", which the coordinator's agent
// reads every second; the rate over the last 5 seconds is served on
// GET /metrics as dsgb10:generation_tokens_per_second, with the gate's live
// in-flight count as dsgb10:requests_running, for readers outside LMW.
// Every anchor must occur exactly once in the pinned file, or the source is
// rejected; the edits only insert text.
func (c *configurationCollector) dsgb10TokenCounter(readSource func(string) ([]byte, error)) error {
	type insertion struct{ anchor, after, text string }
	for _, file := range []struct {
		path  string
		edits []insertion
	}{
		{dsgb10GateSource, []insertion{
			{"\nstruct State {", "\n", dsgb10GateCounter},
			{`refused {}",`, `refused {}`, ` generated {}`},
			{"            s.refused\n        )", "            s.refused", ",\n            GENERATED.load(std::sync::atomic::Ordering::Relaxed)"},
			{"\n    pub fn status(&self, connected: bool) -> String {", "\n", dsgb10GateInFlight},
		}},
		{dsgb10ServerSource, []insertion{
			{"\nasync fn health(", "\n", dsgb10MetricsRoute},
			{`.route("/health", get(health))`, `.route("/health", get(health))`, "\n        .route(\"/metrics\", get(metrics))"},
			{"EngineEvent::Tokens(t) => {\n", "EngineEvent::Tokens(t) => {\n", "                    crate::gate::record_tokens(t.ids.len() as u64);\n"},
		}},
	} {
		content, err := readSource(file.path)
		if err != nil {
			return layoutError(file.path, err)
		}
		configuration := c.configurationFile(content, file.path)
		for _, edit := range file.edits {
			if count := strings.Count(string(content), edit.anchor); count != 1 {
				return layoutError(file.path, fmt.Errorf("live token counter anchor %q occurs %d times, want 1", edit.anchor, count))
			}
			at := strings.Index(string(content), edit.anchor) + len(edit.after)
			configuration.Edits = append(configuration.Edits, sourceconfig.Edit{Start: at, End: at, Template: edit.text, Format: "literal"})
		}
	}
	return nil
}

// dsgb10ServeSource is the DSGB10 engine's request scheduler.
const dsgb10ServeSource = "engine/server/serve.cpp"

// The batch callback's pause rule, as pinned and as reviewed. Upstream pauses
// a decoding batch for a request that ends only while another request waits,
// and a request's end reaches its client only when the batch returns, so a
// short reply waits for the longest one in its batch. The reviewed rule also
// pauses when a request ends, so its end is sent at once and the others resume
// in a new batch.
const (
	dsgb10PauseRule         = `if (!(ctl & kCtlPause) && (io_.submit_waiting() || !wait_.empty()) && (ends || admissible()))`
	dsgb10ReviewedPauseRule = `if (!(ctl & kCtlPause) && (ends || ((io_.submit_waiting() || !wait_.empty()) && admissible())))`
	dsgb10PauseNote         = "      // LMW: a request that ends pauses the batch, so its end is sent now, not when the batch ends.\n"
)

// dsgb10PauseOnEnd applies the reviewed pause rule. The pinned rule must occur
// exactly once, or the source is rejected.
func (c *configurationCollector) dsgb10PauseOnEnd(readSource func(string) ([]byte, error)) error {
	content, err := readSource(dsgb10ServeSource)
	if err != nil {
		return layoutError(dsgb10ServeSource, err)
	}
	anchor := "      " + dsgb10PauseRule
	if count := strings.Count(string(content), anchor); count != 1 {
		return layoutError(dsgb10ServeSource, fmt.Errorf("batch pause rule occurs %d times, want 1", count))
	}
	line := strings.Index(string(content), anchor)
	rule := line + len("      ")
	configuration := c.configurationFile(content, dsgb10ServeSource)
	configuration.Edits = append(configuration.Edits,
		sourceconfig.Edit{Start: line, End: line, Template: dsgb10PauseNote, Format: "literal"},
		sourceconfig.Edit{Start: rule, End: rule + len(dsgb10PauseRule), Template: dsgb10ReviewedPauseRule, Format: "literal"},
	)
	return nil
}

// dsgb10NonStreaming is upstream's non-streaming answer: the whole object is
// written once generation ends, so the server never learns that a client went
// away and keeps decoding for it, holding a session slot until the end.
const dsgb10NonStreaming = `    // non-streaming
    let (mut reasoning, mut content, mut calls) = (String::new(), String::new(), Vec::new());
    let mut out = Vec::new();
    let (finish, usage) = loop {
        let end = gen.next(&mut out).await;
        for d in out.drain(..) {
            match d {
                Delta::Reasoning(s) => reasoning.push_str(&s),
                Delta::Content(s) => content.push_str(&s),
                Delta::ToolCall(_, name, args) => calls.push(tool_call_json(app.cfg.encoding, None, app.random_hex(24), &name, args)),
            }
        }
        match end {
            None => continue,
            Some(Ok(x)) => break x,
            Some(Err(e)) => return error(StatusCode::INTERNAL_SERVER_ERROR, "server_error", e),
        }
    };
    let mut message = json!({"role": "assistant",
        "content": if content.is_empty() && !calls.is_empty() { Value::Null } else { json!(content) }});
    if p.mode == ThinkingMode::Thinking {
        message["reasoning_content"] = json!(reasoning);
    }
    if !calls.is_empty() {
        message["tool_calls"] = Value::Array(calls);
    }
    let body = json!({"id": id, "object": "chat.completion", "created": created, "model": model,
        "choices": [{"index": 0, "message": message, "logprobs": null, "finish_reason": finish.as_str()}],
        "usage": usage.json()});
    (StatusCode::OK, [("content-type", "application/json")], body.to_string()).into_response()
}
`

// dsgb10ReviewedNonStreaming writes the answer while it is computed: a space
// (JSON allows leading whitespace) every KEEP_ALIVE, then the object. A write to
// a client that went away fails, the task ends, and dropping gen cancels the
// request. Gen::next awaits only its event channel, so racing it with the timer
// loses no event. An error after generation starts is sent as an error object
// under the 200 already written.
const dsgb10ReviewedNonStreaming = `    // non-streaming
    // LMW: the answer is written while it is computed, a space (JSON allows leading whitespace) every
    // KEEP_ALIVE and then the object, so a client that went away is noticed at the next write and
    // dropping gen cancels its request instead of decoding for no one.
    let thinking = p.mode == ThinkingMode::Thinking;
    let (tx, rx) = mpsc::channel::<Result<Bytes, Infallible>>(4);
    tokio::spawn(async move {
        let (mut reasoning, mut content, mut calls) = (String::new(), String::new(), Vec::new());
        let mut out = Vec::new();
        let mut tick = tokio::time::interval_at(tokio::time::Instant::now() + KEEP_ALIVE, KEEP_ALIVE);
        let (finish, usage) = loop {
            let end = tokio::select! {
                end = gen.next(&mut out) => end,
                _ = tick.tick() => {
                    if tx.send(Ok(Bytes::from_static(b" "))).await.is_err() {
                        return; // client gone; dropping gen cancels the request
                    }
                    continue;
                }
            };
            for d in out.drain(..) {
                match d {
                    Delta::Reasoning(s) => reasoning.push_str(&s),
                    Delta::Content(s) => content.push_str(&s),
                    Delta::ToolCall(_, name, args) => calls.push(tool_call_json(app.cfg.encoding, None, app.random_hex(24), &name, args)),
                }
            }
            match end {
                None => continue,
                Some(Ok(x)) => break x,
                Some(Err(e)) => {
                    let body = json!({"error": {"message": e, "type": "server_error", "param": null, "code": 500}});
                    let _ = tx.send(Ok(Bytes::from(body.to_string()))).await;
                    return;
                }
            }
        };
        let mut message = json!({"role": "assistant",
            "content": if content.is_empty() && !calls.is_empty() { Value::Null } else { json!(content) }});
        if thinking {
            message["reasoning_content"] = json!(reasoning);
        }
        if !calls.is_empty() {
            message["tool_calls"] = Value::Array(calls);
        }
        let body = json!({"id": id, "object": "chat.completion", "created": created, "model": model,
            "choices": [{"index": 0, "message": message, "logprobs": null, "finish_reason": finish.as_str()}],
            "usage": usage.json()});
        let _ = tx.send(Ok(Bytes::from(body.to_string()))).await;
    });
    let body = axum::body::Body::from_stream(tokio_stream::wrappers::ReceiverStream::new(rx));
    (StatusCode::OK, [("content-type", "application/json")], body).into_response()
}
`

// dsgb10CancelOrphans replaces dsfront's non-streaming answer with the reviewed
// one. The pinned block must occur exactly once, or the source is rejected.
func (c *configurationCollector) dsgb10CancelOrphans(readSource func(string) ([]byte, error)) error {
	content, err := readSource(dsgb10ServerSource)
	if err != nil {
		return layoutError(dsgb10ServerSource, err)
	}
	if count := strings.Count(string(content), dsgb10NonStreaming); count != 1 {
		return layoutError(dsgb10ServerSource, fmt.Errorf("non-streaming answer occurs %d times, want 1", count))
	}
	at := strings.Index(string(content), dsgb10NonStreaming)
	configuration := c.configurationFile(content, dsgb10ServerSource)
	configuration.Edits = append(configuration.Edits, sourceconfig.Edit{
		Start: at, End: at + len(dsgb10NonStreaming), Template: dsgb10ReviewedNonStreaming, Format: "literal",
	})
	return nil
}

// dsgb10KeepNewestImages is inserted before server.rs's prepare. Agent clients
// send every earlier image again with each turn, so once a conversation holds
// more than vision::MAX_IMAGES images, upstream refuses every later request.
// The newest MAX_IMAGES image parts are kept and each older one becomes a text
// note. Upstream's own limit check after encoding stays as it is.
const dsgb10KeepNewestImages = `/// LMW: agent clients send every earlier image again with each turn, so a conversation with more than
/// vision::MAX_IMAGES images would be refused on every turn. The newest MAX_IMAGES image parts are kept;
/// each older one becomes a text note.
fn lmw_keep_newest_images(messages: &mut [Value]) {
    let is_image = |p: &Value| matches!(p.get("type").and_then(Value::as_str), Some("image_url" | "image"));
    let total: usize = messages
        .iter()
        .filter_map(|m| m.get("content").and_then(Value::as_array))
        .map(|parts| parts.iter().filter(|p| is_image(p)).count())
        .sum();
    let mut excess = total.saturating_sub(crate::vision::MAX_IMAGES);
    if excess == 0 {
        return;
    }
    let note = format!("[earlier image omitted: only the {} most recent images are sent]", crate::vision::MAX_IMAGES);
    for parts in messages.iter_mut().filter_map(|m| m.get_mut("content").and_then(Value::as_array_mut)) {
        for p in parts.iter_mut().filter(|p| is_image(p)).take(excess) {
            *p = json!({"type": "text", "text": note});
            excess -= 1;
        }
        if excess == 0 {
            break;
        }
    }
}

`

// dsgb10KeepNewestImagesCall runs it on the converted messages, before encoding.
const dsgb10KeepNewestImagesCall = "    lmw_keep_newest_images(&mut messages);\n"

// dsgb10ImageWindow inserts dsgb10KeepNewestImages and its call into
// server.rs's prepare. Each anchor must occur exactly once in the pinned file,
// or the source is rejected; the edits only insert text.
func (c *configurationCollector) dsgb10ImageWindow(readSource func(string) ([]byte, error)) error {
	content, err := readSource(dsgb10ServerSource)
	if err != nil {
		return layoutError(dsgb10ServerSource, err)
	}
	configuration := c.configurationFile(content, dsgb10ServerSource)
	for _, edit := range []struct{ anchor, after, text string }{
		{"\npub fn prepare(cfg: &ServerConfig, req: &Value) -> Result<Prepared, String> {", "\n", dsgb10KeepNewestImages},
		{"    messages.iter_mut().for_each(crate::encoding::neutralize_image_placeholder);\n", "    messages.iter_mut().for_each(crate::encoding::neutralize_image_placeholder);\n", dsgb10KeepNewestImagesCall},
	} {
		if count := strings.Count(string(content), edit.anchor); count != 1 {
			return layoutError(dsgb10ServerSource, fmt.Errorf("image window anchor %q occurs %d times, want 1", edit.anchor, count))
		}
		at := strings.Index(string(content), edit.anchor) + len(edit.after)
		configuration.Edits = append(configuration.Edits, sourceconfig.Edit{Start: at, End: at, Template: edit.text, Format: "literal"})
	}
	return nil
}

// keyFileGuard matches `[ <test of "$KEY"> ] || die ...`.
func keyFileGuard(stmt *syntax.Stmt) bool {
	or, ok := stmt.Cmd.(*syntax.BinaryCmd)
	if !ok || or.Op != syntax.OrStmt {
		return false
	}
	test, ok := or.X.Cmd.(*syntax.CallExpr)
	if !ok || len(test.Args) == 0 || test.Args[0].Lit() != "[" {
		return false
	}
	die, ok := or.Y.Cmd.(*syntax.CallExpr)
	if !ok || len(die.Args) == 0 || die.Args[0].Lit() != "die" {
		return false
	}
	key := false
	syntax.Walk(test, func(node syntax.Node) bool {
		if p, ok := node.(*syntax.ParamExp); ok && p.Param.Value == "KEY" {
			key = true
		}
		return !key
	})
	return key
}
