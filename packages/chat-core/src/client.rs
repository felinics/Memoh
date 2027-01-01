mod account;
mod catalog;
mod chat;
mod management;
mod page;
mod range;
mod routes;
mod session;
use crate::conversation::{Conversation, Sample};
use crate::directory::{landing, Consent, Membership, Roster};
use crate::wire::{self, encode, reject_if, string, Reply};
use crate::{projections, remote::Failure, rules, Turn};
use base64::{engine::general_purpose::STANDARD, Engine};
use management::Operation;
pub use routes::rpc_route;
use routes::{Binding, Rule};
use serde_json::{json, Value};
use std::collections::{HashMap, HashSet};
use std::sync::{
    atomic::{AtomicBool, Ordering},
    Arc, Weak,
};

const SITE: &str = "site.v1.SiteService";
const AUTH: &str = "iam.v1.AuthService";
const ACCOUNT: &str = "iam.v1.AccountService";
const TENANT: &str = "iam.v1.TenantService";
const CREDENTIAL: &str = "iam.v1.CredentialService";
const CHAT: &str = "agentsession.v1.AgentChatService";
const OBSERVATION: &str = "agentsession.v1.AgentObservationService";
const PROVIDERS: &str = "llmrequests.v1.LlmProviderService";

#[derive(Clone, Copy, PartialEq)]
enum Join {
    Input,
    Answer,
    Config,
}

/** Only a complete unfiltered roster can revoke a membership. Capture that
 * decision before the cursor advances, even when the caller starts partway in. */
#[derive(Default)]
struct Pages {
    complete: bool,
    query: Value,
    items: Vec<Value>,
    tokens: HashSet<String>,
}

#[derive(Default)]
struct Pending {
    rules: &'static [Rule],
    directory_version: Option<usize>,
    directory_bot: Option<String>,
    generation: u64,
    tenant: String,
    list: Option<Box<Pages>>,
    operation: Option<Operation>,
    service: &'static str,
    method: &'static str,
    bytes: Vec<u8>,
    older: bool,
    proved: bool,
    step_up: bool,
    retire_bearer: bool,
    catalog: Option<Box<catalog::Load>>,
    conditional: bool,
    joined: Option<(String, Join)>,
    range: Option<Box<range::Read>>,
    restore: Option<Box<session::Restore>>,
}

/** A server delay overrides local backoff only when a retry actually issued a request. */
fn delayed(plan: Reply, ms: u32) -> Reply {
    let mut plan = plan?;
    if ms > 0 && plan["request"].is_object() {
        plan["request"]["delayMs"] = ms.into();
    }
    Ok(plan)
}

impl Pending {
    /** Encode the route, framing and tenant from the same request that will handle the response. */
    fn plan(&self, id: u32, body: &Value, modern: bool) -> Reply {
        let (mut service, method, tenant) = (self.service, self.method, self.tenant.as_str());
        let mut headers = json!({"Connect-Protocol-Version":"1","Content-Type":"application/json"});
        if !tenant.is_empty() {
            headers["X-Memoh-Tenant-ID"] = tenant.into();
        }
        let stream = matches!(method, "WatchTurn" | "Observe");
        let mut bytes = Vec::with_capacity(128);
        if stream {
            bytes.extend_from_slice(&[0; 5]);
        }
        serde_json::to_writer(&mut bytes, body).map_err(|_| "invalid_request")?;
        if stream {
            if modern {
                service = "agentsession.v1.AgentStreamService";
            }
            headers["Content-Type"] = "application/connect+json".into();
            headers["Connect-Accept-Encoding"] = "identity".into();
            let size = u32::try_from(bytes.len() - 5).map_err(|_| "invalid_request")?;
            bytes[1..5].copy_from_slice(&size.to_be_bytes());
        }
        Ok(
            json!({"request":{"id":id,"path":format!("/memoh.{service}/{method}"),"headers":headers,"bodyBase64":STANDARD.encode(bytes),"delayMs":0}}),
        )
    }

    /** Most responses and stream chunks arrive complete. Only join bytes across a split frame. */
    fn input<'a>(&'a mut self, chunk: &'a [u8]) -> &'a [u8] {
        if self.bytes.is_empty() {
            return chunk;
        }
        self.bytes.extend_from_slice(chunk);
        &self.bytes
    }

    fn retain_tail(&mut self, chunk: &[u8], consumed: usize) {
        if self.bytes.is_empty() {
            self.bytes.extend_from_slice(&chunk[consumed..]);
        } else {
            self.bytes.drain(..consumed);
        }
    }

    fn message<'a>(&'a self, chat: &'a Conversation) -> Reply<&'a str> {
        self.joined
            .as_ref()
            .map(|(id, _)| id.as_str())
            .or_else(|| chat.turn.as_ref().map(|t| t.owner.as_str()))
            .ok_or("no_turn")
    }

    fn history(&self) -> bool {
        self.method == "GetConversation" && self.operation.is_none()
    }
}

