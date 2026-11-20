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

// dsgb10ServerLayout is one pinned shape of dsfront's server.rs and the
// reviewed edits that match it. A recipe update compiles the installed
// revision and the target with this compiler, so both shapes must compile.
type dsgb10ServerLayout struct {
	startImages          string
	startImagesReviewed  string
	nonStreamingReviewed string
	keepNewestImages     bool
}

// dsgb10ServerLayouts are the pinned shapes, newest first: 22a39ac2's rewritten
// vision path, then f2117916's 2.2.0 path.
var dsgb10ServerLayouts = []dsgb10ServerLayout{
	{dsgb10StartImages, dsgb10ReviewedStartImages, dsgb10ReviewedNonStreaming, false},
	{dsgb10StartImagesLegacy, dsgb10ReviewedStartImagesLegacy, dsgb10ReviewedNonStreamingLegacy, true},
}

// dsgb10ServerLayoutFor selects the one layout whose start_images occurs
// exactly once in content. A pinned shape that occurs more than once, or no
// shape at all, is a changed source and is rejected.
func dsgb10ServerLayoutFor(content []byte) (dsgb10ServerLayout, error) {
	for _, layout := range dsgb10ServerLayouts {
		switch count := strings.Count(string(content), layout.startImages); {
		case count == 1:
			return layout, nil
		case count > 1:
			return dsgb10ServerLayout{}, fmt.Errorf("image reuse block %q occurs %d times, want 1", firstLine(layout.startImages), count)
		}
	}
	return dsgb10ServerLayout{}, fmt.Errorf("image reuse block %q occurs 0 times, want 1", firstLine(dsgb10ServerLayouts[0].startImages))
}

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

// dsgb10EngineLayout is one pinned shape of serve.cpp's batch pause rule and
// the reviewed rule that replaces it. Upstream pauses a decoding batch for a
// request that ends only while another request waits, and a request's end
// reaches its client only when the batch returns, so a short reply waits for
// the longest one in its batch. The reviewed rule also pauses when a request
// ends, so its end is sent at once and the others resume in a new batch.
type dsgb10EngineLayout struct {
	pauseRule         string
	reviewedPauseRule string
	// halfOpenTuning releases the frontend's half-open client tuning (2.3.2).
	// 3a862a4f, where the installed 2.3.1 was compiled, and 79e83a74 have the
	// same frontend bytes; only the engine tells them apart, and the installed
	// revision's baseline compile must reproduce 2.3.1 without the new edits.
	halfOpenTuning bool
}

// dsgb10EngineLayouts are the pinned shapes, newest first. 147a984a added
// DSGB10_END_EARLY (default off; the recipe does not set it): with it on, an
// ended request's DONE is sent inside the run and `gone` counts those requests,
// so a later arrival pauses the run for their slots. With it off `gone` stays
// 0 and upstream's rule is the one before it: an end still reaches its client
// only when the run returns, so the reviewed rule is still needed. It keeps
// `gone` as upstream does for arrivals; with END_EARLY on it also pauses the
// batch at each end, after the DONE already went out.
var dsgb10EngineLayouts = []dsgb10EngineLayout{
	{
		`if (!(ctl & kCtlPause) && (io_.submit_waiting() || !wait_.empty()) && (ends || gone > 0 || admissible()))`,
		`if (!(ctl & kCtlPause) && (ends || ((io_.submit_waiting() || !wait_.empty()) && (gone > 0 || admissible()))))`,
		true,
	},
	{
		`if (!(ctl & kCtlPause) && (io_.submit_waiting() || !wait_.empty()) && (ends || admissible()))`,
		`if (!(ctl & kCtlPause) && (ends || ((io_.submit_waiting() || !wait_.empty()) && admissible())))`,
		false,
	},
}

const dsgb10PauseNote = "      // LMW: a request that ends pauses the batch, so its end is sent now, not when the batch ends.\n"

// dsgb10EngineLayoutFor selects the one engine layout whose pause rule occurs
// exactly once in serve.cpp at its indentation; anything else rejects the
// source.
func dsgb10EngineLayoutFor(content []byte) (dsgb10EngineLayout, int, error) {
	for _, layout := range dsgb10EngineLayouts {
		anchor := "      " + layout.pauseRule
		switch count := strings.Count(string(content), anchor); {
		case count == 1:
			return layout, strings.Index(string(content), anchor), nil
		case count > 1:
			return dsgb10EngineLayout{}, 0, fmt.Errorf("batch pause rule occurs %d times, want 1", count)
		}
	}
	return dsgb10EngineLayout{}, 0, fmt.Errorf("batch pause rule occurs 0 times, want 1")
}

