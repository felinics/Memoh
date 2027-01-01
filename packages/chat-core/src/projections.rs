//! Project responses without losing optional fields or int64 precision.
use crate::{
    js_space,
    wire::{self, reject_if, Reply},
};
use serde::Deserialize;
use serde_json::{json, Value};
use std::collections::{BTreeMap, HashSet};

pub(crate) const DEFAULT_ASSISTANT: &str = "default";

fn raw(v: &Value) -> &str {
    v.as_str().unwrap_or_default()
}

fn text(v: &Value) -> &str {
    raw(v).trim_matches(js_space)
}

pub(crate) fn items(v: &Value) -> impl Iterator<Item = &Value> {
    v.as_array().into_iter().flatten()
}

pub(crate) fn assistant() -> Value {
    json!({"id":DEFAULT_ASSISTANT,"name":DEFAULT_ASSISTANT,"display_name":"Memoh","is_active":true,"current_user_permissions":[]})
}

pub(crate) fn profile(user: &Value) -> Reply {
    let user = crate::protocol::iam::User::deserialize(user).map_err(|_| "invalid_user")?;
    reject_if(user.id.is_empty(), "missing_field")?;
    Ok(
        json!({"id":user.id,"username":user.handle.trim(),"email":user.email.trim(),"display_name":user.display_name.trim(),
        "avatar_url":user.avatar_url.trim(),"locale":user.locale.trim(),"role":"","timezone":"","team_creation_allowed":true}),
    )
}

/** The legacy screen expects a flat profile on success or a challenge, never both. */
pub fn login(value: &Value) -> Reply {
    login_payload(value, wire::outcome(value).unwrap_or("unknown"))
}

pub(crate) fn login_payload(value: &Value, kind: &str) -> Reply {
    match kind {
        "authenticated" => {
            let mut result = profile(&value["user"])?;
            result["activeTenantId"] = value["activeTenantId"].clone();
            Ok(result)
        }
        "mfa" => Ok(json!({
            "mfa_required": true, "mfa_token": raw(&value["mfaTicket"]), "methods": value["mfaMethods"]
        })),
        "signup" => Ok(json!({"signup_required":true})),
        "waitlist" => Ok(json!({"user":{"status":"pending_approval"}})),
        _ => Ok(Value::Null),
    }
}

fn preferred_method(password: bool, primary: &str) -> &'static str {
    if primary != "email_otp" && password {
        "password"
    } else {
        "email"
    }
}

/** IDs are global and first occurrence wins. Cursor chains are local to each agent. */
#[derive(Default)]
pub(crate) struct SessionIndex<'a> {
    pub ids: HashSet<&'a str>,
    pub next: BTreeMap<&'a str, &'a str>,
    cursors: HashSet<(&'a str, &'a str)>,
}

impl<'a> SessionIndex<'a> {
    /** A failed final page stays subscribed but cannot advance its cursor. */
    pub fn advance(&mut self, agent: &'a str, cursor: &'a Value, next: &'a Value) {
        if let Some(cursor) = cursor.as_str() {
            self.cursors.insert((agent, cursor));
        }
        let token = text(next);
        if token.is_empty() || self.cursors.contains(&(agent, token)) {
            self.next.remove(agent);
        } else {
            self.next.insert(agent, token);
        }
    }