/** The same conversation UUID in a second tenant must not share activity or deletion flags. */
#[derive(Default)]
struct TenantLease {
    activity: std::sync::RwLock<Vec<Weak<str>>>,
    deleted_ids: std::sync::RwLock<HashSet<String>>,
    withdrawn: AtomicBool,
}

impl TenantLease {
    fn deleted(&self, id: &str) -> bool {
        !id.is_empty()
            && self.deleted_ids.read().map_or(true, |ids| {
                !ids.is_empty() && ids.contains(&id.to_ascii_lowercase())
            })
    }

    fn in_use(&self, id: &str) -> bool {
        self.activity.read().map_or(true, |pages| {
            pages
                .iter()
                .filter_map(Weak::upgrade)
                .any(|active| active.eq_ignore_ascii_case(id))
        })
    }

    fn check_version(&self, version: usize) -> Reply<()> {
        reject_if(self.deletion_count()? != version, "stale_request")
    }

    /** Deletions are monotonic within a lease, so the count also fences in-flight directory reads. */
    fn deletion_count(&self) -> Reply<usize> {
        self.deleted_ids
            .read()
            .map(|ids| ids.len())
            .map_err(|_| "stale_scope")
    }
}

/** One instance belongs to one credential container. A host serializes dispatch and feed. */
#[derive(Default)]
pub struct Client {
    is_page: bool,
    snapshot_pending: bool,
    stream_service: bool,
    lease: Arc<TenantLease>,
    background: HashMap<String, Arc<TenantLease>>,
    revoked: Arc<AtomicBool>,
    next: u32,
    scope: u32,
    pending: HashMap<u32, Pending>,
    captcha: Option<account::Challenges>,
    site_consent: Consent,
    consent: Consent,
    sent: HashSet<String>,
    user_id: String,
    memberships: Roster,
    directory: catalog::Directory,
    tenant: String,
    chat: Conversation,
    retries: u32,
    page: page::Page,
}

impl Client {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn rpc_route(service: &str, method: &str) -> String {
        routes::rpc_route(service, method)
    }

    /** Capture this generation when binding a view, never after an asynchronous wait. */
    pub fn scope(&self) -> u32 {
        // A sibling may have revoked the account between calls. The next dispatch
        // consumes that signal exactly once before evaluating its command.
        if !self.is_page && self.revoked() {
            self.scope.wrapping_add(1)
        } else {
            self.scope
        }
    }

    pub fn user_id(&self) -> String {
        self.identity().0.into()
    }

    pub fn tenant_id(&self) -> String {
        self.identity().1.into()
    }

    /** Pure projections need no session or connection. */
    pub fn project(rule: &str, input: &str) -> Result<String, String> {
        let value = serde_json::from_str(input).map_err(|_| "invalid_projection")?;
        Ok(crate::projections::decide(rule, &value)?.to_string())
    }

    /** Supply an intent, never a host URL. Credentials only occur in the returned HTTP body. */
    pub fn dispatch(&mut self, command: &str) -> String {
        let result = serde_json::from_str(command)
            .map_err(|_| "invalid_command")
            .and_then(|data| self.act(data));
        self.encode_reply(result)
    }

    /** Deliver arbitrary network chunks. Status zero means loss of the transport. */
    pub fn feed(&mut self, id: u32, status: u16, bytes: &[u8], end: bool) -> String {
        if self.sync_revocation() {
            return encode(Err("stale_scope"));
        }
        let Some(pending) = self.pending.remove(&id) else {
            return encode(Err("stale_request"));
        };
        let method = pending.method;
        let joined = pending.joined.as_ref().map(|(_, kind)| *kind);
        let result = match self.receive(id, pending, status, bytes, end) {
            Err("invalid_response" | "response_too_large") if method == "SubmitControl" => {
                if let Some(kind) = joined {
                    self.page.confirm_settings |= kind == Join::Config;
                    self.latest(false)
                } else {
                    self.watch()
                }
            }
            Err("signed_out") => Err("signed_out"),
            Err(_) if method == "WatchTurn" && self.chat.turn.is_some() => self.reconnect(),
            Err(_) if method == "Observe" && self.page.managed => self.resume_observation(),
            result => result,
        };
        self.encode_reply(result)
    }

    /** The generated client keeps its typed error. Only a definitive challenge rejection
     * may authorize acquiring a different proof for the same operation. */
    pub fn reject_unary(&mut self, id: u32, status: u16, kind: &str, code: &str) -> String {
        if self.sync_revocation() {
            return "none".into();
        }
        let std::collections::hash_map::Entry::Occupied(entry) = self.pending.entry(id) else {
            return "none".into();
        };
        let p = entry.get();
        if p.service == CHAT && p.operation.is_none()
            || p.service == OBSERVATION && p.method != "ListConversations"
        {
            return "none".into();
        }
        let pending = entry.remove();
        match self.failure(&pending, status, Failure::decoded(kind, code)) {
            Err("signed_out") => "signed_out".into(),
            Ok(result) if result["retryCaptcha"] == true => "retry_captcha".into(),
            _ => "none".into(),
        }
    }
}