// dsgb10PauseOnEnd applies the reviewed pause rule of the engine's layout.
func (c *configurationCollector) dsgb10PauseOnEnd(readSource func(string) ([]byte, error)) error {
	content, err := readSource(dsgb10ServeSource)
	if err != nil {
		return layoutError(dsgb10ServeSource, err)
	}
	layout, line, err := dsgb10EngineLayoutFor(content)
	if err != nil {
		return layoutError(dsgb10ServeSource, err)
	}
	rule := line + len("      ")
	configuration := c.configurationFile(content, dsgb10ServeSource)
	configuration.Edits = append(configuration.Edits,
		sourceconfig.Edit{Start: line, End: line, Template: dsgb10PauseNote, Format: "literal"},
		sourceconfig.Edit{Start: rule, End: rule + len(layout.pauseRule), Template: layout.reviewedPauseRule, Format: "literal"},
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
    // LMW: upstream's image-row budget is released when Prepared drops; this handler returns before the
    // answer ends, so the task holds it until then.
    let held = p.rows_held.take();
    let (tx, rx) = mpsc::channel::<Result<Bytes, Infallible>>(4);
    tokio::spawn(async move {
        let _held = held;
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
// one that matches the pinned server.rs layout. The pinned block must occur
// exactly once, or the source is rejected.
func (c *configurationCollector) dsgb10CancelOrphans(readSource func(string) ([]byte, error)) error {
	content, err := readSource(dsgb10ServerSource)
	if err != nil {
		return layoutError(dsgb10ServerSource, err)
	}
	layout, err := dsgb10ServerLayoutFor(content)
	if err != nil {
		return layoutError(dsgb10ServerSource, err)
	}
	if count := strings.Count(string(content), dsgb10NonStreaming); count != 1 {
		return layoutError(dsgb10ServerSource, fmt.Errorf("non-streaming answer occurs %d times, want 1", count))
	}
	at := strings.Index(string(content), dsgb10NonStreaming)
	configuration := c.configurationFile(content, dsgb10ServerSource)
	configuration.Edits = append(configuration.Edits, sourceconfig.Edit{
		Start: at, End: at + len(dsgb10NonStreaming), Template: layout.nonStreamingReviewed, Format: "literal",
	})
	return nil
}

// dsgb10ImageWindow inserts the newest-images trim into the 2.2.0 layout, which
// upstream limited to 16 images. The 22a39ac2 layout needs no trim: upstream
// accepts 100 images and enforces its own 40,000-row cap.
func (c *configurationCollector) dsgb10ImageWindow(readSource func(string) ([]byte, error)) error {
	content, err := readSource(dsgb10ServerSource)
	if err != nil {
		return layoutError(dsgb10ServerSource, err)
	}
	layout, err := dsgb10ServerLayoutFor(content)
	if err != nil {
		return layoutError(dsgb10ServerSource, err)
	}
	if !layout.keepNewestImages {
		return nil
	}
	return c.dsgb10ImageWindowLegacy(readSource)
}

// dsgb10SessionSource is dsfront's session table, which matches a request to
// the session it continues.
const dsgb10SessionSource = "frontend/src/session.rs"

const dsgb10SessionImages = `    t_used: u64,
    /// LMW: its text's images, one per image placeholder in order (empty: a text session), and those
    /// of the request in flight on it, which finish makes its own.
    images: Vec<ImageKey>,
    next_images: Vec<ImageKey>,
}

/// LMW: an image of a prompt, by the encoder's hash of its bytes and its span's rows. Two prompts share
/// an image only when both match; hash 0 is unknown and matches nothing.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub struct ImageKey {
    pub hash: u64,
    pub rows: u32,
}

pub struct Plan {
`

const dsgb10SessionImageFns = `/// LMW: shared, the bytes a prompt's text has in common with a session's text, cut at the first image
/// placeholder whose image is not the session's. The texts are the same up to shared, so their
/// placeholders there pair up in order.
fn image_prefix(text: &str, images: &[ImageKey], theirs: &[ImageKey], shared: usize) -> usize {
    if images.is_empty() && theirs.is_empty() {
        return shared; // neither text has an image placeholder (request text is neutralized)
    }
    let mut end = shared;
    while !text.is_char_boundary(end) {
        end -= 1;
    }
    for (k, (i, _)) in text[..end].match_indices(crate::encoding::IMAGE_PLACEHOLDER).enumerate() {
        match (images.get(k), theirs.get(k)) {
            (Some(a), Some(t)) if a == t && a.hash != 0 => {}
            _ => return i,
        }
    }
    shared
}

/// LMW: prompt ids as the engine was sent them, each image's span of placeholder ids folded back into
/// one placeholder id; None when they do not hold the images' spans.
fn fold_images(ids: &[u32], images: &[ImageKey]) -> Option<Vec<u32>> {
    let ph = crate::vision::IMAGE_TOKEN_ID;
    let mut out = Vec::with_capacity(ids.len());
    let (mut i, mut k) = (0, 0);
    while i < ids.len() {
        if ids[i] != ph {
            out.push(ids[i]);
            i += 1;
            continue;
        }
        let rows = images.get(k)?.rows as usize;
        if rows == 0 || i + rows > ids.len() || ids[i..i + rows].iter().any(|&t| t != ph) {
            return None;
        }
        out.push(ph);
        i += rows;
        k += 1;
    }
    (k == images.len()).then_some(out)
}

fn unix_now() -> u64 {
`

const dsgb10SessionPlan = `    pub fn plan(&mut self, text: &str, tok: &Tokenizer, threads: usize) -> (Plan, Vec<u64>) {
        self.plan_with_images(text, &[], tok, threads)
    }

    /// LMW: plan for a prompt with images, one per image placeholder in order. A session's text counts
    /// as shared only up to the first placeholder whose image differs. The plan's ids hold one
    /// placeholder id per image.
    pub fn plan_with_images(&mut self, text: &str, images: &[ImageKey], tok: &Tokenizer, threads: usize) -> (Plan, Vec<u64>) {
        self.clock += 1;
        let mut top: Option<(u64, usize)> = None;
        for (&id, s) in &self.sessions {
            let n = image_prefix(text, images, &s.images, common_prefix(text.as_bytes(), s.text.as_bytes()));
`

const dsgb10SessionFinish = `    pub fn finish(&mut self, session_id: u64, prompt_text: &str, prompt_ids: &[u32], generated: &[u32], tok: &Tokenizer) {
        // LMW: a prompt with images went to the engine with each placeholder expanded into its span
        let images = match self.sessions.get_mut(&session_id) {
            Some(s) => std::mem::take(&mut s.next_images),
            None => return,
        };
        let folded = if images.is_empty() { None } else { fold_images(prompt_ids, &images) };
        if !images.is_empty() && folded.is_none() {
            self.sessions.remove(&session_id);
            return;
        }
        let prompt_ids = folded.as_deref().unwrap_or(prompt_ids);
        let Some(s) = self.sessions.get_mut(&session_id) else { return };
`

// dsgb10StartImages is upstream's start of a request with images: a session
// of its own that the engine frees at its end and the session table never sees.
const dsgb10StartImages = `/// A request with images (docs/vision.md): its images through the encoder, the placeholders expanded into
/// their spans, and a session of its own that the engine frees at the end (no KEEP) and the text table
/// never sees, so text requests' prefix reuse is untouched.
async fn start_images(app: &Arc<App>, p: &Prepared, pass: Pass, info: crate::protocol::HelloEngine) -> Result<Gen, ApiError> {
    let bad = |msg: String| ApiError(StatusCode::BAD_REQUEST, "invalid_request_error".into(), msg);
    let Some(addr) = app.cfg.vision_addr.clone() else {
        return Err(bad("image, audio and video input are not supported".into()));
    };
    // Each URL fetch can take 20 s; allow a full 100-image request to finish encoding.
    let image_timeout = Duration::from_secs(90 + 20 * p.images.len().saturating_sub(1) as u64);
    let enc = crate::vision::encode(&addr, &p.images, image_timeout, app.cfg.max_image_rows).await.map_err(|e| {
        if crate::vision::is_request_error(&e) { bad(e) } else { ApiError(StatusCode::SERVICE_UNAVAILABLE, "server_error".into(), e) }
    })?;
    let ids = {
        let (app2, text) = (app.clone(), p.prompt.clone());
        tokio::task::spawn_blocking(move || app2.tok.encode_parallel(&text, app2.cfg.tokenize_threads))
            .await
            .map_err(|e| ApiError(StatusCode::INTERNAL_SERVER_ERROR, "server_error".into(), e.to_string()))?
    };
    let (ids, starts) = crate::vision::expand(&ids, &enc.rows).map_err(bad)?;
    let (n_images, n_rows, encoder_ms) = (enc.rows.len(), enc.rows.iter().sum::<u32>(), enc.ms);
    // the encoder has said what the images really take: hold that, not the estimate
    if let Some(held) = &p.rows_held {
        held.shrink_to(n_rows as usize);
    }
    let ctx = info.max_context as usize;
    if ids.len() >= ctx {
        return Err(bad(format!("the prompt is {} tokens with its images; the context window is {ctx}", ids.len())));
    }
    let max_new = (p.max_tokens as usize).min(ctx - ids.len()) as u32;
    let mut stop_ids = p.stop_ids.clone();
    if !p.ignore_eos {
        stop_ids.push(info.eos_id);
    }
    let session_id = (1u64 << 63) | u64::from_str_radix(&app.random_hex(15), 16).unwrap_or(1);
    let submit = Submit {
        req_id: 0,
        session_id,
        base_session_id: 0,
        seed: p.seed.unwrap_or(0),
        temperature: p.temperature,
        top_p: p.top_p,
        top_k: p.top_k,
        max_new_tokens: max_new,
        flags: crate::protocol::FLAG_IMAGES | if p.seed.is_some() { FLAG_SEED } else { 0 },
        n_top_logprobs: 0,
        prefix_hint: 0,
        stop_ids: stop_ids.clone(),
        prompt: ids.clone(),
        images: Some(crate::vision::payload(&starts, enc)), // the encoder's buffer itself, not a copy
        prediction: Vec::new(),
    };
    let (req_id, rx) = app.engine.submit(submit).map_err(|e| ApiError(StatusCode::SERVICE_UNAVAILABLE, "server_error".into(), e))?;
    eprintln!(
        "req {req_id} images: {n_images} ({n_rows} rows), encoder {encoder_ms:.0} ms; prompt {} ids; session {session_id} (not kept)",
        ids.len()
    );
    Ok(Gen {
        app: app.clone(),
        _pass: pass,
        req_id,
        session_id,
        prompt_text: p.prompt.clone(),
        prompt_ids: ids,
`

// dsgb10ReviewedStartImages matches the request in the session table, capped
// at its first image that differs, and keeps its session on the engine.
const dsgb10ReviewedStartImages = `/// A request with images (docs/vision.md): its images through the encoder, the placeholders expanded into
/// their spans. LMW: the session table matches it as it does a text request, but only up to the first image
/// that differs (session::ImageKey), and the engine keeps the session for the next turn.
async fn start_images(app: &Arc<App>, p: &Prepared, pass: Pass, info: crate::protocol::HelloEngine) -> Result<Gen, ApiError> {
    let bad = |msg: String| ApiError(StatusCode::BAD_REQUEST, "invalid_request_error".into(), msg);
    let Some(addr) = app.cfg.vision_addr.clone() else {
        return Err(bad("image, audio and video input are not supported".into()));
    };
    // Each URL fetch can take 20 s; allow a full 100-image request to finish encoding.
    let image_timeout = Duration::from_secs(90 + 20 * p.images.len().saturating_sub(1) as u64);
    let enc = crate::vision::encode(&addr, &p.images, image_timeout, app.cfg.max_image_rows).await.map_err(|e| {
        if crate::vision::is_request_error(&e) { bad(e) } else { ApiError(StatusCode::SERVICE_UNAVAILABLE, "server_error".into(), e) }
    })?;
    let keys: Vec<crate::session::ImageKey> =
        enc.rows.iter().zip(&enc.hashes).map(|(&rows, &hash)| crate::session::ImageKey { hash, rows }).collect();
    let (plan, released) = {
        let (app2, text, keys) = (app.clone(), p.prompt.clone(), keys.clone());
        tokio::task::spawn_blocking(move || {
            let mut t = app2.sessions.lock().unwrap();
            t.plan_with_images(&text, &keys, &app2.tok, app2.cfg.tokenize_threads)
        })
        .await
        .map_err(|e| ApiError(StatusCode::INTERNAL_SERVER_ERROR, "server_error".into(), e.to_string()))?
    };
    for s in released {
        app.engine.release(s);
    }
    let fail = |e: ApiError| {
        app.sessions.lock().unwrap().abandon(plan.session_id);
        Err(e)
    };
    let (ids, starts) = match crate::vision::expand(&plan.ids, &enc.rows) {
        Ok(x) => x,
        Err(e) => return fail(bad(e)),
    };
    let (n_images, n_rows, encoder_ms) = (enc.rows.len(), enc.rows.iter().sum::<u32>(), enc.ms);
    // the encoder has said what the images really take: hold that, not the estimate
    if let Some(held) = &p.rows_held {
        held.shrink_to(n_rows as usize);
    }
    let ctx = info.max_context as usize;
    if ids.len() >= ctx {
        return fail(bad(format!("the prompt is {} tokens with its images; the context window is {ctx}", ids.len())));
    }
    let max_new = (p.max_tokens as usize).min(ctx - ids.len()) as u32;
    let mut stop_ids = p.stop_ids.clone();
    if !p.ignore_eos {
        stop_ids.push(info.eos_id);
    }
    // the reused ids as the engine holds them: each image placeholder among them is its span's rows
    let reused = plan.reused
        + plan.ids[..plan.reused].iter().filter(|&&t| t == crate::vision::IMAGE_TOKEN_ID).zip(&enc.rows).map(|(_, &r)| r as usize - 1).sum::<usize>();
    let submit = Submit {
        req_id: 0,
        session_id: plan.session_id,
        base_session_id: plan.base_session_id,
        seed: p.seed.unwrap_or(0),
        temperature: p.temperature,
        top_p: p.top_p,
        top_k: p.top_k,
        max_new_tokens: max_new,
        flags: FLAG_KEEP | crate::protocol::FLAG_IMAGES | if p.seed.is_some() { FLAG_SEED } else { 0 },
        n_top_logprobs: 0,
        prefix_hint: reused as u32,
        stop_ids: stop_ids.clone(),
        prompt: ids.clone(),
        images: Some(crate::vision::payload(&starts, enc)), // the encoder's buffer itself, not a copy
        prediction: Vec::new(),
    };
    let (req_id, rx) = match app.engine.submit(submit) {
        Ok(x) => x,
        Err(e) => return fail(ApiError(StatusCode::SERVICE_UNAVAILABLE, "server_error".into(), e)),
    };
    eprintln!(
        "req {req_id} images: {n_images} ({n_rows} rows), encoder {encoder_ms:.0} ms; prompt {} ids; plan: {}",
        ids.len(),
        plan.describe(p.prompt.len())
    );
    Ok(Gen {
        app: app.clone(),
        _pass: pass,
        req_id,
        session_id: plan.session_id,
        prompt_text: p.prompt.clone(),
        prompt_ids: ids,
`

const dsgb10ImagePrefix = `  while (i < n && a[i] == b[i]) ++i;
  return (int)i;
}

// LMW: a common prefix p of a session's history and a prompt, cut at the first image span of either that
// the other does not hold at the same place with the same rows and hash (hash 0 matches nothing). Every
// image position holds the same id, so the ids alone cannot tell two images apart.
int image_prefix(const std::vector<fe::ImageSpan>& a, const std::vector<fe::ImageSpan>& b, int p) {
  auto held = [](const std::vector<fe::ImageSpan>& v, const fe::ImageSpan& s) {
    for (const fe::ImageSpan& x : v)
      if (s.hash != 0 && x.start == s.start && x.rows == s.rows && x.hash == s.hash) return true;
    return false;
  };
  for (const fe::ImageSpan& s : a)
    if ((int)s.start < p && !held(b, s)) p = (int)s.start;
  for (const fe::ImageSpan& s : b)
    if ((int)s.start < p && !held(a, s)) p = (int)s.start;
  return p;
}
`

const dsgb10SendImages = `  // Vision: rq's spans and rows to every rank (kCmdImages), for the prefill chunks that follow.
  void images(const Request& rq) {
    const double t0 = now_s();
    Cmd c{};
    c.op = kCmdImages;
    c.n = (int)rq.spans.size();
    issue(c);
    std::vector<int32_t> lh(2 * rq.spans.size());
    for (size_t i = 0; i < rq.spans.size(); ++i)
      lh[i] = (int32_t)rq.spans[i].start, lh[rq.spans.size() + i] = (int32_t)(rq.spans[i].start + rq.spans[i].rows);
    bcast_payload(ring_, lh.data(), lh.size() * 4, 0);
    std::vector<uint16_t> rows(rq.img);
    bcast_payload(ring_, rows.data(), rows.size() * 2, 0);
    m_.set_images(c.n, lh.data(), lh.data() + c.n, rows.data());
    std::printf("serve: req %llu images: %d spans, %zu rows, sent to every rank in %.1f ms\n",
                (unsigned long long)rq.h.req_id, c.n, rows.size() / fe::kImageDim, 1e3 * (now_s() - t0));
  }
`

const dsgb10ReviewedSendImages = `  // Vision: rq's spans and rows to every rank (kCmdImages), for the prefill chunks that follow. LMW: only
  // the spans that end after q, the first position this run computes; the state holds those before it.
  void images(const Request& rq, int q) {
    size_t i0 = 0, skip = 0;
    for (; i0 < rq.spans.size() && (int)(rq.spans[i0].start + rq.spans[i0].rows) <= q; ++i0) skip += rq.spans[i0].rows;
    const int n = (int)(rq.spans.size() - i0);
    if (n == 0) return;
    const double t0 = now_s();
    Cmd c{};
    c.op = kCmdImages;
    c.n = n;
    issue(c);
    std::vector<int32_t> lh(2 * n);
    for (int i = 0; i < n; ++i)
      lh[i] = (int32_t)rq.spans[i0 + i].start, lh[n + i] = (int32_t)(rq.spans[i0 + i].start + rq.spans[i0 + i].rows);
    bcast_payload(ring_, lh.data(), lh.size() * 4, 0);
    std::vector<uint16_t> rows(rq.img.begin() + skip * fe::kImageDim, rq.img.end());
    bcast_payload(ring_, rows.data(), rows.size() * 2, 0);
    m_.set_images(c.n, lh.data(), lh.data() + c.n, rows.data());
    std::printf("serve: req %llu images: %d of %zu spans, %zu rows, sent to every rank in %.1f ms\n",
                (unsigned long long)rq.h.req_id, c.n, rq.spans.size(), rows.size() / fe::kImageDim, 1e3 * (now_s() - t0));
  }
`

// dsgb10ImageReuseEdits let a request with images reuse a kept session's state
// up to its first image that differs. Upstream gives every request with images
// a session of its own that is not kept, so an agent that sends screenshots
// prefills its whole conversation on every turn. dsfront's session table
// records each session's images (the encoder's hash of the bytes and the
// span's rows) and counts text as shared only up to the first placeholder
// whose image differs; the engine keeps the session. The engine's sessions
// record their image spans, and a session's common prefix with a prompt ends
// at the first span either side does not hold with the same rows and hash,
// since every image position holds the same id. Only the image rows after the
// run's restart point go to the ranks.
var dsgb10ImageReuseEdits = []struct{ path, pinned, reviewed string }{
	{dsgb10SessionSource, "    t_used: u64,\n}\n\npub struct Plan {\n", dsgb10SessionImages},
	{dsgb10SessionSource, "fn unix_now() -> u64 {\n", dsgb10SessionImageFns},
	{dsgb10SessionSource, "            if s.busy || now.saturating_sub(s.t_used) > max_age_s {\n",
		"            // LMW: the file has no images; a session with images is left out (it starts cold after a restart)\n" +
			"            if s.busy || now.saturating_sub(s.t_used) > max_age_s || !s.images.is_empty() {\n"},
	{dsgb10SessionSource, "busy: false, last_used, t_used });\n", "busy: false, last_used, t_used, images: Vec::new(), next_images: Vec::new() });\n"},
	{dsgb10SessionSource, "    pub fn plan(&mut self, text: &str, tok: &Tokenizer, threads: usize) -> (Plan, Vec<u64>) {\n" +
		"        self.clock += 1;\n        let mut top: Option<(u64, usize)> = None;\n        for (&id, s) in &self.sessions {\n" +
		"            let n = common_prefix(text.as_bytes(), s.text.as_bytes());\n", dsgb10SessionPlan},
	{dsgb10SessionSource, "            t_used: 0,\n        });\n        s.busy = true;\n        s.last_used = clock;\n        s.t_used = unix_now();\n",
		"            t_used: 0,\n            images: Vec::new(),\n            next_images: Vec::new(),\n        });\n" +
			"        s.busy = true;\n        s.last_used = clock;\n        s.t_used = unix_now();\n        s.next_images = images.to_vec();\n"},
	{dsgb10SessionSource, "    pub fn finish(&mut self, session_id: u64, prompt_text: &str, prompt_ids: &[u32], generated: &[u32], tok: &Tokenizer) {\n" +
		"        let Some(s) = self.sessions.get_mut(&session_id) else { return };\n", dsgb10SessionFinish},
	{dsgb10SessionSource, "        s.prompt_len = prompt_text.len();\n", "        s.prompt_len = prompt_text.len();\n        s.images = images;\n"},
	{dsgb10ServeSource, "  std::vector<int32_t> hist;   // the tokens whose state the session holds: positions [0, size)\n",
		"  std::vector<int32_t> hist;   // the tokens whose state the session holds: positions [0, size)\n" +
			"  std::vector<fe::ImageSpan> spans;  // LMW: the image spans of hist's last prompt (none: a kept session's)\n"},
	{dsgb10ServeSource, "  while (i < n && a[i] == b[i]) ++i;\n  return (int)i;\n}\n", dsgb10ImagePrefix},
	{dsgb10ServeSource, "    const int p = src ? std::min(lcp(src->hist, prompt), n - 1) : 0;\n",
		"    const int p = src ? image_prefix(src->spans, f.rq.spans, std::min(lcp(src->hist, prompt), n - 1)) : 0;\n"},
	{dsgb10ServeSource, "    S->hist.assign(prompt.begin(), prompt.begin() + q);\n",
		"    S->hist.assign(prompt.begin(), prompt.begin() + q);\n    S->spans = f.rq.spans;  // LMW: the image spans of hist, for image_prefix\n"},
	{dsgb10ServeSource, "      if (!f.rq.spans.empty()) images(f.rq);\n", "      if (!f.rq.spans.empty()) images(f.rq, q);\n"},
	{dsgb10ServeSource, dsgb10SendImages, dsgb10ReviewedSendImages},
}

// dsgb10ImageReuse applies the image-session reuse edits that match the pinned
// server.rs layout. Each pinned block must occur exactly once in its pinned
// file, or the source is rejected.
func (c *configurationCollector) dsgb10ImageReuse(readSource func(string) ([]byte, error)) error {
	content, err := readSource(dsgb10ServerSource)
	if err != nil {
		return layoutError(dsgb10ServerSource, err)
	}
	layout, err := dsgb10ServerLayoutFor(content)
	if err != nil {
		return layoutError(dsgb10ServerSource, err)
	}
	at := strings.Index(string(content), layout.startImages)
	configuration := c.configurationFile(content, dsgb10ServerSource)
	configuration.Edits = append(configuration.Edits, sourceconfig.Edit{
		Start: at, End: at + len(layout.startImages), Template: layout.startImagesReviewed, Format: "literal",
	})
	for _, edit := range dsgb10ImageReuseEdits {
		content, err := readSource(edit.path)
		if err != nil {
			return layoutError(edit.path, err)
		}
		if count := strings.Count(string(content), edit.pinned); count != 1 {
			return layoutError(edit.path, fmt.Errorf("image reuse block %q occurs %d times, want 1", firstLine(edit.pinned), count))
		}
		at := strings.Index(string(content), edit.pinned)
		configuration := c.configurationFile(content, edit.path)
		configuration.Edits = append(configuration.Edits, sourceconfig.Edit{
			Start: at, End: at + len(edit.pinned), Template: edit.reviewed, Format: "literal",
		})
	}
	return nil
}

// dsgb10FrontendManifest and dsgb10FrontendMain are where dsfront accepts
// client connections. A client that vanishes without a FIN or RST (a WiFi
// drop) leaves the connection half-open; the kernel keeps retransmitting until
// tcp_retries2 expires (about 16 minutes), and the request holds its engine
// slot for that long. The reviewed edit sets TCP_USER_TIMEOUT (30 s) and TCP
// keepalive (10 s idle, 5 s interval, 3 probes) on every accepted socket, so
// the socket errors in about 30 s, hyper drops the response body, and the
// existing cancel path drops the request's generator.
const (
	dsgb10FrontendManifest = "frontend/Cargo.toml"
	dsgb10FrontendMain     = "frontend/src/main.rs"
)

const dsgb10Socket2 = `socket2 = { version = "0.6", features = ["all"] }
`

const dsgb10ClientTuning = `/// LMW: socket options for every accepted client connection. A client that vanishes without a FIN
/// or RST (a WiFi drop) leaves the connection half-open, and the kernel would keep retransmitting
/// for about 16 minutes. TCP_USER_TIMEOUT aborts a connection whose data stays unacknowledged for
/// 30 s; keepalive probes an idle one (a long prefill) after 10 s, every 5 s, three times. Either
/// failure errors the connection's I/O, hyper drops the response body, and the existing cancel path
/// drops the request's generator.
fn tune_client(stream: &mut tokio::net::TcpStream) {
    let socket = socket2::SockRef::from(&*stream);
    let keepalive = socket2::TcpKeepalive::new()
        .with_time(std::time::Duration::from_secs(10))
        .with_interval(std::time::Duration::from_secs(5))
        .with_retries(3);
    if let Err(e) = socket.set_tcp_keepalive(&keepalive) {
        eprintln!("client socket keepalive: {e}");
    }
    if let Err(e) = socket.set_tcp_user_timeout(Some(std::time::Duration::from_secs(30))) {
        eprintln!("client socket user timeout: {e}");
    }
}

`

const dsgb10HalfOpenTest = `#[cfg(test)]
mod half_open_tests {
    use super::tune_client;
    use std::time::Duration;

    // A peer that drops packets cannot be simulated without privileges; this checks the options
    // the kernel needs to abort a half-open connection and to probe an idle one.
    #[tokio::test]
    async fn client_sockets_get_user_timeout_and_keepalive() {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let (accepted, connected) = tokio::join!(listener.accept(), tokio::net::TcpStream::connect(addr));
        let (mut stream, _) = accepted.unwrap();
        connected.unwrap();
        tune_client(&mut stream);
        let socket = socket2::SockRef::from(&stream);
        assert_eq!(socket.tcp_user_timeout().unwrap(), Some(Duration::from_secs(30)));
        assert!(socket.keepalive().unwrap(), "SO_KEEPALIVE");
        assert_eq!(socket.tcp_keepalive_time().unwrap(), Duration::from_secs(10));
        assert_eq!(socket.tcp_keepalive_interval().unwrap(), Duration::from_secs(5));
        assert_eq!(socket.tcp_keepalive_retries().unwrap(), 3);
    }
}

`

// dsgb10HalfOpenEdits set the socket options on every accepted client
// connection. The listener is wrapped with axum's ListenerExt::tap_io, which
// runs on each accepted TcpStream; socket2 is already in Cargo.lock through
// tokio, so this adds a direct dependency and no new crate.
var dsgb10HalfOpenEdits = []struct{ path, pinned, reviewed string }{
	{dsgb10FrontendManifest,
		"tokio = { version = \"1\", features = [\"rt-multi-thread\", \"macros\", \"net\", \"io-util\", \"sync\", \"time\", \"signal\", \"fs\"] }\n",
		"tokio = { version = \"1\", features = [\"rt-multi-thread\", \"macros\", \"net\", \"io-util\", \"sync\", \"time\", \"signal\", \"fs\"] }\n" + dsgb10Socket2},
	{dsgb10FrontendMain,
		"use dsfront::server::{router, App, ServerConfig};\n",
		"use dsfront::server::{router, App, ServerConfig};\n    use axum::serve::ListenerExt;\n"},
	{dsgb10FrontendMain,
		"axum::serve(l, routes.clone())",
		"axum::serve(l.tap_io(tune_client), routes.clone())"},
	{dsgb10FrontendMain,
		"/// 0.0.0.0, ::, and :: with 0.0.0.0 mapped into it: every address of the box\n",
		dsgb10ClientTuning + "/// 0.0.0.0, ::, and :: with 0.0.0.0 mapped into it: every address of the box\n"},
	{dsgb10FrontendMain,
		"#[cfg(test)]\nmod tests {",
		dsgb10HalfOpenTest + "#[cfg(test)]\nmod tests {"},
}

// dsgb10HalfOpen applies the client socket tuning to the 147a984a engine layout
// and later. Each pinned block must occur exactly once, or the source is
// rejected. Older layouts (f2117916's 2.2.0, 3a862a4f's 2.3.1) are left
// untouched so their baseline compiles still reproduce the installed packages.
func (c *configurationCollector) dsgb10HalfOpen(readSource func(string) ([]byte, error)) error {
	content, err := readSource(dsgb10ServeSource)
	if err != nil {
		return layoutError(dsgb10ServeSource, err)
	}
	layout, _, err := dsgb10EngineLayoutFor(content)
	if err != nil {
		return layoutError(dsgb10ServeSource, err)
	}
	if !layout.halfOpenTuning {
		return nil
	}
	for _, edit := range dsgb10HalfOpenEdits {
		content, err := readSource(edit.path)
		if err != nil {
			return layoutError(edit.path, err)
		}
		if count := strings.Count(string(content), edit.pinned); count != 1 {
			return layoutError(edit.path, fmt.Errorf("half-open client anchor %q occurs %d times, want 1", firstLine(edit.pinned), count))
		}
		at := strings.Index(string(content), edit.pinned)
		configuration := c.configurationFile(content, edit.path)
		configuration.Edits = append(configuration.Edits, sourceconfig.Edit{
			Start: at, End: at + len(edit.pinned), Template: edit.reviewed, Format: "literal",
		})
	}
	return nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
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