    pub fn insert(&mut self, value: &'a Value) -> Option<&'a str> {
        let id = text(value);
        (!id.is_empty() && self.ids.insert(id)).then_some(id)
    }
}

/** Return positions so the caller can keep its live row objects. */
pub(crate) fn index(pages: &Value) -> Reply {
    let mut rows = Vec::new();
    let mut sessions = SessionIndex::default();
    for (page, value) in pages.as_array().ok_or("invalid_pages")?.iter().enumerate() {
        let agent = wire::string(value, "agent")?;
        sessions.advance(agent, &value["cursor"], &value["next"]);
        for (index, item) in items(&value["ids"]).enumerate() {
            if let Some(id) = sessions.insert(item) {
                rows.push((page, index, id));
            }
        }
    }
    Ok(json!({"rows":rows,"next":sessions.next}))
}

/** A present but empty authoritative catalog deliberately disables the fallback model. */
pub(crate) fn models(providers: &[Value]) -> Vec<Value> {
    use crate::protocol::provider::{
        llm_provider::ProtocolConfig as Config, LlmProvider, ProviderTransport,
    };
    let mut models = vec![];
    for raw in providers {
        let Ok(provider) = LlmProvider::deserialize(raw) else {
            continue;
        };
        let transport = provider.capabilities.map(|c| c.transport());
        if provider.id.is_empty() || !provider.enabled || transport != Some(ProviderTransport::Http)
        {
            continue;
        }
        let fallback = match provider.protocol_config {
            Some(Config::Responses(c)) => c.default_model,
            Some(Config::DeepSeekResponses(c)) => c.default_model,
            Some(Config::Messages(c)) => c.default_model,
            Some(Config::ChatCompletions(c)) => c.default_model,
            Some(Config::GeminiInteractions(c)) => c.default_model,
            Some(Config::Acp(_)) | None => continue,
        };
        let fallback_allowed = !provider.has_model_catalog
            && !fallback.is_empty()
            && !provider.models.iter().any(|m| m.id == fallback);
        let start = models.len();
        let primary = provider.models.iter().filter(|m| m.id == fallback);
        let others = provider.models.iter().filter(|m| m.id != fallback);
        for model in primary.chain(others) {
            if model.supports_tools == Some(false) || model.id.is_empty() {
                continue;
            }
            models.push(json!({
                "providerId":provider.id, "providerName":provider.display_name,
                "slug":model.id, "name":if model.display_name.is_empty(){&model.id}else{&model.display_name},
                "supportsTools":model.supports_tools, "supportsVision":model.supports_vision,
                "supportsReasoning":model.supports_reasoning,
                "effort":model.effort.as_ref().filter(|_| model.supports_reasoning != Some(false)),
                "contextWindow":model.context_window.map(|n| n.to_string()),
                "maxOutputTokens":model.max_output_tokens.map(|n| n.to_string()),
                "serviceTiers":model.service_tiers
            }));
        }
        if start == models.len() && fallback_allowed {
            models.push(json!({"providerId":provider.id,"providerName":provider.display_name,"slug":fallback,"name":fallback,"effort":null}));
        }
    }
    models
}

/** Search only hides rows. A saved selection must still match the full provider/model
 * pair, and a retired effort must not prevent using an otherwise valid model. */
fn model_picker(input: &Value) -> Reply {
    let models = input["models"].as_array().ok_or("invalid_models")?;
    let query = text(&input["query"]).to_lowercase();
    let preferred = &input["preferred"];
    let mut selected = Value::Null;
    let mut visible = Vec::new();
    for model in models {
        let provider = text(&model["providerId"]);
        let slug = text(&model["slug"]);
        if provider.is_empty() || slug.is_empty() || model["supportsTools"] == false {
            continue;
        }
        if preferred["providerId"] == provider && preferred["model"] == slug {
            selected = json!({"providerId":provider,"model":slug});
            let effort = text(&preferred["reasoningEffort"]);
            if !effort.is_empty()
                && model["supportsReasoning"] != false
                && items(&model["effort"]["supportedLevels"]).any(|level| level == effort)
            {
                selected["reasoningEffort"] = json!(effort);
            }
        }
        if query.is_empty()
            || [slug, text(&model["name"]), text(&model["providerName"])]
                .iter()
                .any(|value| value.to_lowercase().contains(&query))
        {
            visible.push(model);
        }
    }
    Ok(json!({"models":visible,"selection":selected}))
}

/** Hydrate missing pins only after the first directory read settles. A main session may also be pinned. */
pub fn candidates(value: &Value) -> Reply {
    let set = |key: &str| {
        items(&value[key])
            .filter_map(Value::as_str)
            .collect::<HashSet<_>>()
    };
    let loaded = set("loaded");
    let settled = set("settled");
    let pins = items(&value["pinned"])
        .filter_map(|v| Some((v["botId"].as_str()?, v["sessionId"].as_str()?, true)));
    let entries = value["main"].as_object().into_iter().flatten();
    let main = entries.filter_map(|(bot, id)| Some((bot.as_str(), id.as_str()?, false)));
    let mut seen = HashSet::new();
    let mut result = vec![];
    for (bot, id, pinned) in pins.chain(main) {
        if (!pinned || settled.contains(bot)) && !loaded.contains(id) && seen.insert((bot, id)) {
            result.push(json!({"botId":bot,"sessionId":id,"isPinned":pinned}));
        }
    }
    Ok(Value::Array(result))
}

pub fn session_failure(status: u16, failures: u32) -> String {
    match (status, failures) {
        (403 | 404, _) => "prune",
        (_, 0) => "retry",
        _ => "keep",
    }
    .into()
}

fn challenged(input: &Value) -> bool {
    ["signup_required", "mfa_required", "requires_mfa"]
        .iter()
        .any(|k| input[k] == true)
        || input["next"] == "mfa"
        || ["mfa_token", "challenge_token", "mfa_challenge_token"]
            .iter()
            .any(|k| !text(&input[k]).is_empty())
        || matches!(
            input["user"]["status"].as_str(),
            Some("USER_STATUS_PENDING_APPROVAL" | "pending_approval")
        )
}

fn slug(input: &Value) -> Value {
    let mut base = String::new();
    for ch in text(&input["name"]).to_lowercase().chars() {
        if ch.is_ascii_alphanumeric() {
            base.push(ch)
        } else if (ch == '-' || js_space(ch)) && !base.is_empty() && !base.ends_with('-') {
            base.push('-')
        }
    }
    base.truncate(base.trim_end_matches('-').len().min(48));
    if !input["suffix"].is_string() || (!base.is_empty() && input["attempt"] == 0) {
        return base.into();
    }
    base.truncate(40);
    let base = if base.is_empty() { "team" } else { &base };
    let prefix = base.trim_end_matches('-');
    format!("{prefix}-{}", text(&input["suffix"])).into()
}

/** A cursor is only meaningful for the same tenant, bot and query. Keep failed pages subscribed. */
fn pages(input: &Value) -> Value {
    let team = text(&input["teamId"]);
    let mut result = json!({"scope":{"teamId":team, "cursorsByBot":{}}, "descriptors":[]});
    if team.is_empty() {
        return result;
    }
    let target = text(&input["target"]);
    let query = &input["query"];
    let old = &input["scope"];
    result["scope"]["query"] = query.clone();
    let cursors = &mut result["scope"]["cursorsByBot"];
    if old["teamId"] == team && old["query"] == *query && old["cursorsByBot"].is_object() {
        *cursors = old["cursorsByBot"].clone();
    }
    let mut seen = HashSet::new();
    let mut descriptors = vec![];
    let bots = items(&input["botIds"]).map(text);
    for bot in bots.filter(|s| !s.is_empty() && seen.insert(*s)) {
        let saved = items(&cursors[bot]).map(text);
        let mut list: Vec<_> = saved.filter(|v| !v.is_empty()).collect();
        let next = text(&input["next"][bot]);
        if (target.is_empty() || target == bot) && !next.is_empty() && !list.contains(&next) {
            list.push(next);
        }
        descriptors.push(
            json!({"botId":bot,"pageIndex":0,"query":query,"poll":crate::directory::POLL_MS}),
        );
        for (idx, cursor) in list.iter().enumerate() {
            let mut page = json!({"botId":bot,"pageIndex":idx+1,"query":query,"poll":false});
            page["query"]["cursor"] = json!(cursor);
            descriptors.push(page);
        }
        cursors[bot] = json!(list);
    }
    result["descriptors"] = Value::Array(descriptors);
    result
}

pub(crate) fn decide(rule: &str, v: &Value) -> Reply {
    Ok(match rule {
        "assistant" => assistant(),
        "profile" => return profile(v),
        "login" => return login(v),
        "loginMethod" => {
            let password = items(&v["methods"]).any(|item| item == "password");
            preferred_method(password, text(&v["primary"])).into()
        }
        "directory" => return wire::directory(v, text(&v["botId"])),
        "sessionSections" => return crate::directory::sections(v),
        "sessionIndex" => return index(v),
        "hydration" => return candidates(v),
        "sessionFailure" => Value::String(session_failure(
            v["status"].as_u64().unwrap_or_default() as u16,
            v["attempt"].as_u64().unwrap_or_default() as u32,
        )),
        "models" => Value::Array(models(v.as_array().ok_or("invalid_providers")?)),
        "modelPicker" => return model_picker(v),
        "teamRole" => {
            let raw = text(v).to_ascii_uppercase();
            let name = raw.strip_prefix("TEAM_ROLE_").unwrap_or(&raw);
            let role = match name {
                "OWNER" | "ADMIN" | "MEMBER" => name,
                _ => "UNSPECIFIED",
            };
            json!({"role":format!("TEAM_ROLE_{role}"),"manage":matches!(role,"ADMIN"|"OWNER")})
        }
        "teamSlug" => slug(v),
        "departure" => {
            let keep: Vec<_> = items(&v["ids"])
                .enumerate()
                .filter_map(|(i, id)| (id != &v["target"]).then_some(i))
                .collect();
            json!({"keep":keep,"next":keep.first().map(|&idx|&v["ids"][idx]),"switch":v["current"]==v["target"]||text(&v["current"]).is_empty()})
        }
        "invitation" => {
            let email = text(&v["email"]).to_lowercase();
            let found = items(&v["items"]).position(|item| {
                text(&item["status"]).eq_ignore_ascii_case("pending")
                    && text(&item["email"]).to_lowercase() == email
            });
            json!(found)
        }
        "oauthStart" => oauth_start(v)?.into(),
        "oauth" => items(v)
            .filter_map(|m| m.as_str()?.strip_prefix("oauth_"))
            .map(|name| Value::String(name.to_uppercase()))
            .collect(),
        "challenge" => json!(challenged(v)),
        "finishLogin" => {
            json!({"complete":!challenged(v)&&!text(&v["id"]).is_empty(),"tenant":v["activeTenantId"],"returnTo":v["returnTo"]})
        }
        "profileSteps" => {
            let mut steps = vec![];
            if v.get("display_name").is_some() || v.get("locale").is_some() {
                steps.push("profile");
            }
            match v.get("avatar_url") {
                Some(url) if text(url).is_empty() => steps.push("deleteAvatar"),
                Some(_) => steps.push("uploadAvatar"),
                None if steps.is_empty() => steps.push("me"),
                None => {}
            }
            json!(steps)
        }
        "mfa" => json!({
            "method": if v["method"] == "passkey" { "passkey" } else { "code" },
            "ticket": raw(&v["mfa_token"])
        }),
        "pages" => pages(v),
        "prune" if v["enabled"] == false => json!([]),
        "prune" => items(&v["items"])
            .filter(|item| {
                item["isPinned"] == true && matches!(item["status"].as_u64(), Some(403 | 404))
            })
            .map(|item| item["sessionId"].clone())
            .collect(),
        _ => return Err("unknown_rule"),
    })
}

pub(crate) fn devices(items: &[Value]) -> Value {
    let session = items.iter().find(|s| s["isCurrent"] == true);
    let current = session.map(|s| &s["id"]);
    let mut result = json!({
        "currentSessionId": current,
        "devices": {"current_session_id": current.map_or("", raw)}
    });
    let device = |s: &Value| {
        json!({
            "id": s["id"], "user_agent": raw(&s["userAgentSummary"]), "ip_address": raw(&s["ipMasked"]),
            "created_at": s["createdAt"], "last_active_at": s["lastSeenAt"], "expires_at": s["expiresAt"]
        })
    };
    result["devices"]["sessions"] = items.iter().map(device).collect();
    result
}

/** The host navigates a relative URL on its own trusted origin. Never accept another
 * origin, a dot segment or a recursive sign-in route as the post-login target. */
pub(crate) fn oauth_start(input: &Value) -> Reply<String> {
    let provider = text(&input["provider"]).to_ascii_lowercase();
    if provider.is_empty()
        || !provider
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
    {
        return Err("invalid_provider");
    }
    let mut query = form_urlencoded::Serializer::new(String::new());
    let target = text(&input["returnTo"]);
    let path = target.split(['?', '#']).next().unwrap_or_default();
    if let Ok(decoded) = percent_encoding::percent_decode_str(path).decode_utf8() {
        let lower = decoded.to_ascii_lowercase();
        let segment = lower.split('/').nth(1).unwrap_or_default();
        if target != "/"
            && target.starts_with('/')
            && target.len() <= 2048
            && !lower.starts_with("//")
            && !lower.starts_with("/memoh.")
            && !matches!(segment, "auth" | "login" | "logout" | "signup")
            && !lower.split('/').any(|s| matches!(s, "." | ".."))
            && !lower.contains('%')
            && !decoded
                .chars()
                .chain(target.chars())
                .any(|c| c.is_control() || c == '\\')
        {
            query.append_pair("return_to", target);
        }
    }
    for (key, wire) in [
        ("inviteToken", "invite_token"),
        ("signupInviteCode", "signup_invite_code"),
        ("locale", "locale"),
    ] {
        let value = text(&input[key]);
        if !value.is_empty() {
            query.append_pair(wire, value);
        }
    }
    let suffix = query.finish();
    let mut path = format!("/auth/v1/oauth/{provider}/start");
    if !suffix.is_empty() {
        path.push('?');
        path.push_str(&suffix)
    }
    Ok(path)
}