impl Client {
    /** Serialize the authoritative rows by reference. A snapshot can accompany a follow-up subscription. */
    fn encode_reply(&mut self, result: Reply) -> String {
        self.sync_activity();
        if !std::mem::take(&mut self.snapshot_pending) {
            return encode(result);
        }
        #[derive(serde::Serialize)]
        struct WithHistory<'a> {
            #[serde(flatten)]
            fields: Value,
            history: &'a std::collections::VecDeque<crate::rows::Row>,
        }
        #[derive(serde::Serialize)]
        struct WithSubscription<'a> {
            #[serde(flatten)]
            plan: Value,
            snapshot: WithHistory<'a>,
        }
        let Ok(mut value) = result else {
            return encode(result);
        };
        let with_history = |fields| WithHistory {
            fields,
            history: &self.chat.rows,
        };
        let encoded = match value.as_object_mut().and_then(|m| m.remove("snapshot")) {
            Some(fields) => serde_json::to_string(&WithSubscription {
                plan: value,
                snapshot: with_history(fields),
            }),
            None => serde_json::to_string(&with_history(value)),
        };
        encoded.unwrap_or_else(|_| encode(Err("invalid_response")))
    }

    /** Windowed clients read live content once via updates. A history notification
     * only identifies the slice to fetch. An explicit snapshot still carries the view. */
    fn snapshot(&mut self, explicit: bool) -> Value {
        self.snapshot_pending = !self.page.windowed;
        let mut snapshot = if self.page.display_only && !explicit {
            json!({})
        } else {
            self.chat.snapshot()
        };
        snapshot["scope"] = self.scope.into();
        if self.stream_service && !self.page.windowed {
            snapshot["display"] = self.chat.display();
        }
        if self.page.windowed {
            snapshot["history"] = Value::Array(Vec::new());
            snapshot["historyCount"] = self.chat.rows.len().into();
            if let Some(count) = self.chat.prepend {
                snapshot["prepend"] =
                    json!({"window":self.chat.window.wrapping_sub(1),"count":count});
            } else if self.chat.retained > 0 {
                snapshot["retained"] = self.chat.retained.into();
            }
        }
        snapshot
    }

    /** Resolve only after membership validation. Pages and their parent share this exact lease. */
    fn lease_for(&mut self, tenant: &str) -> &Arc<TenantLease> {
        if tenant == self.tenant {
            &self.lease
        } else {
            self.background.entry(tenant.to_owned()).or_default()
        }
    }

    /** A sibling may delete the visible conversation without revoking the account. */
    fn sync_revocation(&mut self) -> bool {
        if !self.is_page && self.lease.deleted(&self.chat.id) {
            self.leave_chat();
        }
        self.revoked()
    }

    fn identity(&self) -> (&str, &str) {
        if self.revoked() {
            ("", "")
        } else {
            (&self.user_id, &self.tenant)
        }
    }

    fn revoked(&self) -> bool {
        self.revoked.load(Ordering::Acquire)
            || self.lease.withdrawn.load(Ordering::Acquire)
            || self.is_page && self.lease.deleted(&self.chat.id)
    }

    /** Child pages keep a one-way revocation flag, even if the same tenant is selected again. */
    fn leave_tenant(&mut self) {
        self.revoked.store(true, Ordering::Release);
        self.revoked = Arc::default();
        self.lease = Arc::default();
        self.background.clear();
        self.directory = Default::default();
        self.leave_chat();
    }

    pub(crate) fn release_owner(&self) {
        if !self.is_page {
            self.revoked.store(true, Ordering::Release);
        }
    }

    /** Revocation is permanent for a child. Only the owner can start a new identity. */
    fn reset(&mut self) {
        self.revoked.store(true, Ordering::Release);
        if self.is_page {
            return;
        }
        *self = Self {
            stream_service: self.stream_service,
            captcha: self.captcha.take(),
            next: self.next,
            scope: self.scope.wrapping_add(1),
            ..Self::default()
        };
    }

    /** Each busy page owns one entry until it settles, navigates away or drops.
     * Management checks are rare. Stream frames only need the page-local reference. */
    fn sync_activity(&mut self) {
        if !self.stream_service || self.chat.id.is_empty() || !self.chat.busy() {
            self.page.activity = None;
        } else if self.page.activity.is_none() {
            if let Ok(mut pages) = self.lease.activity.write() {
                pages.retain(|entry| entry.strong_count() > 0);
                let id = Arc::from(self.chat.id.as_str());
                pages.push(Arc::downgrade(&id));
                self.page.activity = Some(id);
            }
        }
    }

    fn leave_chat(&mut self) {
        self.scope = self.scope.wrapping_add(1);
        self.pending.retain(|_, p| {
            matches!(
                p.operation,
                Some(Operation::Detail(_) | Operation::Edit(_) | Operation::Delete(_))
            ) || p.service != CHAT
                && p.range.is_none()
                && !matches!(p.method, "GetConversationState" | "Observe")
        });
        self.retries = 0;
        self.page = page::Page {
            managed: self.page.managed,
            ..Default::default()
        };
        self.chat = Conversation::default();
    }

    fn change_tenant(&mut self, tenant: &str) {
        self.leave_tenant();
        self.pending.retain(|_, p| p.tenant.is_empty());
        self.tenant = tenant.to_owned();
    }

    fn in_progress(&self, method: &str) -> bool {
        self.pending.values().any(|p| p.method == method)
    }

    fn reading(&self, older: bool) -> bool {
        self.pending
            .values()
            .any(|p| p.history() && p.older == older)
    }

    /** A continuation belongs to the request just issued, even if other requests are pending. */
    fn last_pending(&mut self) -> Reply<&mut Pending> {
        self.pending.get_mut(&self.next).ok_or("stale_request")
    }

    fn issue(&mut self, service: &'static str, method: &'static str, body: Value) -> Reply {
        let rpc = (service, method, routes::rules(service, method));
        self.request(rpc, body, None)
    }

    fn request(
        &mut self,
        (service, method, rules): Binding,
        mut body: Value,
        operation: Option<Operation>,
    ) -> Reply {
        let mut request = Pending {
            rules,
            service,
            method,
            operation,
            generation: self.page.generation,
            older: !body["before"].is_null(),
            conditional: !body["expectedRevertClock"].is_null(),
            ..Default::default()
        };
        if routes::scoped(service, rules) {
            request.tenant = match body.as_object_mut().and_then(|m| m.remove("requestTenant")) {
                Some(Value::String(id)) if !id.is_empty() => id,
                None | Some(Value::String(_)) => self.tenant.clone(),
                _ => return Err("wrong_scope"),
            };
            reject_if(request.tenant.is_empty(), "select_tenant")?;
        }
        if rules.contains(&Rule::Aggregate) {
            if body.get("pageSize").is_none() {
                body["pageSize"] = 100.into();
            }
            request.list = Some(Box::new(Pages {
                complete: body["pageToken"].as_str().is_none_or(str::is_empty)
                    && body["statuses"].as_array().is_none_or(Vec::is_empty),
                ..Default::default()
            }));
        }
        self.enqueue(request, body)
    }

    /** Recheck membership on every continuation without rebuilding its tenant, route or filters. */
    fn enqueue(&mut self, mut request: Pending, mut body: Value) -> Reply {
        let (service, method, rules) = (request.service, request.method, request.rules);
        let tenant = request.tenant.as_str();
        if !tenant.is_empty() && self.is_page {
            reject_if(tenant != self.tenant, "wrong_scope")?;
        } else if !tenant.is_empty() {
            let tier = self.tier(tenant).ok_or("not_a_member")?;
            reject_if(tier > 0 && !rules.contains(&Rule::Rescue), "not_a_member")?;
        }
        if let Some(action) = &request.operation {
            action.admit(self.lease_for(tenant))?;
        }
        if method == "ListConversations" {
            request.directory_version = Some(self.lease_for(tenant).deletion_count()?);
            if let Some(fields) = body.as_object_mut() {
                let bot = fields.remove("botId");
                if fields.remove("projectDirectory") == Some(Value::Bool(true))
                    || self.stream_service
                {
                    request.directory_bot = Some(match bot {
                        Some(Value::String(id)) => id,
                        _ => projections::DEFAULT_ASSISTANT.into(),
                    });
                }
            }
        }
        let authenticates = rules.contains(&Rule::Authenticates);
        if self.pending.values().any(|p| {
            use Operation::{Delete, Edit};
            if authenticates && p.rules.contains(&Rule::Authenticates) {
                return true;
            }
            if p.method != method || p.tenant != tenant {
                return false;
            }
            match (&request.operation, &p.operation) {
                (Some(Edit(a) | Delete(a)), Some(Edit(b) | Delete(b))) => a.eq_ignore_ascii_case(b),
                _ if request.history() => p.history() && p.older == request.older,
                _ => {
                    !method.starts_with("List")
                        && !method.starts_with("Get")
                        && !rules.contains(&Rule::Parallel)
                }
            }
        }) {
            return Err("request_in_progress");
        }
        if let Some(list) = &mut request.list {
            if let Ok(token) = string(&body, "pageToken") {
                let repeated = !list.tokens.insert(token.into());
                reject_if(repeated || list.tokens.len() > 1000, "invalid_cursor")?;
            }
            list.query = body.take();
        }
        self.next = self.next.checked_add(1).ok_or("client_exhausted")?;
        let input = request.list.as_ref().map_or(&body, |list| &list.query);
        let mut plan = request.plan(self.next, input, self.stream_service)?;
        self.pending.insert(self.next, request);
        // Neither a probe nor a previous sign-out can speak for a new sign-in.
        if service == AUTH
            && (authenticates || matches!(method, "SendEmailOTP" | "BeginPasskeyLogin"))
        {
            let before = self.pending.len();
            self.pending
                .retain(|_, p| p.restore.is_none() && p.method != "Logout");
            if self.pending.len() != before {
                plan["cancelRestore"] = true.into();
            }
        }
        Ok(plan)
    }

    fn watch(&mut self) -> Reply {
        let t = self.chat.turn.as_ref().ok_or("no_turn")?;
        let body =
            json!({"conversationId":self.chat.id,"messageId":t.owner,"afterOffset":t.offset});
        delayed(
            self.issue(CHAT, "WatchTurn", body),
            rules::retry_delay(self.retries),
        )
    }

    fn check_receipts(&self, body: &mut Value) {
        let ids: Vec<_> = self.chat.receipts().collect();
        if !ids.is_empty() {
            body["checkMessageIds"] = ids.into();
        }
    }

    fn latest(&mut self, older: bool) -> Reply {
        reject_if(self.chat.id.is_empty(), "no_conversation")?;
        if !older && self.reading(false) {
            self.page.trailing = true;
            return Ok(json!({"coalesced":true,"ended":true}));
        }
        let mut body = json!({"conversationId":self.chat.id});
        if older {
            reject_if(self.chat.before.is_null(), "no_older_page")?;
            body["before"] = self.chat.before.clone();
            body["expectedRevertClock"] = self.chat.typed.revert_clock.to_string().into();
        } else {
            if self.chat.loaded && self.chat.typed.revert_clock >= self.chat.revision_floor {
                body["expectedRevertClock"] = self.chat.typed.revert_clock.to_string().into();
                body["knownHeadCommitIndex"] = self.chat.typed.head_commit_index.to_string().into();
            }
            if self.stream_service {
                body["includeOpenWork"] = true.into();
            }
            self.check_receipts(&mut body);
        }
        self.issue(CHAT, "GetConversation", body)
    }

    fn act(&mut self, mut data: Value) -> Reply {
        if self.sync_revocation() {
            reject_if(self.is_page, "stale_scope")?;
            self.reset();
        }
        let fields = data.as_object_mut().ok_or("missing_field")?;
        let Some(Value::String(op)) = fields.remove("op").filter(|v| v != "") else {
            return Err("missing_field");
        };
        match (op.as_str(), fields.remove("scope")) {
            ("site" | "active" | "cancel", _) => {}
            (_, Some(scope)) => reject_if(scope != self.scope, "stale_scope")?,
            (
                "logout" | "tenants" | "agents" | "providers" | "sessions" | "devices"
                | "mfaStatus",
                None,
            ) => {}
            (_, None) => reject_if(!self.user_id.is_empty(), "scope_required")?,
        }
        let proof = fields.remove("captcha");
        let step_up = fields.remove("stepUp") == Some(Value::Bool(true));
        match op.as_str() {
            "draft" | "send" | "answer" | "config" | "compact" | "continueTurn" | "stop"
            | "resume" | "older" | "history" => self.chat.check_id(fields.get("conversationId"))?,
            _ => {}
        }
        let headers = if let Some(proof) = &proof {
            Some(self.captcha_headers(&op, proof)?)
        } else if let Some((action, providers)) = self.challenge(&op) {
            return Ok(json!({"error":"captcha_required","scope":self.scope,
                "challenge":{"action":action,"providers":providers}}));
        } else {
            None
        };
        let mut plan = self.execute(&op, data)?;
        if (headers.is_some() || step_up) && plan["request"].is_object() {
            let request = self.last_pending()?;
            request.step_up = step_up;
            if let Some((provider, token)) = headers {
                request.proved = true;
                plan["request"]["headers"]["X-Memoh-Captcha-Provider"] = provider.into();
                plan["request"]["headers"]["X-Memoh-Captcha-Token"] = token.into();
            }
        }
        Ok(plan)
    }

    fn execute(&mut self, op: &str, data: Value) -> Reply {
        match op {
            "snapshot" => Ok(self.snapshot(true)),
            "view" => Ok(self.view(data["includeText"] == true)),
            "identity" => {
                let (user, tenant) = self.identity();
                Ok(json!({"userId":user,"tenantId":tenant,"scope":self.scope}))
            }
            "active" | "cancel" => {
                let id = data["id"].as_u64().and_then(|v| u32::try_from(v).ok());
                if op == "active" {
                    return Ok(
                        json!({"active":id.is_some_and(|id| self.pending.contains_key(&id))}),
                    );
                }
                let id = id.ok_or("stale_request")?;
                let request = self.pending.remove(&id).ok_or("stale_request")?;
                if request.method == "SubmitControl" {
                    if data["started"] == false {
                        self.reject_input(&request, true);
                    } else if matches!(request.joined, Some((_, Join::Config))) {
                        self.page.confirm_settings = true;
                    }
                }
                Ok(json!({"cancelled":id}))
            }
            _ if self.is_page => self.chat_command(op, data),
            "project" => {
                let value = projections::decide(string(&data, "rule")?, &data["input"])?;
                Ok(Value::from_iter([("value", value)]))
            }
            "protocol" => {
                reject_if(!self.user_id.is_empty(), "already_signed_in")?;
                reject_if(!self.pending.is_empty(), "request_in_progress")?;
                self.stream_service = data["streamService"].as_bool().ok_or("missing_field")?;
                Ok(json!({"streamService":self.stream_service}))
            }
            "captcha" => {
                let intent = string(&data, "intent")?;
                let tried = data["tried"].as_array().ok_or("missing_field")?;
                let challenge = self.challenge(intent).and_then(|(action, providers)| {
                    let available: Vec<_> = providers
                        .iter()
                        .filter(|item| !tried.iter().any(|v| v == &item.provider))
                        .collect();
                    (!available.is_empty()).then(|| json!({"action":action,"providers":available}))
                });
                Ok(json!({"scope":self.scope,"challenge":challenge}))
            }
            "invalidate" => {
                self.reset();
                Ok(json!({"scope":self.scope}))
            }
            _ => self.account_command(op, data),
        }
    }

    fn observe_request(&mut self, method: &'static str) -> Reply {
        self.issue(OBSERVATION, method, json!({"conversationId":self.chat.id}))
    }

    /** A joined input never passes here. Only a new owner resets replay state. */
    fn begin_turn(&mut self, id: String, control: bool) {
        self.chat.turn = Some(Turn::subscription(id, self.stream_service, control));
        self.chat.stream_bytes = 0;
        self.chat.settlement = None;
        self.page.phase = "";
        self.retries = 0;
    }

    fn watch_snapshot(&mut self) -> Reply {
        let mut plan = self.watch()?;
        plan["snapshot"] = self.snapshot(false);
        Ok(plan)
    }

    fn watchable_owner(&self) -> Option<&str> {
        self.owner()
            .filter(|id| Some(*id) != self.chat.retired.as_deref())
    }

    fn attach(&mut self) -> Reply {
        if self.chat.turn.is_some() {
            return Ok(self.snapshot(false));
        }
        if let Some(id) = self.page.restored_control.take() {
            self.chat.turn = Some(Turn::subscription(id, self.stream_service, true));
        } else if let Some(owner) = self.watchable_owner() {
            self.begin_turn(owner.into(), false);
            self.page.accepted = true;
            self.page.target = self.chat.state["settings"].clone();
        } else {
            return Ok(self.snapshot(false));
        }
        self.watch_snapshot()
    }

    /** A changed history head ends this observation cycle. The next subscription starts with a full state. */
    fn observation(&mut self, id: u32, mut pending: Pending, bytes: &[u8], end: bool) -> Reply {
        let (frames, stream) = wire::consume(pending.input(bytes), end)?;
        if let Some(error) = stream.error {
            return self.failure(&pending, 200, error);
        }
        let mut changes = vec![];
        let mut decision = "ignore";
        for frame in frames {
            self.page.observations = 0;
            let action = self
                .chat
                .observe(frame, Sample::Push, self.stream_service)?;
            if action == "ignore" {
                continue;
            }
            self.page.generation += 1;
            if decision != "reload" {
                decision = action;
            }
            if action == "publish" {
                changes.push(json!({"kind":"state","value":self.chat.state}));
            }
        }
        pending.retain_tail(bytes, stream.consumed);
        match decision {
            "check" => return self.observe_request("GetConversationState"),
            "reload" => return self.latest(false),
            "publish"
                if self.chat.turn.is_none()
                    && (self.watchable_owner().is_some()
                        || self.page.restored_control.is_some()) =>
            {
                return self.attach()
            }
            _ => {}
        }
        if !stream.ended {
            self.pending.insert(id, pending);
        }
        let mut plan = if self.page.managed && stream.ended {
            self.resume_observation()?
        } else {
            json!({"scope":self.scope,"ended":stream.ended})
        };
        plan["changes"] = Value::Array(changes);
        Ok(plan)
    }

    fn reconcile(&mut self) -> Reply {
        self.pending.retain(|_, p| !p.history() || p.older);
        self.page.trailing = false;
        self.latest(false)
    }

    /** The same admission can arrive in a success body or in the error metadata
     * after a durable enqueue. Only the original sender owns the watch. */
    fn submission(&mut self, pending: &Pending, admitted: bool, read_back: bool) -> Reply {
        let mut plan = if let Some((_, kind)) = pending.joined {
            self.page.confirm_settings |= kind == Join::Config && !admitted;
            if !admitted || read_back || kind != Join::Input {
                self.latest(false)?
            } else {
                json!({})
            }
        } else {
            self.page.accepted = admitted;
            self.watch()?
        };
        plan["admitted"] = admitted.into();
        if admitted {
            let message = pending.message(&self.chat)?;
            plan["scope"] = self.scope.into();
            plan["messageId"] = message.into();
        }
        Ok(plan)
    }

    fn failure(&mut self, pending: &Pending, status: u16, failure: Failure) -> Reply {
        let (code, kind) = (failure.code.as_str(), failure.kind.as_str());
        if failure.unauthenticated(status) {
            if routes::rejected_proof(pending, code) {
                return Ok(failure.result(status));
            }
            self.reset();
            return Err("signed_out");
        }
        let signal = |key: &str, scope: u32| {
            let mut response = failure.result(status);
            response[key] = true.into();
            response["scope"] = scope.into();
            Ok(response)
        };
        match (code, status, pending.proved) {
            ("iam.step_up_required", 403, _)
                if pending.step_up && matches!(pending.service, ACCOUNT | TENANT | CREDENTIAL) =>
            {
                return signal("stepUp", self.scope)
            }
            ("captcha.challenge_required", 400.., false)
            | ("captcha.provider_unavailable", 400.., true)
                if routes::challenge_intent(pending.service, pending.method).is_some() =>
            {
                return signal("retryCaptcha", self.scope)
            }
            ("iam.legal_acceptance_required", _, _) if pending.method == "RegisterWithPassword" => {
                self.site_consent.refresh = true;
            }
            ("iam.legal_acceptance_required", _, _) => self.consent.refresh = true,
            _ => {}
        }
        if pending.operation.is_some() {
            return Ok(failure.result(status));
        }
        // Writes must resolve their receipt or restore the input, even when reads would back off.
        if pending.method != "SubmitControl"
            && (status == 429 || code == "rate_limited" || code.ends_with(".rate_limited"))
        {
            let plan = match pending.method {
                "WatchTurn" => self.reconnect(),
                "GetConversation" if self.page.reads < 4 => self.retry_history(pending.older),
                "Observe" | "GetConversationState" => self.resume_observation(),
                _ => return Ok(failure.result(status)),
            };
            return delayed(plan, failure.retry_after());
        }
        let missing_session = code == "agentcore.session_not_found";
        let reads_chat = pending.range.is_some()
            || matches!(
                pending.method,
                "GetConversation" | "Observe" | "GetConversationState"
            );
        if reads_chat
            && (self.chat.loaded || status == 403)
            && (matches!(status, 403 | 404)
                || matches!(kind, "permission_denied" | "not_found")
                || missing_session)
        {
            let id = std::mem::take(&mut self.chat.id);
            self.leave_chat();
            self.chat.id = id;
            self.page.missing = true;
            return signal("revoked", self.scope);
        }
        let disconnected = matches!(status, 0 | 408 | 500..)
            || matches!(kind, "unavailable" | "deadline_exceeded");
        match pending.method {
            "Observe" | "GetConversationState" if self.page.managed && disconnected => {
                return self.resume_observation()
            }
            "GetConversation" => {
                let awaiting_echo = missing_session && !self.chat.joined.is_empty();
                if self.page.managed && self.page.reads < 4 && (disconnected || awaiting_echo) {
                    return self.retry_history(pending.older);
                }
                if missing_session || kind == "not_found" {
                    self.page.missing = !self.chat.loaded;
                } else if pending.conditional && code == "agentcore.clock_conflict" {
                    let mut request = json!({"conversationId":self.chat.id});
                    self.check_receipts(&mut request);
                    return self.issue(CHAT, "GetConversation", request);
                }
            }
            "SubmitControl" => {
                let id = pending.message(&self.chat)?;
                let action = rules::admission(
                    &self.chat.id,
                    id,
                    failure.metadata("admitted_conversation_id"),
                    failure.metadata("admitted_message_id"),
                    code,
                    if disconnected { "network" } else { kind },
                );
                if action != "rejected" {
                    return self.submission(pending, action == "admitted", true);
                }
                self.reject_input(pending, false);
            }
            "WatchTurn" => {
                let turn = self.chat.turn.as_mut().ok_or("no_turn")?;
                let outcome =
                    rules::watch_outcome(&turn.owner, failure.metadata("settled_message_id"), code);
                if outcome == "unconfirmed" {
                    if kind == "not_found" {
                        turn.clear();
                    } else if turn.ended() {
                        return self.reconcile();
                    } else if disconnected {
                        return self.reconnect();
                    }
                }
                self.chat.settlement = Some(outcome);
                return self.reconcile();
            }
            _ => {}
        }
        Ok(failure.result(status))
    }

    fn receive(
        &mut self,
        id: u32,
        mut pending: Pending,
        status: u16,
        bytes: &[u8],
        end: bool,
    ) -> Reply {
        let size = pending.bytes.len().saturating_add(bytes.len());
        reject_if(size > 32 * 1024 * 1024, "response_too_large")?;
        let ok = (200..300).contains(&status);
        if pending.method == "Observe" && ok {
            return self.observation(id, pending, bytes, end);
        }
        if pending.method == "WatchTurn" && ok {
            self.chat.stream_bytes = self.chat.stream_bytes.saturating_add(bytes.len());
            if self.chat.stream_bytes > 64 * 1024 * 1024 {
                self.chat.settlement = Some("unconfirmed");
                return self.reconcile();
            }
            let turn = self.chat.turn.as_mut().ok_or("no_turn")?;
            let cursor = (self.retries > 0).then(|| turn.offset.clone());
            let (frames, stream) = wire::consume(pending.input(bytes), end)?;
            let mut changes = Vec::with_capacity(frames.len());
            let mut text_only = (self.page.windowed || self.page.managed)
                && !stream.ended
                && self.retries == 0
                && self.page.accepted
                && self.page.phase == "streaming"
                && !turn.ended();
            for frame in frames {
                if let Some(change) = turn.apply(frame)? {
                    text_only &= change.text_only;
                    self.page.phase = change.phase;
                    self.page.accepted = true;
                    changes.push(change);
                }
            }
            pending.retain_tail(bytes, stream.consumed);
            if cursor.is_some_and(|old| old != turn.offset) {
                self.retries = 0;
            }
            let slots = (text_only && !changes.is_empty() && !turn.ended())
                .then(|| changes.iter().map(|c| Value::from(c.slot)).collect());
            let compact = self.page.windowed && slots.is_some();
            let changes = changes
                .into_iter()
                .map(|c| if compact { c.value } else { c.patch(turn) })
                .collect();
            let mut result = if let Some(error) = stream.error {
                self.failure(&pending, status, error)?
            } else if stream.ended {
                if turn.ended() {
                    self.reconcile()?
                } else if turn.failure.is_some() {
                    self.read_unconfirmed()?
                } else {
                    self.reconnect()?
                }
            } else {
                self.pending.insert(id, pending);
                json!({})
            };
            if let Some(slots) = slots {
                result["textSlots"] = Value::Array(slots);
            }
            result[if compact { "deltas" } else { "changes" }] = Value::Array(changes);
            result["scope"] = self.scope.into();
            return Ok(result);
        }
        if !end {
            pending.bytes.extend_from_slice(bytes);
            self.pending.insert(id, pending);
            return Ok(json!({"pending":true}));
        }
        if !ok {
            let data = serde_json::from_slice(pending.input(bytes)).unwrap_or(Value::Null);
            let failure = Failure::parse(&data);
            if !failure.unauthenticated(status)
                && failure.code != "iam.step_up_required"
                && matches!(pending.operation, Some(Operation::Detail(_)))
            {
                if let Some(load) = pending.catalog.take() {
                    return self.directory_failure(load, status, failure.retry_after());
                }
            }
            return self.failure(&pending, status, failure);
        }
        if let Some(version) = pending.directory_version {
            self.lease_for(&pending.tenant).check_version(version)?;
        }
        if pending.history() {
            let older = pending.older;
            let was_control = self.chat.turn.as_ref().is_some_and(|t| t.control);
            let crossed = !older && pending.generation != self.page.generation;
            let page = wire::response(pending.input(bytes))?;
            let empty = match self.chat.publish(page, older, crossed, self.stream_service) {
                Err("superseded") => return Ok(json!({"superseded":true})),
                Err("stale_history" | "history_behind")
                    if self.page.managed && self.page.reads < 4 =>
                {
                    return self.retry_history(false)
                }
                r => r?,
            };
            drop(pending.bytes);
            self.page.reads = 0;
            self.page.missing = false;
            if self.chat.turn.is_none() {
                if !self.clock_stop() && self.owner().is_none() {
                    self.pending.retain(|_, p| p.method != "StopTurn");
                }
                self.page.stopping = false;
                if was_control && self.chat.settlement == Some("unconfirmed") {
                    self.page.confirm_settings = true;
                }
            }
            self.page.failed = self.chat.initialization_failed();
            if !pending.older && (std::mem::take(&mut self.page.trailing) || crossed) {
                let mut plan = self.latest(false)?;
                plan["snapshot"] = self.snapshot(false);
                return Ok(plan);
            }
            if self.chat.turn.is_some()
                && self.chat.settlement.is_none()
                && self.retries > 0
                && !self.in_progress("WatchTurn")
            {
                return self.watch_snapshot();
            }
            if empty && self.chat.rows.is_empty() && !self.chat.before.is_null() {
                self.chat.hidden_pages += 1;
                reject_if(self.chat.hidden_pages > 64, "invalid_cursor")?;
                return self.latest(true);
            }
            self.chat.hidden_pages = 0;
            return self.attach();
        }
        let body = wire::response(pending.input(bytes))?;
        if let Some(load) = pending.catalog {
            return self.directory_page(load, pending.operation, body);
        }
        if let Some(action) = pending.operation {
            return self.managed_response(action, &pending.tenant, body);
        }
        if let Some(read) = pending.range {
            return self.finish_range(read, body, size);
        }
        match pending.method {
            "GetConversationState" => {
                let sample = if pending.generation == self.page.generation {
                    Sample::Fresh
                } else {
                    Sample::Crossed
                };
                self.page.generation += 1;
                match self.chat.observe(body, sample, self.stream_service)? {
                    "reload" => self.latest(false),
                    "check" => self.observe_request("GetConversationState"),
                    _ => self.attach(),
                }
            }
            "SubmitControl" => {
                let admitted = body["messageId"] == pending.message(&self.chat)?
                    && body["conversationId"] == self.chat.id;
                self.submission(&pending, admitted, false)
            }
            "StopTurn" => {
                self.page.stopping = self.chat.busy();
                if self.chat.turn.is_none() {
                    return self.latest(false);
                }
                Ok(body)
            }
            _ => self.account_response(pending, body),
        }
    }

    fn read_unconfirmed(&mut self) -> Reply {
        self.chat.settlement = Some("unconfirmed");
        self.chat.transient = true;
        self.retries = self.retries.max(1);
        self.reconcile()
    }

    fn reconnect(&mut self) -> Reply {
        self.retries = self.retries.saturating_add(1);
        if self.retries > 4 {
            return self.read_unconfirmed();
        }
        self.watch()
    }
}
