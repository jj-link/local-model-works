package repositorycompiler

import (
	"fmt"
	"strings"

	"github.com/jj-link/local-model-works/internal/sourceconfig"
)

// The DSGB10 compiler also serves recipe updates: CompileRepositoryUpdate
// compiles the installed revision and the target with the same compiler, and
// the installed manifest is the baseline that distinguishes saved overrides.
// The 2.2.0 recipe was compiled from pico-dgx-ds4 f2117916, whose server.rs had
// a different image path, a non-streaming answer without the image-row budget,
// and the newest-images trim. Its reviewed texts are kept so that the baseline
// compile reproduces the installed manifest exactly.

// dsgb10StartImagesLegacy is f2117916's start of a request with images.
const dsgb10StartImagesLegacy = `/// A request with images (docs/vision.md): its images through the encoder, the placeholders expanded into
/// their spans, and a session of its own that the engine frees at the end (no KEEP) and the text table
/// never sees, so text requests' prefix reuse is untouched.
async fn start_images(app: &Arc<App>, p: &Prepared, pass: Pass, info: crate::protocol::HelloEngine) -> Result<Gen, ApiError> {
    let bad = |msg: String| ApiError(StatusCode::BAD_REQUEST, "invalid_request_error".into(), msg);
    let Some(addr) = app.cfg.vision_addr.clone() else {
        return Err(bad("image, audio and video input are not supported".into()));
    };
    let enc = crate::vision::encode(&addr, &p.images, Duration::from_secs(90)).await.map_err(|e| {
        if e.starts_with("cannot read") { bad(e) } else { ApiError(StatusCode::SERVICE_UNAVAILABLE, "server_error".into(), e) }
    })?;
    let ids = {
        let (app2, text) = (app.clone(), p.prompt.clone());
        tokio::task::spawn_blocking(move || app2.tok.encode_parallel(&text, app2.cfg.tokenize_threads))
            .await
            .map_err(|e| ApiError(StatusCode::INTERNAL_SERVER_ERROR, "server_error".into(), e.to_string()))?
    };
    let (ids, starts) = crate::vision::expand(&ids, &enc.rows).map_err(bad)?;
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
        images: Some(crate::vision::payload(&starts, &enc)),
    };
    let (req_id, rx) = app.engine.submit(submit).map_err(|e| ApiError(StatusCode::SERVICE_UNAVAILABLE, "server_error".into(), e))?;
    eprintln!(
        "req {req_id} images: {} ({} rows), encoder {:.0} ms; prompt {} ids; session {session_id} (not kept)",
        enc.rows.len(),
        enc.rows.iter().sum::<u32>(),
        enc.ms,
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

// dsgb10ReviewedStartImagesLegacy matches f2117916's image request in the
// session table and keeps its session on the engine.
const dsgb10ReviewedStartImagesLegacy = `/// A request with images (docs/vision.md): its images through the encoder, the placeholders expanded into
/// their spans. LMW: the session table matches it as it does a text request, but only up to the first image
/// that differs (session::ImageKey), and the engine keeps the session for the next turn.
async fn start_images(app: &Arc<App>, p: &Prepared, pass: Pass, info: crate::protocol::HelloEngine) -> Result<Gen, ApiError> {
    let bad = |msg: String| ApiError(StatusCode::BAD_REQUEST, "invalid_request_error".into(), msg);
    let Some(addr) = app.cfg.vision_addr.clone() else {
        return Err(bad("image, audio and video input are not supported".into()));
    };
    let enc = crate::vision::encode(&addr, &p.images, Duration::from_secs(90)).await.map_err(|e| {
        if e.starts_with("cannot read") { bad(e) } else { ApiError(StatusCode::SERVICE_UNAVAILABLE, "server_error".into(), e) }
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
        images: Some(crate::vision::payload(&starts, &enc)),
    };
    let (req_id, rx) = match app.engine.submit(submit) {
        Ok(x) => x,
        Err(e) => return fail(ApiError(StatusCode::SERVICE_UNAVAILABLE, "server_error".into(), e)),
    };
    eprintln!(
        "req {req_id} images: {} ({} rows), encoder {:.0} ms; prompt {} ids; plan: {}",
        enc.rows.len(),
        enc.rows.iter().sum::<u32>(),
        enc.ms,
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

// dsgb10ReviewedNonStreamingLegacy is the 2.2.0 answer: written while it is
// computed, before upstream had an image-row budget to keep held.
const dsgb10ReviewedNonStreamingLegacy = `    // non-streaming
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

// dsgb10KeepNewestImagesLegacy is the 2.2.0 newest-images trim, inserted before
// f2117916's prepare. Upstream then accepted 16 images and refused more.
const dsgb10KeepNewestImagesLegacy = `/// LMW: agent clients send every earlier image again with each turn, so a conversation with more than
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

// dsgb10KeepNewestImagesCallLegacy runs it on the converted messages, before encoding.
const dsgb10KeepNewestImagesCallLegacy = "    lmw_keep_newest_images(&mut messages);\n"

// dsgb10ImageWindowLegacy inserts the newest-images trim and its call into
// f2117916's prepare. Each anchor must occur exactly once in the pinned file,
// or the source is rejected; the edits only insert text.
func (c *configurationCollector) dsgb10ImageWindowLegacy(readSource func(string) ([]byte, error)) error {
	content, err := readSource(dsgb10ServerSource)
	if err != nil {
		return layoutError(dsgb10ServerSource, err)
	}
	configuration := c.configurationFile(content, dsgb10ServerSource)
	for _, edit := range []struct{ anchor, after, text string }{
		{"\npub fn prepare(cfg: &ServerConfig, req: &Value) -> Result<Prepared, String> {", "\n", dsgb10KeepNewestImagesLegacy},
		{"    messages.iter_mut().for_each(crate::encoding::neutralize_image_placeholder);\n", "    messages.iter_mut().for_each(crate::encoding::neutralize_image_placeholder);\n", dsgb10KeepNewestImagesCallLegacy},
	} {
		if count := strings.Count(string(content), edit.anchor); count != 1 {
			return layoutError(dsgb10ServerSource, fmt.Errorf("image window anchor %q occurs %d times, want 1", edit.anchor, count))
		}
		at := strings.Index(string(content), edit.anchor) + len(edit.after)
		configuration.Edits = append(configuration.Edits, sourceconfig.Edit{Start: at, End: at, Template: edit.text, Format: "literal"})
	}
	return nil
}
