use base64::{engine::general_purpose::STANDARD, Engine};
use chat_core::{protocol::common::ErrorDetail, Client};
use prost::Message;
use serde_json::{json, Value};

const CHAT: &str = "00000000-0000-4000-8000-000000000001";
const FIRST: &str = "00000000-0000-4000-8000-000000000002";
const SECOND: &str = "00000000-0000-4000-8000-000000000003";
const OTHER: &str = "00000000-0000-4000-8000-000000000004";

const EMAIL: &str = "user@example.invalid";
const HISTORY: &str = "/memoh.agentsession.v1.AgentChatService/GetConversation";
const WATCH: &str = "/memoh.agentsession.v1.AgentChatService/WatchTurn";
const OBSERVE: &str = "/memoh.agentsession.v1.AgentObservationService/Observe";
const LOGIN: &str = "/memoh.iam.v1.AuthService/LoginWithPassword";
const TENANTS: &str = "/memoh.iam.v1.TenantService/ListMyTenants";

trait Reply: std::borrow::Borrow<Value> {
    /** Missing plans must never compare equal just because both paths index JSON null. */
    #[track_caller]
    fn request(&self) -> &Value {
        self.borrow()
            .get("request")
            .filter(|r| r.is_object())
            .expect("expected an RPC request")
    }

    fn request_id(&self) -> u32 {
        self.request()["id"].as_u64().unwrap() as u32
    }

    /** The RPC method determines its framing. Neither a mislabeled stream nor a bare
     * JSON feed should pass a check by declaring its own encoding. */
    #[track_caller]
    fn body(&self) -> Value {
        let request = self.request();
        let bytes = STANDARD
            .decode(request["bodyBase64"].as_str().unwrap())
            .unwrap();
        let method = request["path"].as_str().unwrap().rsplit('/').next();
        let content = &request["headers"]["Content-Type"];
        let payload = if matches!(method, Some("WatchTurn" | "Observe")) {
            assert_eq!(content, "application/connect+json");
            assert_eq!(bytes[0], 0);
            assert_eq!(&bytes[1..5], &((bytes.len() - 5) as u32).to_be_bytes());
            &bytes[5..]
        } else {
            assert_eq!(content, "application/json");
            &bytes[..]
        };
        serde_json::from_slice(payload).unwrap()
    }

    #[track_caller]
    fn assert_unary(&self, expected: Value) {
        let headers = &self.request()["headers"];
        assert_eq!(headers["Content-Type"], "application/json");
        assert_eq!(self.body(), expected);
    }

    #[track_caller]
    fn assert_captcha(&self, provider: &str, token: &str) {
        self.request()["headers"].assert_fields(json!({
            "X-Memoh-Captcha-Provider":provider, "X-Memoh-Captcha-Token":token
        }));
        assert!(self.body().get("captcha").is_none());
    }

    /** Match the named top-level fields exactly, leaving unrelated response data unconstrained. */
    #[track_caller]
    fn assert_fields(&self, expected: Value) {
        for (key, value) in expected.as_object().unwrap() {
            assert_eq!(&self.borrow()[key], value, "field {key}");
        }
    }

    /** A rejection cannot also authorize an outbound request. */
    #[track_caller]
    fn assert_error(&self, code: &str) {
        let reply = self.borrow();
        assert_eq!(reply["error"], code);
        assert!(reply.get("request").is_none(), "{reply}");
    }

    #[track_caller]
    fn assert_path(&self, path: &str) {
        assert_eq!(self.request()["path"], path);
    }

    #[track_caller]
    fn assert_path_suffix(&self, suffix: &str) {
        let path = self.request()["path"].as_str().unwrap();
        assert!(path.ends_with(suffix), "{path} does not end with {suffix}");
    }

    #[track_caller]
    fn assert_tenant(&self, tenant: &str) {
        assert_eq!(self.request()["headers"]["X-Memoh-Tenant-ID"], tenant);
    }

    #[track_caller]
    fn assert_array_len(&self, expected: usize) {
        assert_eq!(self.borrow().as_array().unwrap().len(), expected);
    }

    #[track_caller]
    fn assert_check_ids(&self, ids: &[&str]) {
        assert_eq!(self.body()["checkMessageIds"], json!(ids));
    }

    #[track_caller]
    fn assert_message_id(&self, id: &str) {
        assert_eq!(self.body()["messageId"], id);
    }

    #[track_caller]
    fn assert_stream_offset(&self, offset: &str) {
        self.assert_path_suffix("/WatchTurn");
        assert_eq!(self.body()["afterOffset"], offset);
    }

    #[track_caller]
    fn assert_redacted(&self, secret: &str) {
        assert!(!self.borrow().to_string().contains(secret));
    }
}

impl Reply for Value {}

trait Scenario {
    /** A bare operation has no arguments. Explicit scopes must survive dispatch verbatim. */
    fn act(&mut self, command: impl Into<Value>) -> Value;
    fn feed_plan(&mut self, plan: &Value, status: u16, bytes: &[u8], eof: bool) -> Value;

    fn receive(&mut self, plan: &Value, body: Value) -> Value {
        self.feed_plan(plan, 200, body.to_string().as_bytes(), true)
    }

    fn ack(&mut self, plan: &Value) -> Value {
        self.receive(plan, json!({}))
    }

    /** Use only for a round trip without intervening actions or request checks. */
    fn exchange(&mut self, command: impl Into<Value>, body: Value) -> Value {
        let plan = self.act(command);
        self.receive(&plan, body)
    }

    /** A string is a bare RPC error code. A full error preserves its encoded details. */
    fn http_error(&mut self, plan: &Value, status: u16, error: impl Into<Value>) -> Value {
        let body = match error.into() {
            Value::String(code) => json!({"code":code}),
            detail => detail,
        };
        self.feed_plan(plan, status, body.to_string().as_bytes(), true)
    }

    fn reject(&mut self, command: impl Into<Value>, status: u16, error: impl Into<Value>) -> Value {
        let plan = self.act(command);
        self.http_error(&plan, status, error)
    }

    fn stream(&mut self, plan: &Value, events: impl IntoIterator<Item = Value>) -> Value {
        self.feed_plan(plan, 200, &frame_bytes(events), false)
    }

    fn finish(&mut self, plan: &Value, frames: impl IntoIterator<Item = Value>) -> Value {
        let mut bytes = frame_bytes(frames);
        bytes.extend(envelope(json!({}), true));
        self.feed_plan(plan, 200, &bytes, true)
    }

    fn complete(&mut self, plan: &Value, clock: &str) -> Value {
        self.finish(plan, [json!({"completedTurnClock":clock})])
    }

    fn admit(&mut self, plan: &Value, id: &str) -> Value {
        self.receive(plan, json!({"conversationId":CHAT,"messageId":id}))
    }

    fn start_turn(&mut self) -> Value {
        self.chat("new", CHAT);
        let submit = self.act(first_input("test", "message"));
        self.admit(&submit, FIRST)
    }

    fn cancel_request(&mut self, plan: &Value, started: Option<bool>) {
        let mut cancel = json!({"op":"cancel","id":plan.request()["id"]});
        if let Some(started) = started {
            cancel["started"] = json!(started);
        }
        self.act(cancel);
    }

    fn send_text(&mut self, id: &str, text: &str) -> Value {
        self.act(json!({"op":"send","messageId":id,"text":text}))
    }

    fn draft(&mut self, text: &str) -> Value {
        self.act(json!({"op":"draft","text":text}))
    }

    fn chat(&mut self, op: &str, id: &str) -> Value {
        self.act(json!({"op":op,"conversationId":id}))
    }

    fn manage(&mut self, op: &str, tenant: impl Into<Value>) -> Value {
        let tenant: Value = tenant.into();
        self.act(json!({"op":op,"requestTenant":tenant,"conversationId":CHAT}))
    }

    #[track_caller]
    fn delete_and_check_checkpoint(&mut self) {
        let plan = self.chat("deleteSession", CHAT);
        assert_eq!(self.ack(&plan)["removeCheckpoint"], CHAT);
    }

    fn load_managed(&mut self, page: Value) -> Value {
        let open = json!({"op":"open","conversationId":CHAT,"managed":true});
        self.exchange(open, page)
    }

    fn load_chat(&mut self, page: Value) -> Value {
        let read = self.chat("open", CHAT);
        self.receive(&read, page)
    }

    fn enter_window(&mut self, page: Value) -> Value {
        let enter = json!({"op":"enter","conversationId":CHAT,"resume":true,"windowed":true});
        self.exchange(enter, page)
    }

    fn window_id(&mut self) -> u32 {
        self.act("view")["window"].as_u64().unwrap() as u32
    }

    #[track_caller]
    fn sign_in(&mut self, email: &str, id: &str, teams: &[&str]) {
        let plan = self.act(password_login(email));
        plan.assert_path(LOGIN);
        let body = json!({"outcome":1,"user":{"id":id},"activeTenantId":teams[0],"tenants":memberships(teams)});
        assert_eq!(self.receive(&plan, body)["kind"], "authenticated");
    }

    fn reject_credentials(&mut self, command: impl Into<Value>, code: &str) -> Value {
        let err = detail("unauthenticated", code, &[("action", "verify")]);
        self.reject(command, 401, err)
    }

    fn require_step_up(&mut self, plan: &Value) -> Value {
        let err = failure("iam.step_up_required", "action", "verify");
        self.http_error(plan, 403, err)
    }

    fn saved_checkpoint(&mut self) -> Value {
        self.act("checkpoint")["checkpoint"].take()
    }

    fn recover(&mut self, checkpoint: &Value) -> Value {
        self.act(json!({"op":"recover","checkpoint":checkpoint}))
    }

    fn select_tenant(&mut self, id: &str) -> Value {
        self.act(json!({"op":"selectTenant","tenantId":id}))
    }

    #[track_caller]
    fn assert_active(&mut self, plan: &Value, expected: bool) {
        let result = self.act(json!({"op":"active","id":plan.request()["id"]}));
        assert_eq!(result["active"], expected);
    }
}

impl Scenario for Client {
    fn act(&mut self, command: impl Into<Value>) -> Value {
        let mut command = match command.into() {
            Value::String(op) => json!({"op":op}),
            command => command,
        };
        if command.get("scope").is_none() {
            command["scope"] = json!(self.scope());
        }
        serde_json::from_str(&self.dispatch(&command.to_string())).unwrap()
    }

    fn feed_plan(&mut self, plan: &Value, status: u16, bytes: &[u8], eof: bool) -> Value {
        serde_json::from_str(&self.feed(plan.request_id(), status, bytes, eof)).unwrap()
    }
}

/** Keep literal wire fixtures separate from helpers that drive the client. Each
 * constructor takes typed inputs and produces an independent JSON value. */
macro_rules! fixtures {
    ($( $name:ident($($arg:ident: $ty:ty),*) => $shape:tt ),+ $(,)?) => {
        $(fn $name($($arg: $ty),*) -> Value { json!($shape) })+
    };
}

fixtures! {
    user(id: &str) => {"user":{"id":id}},
    empty_page() => {"items":[]},
    continued(item: Value, token: &str) => {"items":[item], "nextPageToken":token},
    membership(id: &str) => {"tenant":{"id":id}},
    roster(ids: &[&str]) => {"items": memberships(ids)},
}

fn memberships(ids: &[&str]) -> Vec<Value> {
    ids.iter().copied().map(membership).collect()
}

fn with_captcha(providers: Value, procedures: Value) -> Client {
    let mut c = Client::new();
    let captcha = json!({"providers":providers,"protectedProcedures":procedures});
    c.exchange("site", json!({"captcha":captcha}));
    c
}

fn otp_site(providers: Value, action: &str) -> Client {
    with_captcha(
        providers,
        json!({"/memoh.iam.v1.AuthService/SendEmailOTP":action}),
    )
}

fixtures! {
    send_code(email: &str) => {"op":"sendCode","email":email},
    password_login(email: &str) => {"op":"login","email":email,"password":"synthetic"},
    verify_code(challenge: &str) =>
        {"op":"verifyCode","email":EMAIL,"challengeId":challenge,"code":"123456"},
    register(password: &str, agreements: Value) =>
        {"op":"register","email":"a@example.invalid","password":password,"acceptedAgreements":agreements},
    complete_signup(agreements: Value) => {"op":"completeSignup","acceptedAgreements":agreements},
    documents(kind: &str, version: &str) => [{"type":kind, "version":version}],
    pending_signup(kind: &str, version: &str) =>
        {"pendingSignup":{"requiredLegalDocuments":documents(kind,version)}},
}

/** The password login fixture uses the legacy transport and two memberships. */
fn signed_in() -> Client {
    let mut c = Client::new();
    c.sign_in(" a@example.invalid ", "a", &["t", "other"]);
    c
}

fn new_chat_as_other_member(c: &mut Client) -> Value {
    c.sign_in("b@example.invalid", "b", &["t"]);
    c.chat("new", CHAT)
}

#[track_caller]
fn with_chat_page(account: Client) -> (Client, Client) {
    let page = account.fork_chat("a", "t").unwrap();
    (account, page)
}

fn new_chat() -> Client {
    let mut c = signed_in();
    c.chat("new", CHAT);
    c
}

fn running_turn() -> (Client, Value) {
    let mut c = signed_in();
    let watch = c.start_turn();
    (c, watch)
}

/** Pin the stream service before restoring the account through membership discovery. */
fn current_client() -> Client {
    let mut c = Client::new();
    let protocol = c.act(json!({"op":"protocol","streamService":true}));
    assert_eq!(protocol["streamService"], true);
    let list = c.exchange(json!({"op":"restoreSession","tenantId":"t"}), user("a"));
    c.receive(&list, roster(&["t"]));
    c
}

fn two_workspaces() -> Client {
    let mut c = current_client();
    c.exchange("tenants", roster(&["t", "other"]));
    c
}

#[track_caller]
fn with_management_page(tenant: &str) -> (Client, Client) {
    let mut account = two_workspaces();
    let page = account.fork_management("a", tenant).unwrap();
    (account, page)
}

fixtures! {
    send_draft(id: &str, model: &str) => {"op":"send","messageId":id,"providerId":"p","model":model},
    live_config() => {"op":"config","model":"m","providerId":"p","messageId":SECOND},
    position(index: &str) => {"commitIndex":index},
    final_text(index: &str, text: &str) => {"pos":position(index),"finalText":text},
    input_row(index: &str, text: &str) =>
        {"pos":position(index),"user":{"messageId":FIRST,"text":text}},
    work_range(first: &str, last: &str, revision: &str) =>
        {"op":"work","first":position(first),"last":position(last),"revision":revision},
    initialized(clock: &str) => {"conversationId":CHAT,"initialized":true,"turnClock":clock},
    state_only(state: &Value) => {"state":state},
    unchanged(state: &Value) => {"state":state,"unchanged":true},
    head_only(head: &str) => {"conversationId":CHAT,"initialized":true,"headCommitIndex":head},
    recorded(state: &Value) => {"state":state,"recordedMessageIds":[FIRST]},
    idle_page(clock: &str) => {"state":initialized(clock)},
    search_result() => {
        "offset":"1-0","toolCommitIndex":"7",
        "tool":{"instanceId":"t","name":"search","resultJson":"found"}
    },
}

fn first_input(model: &str, text: &str) -> Value {
    let mut command = send_draft(FIRST, model);
    command["text"] = json!(text);
    command
}

/** Keep the cursor's wire type and part index identical to the first visible row. */
fn paged_history(state: &Value, items: Value) -> Value {
    json!({"state":state,"nextBefore":items[0]["pos"],"items":items})
}

fn revised(mut state: Value, clock: &str) -> Value {
    state["revertClock"] = json!(clock);
    state
}

fn at_head(clock: &str, head: &str) -> Value {
    let mut state = initialized(clock);
    state["headCommitIndex"] = head.into();
    state
}

fn appendable(mut state: Value) -> Value {
    state["turnOpen"] = json!(true);
    state["activeMessageId"] = json!(FIRST);
    state["canAppend"] = json!(true);
    state
}

fn active_state() -> Value {
    appendable(at_head("3", "5"))
}

/** An omitted phase and an explicitly empty phase are distinct wire fixtures. */
fn ownerless_turn(stage: &str, running: bool, phase: Option<&str>) -> (Client, Value) {
    let mut c = current_client();
    let mut state = revised(at_head("40", "11"), "12");
    state["turnOpen"] = json!(running);
    state["stage"] = json!(stage);
    if let Some(phase) = phase {
        state["phase"] = json!(phase);
    }
    c.load_chat(state_only(&state));
    (c, state)
}

fn frame_bytes(events: impl IntoIterator<Item = Value>) -> Vec<u8> {
    events
        .into_iter()
        .flat_map(|event| envelope(event, false))
        .collect()
}

fn envelope(event: Value, end: bool) -> Vec<u8> {
    let payload = event.to_string();
    let mut frame = vec![if end { 2 } else { 0 }];
    frame.extend_from_slice(&(payload.len() as u32).to_be_bytes());
    frame.extend_from_slice(payload.as_bytes());
    frame
}

fn rpc_error(code: &str, detail: ErrorDetail) -> Value {
    json!({"code":code,"details":[{
        "type":"memoh.common.v1.ErrorDetail","value":STANDARD.encode(detail.encode_to_vec())
    }]})
}

fn detail(kind: &str, code: &str, fields: &[(&str, &str)]) -> Value {
    rpc_error(
        kind,
        ErrorDetail {
            code: code.into(),
            metadata: fields.iter().map(|&(k, v)| (k.into(), v.into())).collect(),
            ..Default::default()
        },
    )
}

fn failure(code: &str, key: &str, value: &str) -> Value {
    detail("failed_precondition", code, &[(key, value)])
}

fn admitted_failure(message: &str) -> Value {
    detail(
        "internal",
        "agentcore.wakeup_enqueue_failed",
        &[
            ("admitted_conversation_id", CHAT),
            ("admitted_message_id", message),
        ],
    )
}

#[test]
fn password_registration_returns_the_created_user_without_retaining_the_password() {
    let mut c = Client::new();
    let plan = c.act(register("secret1234", json!([])));
    plan.assert_path("/memoh.iam.v1.AuthService/RegisterWithPassword");
    let body = json!({"outcome":"AUTH_OUTCOME_AUTHENTICATED","user":{"id":"a"}});
    let result = c.receive(&plan, body);
    assert_eq!(result["kind"], "authenticated");
    assert_eq!(result["user"]["id"], "a");
    c.act("snapshot").assert_redacted("secret1234");
}

#[test]
fn challenges_are_not_sessions_and_passwords_are_never_snapshotted() {
    let mut c = Client::new();
    let plan = c.act(json!({"op":"login","email":"a@example.invalid","password":"secret1234"}));
    plan.assert_path(LOGIN);
    let body =
        json!({"outcome":"AUTH_OUTCOME_MFA_REQUIRED","mfaTicket":"ticket","mfaMethods":["totp"]});
    let result = c.receive(&plan, body);
    result.assert_fields(json!({"kind": "mfa", "mfaTicket": "ticket", "mfaMethods": ["totp"]}));
    c.act("sessions").assert_error("signed_out");
    c.act("snapshot").assert_redacted("secret1234");
}

#[test]
fn tenant_switch_fences_replies_and_draft_imports() {
    let mut c = signed_in();
    let old = c.act("sessions");
    old.assert_tenant("t");
    c.select_tenant("unknown").assert_error("not_a_member");
    c.chat("new", CHAT);
    let saved = c.draft("keep private");
    assert_eq!(saved["draft"]["text"], "keep private");
    c.assert_active(&old, true);
    c.select_tenant("other");
    c.assert_active(&old, false);
    c.receive(&old, empty_page()).assert_error("stale_request");
    c.chat("new", CHAT);
    c.act(json!({"op":"restore","draft":saved["draft"]}))
        .assert_error("wrong_scope");
    let current = c.act("sessions");
    c.act("logout");
    c.receive(&current, empty_page())
        .assert_error("stale_request");
    c.act("sessions").assert_error("signed_out");
}

#[test]
fn account_updates_survive_navigation_and_tenant_changes() {
    let mut c = signed_in();
    let profile = c.act(json!({"op":"profile","displayName":"Updated"}));
    c.chat("new", CHAT);
    c.select_tenant("other");
    let updated = c.receive(&profile, json!({"user":{"id":"a","displayName":"Updated"}}));
    assert_eq!(updated["user"]["displayName"], "Updated");
    c.act("sessions").assert_tenant("other");
}

#[test]
fn fragmented_frames_resume_without_resubmitting_and_reconcile_terminal_history() {
    let mut c = new_chat();
    let send = c.act(first_input("model", "hello"));
    let watch = c.admit(&send, FIRST);
    let id = watch.request_id();
    let text = "你好🐾";
    let clock = "9007199254740995";
    let head = "9007199254740994";
    let delta = json!({"textDelta":text,"outputIndex":"9007199254740993","offset":"9-0"});
    for byte in envelope(delta.clone(), false) {
        let reply = c.feed(id, 200, &[byte], false);
        assert!(!reply.contains("error"), "{reply}");
    }
    let next = c.finish(&watch, []);
    next.assert_path(WATCH);
    next.assert_stream_offset("9-0");
    let done = c.finish(&next, [delta, json!({"completedTurnClock":clock})]);
    done.assert_path(HISTORY);
    assert_eq!(c.act("snapshot")["preview"][0]["text"], text);
    let history = json!({
        "state":{"conversationId":CHAT,"turnClock":clock,"headCommitIndex":head,"revertClock":"1"},
        "items":[final_text(head, text)]
    })
    .to_string();
    let (first, rest) = history.as_bytes().split_at(history.find('🐾').unwrap() + 1);
    assert_eq!(c.feed_plan(&done, 200, first, false)["pending"], true);
    let result = c.feed_plan(&done, 200, rest, true);
    assert_eq!(result["history"][0]["finalText"], text);
    assert_eq!(result["preview"], json!([]));
}

#[test]
fn a_lost_admission_response_can_only_watch_the_original_id() {
    let mut c = new_chat();
    let send = c.act(first_input("x", "hello"));
    let uncertain = c.feed_plan(&send, 0, &[], true);
    uncertain.assert_path(WATCH);
    c.send_text(SECOND, "hello")
        .assert_error("turn_in_progress");
    let history = c.complete(&uncertain, "1");
    history.assert_path(HISTORY);
    history.assert_check_ids(&[FIRST]);
    let confirmed = c.receive(&history, recorded(&initialized("1")));
    confirmed.assert_fields(json!({
        "settlement": "completed", "draft": "",
        "request": null, "messageId": null, "recoverable": null, "localInput": null
    }));
    assert_eq!(c.send_text(SECOND, "next").body()["expectedTurnClock"], "1");
}

#[test]
fn concurrent_directory_and_stop_do_not_swallow_the_completion_read() {
    let (mut c, watch) = running_turn();
    let directory = c.act("sessions");
    let stop = c.act("stop");
    stop.assert_path("/memoh.agentsession.v1.AgentChatService/StopTurn");
    c.complete(&watch, "2").assert_path(HISTORY);
    c.receive(&directory, empty_page())["items"].assert_array_len(0);
    assert_eq!(c.ack(&stop), json!({}));
}

#[test]
fn failure_readback_releases_the_turn_and_preserves_later_edits() {
    let mut c = new_chat();
    c.draft("input");
    let plan = c.act(send_draft(FIRST, "test"));
    c.draft("next");
    let watch = c.admit(&plan, FIRST);
    let history = c.finish(&watch, [json!({"failureNotice":"failed"})]);
    let done = c.receive(
        &history,
        json!({"state":at_head("1", "1"),
        "items":[{"pos":position("1"),"failureNotice":"failed"}]}),
    );
    done.assert_fields(json!({"draft": "next", "messageId": null, "preview": []}));
    c.act(json!({"op":"send","messageId":SECOND}))
        .assert_path("/memoh.agentsession.v1.AgentChatService/SubmitControl");
}

#[test]
fn an_unloaded_existing_chat_cannot_be_submitted_as_new() {
    let mut c = signed_in();
    let open = c.chat("open", CHAT);
    c.act(json!({"op":"send","messageId":"id","text":"test","model":"m","providerId":"p"}))
        .assert_error("awaiting_history");
    c.receive(&open, json!({"state":{"conversationId":"another"}}))
        .assert_error("wrong_conversation");
    c.send_text("id", "again").assert_error("awaiting_history");
}

#[test]
fn pending_membership_pages_do_not_drop_the_current_tenant() {
    let mut c = signed_in();
    let next = c.exchange("tenants", continued(membership("other"), "2"));
    next.assert_path(TENANTS);
    c.receive(&next, roster(&["t"]))["items"].assert_array_len(2);
    let partial = json!({"op":"tenants","pageToken":"start"});
    let page = c.exchange(partial.clone(), continued(membership("other"), "next"));
    c.receive(&page, continued(membership("other"), "start"))
        .assert_error("invalid_cursor");
    c.exchange(partial, roster(&["other"]));
    assert_eq!(c.tenant_id(), "t");
    for broken in [json!({"items":{}}), json!({"nextPageToken":42})] {
        let last = c.exchange("tenants", continued(membership("other"), "2"));
        c.receive(&last, broken).assert_error("invalid_response");
        c.act("sessions").assert_tenant("t");
    }
}

#[test]
fn revoked_membership_cancels_live_requests_and_new_drafts() {
    let (mut c, watch) = running_turn();
    c.exchange("tenants", empty_page());
    c.finish(&watch, [json!({"textDelta":"private"})])
        .assert_error("stale_request");
    assert_eq!(c.act("snapshot")["conversationId"], "");
    c.chat("new", CHAT).assert_error("select_tenant");
}

#[test]
fn email_registration_requires_user_acceptance_and_cookie_continuation() {
    let mut c = Client::new();
    let site = c.act("site");
    site.assert_path("/memoh.site.v1.SiteService/GetSiteMeta");
    c.receive(&site, json!({"capabilities":{"authMethods":["email_otp"]}}));
    c.exchange(send_code(EMAIL), json!({"challengeId":"challenge"}));
    let verified = c.exchange(verify_code("challenge"), json!({"outcome":5}));
    assert_eq!(verified["kind"], "signup");
    let pending = c.act("pendingSignup");
    pending.assert_path("/memoh.iam.v1.AuthService/GetPendingSignup");
    c.receive(&pending, pending_signup("terms", "v"));
    c.act("completeSignup").assert_error("agreements_required");
    let cancel = c.act("cancelSignup");
    cancel.assert_path("/memoh.iam.v1.AuthService/CancelPendingSignup");
    c.ack(&cancel);
    c.act("sessions").assert_error("signed_out");
}

#[test]
fn delayed_login_cannot_publish_after_cancellation_and_logout() {
    let mut c = Client::new();
    let login = c.act(verify_code("a"));
    c.cancel_request(&login, None);
    c.receive(&login, json!({"outcome":1,"user":{"id":"a"}}))
        .assert_error("stale_request");
    c.act("sessions").assert_error("signed_out");
}

#[test]
fn late_ui_events_require_the_original_view_and_cannot_change_another_chat() {
    let mut c = signed_in();
    let old = c.chat("new", CHAT);
    c.chat("new", OTHER);
    c.act(json!({"op":"draft","text":"private","scope":old["scope"]}))
        .assert_error("stale_scope");
    let unscoped: Value =
        serde_json::from_str(&c.dispatch(r#"{"op":"draft","text":"private"}"#)).unwrap();
    unscoped.assert_error("scope_required");
    assert_eq!(c.act("snapshot")["draft"], "");
}

#[test]
fn challenge_headers_are_action_bound_and_never_in_the_protocol_body() {
    let mut c = Client::new();
    let mut command = send_code("sample@example.invalid");
    let challenge = c.reject(
        command.clone(),
        400,
        failure("captcha.challenge_required", "action", "send_email_otp"),
    );
    challenge.assert_fields(json!({
        "error": "captcha.challenge_required", "retryCaptcha": true, "action": "send_email_otp"
    }));
    command["captcha"] =
        json!({"provider":"turnstile","token":"synthetic","action":"register_with_password"});
    c.act(command.clone()).assert_error("invalid_captcha");
    command["captcha"]["action"] = json!("send_email_otp");
    let plan = c.act(command);
    plan.assert_captcha("turnstile", "synthetic");
    plan.assert_unary(json!({"email":"sample@example.invalid"}));
}

#[test]
fn settled_cancel_reconciles_and_expired_watch_does_not_resubmit() {
    let (mut c, watch) = running_turn();
    let err = failure("rpc.canceled", "settled_message_id", FIRST);
    let bytes = envelope(json!({"error":err}), true);
    let result = c.feed_plan(&watch, 200, &bytes, true);
    result.assert_path(HISTORY);
    let settled = c.receive(&result, idle_page("1"));
    settled.assert_fields(json!({"messageId": null, "settlement": "cancelled"}));
    let second = c.send_text(SECOND, "message");
    assert_eq!(second.body()["expectedTurnClock"], "1");
    let next = c.admit(&second, SECOND);
    let read = c.http_error(&next, 404, "not_found");
    read.assert_path(HISTORY);
    let result = c.receive(&read, idle_page("1"));
    result.assert_fields(json!({"settlement": "unconfirmed", "recoverable": "message"}));
}

#[test]
fn resume_after_a_settled_cancel_retries_the_history_read_only() {
    let (mut c, watch) = running_turn();
    let err = failure("rpc.canceled", "settled_message_id", FIRST);
    let history = c.http_error(&watch, 400, err);
    c.http_error(&history, 503, "unavailable");
    let resumed = c.act("resume");
    resumed.assert_path(HISTORY);
    resumed.assert_check_ids(&[FIRST]);
    let recovered = c.receive(&resumed, idle_page("1"));
    recovered.assert_fields(json!({"settlement": "cancelled", "recoverable": "message"}));
}

#[test]
fn model_and_compaction_controls_keep_the_editor_and_reconcile_without_a_new_turn() {
    let mut c = new_chat();
    c.act(json!({"op":"compact","messageId":FIRST}))
        .assert_error("not_initialized");
    let mut state = at_head("9007199254740993", "5");
    c.load_chat(state_only(&state));
    c.draft("still editing");
    for (id, action, expected) in [
        (
            FIRST,
            "config",
            json!({"providerId":"p","model":"new","reasoningEffort":"high","serviceTier":"","resume":false}),
        ),
        (SECOND, "compact", json!({"resume":false})),
    ] {
        let control = c.act(
            json!({"op":action,"messageId":id,"providerId":"p","model":"new",
            "reasoningEffort":"high","serviceTier":"","text":"must not leak"}),
        );
        control.assert_unary(json!({"conversationId":CHAT,"messageId":id,
            "expectedTurnClock":"9007199254740993",(action):expected}));
        let watch = c.admit(&control, id);
        watch.assert_message_id(id);
        let read = c.finish(&watch, [json!({"controlApplied":{}})]);
        read.assert_path(HISTORY);
        c.http_error(&read, 503, "unavailable");
        let retry = c.act("resume");
        assert_eq!(retry.request()["path"], read.request()["path"]);
        state["settings"] = json!({"providerId":"p","model":"new"});
        let done = c.receive(&retry, unchanged(&state));
        assert_eq!(done["state"]["settings"]["model"], "new");
        done.assert_fields(json!({
            "draft": "still editing", "settlement": "completed",
            "messageId": null, "localInput": null
        }));
    }
}

#[test]
fn revision_conflict_retries_once_without_the_old_boundary() {
    let mut c = signed_in();
    c.load_chat(state_only(&revised(initialized("3"), "1")));
    let conflict = failure("agentcore.clock_conflict", "ignored", "x");
    let next = c.reject("history", 409, conflict.clone());
    next.assert_unary(json!({"conversationId":CHAT}));
    c.http_error(&next, 409, conflict)
        .assert_error("agentcore.clock_conflict");
}

#[test]
fn cancelled_before_dispatch_recovers_draft_while_unknown_send_only_resumes() {
    let mut c = new_chat();
    c.draft("first");
    let plan = c.act(send_draft(FIRST, "x"));
    c.assert_active(&plan, true);
    c.cancel_request(&plan, Some(false));
    c.assert_active(&plan, false);
    c.act("snapshot")
        .assert_fields(json!({"draft": "first", "messageId": null}));
    let second = c.act(send_draft(SECOND, "x"));
    c.cancel_request(&second, Some(true));
    c.act("resume").assert_path(WATCH);
}

#[test]
fn failed_initialization_and_id_reuse_are_not_new_commands() {
    let mut c = signed_in();
    c.chat("new", "oops").assert_error("invalid_uuid");
    c.load_chat(json!({"state":{"conversationId":CHAT,"phase":"failed","initialized":false}}));
    c.send_text(FIRST, "oops").assert_error("not_initialized");
    assert_eq!(c.chat("new", OTHER)["conversationId"], OTHER);
    let command = first_input("model", "draft");
    c.reject(command.clone(), 400, "invalid_argument");
    c.act(command).assert_error("duplicate_message");
}

#[test]
fn observe_rechecks_activity_then_joins_the_original_owner_and_guards_late_frames() {
    let mut c = signed_in();
    let state = at_head("2", "2");
    c.load_chat(state_only(&state));
    let observe = c.act("observe");
    observe.assert_path(OBSERVE);
    assert_eq!(observe.body()["conversationId"], CHAT);
    let state = appendable(state);
    let check = c.finish(&observe, [state_only(&state)]);
    check.assert_path("/memoh.agentsession.v1.AgentObservationService/GetConversationState");
    let watch = c.receive(&check, state_only(&state));
    assert_eq!(watch["snapshot"]["state"], state);
    watch.assert_message_id(FIRST);
    let join = c.send_text(SECOND, "also");
    join.assert_unary(json!({"expectedTurnClock":"2","conversationId":CHAT,"messageId":SECOND,"input":{"text":"also"}}));
    let receipt = c.admit(&join, SECOND);
    assert_eq!(receipt["admitted"], true);
    assert!(receipt.get("request").is_none());
    assert_eq!(c.act("snapshot")["messageId"], FIRST);
    let read = c.complete(&watch, "3");
    read.assert_check_ids(&[FIRST, SECOND]);
    let done = at_head("3", "5");
    c.receive(
        &read,
        json!({"state":done,"recordedMessageIds":[FIRST, SECOND]}),
    );
    c.exchange("history", unchanged(&done));
    assert_eq!(c.act("view")["recordedMessageIds"], json!([FIRST, SECOND]));
    let late = c.act("observe");
    c.chat("new", OTHER);
    c.finish(&late, [state_only(&state)])
        .assert_error("stale_request");
}

#[test]
fn queued_owner_and_hidden_pages_do_not_lose_the_anchor() {
    let mut c = signed_in();
    let state = json!({
        "conversationId":CHAT,"turnOpen":true,"headCommitIndex":"8",
        "pending":[{"messageId":FIRST}]
    });
    let page = c.load_chat(json!({"state":state,"nextBefore":position("6")}));
    assert_eq!(page.body()["before"]["commitIndex"], "6");
    let watch = c.receive(
        &page,
        json!({"state":state,"items":[final_text("3", "first visible")]}),
    );
    watch.assert_message_id(FIRST);
    assert_eq!(
        watch["snapshot"]["history"][0]["finalText"],
        "first visible"
    );
}

#[test]
fn model_projection_and_session_pagination_preserve_the_protocol() {
    let mut c = signed_in();
    let provider = |id: &str, model: &str| {
        json!({
            "id":id,"enabled":true,"responses":{"defaultModel":model},"capabilities":{"transport":1}
        })
    };
    let first = continued(provider("a", "fallback"), "more");
    let second = c.exchange("providers", first);
    assert_eq!(second.body()["pageToken"], "more");
    let mut hidden = provider("b", "hidden");
    hidden["hasModelCatalog"] = json!(true);
    let page = c.receive(&second, json!({"items":[
        hidden,
        {"id":"c","enabled":true,"messages":{"defaultModel":"yes"},"capabilities":{"transport":"PROVIDER_TRANSPORT_HTTP"},
         "models":[{"id":"no","supportsTools":false},{"id":"alternate"},{"id":"yes"}]},
        {"id":"d","enabled":true,"acp":{},"capabilities":{"transport":1},"models":[{"id":"hidden"}]}
    ]}));
    page["models"].assert_array_len(3);
    assert_eq!(page["models"][0]["slug"], "fallback");
    assert_eq!(page["models"][1]["slug"], "yes");
    assert_eq!(page["models"][2]["slug"], "alternate");
    let raw = json!({
        "items":[{"conversationId":CHAT,"turnClock":"9007199254740999"}],
        "prevPageToken":"prev","nextPageToken":"next"
    });
    assert_eq!(c.exchange("sessions", raw.clone()), raw);
}

#[test]
fn legal_changes_require_new_explicit_consent_and_do_not_forward_old_versions() {
    let mut c = Client::new();
    c.exchange("pendingSignup", pending_signup("terms", "2"));
    for agreements in [json!([]), documents("terms", "1")] {
        c.act(complete_signup(agreements))
            .assert_error("agreements_required");
    }
    let command = complete_signup(documents("terms", "2"));
    let result = c.reject(
        command.clone(),
        400,
        failure("iam.legal_acceptance_required", "action", "refresh"),
    );
    result.assert_fields(json!({"error": "iam.legal_acceptance_required", "action": "refresh"}));
    c.act(command).assert_error("refresh_agreements");
}

#[test]
fn disabled_tenants_are_not_selectable_and_device_pages_are_complete() {
    let mut c = signed_in();
    let result = c.exchange(
        "tenants",
        json!({"items":[
            {"tenant":{"id":"t"}},
            {"tenant":{"id":"z","status":"DELETED","suspended":true}},
            {"tenant":{"id":"o","deleteAfter":"soon"}}
        ]}),
    );
    result["items"].assert_array_len(1);
    c.select_tenant("z").assert_error("not_a_member");
    let more = c.exchange("devices", continued(json!({"id":"d1"}), "next"));
    assert_eq!(more.body()["pageToken"], "next");
    let result = c.receive(&more, json!({"items":[{"id":"d2","isCurrent":true}]}));
    result["items"].assert_array_len(2);
    assert_eq!(result["currentSessionId"], "d2");
    assert_eq!(result["devices"]["current_session_id"], "d2");
    assert_eq!(result["devices"]["sessions"][1]["id"], "d2");
    let empty = c.exchange("devices", json!({}));
    empty.assert_fields(
        json!({"currentSessionId":null,"devices":{"current_session_id":"","sessions":[]}}),
    );
}

#[test]
fn expired_owner_is_not_reopened_while_server_still_lists_it() {
    let (mut c, watch) = running_turn();
    let read = c.http_error(&watch, 404, "not_found");
    let mut state = initialized("1");
    state["turnOpen"] = json!(true);
    state["activeMessageId"] = json!(FIRST);
    let snapshot = c.receive(&read, state_only(&state));
    assert!(snapshot.get("request").is_none());
    snapshot.assert_fields(json!({"settlement": "unconfirmed", "recoverable": "message"}));
}

#[test]
fn another_member_in_the_same_tenant_cannot_restore_an_old_view_or_pending_input() {
    let (mut c, pending) = running_turn();
    let old_scope = c.scope();
    let draft = c.draft("private");
    let saved = c.saved_checkpoint();
    assert_eq!(saved["inputs"][0]["text"], "message");
    c.exchange("logout", json!({}));
    let current = new_chat_as_other_member(&mut c);
    assert_eq!(c.user_id(), "b");
    assert_eq!(c.tenant_id(), "t");
    assert_eq!(current["conversationId"], CHAT);
    assert_ne!(c.scope(), old_scope);
    c.finish(
        &pending,
        [json!({"textDelta":"private reply","requestIndex":1})],
    )
    .assert_error("stale_request");
    for command in [
        json!({"op":"restore","draft":draft["draft"]}),
        json!({"op":"recover","checkpoint":saved}),
    ] {
        c.act(command).assert_error("wrong_scope");
    }
    for op in ["send", "config", "compact", "stop"] {
        let late = c.act(json!({"op":op,"messageId":SECOND,"scope":old_scope,
            "conversationId":CHAT,"text":"late","providerId":"p","model":"example"}));
        late.assert_error("stale_scope");
    }
    assert_eq!(c.act("snapshot"), current);
}

#[test]
fn step_up_requires_explicit_retry_of_the_protected_action() {
    let mut c = signed_in();
    let command = json!({"op":"revokeDevice","sessionId":"another"});
    let revoke = c.act(command.clone());
    let challenge = c.require_step_up(&revoke);
    challenge.assert_error("iam.step_up_required");
    assert_eq!(challenge["action"], "verify");
    let begin = c.act(json!({"op":"beginStepUp","preferredMethod":"totp"}));
    begin.assert_unary(json!({"preferredMethod":"totp"}));
    let options = json!({"methods":["totp"]});
    assert_eq!(c.receive(&begin, options.clone()), options);
    let answer = c.act(json!({"op":"verifyStepUp","totpCode":"123456"}));
    answer.assert_unary(json!({"totpCode":"123456"}));
    assert_eq!(c.ack(&answer), json!({}));
    let retry = c.act(command);
    retry.assert_path("/memoh.iam.v1.AccountService/RevokeSession");
    retry.assert_unary(json!({"sessionId":"another"}));
    assert_ne!(retry.request()["id"], revoke.request()["id"]);
    assert_eq!(c.ack(&retry), json!({}));
    c.act("snapshot").assert_redacted("123456");
}

#[test]
fn saved_input_restores_without_issuing_a_second_write() {
    let (mut c, _) = running_turn();
    c.draft("new edit");
    let saved = c.saved_checkpoint();
    assert_eq!(saved["inputs"][0]["messageId"], FIRST);
    let mut next = signed_in();
    let restore = next.recover(&saved);
    restore.assert_path(HISTORY);
    restore.assert_check_ids(&[FIRST]);
    let snapshot = next.receive(&restore, recorded(&initialized("1")));
    snapshot.assert_fields(json!({"draft": "new edit", "joined": []}));
    next.select_tenant("other");
    next.recover(&saved).assert_error("wrong_scope");
}

#[test]
fn page_lease_checks_the_principal_and_keeps_background_work_independent() {
    let account = signed_in();
    assert!(account.fork_chat("b", "t").is_err());
    assert!(account.fork_chat("a", "other").is_err());
    let (mut account, mut page) = with_chat_page(account);
    let open = page.chat("open", CHAT);
    let retry = page.http_error(&open, 503, "unavailable");
    assert_eq!(retry.request()["path"], open.request()["path"]);
    assert!(retry.request()["delayMs"].as_u64().unwrap() > 0);
    let state = at_head("9007199254740993", "4");
    page.receive(&retry, state_only(&state));
    let observe = page.act("follow");
    observe.assert_path(OBSERVE);
    assert!(page.act("follow").get("request").is_none());
    let next = page.finish(&observe, []);
    assert_eq!(next.request()["path"], observe.request()["path"]);
    assert!(next.request()["delayMs"].as_u64().unwrap() > 0);
    let submit = page.send_text(FIRST, "hello");
    assert_eq!(submit.body()["expectedTurnClock"], "9007199254740993");
    let watch = page.admit(&submit, FIRST);
    let delta = json!({"requestIndex":1,"textDelta":"🐾","offset":"1-0"});
    page.stream(&watch, [delta.clone()]);
    let live = page.act("view");
    assert!(live.get("history").is_none());
    assert_eq!(live["live"]["messageId"], FIRST);
    assert_eq!(live["canSend"], false);
    assert_eq!(page.read_slot(0).unwrap().read(), "🐾");
    page.stream(&watch, [delta]);
    assert_eq!(page.read_slot(0).unwrap().read(), "🐾");
    page.act("older").assert_error("no_older_page");
    let read = page.complete(&watch, "9007199254740994");
    let lag = page.receive(&read, state_only(&state));
    assert_eq!(lag.request()["path"], read.request()["path"]);
    let done = page.receive(&lag, recorded(&at_head("9007199254740994", "5")));
    assert_eq!(done["settlement"], "completed");
    assert_eq!(page.act("view")["canSend"], true);
    assert!(page.read_slot(0).is_none());
    assert!(account.act("snapshot")["messageId"].is_null());
    account.act("logout");
    assert!(account.fork_chat("a", "t").is_err());
}

#[test]
fn range_reads_pin_revision_and_never_forward_private_reasoning() {
    let mut c = signed_in();
    c.load_chat(state_only(&revised(at_head("1", "9007199254740999"), "8")));
    c.exchange(work_range("2", "3", "8"), json!([]))
        .assert_error("invalid_response");
    let records = c.act(
        json!({"op":"records","first":"9007199254740994","last":"9007199254740999","revision":"8"}),
    );
    records.assert_path("/memoh.agentsession.v1.AgentObservationService/GetConversationHistory");
    assert_eq!(
        records.body()["range"]["afterCommitIndex"],
        "9007199254740993"
    );
    let work = c.act(work_range("2", "4", "8"));
    let next = c.receive(
        &records,
        json!({"revertClock":"8","items":[
        {"commitType":"Work.Reasoning","diagnostic":"private thought"}],
        "next":{"afterCommitIndex":"9007199254740995"}}),
    );
    next.body()["range"].assert_fields(json!({
        "expectedRevertClock": "8", "upToCommitIndex": "9007199254740999"
    }));
    let result = c.receive(
        &next,
        json!({"items":[{
            "pos":{"commitIndex":"9007199254740996","partIndex":1},
            "message":{},"createdAt":"2026-12-28T12:30:00Z"
        }]}),
    );
    assert_eq!(result["records"]["9007199254740996:1"]["thoughts"], 1);
    result.assert_redacted("private thought");
    let more = c.receive(
        &work,
        json!({"items":[final_text("2", "a")],"nextFirst":position("3")}),
    );
    assert_eq!(more.body()["first"]["commitIndex"], "3");
    c.receive(&more, json!({"nextFirst":position("3")}))
        .assert_error("invalid_cursor");
    c.act(work_range("1", "2", "4"))
        .assert_error("history_changed");
}

#[test]
fn a_session_hint_never_authenticates_or_selects_a_tenant_before_verification() {
    let hint = signed_in().act("sessionHint");
    assert_eq!(hint, json!({"version":1,"userId":"a","tenantId":"t"}));
    let mut c = Client::new();
    let restore = json!({"op":"restoreSession","hint":hint});
    let plan = c.act(restore.clone());
    plan.assert_path("/memoh.iam.v1.AccountService/GetMe");
    plan.assert_unary(json!({}));
    c.act("sessions").assert_error("signed_out");
    c.receive(&plan, user("b")).assert_error("account_changed");
    assert!(c.user_id().is_empty());
    let check = c.exchange(restore.clone(), user("a"));
    check.assert_path(TENANTS);
    assert!(c.user_id().is_empty());
    let next = c.receive(&check, continued(membership("t"), "more"));
    assert!(c.tenant_id().is_empty());
    assert_eq!(
        c.receive(&next, roster(&["unrelated"]))["activeTenantId"],
        "t"
    );
    let profile = c.act(json!({"op":"profile","displayName":"a"}));
    c.exchange("logout", json!({}));
    c.receive(&profile, user("a")).assert_error("stale_request");
    let list = c.exchange(restore, user("a"));
    let denied = c.receive(
        &list,
        json!({"items":[{"tenant":{"id":"t","status":"DELETED","suspended":true}}]}),
    );
    assert_eq!(denied["activeTenantId"], "");
    c.act("sessions").assert_error("select_tenant");
}

#[test]
fn invalid_profile_never_commits_a_restored_identity() {
    let mut c = Client::new();
    let scope = c.scope();
    let invalid = json!({"user":{"id":"a","handle":123}});
    let list = c.exchange("restoreSession", invalid);
    list.assert_path(TENANTS);
    c.receive(&list, roster(&["t"]))
        .assert_error("invalid_user");
    assert_eq!(c.scope(), scope);
    assert!(c.user_id().is_empty() && c.tenant_id().is_empty());
    c.act("sessions").assert_error("signed_out");
}

#[test]
fn cancelling_or_expiring_restoration_discards_the_staged_identity() {
    let mut c = Client::new();
    let list = c.exchange("restoreSession", user("a"));
    c.cancel_request(&list, None);
    c.receive(&list, empty_page()).assert_error("stale_request");
    assert_eq!(c.user_id(), "");
    c.reject("restoreSession", 401, "unauthenticated")
        .assert_error("signed_out");
    assert_eq!(c.user_id(), "");
}

#[test]
fn recover_control_watches_the_original_id_and_waits_for_reconciliation() {
    let mut c = signed_in();
    let page = state_only(&at_head("1", "5"));
    c.load_chat(page.clone());
    c.draft("second edit");
    c.act(json!({"op":"compact","messageId":FIRST}));
    let saved = c.saved_checkpoint();
    assert_eq!(saved["control"], FIRST);
    saved.assert_redacted("compact");
    let mut next = signed_in();
    let recover = json!({"op":"recover","checkpoint":saved,"managed":true});
    let retry = next.reject(recover, 503, "unavailable");
    assert_eq!(retry.request()["delayMs"], 1000);
    assert_eq!(next.saved_checkpoint(), saved);
    let watch = next.receive(&retry, page.clone());
    watch.assert_path(WATCH);
    watch.assert_message_id(FIRST);
    assert_eq!(next.act("view")["live"]["configuring"], true);
    let read = next.finish(&watch, [json!({"controlApplied":{}})]);
    let done = next.receive(&read, page);
    done.assert_fields(json!({"draft": "second edit", "settlement": "completed"}));
    assert!(next.saved_checkpoint()["control"].is_null());
    let mut bad = saved;
    bad["control"] = json!("bad-id");
    assert!(next.recover(&bad)["error"].is_string());
}

#[test]
fn final_history_retires_a_late_stop_before_the_next_input() {
    let (mut c, watch) = running_turn();
    let stop = c.act("stop");
    let history = c.complete(&watch, "2");
    c.receive(&history, idle_page("2"));
    assert_eq!(c.act("view")["canSend"], true);
    let second = c.send_text(SECOND, "next");
    c.admit(&second, SECOND);
    c.ack(&stop).assert_error("stale_request");
    c.act("view")
        .assert_fields(json!({"stopping": false, "canStop": true}));
}

#[test]
fn lost_receipt_allows_manual_draft_recovery_only_after_an_idle_read() {
    let (mut c, _) = running_turn();
    let saved = c.saved_checkpoint();
    let mut next = signed_in();
    let read = next.recover(&saved);
    next.act("restoreInput");
    assert_eq!(next.act("view")["draft"], "");
    let page = idle_page("1");
    next.receive(&read, page.clone());
    assert_eq!(next.act("view")["recoverable"], "message");
    next.draft("later edit");
    next.act("restoreInput");
    assert_eq!(next.act("view")["draft"], "later edit");
    next.draft("");
    let refresh = next.act("history");
    next.act("restoreInput");
    assert_eq!(next.act("view")["draft"], "");
    next.receive(&refresh, page);
    assert!(next.act("restoreInput")["request"].is_null());
    let draft = next.saved_checkpoint();
    draft.assert_fields(json!({"text": "message", "inputs": []}));
}

#[test]
fn stream_retry_delays_match_the_web_transport_and_reset_after_progress() {
    let (mut c, mut watch) = running_turn();
    let progress = json!({"offset":"new","textDelta":"text"});
    for (frame, delay) in [(None, 1000), (None, 2000), (Some(progress), 1000)] {
        watch = c.finish(&watch, frame);
        assert_eq!(watch.request()["delayMs"], delay);
    }
    assert_eq!(watch.body()["afterOffset"], "new");
}

#[test]
fn revoked_page_cannot_read_write_or_accept_a_late_reply_even_after_reselection() {
    let (mut account, mut page) = with_chat_page(signed_in());
    let watch = page.start_turn();
    account.select_tenant("other");
    account.select_tenant("t");
    for command in [
        json!({"op":"view"}),
        json!({"op":"draft","text":"stale"}),
        json!({"op":"stop"}),
    ] {
        page.act(command).assert_error("stale_scope");
    }
    page.finish(&watch, []).assert_error("stale_scope");
    assert!(page.fork_chat("a", "t").is_err());
    assert_eq!(page.user_id(), "");
    let mut other = account.fork_chat("a", "t").unwrap();
    let me = account.act("me");
    account.act("invalidate");
    assert_eq!(account.user_id(), "");
    account
        .receive(&me, user("a"))
        .assert_error("stale_request");
    other.act("snapshot").assert_error("stale_scope");
}

#[test]
fn unconfirmed_input_survives_disk_restart_alongside_a_new_draft_until_echo() {
    let (mut c, watch) = running_turn();
    c.draft("second edit");
    let read = c.http_error(&watch, 404, "not_found");
    let state = initialized("1");
    c.receive(&read, state_only(&state));
    let saved = json!({"hint":c.act("sessionHint"), "page":c.saved_checkpoint()});
    let path = std::env::temp_dir().join(format!("chat-restore-{}.json", std::process::id()));
    let mut file = std::fs::File::create_new(&path).unwrap();
    serde_json::to_writer(&mut file, &saved).unwrap();
    drop(file);
    drop(c);
    let data = std::fs::read(&path).unwrap();
    std::fs::remove_file(path).unwrap();
    let data: Value = serde_json::from_slice(&data).unwrap();
    data.assert_redacted("synthetic");
    let mut next = Client::new();
    let list = next.exchange(
        json!({"op":"restoreSession","hint":data["hint"]}),
        user("a"),
    );
    assert_eq!(next.receive(&list, roster(&["t"]))["activeTenantId"], "t");
    let read = next.recover(&data["page"]);
    read.assert_check_ids(&[FIRST]);
    next.receive(&read, state_only(&state));
    next.act("view")
        .assert_fields(json!({"recoverable": "message", "draft": "second edit"}));
    next.exchange("history", recorded(&state));
    assert!(next.act("view")["recoverable"].is_null());
    assert_eq!(next.saved_checkpoint()["inputs"], json!([]));
}

#[test]
fn stop_blocks_append_even_when_the_last_remote_state_allowed_it() {
    let mut c = signed_in();
    c.load_chat(state_only(&appendable(initialized("2"))));
    let stop = c.act("stop");
    c.send_text(SECOND, "pending")
        .assert_error("turn_in_progress");
    c.ack(&stop);
    c.send_text(SECOND, "pending")
        .assert_error("turn_in_progress");
}

#[test]
fn rejected_first_input_and_later_edit_are_independently_restorable() {
    let mut c = new_chat();
    let send = c.act(first_input("m", "first"));
    c.draft("second");
    c.http_error(&send, 400, "invalid_argument");
    let checkpoint = c.saved_checkpoint();
    let page = signed_in().recover(&checkpoint);
    page.assert_fields(json!({"draft": "second", "recoverable": "first"}));
    assert!(page.get("request").is_none());
}

#[test]
fn tab_storage_recovers_only_the_active_scope_and_removes_confirmed_entries() {
    let (mut c, watch) = running_turn();
    let saved = c.act(json!({"op":"cache","storage":"{invalid"}));
    let raw = saved["storage"].as_str().unwrap();
    assert!(raw.contains(FIRST));
    assert!(!raw.contains("synthetic"));
    let mut next = signed_in();
    let enter = json!({"op":"enter","conversationId":CHAT,"storage":raw,"resume":true});
    let mut edited = enter.clone();
    edited["control"] = json!("bad");
    edited["text"] = json!("next");
    let read = next.act(edited);
    read.assert_check_ids(&[FIRST]);
    next.receive(&read, recorded(&initialized("2")));
    let cache = json!({"op":"cache","storage":raw});
    assert_eq!(next.act(cache.clone())["storage"], "");
    assert_eq!(next.act("view")["draft"], "next");
    next.select_tenant("other");
    assert!(next.act(enter).body()["checkMessageIds"].is_null());
    assert_eq!(next.act(cache)["storage"], raw);
    assert!(watch["request"].is_object());
}

#[test]
fn tab_recovery_checks_embedded_identity_and_validates_replacement_inputs_atomically() {
    let (mut page, _) = running_turn();
    let mut checkpoint = page.act("checkpoint");
    let mut saved = checkpoint["checkpoint"].take();
    let slot = checkpoint["checkpointKey"].as_str().unwrap();
    saved["tenantId"] = json!("other");
    saved["rejected"] = json!("private");
    let mut enter = json!({"op":"enter","conversationId":CHAT,
        "storage":json!({slot:saved.to_string()}).to_string(),"text":"edit"});
    let mut next = signed_in();
    next.act(enter.clone());
    let clean = next.saved_checkpoint();
    clean.assert_fields(json!({"inputs": [], "rejected": null, "text": "edit"}));
    let file = json!({"messageId":SECOND,"text":"","attachmentOnly":true});
    enter["inputs"] = json!([file, file]);
    next.act(enter.clone()).assert_error("invalid_draft");
    assert_eq!(next.saved_checkpoint(), clean);
    enter["inputs"] = json!([file]);
    enter["control"] = json!(SECOND);
    next.act(enter).assert_check_ids(&[SECOND]);
    assert_eq!(next.saved_checkpoint()["inputs"], json!([file]));
}

#[test]
fn effects_report_the_original_owner_once_and_keep_append_errors_off_history() {
    let (mut c, watch) = running_turn();
    c.exchange("history", state_only(&appendable(initialized("1"))));
    let append = c.send_text(SECOND, "also");
    c.http_error(&append, 400, "invalid_argument");
    let view = c.act(json!({"op":"updates","action":"send","failed":true}));
    assert_eq!(view["errorSlot"], "turn");
    let read = c.complete(&watch, "2");
    c.receive(&read, recorded(&initialized("2")));
    let result = c.act(json!({"op":"updates","action":"send","published":true}));
    result.assert_fields(json!({
        "reply": {"messageId": FIRST, "status": "completed"},
        "invalidateDirectory": true
    }));
    assert!(c.act(json!({"op":"updates","action":"history"}))["reply"].is_null());
}

#[test]
fn protocol_is_pinned_before_login_and_never_probed_by_writing() {
    let mut old = signed_in();
    old.act(json!({"op":"protocol","streamService":true}))
        .assert_error("already_signed_in");
    assert!(old.chat("deleteSession", CHAT)["request"].is_null());
    let (mut c, mut page) = with_chat_page(current_client());
    let watch = page.start_turn();
    watch.assert_path("/memoh.agentsession.v1.AgentStreamService/WatchTurn");
    page.act("observe")
        .assert_path("/memoh.agentsession.v1.AgentStreamService/Observe");
    let rename = c.act(json!({"op":"renameSession","conversationId":CHAT,"title":"  name  "}));
    rename.assert_unary(json!({"conversationId":CHAT,"title":"name"}));
    assert_eq!(c.ack(&rename)["invalidateDirectory"], true);
    let set_archived =
        |archived: bool| json!({"op":"archiveSession","conversationId":CHAT,"archived":archived});
    let code = "agentcore.schedule_archive_conflict";
    let conflict = c.reject(
        set_archived(true),
        400,
        failure(code, "conversation_id", CHAT),
    );
    conflict.assert_fields(json!({"error": code, "invalidateDirectory": null, "request": null}));
    assert_eq!(page.user_id(), "a");
    let archive = c.act(set_archived(false));
    assert_eq!(archive.body()["archived"], false);
    c.ack(&archive);
    let other = c.chat("detail", OTHER);
    let detail = c.chat("detail", CHAT);
    c.receive(&other, json!({"state":{"conversationId":CHAT}}))
        .assert_error("wrong_conversation");
    let result = c.receive(
        &detail,
        json!({
            "state":{"conversationId":CHAT,"turnOpen":true},
            "items":[{"user":{"text":"title"}}]
        }),
    );
    assert_eq!(result["title"], "title");
    c.chat("deleteSession", CHAT)
        .assert_error("turn_in_progress");
    let read = page.complete(&watch, "1");
    page.receive(&read, idle_page("1"));
    let del = c.chat("deleteSession", CHAT);
    del.assert_tenant("t");
    assert_eq!(c.ack(&del)["removeCheckpoint"], CHAT);
    page.send_text(SECOND, "stale").assert_error("stale_scope");
}

#[test]
fn branch_controls_pin_revision_and_discard_reads_started_before_revert() {
    let mut c = current_client();
    let open = c.chat("open", CHAT);
    assert_eq!(open.body()["includeOpenWork"], true);
    let state = revised(at_head("2", "11"), "9007199254740999");
    c.receive(&open, state_only(&state));
    let fork = c.act(json!({"op":"fork","targetConversationId":OTHER,"targetCommitIndex":"10"}));
    assert_eq!(fork.body()["expectedRevertClock"], "9007199254740999");
    c.receive(&fork, json!({"conversationId":CHAT}))
        .assert_error("wrong_conversation");
    let old = c.act("history");
    let read = c.exchange(
        json!({"op":"revert","targetCommitIndex":"5"}),
        json!({"state":{"conversationId":CHAT,"revertClock":"9007199254741000"}}),
    );
    read.body()
        .assert_fields(json!({"conversationId": CHAT, "knownHeadCommitIndex": null}));
    c.receive(&old, state_only(&state))
        .assert_error("stale_request");
    assert!(c.send_text(FIRST, "early")["request"].is_null());
}

#[test]
fn parked_turn_and_segmented_work_have_distinct_wire_targets() {
    let (mut c, _) = ownerless_turn("await_pending", false, None);
    let stop = c.act("stop");
    stop.assert_unary(
        json!({"conversationId":CHAT,"targetTurn":{"turnClock":"40","revertClock":"12"}}),
    );
    let mut request = work_range("1", "10", "12");
    request["segmented"] = json!(true);
    let range = c.act(request.clone());
    assert_eq!(range.body()["segmented"], true);
    let boundary = json!({"commitIndex":"6","partIndex":1});
    let page = |next: &Value| json!({"segmented":true,"items":[{"id":"new"}],"nextBefore":next});
    let result = c.receive(&range, page(&boundary));
    assert_eq!(result["nextBefore"], boundary);
    request["before"] = boundary.clone();
    let earlier = c.act(request.clone());
    assert_eq!(earlier.body()["before"], boundary);
    c.receive(&earlier, page(&boundary))
        .assert_error("invalid_cursor");
    let same_commit = position("6");
    let older = c.exchange(request.clone(), page(&same_commit));
    assert_eq!(older["nextBefore"], same_commit);
    request["before"]["partIndex"] = json!(2147483648_i64);
    c.act(request).assert_error("invalid_position");
}

#[test]
fn workspace_and_ask_values_are_bound_to_their_current_turn_only() {
    let mut c = current_client();
    c.chat("new", CHAT);
    let mut command = first_input("m", "hello");
    command["workspaceId"] = json!("desk");
    command["workingDirectory"] = json!("src");
    assert_eq!(c.act(command).body()["input"]["workingDirectory"], "src");
    let ask_id = "9007199254740993";
    c.load_chat(json!({
        "state":revised(initialized("3"), "4"),
        "pendingAsks":[{"askId":ask_id,"questions":[{"id":"q","isSecret":true}]}]
    }));
    let mut answer = json!({
        "op":"answer","messageId":SECOND,"askId":ask_id,"expectedRevertClock":"3",
        "answers":{"q":{"answers":["sensitive"]}}
    });
    c.act(answer.clone()).assert_error("history_changed");
    answer["expectedRevertClock"] = json!("4");
    assert_eq!(c.act(answer).body()["submitAskResponse"]["askId"], ask_id);
    c.act("checkpoint").assert_redacted("sensitive");
}

#[test]
fn membership_edits_drop_stale_pages_and_unauthorized_commands() {
    let mut c = signed_in();
    let next = c.exchange("members", continued(json!({"userId":"a"}), "next"));
    assert_eq!(next.body()["pageToken"], "next");
    next.assert_tenant("t");
    c.exchange("leaveTenant", json!({}));
    assert_eq!(c.tenant_id(), "");
    c.ack(&next).assert_error("stale_request");
    c.select_tenant("t").assert_error("not_a_member");
    c.act(json!({"op":"removeMember","userId":"b"}))
        .assert_error("select_tenant");
}

#[test]
fn pinned_sessions_only_prune_on_confirmed_denial_and_preserve_priority() {
    use chat_core::projections::*;
    let pin = json!({"botId":"a","sessionId":"one"});
    let found = candidates(&json!({
        "pinned":[pin,pin,{"botId":"b","sessionId":"two"}],
        "settled":["a"],"loaded":["three"],"main":{"a":"one","b":"four","c":"three"}
    }))
    .unwrap();
    assert_eq!(
        found,
        json!([
            {"botId":"a","sessionId":"one","isPinned":true},
            {"botId":"b","sessionId":"four","isPinned":false}
        ])
    );
    assert_eq!(session_failure(403, 0), "prune");
    assert_eq!(session_failure(404, 0), "prune");
    assert_eq!(session_failure(500, 0), "retry");
    assert_eq!(session_failure(401, 1), "keep");
}

#[test]
fn malformed_history_never_replaces_a_readable_window() {
    let mut c = signed_in();
    let state = at_head("2", "5");
    let rows = json!([input_row("4", "local")]);
    let page = c.load_chat(paged_history(&state, rows.clone()));
    assert_eq!(page["history"], rows);
    for response in [
        json!({"state":state,"items":"not an array"}),
        json!({"state":state,"items":[[]]}),
        json!({"state":state,"pendingAsks":"not an array"}),
        json!({"state":state,"recordedMessageIds":"not an array"}),
        json!({"state":state,"recordedMessageIds":[FIRST, null]}),
        json!({"state":state,"unchanged":"true"}),
        json!([[], state, null, false, [], []]),
    ] {
        c.exchange("history", response)
            .assert_error("invalid_response");
        assert_eq!(c.act("snapshot")["history"], rows);
    }
    let full = c.exchange(
        "older",
        json!({"state":state,"items":[{"pos":position("2"),"text":"older"}]}),
    );
    assert_eq!(full["history"][0]["text"], "older");
    assert_eq!(full["history"][1], rows[0]);
    assert_eq!(c.act("snapshot")["history"], full["history"]);
}

#[test]
fn intercepted_unauthorized_cannot_turn_a_page_into_an_account_client() {
    let (mut account, mut page) = with_chat_page(signed_in());
    let id = page.act("sessions").request_id();
    assert_eq!(
        page.reject_unary(id, 401, "unauthenticated", ""),
        "signed_out"
    );
    page.act("restoreSession").assert_error("stale_scope");
    assert!(account.user_id().is_empty());
    account.act("restoreSession").assert_path_suffix("/GetMe");
}

#[test]
fn intercepted_unauthorized_from_a_deleted_page_is_stale() {
    let (mut account, mut page) = with_chat_page(current_client());
    page.load_chat(idle_page("1"));
    let id = page.act("sessions").request_id();
    account.delete_and_check_checkpoint();
    assert_eq!(page.reject_unary(id, 401, "unauthenticated", ""), "none");
    assert_eq!(account.user_id(), "a");
}

#[test]
fn page_unauthorized_revokes_siblings_and_the_account_can_reauthenticate() {
    let (mut c, mut page) = with_chat_page(signed_in());
    let mut sibling = c.fork_chat("a", "t").unwrap();
    page.act(json!({"op":"profile","displayName":"x"}))
        .assert_error("wrong_scope");
    let open = page.chat("open", CHAT);
    page.http_error(&open, 401, "unauthenticated")
        .assert_error("signed_out");
    assert_eq!(c.user_id(), "");
    sibling.act("view").assert_error("stale_scope");
    c.act("restoreSession").assert_path_suffix("/GetMe");
}

#[test]
fn system_turn_does_not_watch_or_stop_the_next_queued_input() {
    let mut c = current_client();
    let mut state = revised(at_head("7", "1"), "2");
    state["turnOpen"] = true.into();
    state["phase"] = "running".into();
    state["canAppend"] = true.into();
    state["pending"] = json!([{"messageId":SECOND,"text":"Next"}]);
    let page = c.load_chat(state_only(&state));
    assert!(page.get("request").is_none());
    c.act("view")
        .assert_fields(json!({"canSend":true,"live":null}));
    let send = c.act(first_input("m", "join"));
    assert_eq!(send.body()["expectedTurnClock"], "7");
    let ack = c.admit(&send, FIRST);
    assert_eq!(ack["admitted"], true);
    assert!(ack.get("request").is_none());
    assert_eq!(c.act("stop").body()["targetTurn"]["turnClock"], "7");
}

#[test]
fn pending_cancellation_reports_a_race_even_when_reloading_history() {
    for removed in [true, false] {
        let mut c = current_client();
        let mut state = active_state();
        state["pending"] = json!([{"messageId":SECOND,"text":"queued"}]);
        c.load_chat(state_only(&state));
        let cancel = json!({"op":"cancelInput","messageId":SECOND});
        let plan = c.exchange(cancel, json!({"removed":removed}));
        assert_eq!(plan["removed"], removed);
    }
}

#[test]
fn reading_a_directory_detail_is_independent_of_the_live_page() {
    let mut c = signed_in();
    let read = c.chat("detail", OTHER);
    let watch = c.start_turn();
    assert!(c.complete(&watch, "3").get("request").is_some());
    let result = c.receive(
        &read,
        json!({"state":{"conversationId":OTHER},"items":[{"user":{"text":"another"}}]}),
    );
    assert_eq!(result["title"], "another");
    assert_eq!(c.act("snapshot")["conversationId"], CHAT);
}

#[test]
fn tool_title_and_wait_deadline_survive_projection_and_settlement_clears_the_deadline() {
    let mut c = current_client();
    let watch = c.start_turn();
    let mut tool = json!({
        "instanceId":"u","name":"wait","title":"Wait for build",
        "timeoutAt":"2026-12-29T01:00:00.500000000Z","argumentsJson":"{}","futureField":1
    });
    for (offset, settled) in [("1-0", false), ("2-0", true)] {
        if settled {
            tool.as_object_mut().unwrap().remove("timeoutAt");
            tool["resultJson"] = json!("{}");
        }
        let event = json!({"requestIndex":1,"offset":offset,"tool":tool});
        let patch = c.stream(&watch, [event]);
        assert_eq!(patch["changes"][0]["value"], tool);
        let view = c.act("view");
        let slot = &view["live"]["slots"][0]["tool"];
        slot.assert_fields(json!({
            "isError": false, "resultJson": if settled { "{}" } else { "" },
            "title": "Wait for build", "timeoutAt": tool["timeoutAt"]
        }));
        view["live"]["slots"].assert_array_len(1);
        assert!(slot.get("futureField").is_none());
        assert_eq!(slot, &c.act("snapshot")["preview"][0]["tool"]);
        assert_eq!(slot, &c.act("transcript")["items"][1]["tool"]);
    }
}

#[test]
fn unchanged_head_always_replaces_current_forms_but_observation_does_not() {
    let mut c = current_client();
    let state = at_head("2", "6");
    c.load_chat(state_only(&state));
    let forms = json!([{"askId":"6","questions":[{"id":"confirm"}]}]);
    let result = c.exchange(
        "history",
        json!({"state":state,"unchanged":true,"pendingAsks":forms}),
    );
    assert_eq!(result["pendingAsks"], forms);
    c.exchange("refreshState", state_only(&state));
    assert_eq!(c.act("view")["pendingAsks"], forms);
    let done = c.exchange("history", unchanged(&state));
    assert_eq!(done["pendingAsks"], json!([]));
}

#[test]
fn old_readers_cannot_snapshot_another_identity() {
    let mut c = signed_in();
    let scope = c.scope();
    c.act("logout");
    new_chat_as_other_member(&mut c);
    c.draft("private");
    c.act(json!({"op":"snapshot","scope":scope}))
        .assert_error("stale_scope");
    serde_json::from_str::<Value>(&c.dispatch(r#"{"op":"snapshot"}"#))
        .unwrap()
        .assert_error("scope_required");
}

#[test]
fn site_consent_and_signup_tickets_refresh_independently() {
    let mut c = Client::new();
    let required = documents("terms", "1");
    let policy = |docs: &Value| json!({"capabilities":{"requiredLegalDocuments":docs}});
    c.exchange("site", policy(&required));
    c.exchange("pendingSignup", pending_signup("other", "3"));
    let mut cmd = register("synthetic", required);
    let expired = failure("iam.legal_acceptance_required", "field", "agreements");
    c.reject(cmd.clone(), 400, expired);
    c.act(cmd.clone()).assert_error("refresh_agreements");
    c.exchange("site", policy(&documents("terms", "2")));
    c.act(cmd.clone()).assert_error("agreements_required");
    cmd["acceptedAgreements"][0]["version"] = json!("2");
    c.act(json!({"op":"completeSignup","acceptedAgreements":cmd["acceptedAgreements"]}))
        .assert_error("agreements_required");
    assert!(c.act(cmd)["request"].is_object());
}

#[test]
fn rescue_membership_preserves_owner_restore_but_denies_normal_chat() {
    let mut c = Client::new();
    let result = c.exchange(
        password_login("a@example.invalid"),
        json!({"outcome":1,"user":{"id":"a"},"tenants":[
        {"tenant":{"id":"deleted","status":"PENDING_DELETION"},"member":{"role":"member"}},
        {"tenant":{"id":"restore","status":"PENDING_DELETION"},"member":{"role":"owner"}},
        {"tenant":{"id":"rescue","status":"ACTIVE","suspended":true}}]}),
    );
    assert_eq!(result["activeTenantId"], "rescue");
    result["tenants"].assert_array_len(3);
    assert_eq!(result["items"][0]["tenant"]["id"], "rescue");
    assert_eq!(result["items"][1]["tenant"]["id"], "restore");
    assert_eq!(result["workspaceCount"], 0);
    c.select_tenant("deleted").assert_error("not_a_member");
    c.select_tenant("restore");
    assert!(c.act("sessions")["request"].is_null());
    let restore = c.act("restoreTenant");
    restore.assert_tenant("restore");
    c.receive(
        &restore,
        json!({"tenant":{"id":"restore","status":"ACTIVE"}}),
    );
    assert!(c.act("sessions")["request"].is_object());
}

#[test]
fn concurrent_filtered_reads_have_private_cursors_and_do_not_change_the_principal() {
    let mut c = signed_in();
    let one = c.act(json!({
        "op":"members","roles":["owner"],"query":"one",
        "pageToken":"start","requestTenant":"other"
    }));
    let two = c.act(json!({"op":"members","roles":["admin"]}));
    one.assert_tenant("other");
    assert_eq!(one.body()["pageToken"], "start");
    let more = c.receive(&one, continued(json!({"id":"one"}), "two"));
    more.body()
        .assert_fields(json!({"query": "one", "roles": ["owner"]}));
    more.assert_tenant("other");
    c.receive(&two, json!({"items":[{"id":"admin"}]}))["items"].assert_array_len(1);
    c.receive(&more, json!({"items":[{"id":"two"}]}))["items"].assert_array_len(2);
    c.exchange(
        json!({"op":"tenants","statuses":["pending_deletion"]}),
        json!({}),
    );
    assert_eq!(c.tenant_id(), "t");
}

#[test]
fn one_tap_discovery_does_not_block_login_and_signed_in_clients_reject_reentry() {
    let mut c = Client::new();
    let discover = c.act("beginGoogle");
    c.exchange(
        password_login("a@example.invalid"),
        json!({"outcome":1,"user":{"id":"a"}}),
    );
    c.ack(&discover).assert_error("stale_request");
    for op in [
        "beginGoogle",
        "finishGoogle",
        "beginPasskey",
        "finishPasskey",
        "beginPasskeyMfa",
        "finishPasskeyMfa",
    ] {
        c.act(op).assert_error("already_signed_in");
    }
    let me = c.act("me");
    let other = c.act("me");
    assert!(other["request"].is_object());
    c.receive(&me, user("b")).assert_error("account_changed");
    assert_eq!(c.user_id(), "");
    c.receive(&other, user("a")).assert_error("stale_request");
}

#[test]
fn admission_detail_starts_a_parallel_initial_read_only_for_the_right_message() {
    for id in [FIRST, OTHER] {
        let mut c = signed_in();
        c.act(json!({"op":"new","conversationId":CHAT,"managed":true}));
        let watch = c.reject(first_input("m", "new"), 500, admitted_failure(id));
        watch.assert_message_id(FIRST);
        assert_eq!(watch["admitted"] == true, id == FIRST);
        let update = c.act(json!({"op":"updates","action":"send","admitted":watch["admitted"]}));
        assert_eq!(update["invalidateDirectory"] == true, id == FIRST);
        assert_eq!(update["refresh"].is_object(), id == FIRST);
    }
}

#[test]
fn joined_admission_detail_publishes_the_receipt_without_taking_over_the_watch() {
    let mut c = signed_in();
    let watch = c.load_chat(state_only(&active_state()));
    let join = c.send_text(SECOND, "also");
    let receipt = c.http_error(&join, 409, admitted_failure(SECOND));
    receipt.assert_fields(json!({"admitted": true, "messageId": SECOND, "scope": c.scope()}));
    receipt.assert_check_ids(&[FIRST, SECOND]);
    c.assert_active(&watch, true);
}

#[test]
fn retired_owner_does_not_consume_an_observation_subscription() {
    for mut c in [signed_in(), current_client()] {
        let state = active_state();
        let watch = c.load_managed(state_only(&state));
        let read = c.complete(&watch, "3");
        c.receive(&read, state_only(&state));
        assert_eq!(c.act("view")["retired"], FIRST);
        let observe = c.act("follow");
        observe.assert_path_suffix("/Observe");
        let published = c.stream(&observe, [state_only(&state)]);
        c.assert_active(&observe, true);
        assert_eq!(published["changes"][0]["value"], state);
        let newer = c.stream(&observe, [state_only(&at_head("4", "6"))]);
        newer.assert_path_suffix("/GetConversation");
        c.assert_active(&observe, false);
    }
}

#[test]
fn device_grant_can_be_revoked_before_a_session_is_restored() {
    let mut c = Client::new();
    let restore = c.act("restoreSession");
    c.http_error(&restore, 503, "unavailable");
    c.act(json!({"op":"revokePersonalToken","tokenId":"invalid"}))
        .assert_error("invalid_uuid");
    c.act(json!({"op":"revokePersonalToken","tokenId":FIRST,"requestTenant":"other"}))
        .assert_error("wrong_scope");
    let revoke = c.act(json!({"op":"revokePersonalToken","tokenId":FIRST}));
    revoke.assert_path_suffix("/RevokePersonalAccessToken");
    assert_eq!(revoke.body(), json!({"tokenId":FIRST}));
    c.ack(&revoke);
    c.act("devices").assert_error("signed_out");
}

#[test]
fn grant_retirement_is_local_and_only_applied_on_success() {
    let mut c = signed_in();
    let revoke = |own| json!({"op":"revokePersonalToken","tokenId":FIRST,"retireBearer":own});
    let scope = c.scope();
    let failed = c.act(revoke(true));
    c.http_error(&failed, 503, "unavailable");
    let other = c.act(revoke(false));
    assert_eq!(c.ack(&other), json!({}));
    assert_eq!(c.scope(), scope);
    let own = c.act(revoke(true));
    assert_eq!(own.body(), json!({"tokenId":FIRST}));
    c.act("unselectTenant");
    let reply = c.ack(&own);
    assert_eq!(reply["retiredBearer"], true);
    assert!(c.user_id().is_empty());
    c.act("devices").assert_error("signed_out");
}

#[test]
fn managed_observation_terminal_is_final_even_while_a_history_refresh_is_running() {
    let mut c = signed_in();
    let state = at_head("2", "2");
    c.load_managed(state_only(&state));
    let observe = c.act("follow");
    let mut packet = envelope(state_only(&state), false);
    let boundary = packet.len() + 2;
    packet.extend(envelope(json!({}), true));
    assert_eq!(
        c.feed_plan(&observe, 200, &packet[..boundary], false)["ended"],
        false
    );
    let read = c.act("history");
    let terminal = c.feed_plan(&observe, 200, &packet[boundary..], false);
    terminal.assert_fields(json!({"coalesced": true, "ended": true, "scope": c.scope()}));
    c.assert_active(&observe, false);
    c.assert_active(&read, true);
    c.receive(&read, state_only(&state));
    c.act("follow").assert_path_suffix("/Observe");
}

#[test]
fn access_loss_forgets_loaded_rows_and_inflight_subscriptions() {
    for status in [403, 404] {
        let mut c = signed_in();
        let watch =
            c.load_chat(json!({"state":active_state(),"items":[input_row("5", "private")]}));
        c.draft("private");
        let read = c.act("history");
        let prior = c.scope();
        c.http_error(&read, status, json!({}));
        assert_ne!(prior, c.scope());
        assert_eq!(c.act("view")["missing"], true);
        c.act("snapshot").assert_redacted("private");
        c.finish(&watch, []).assert_error("stale_request");
    }
}

#[test]
fn notice_loss_and_retry_exhaustion_reattach_while_owner_is_confirmed() {
    let (mut c, mut watch) = running_turn();
    let notice = json!({"offset":"opaque","failureNotice":"notice"});
    let mut read = c.finish(&watch, [notice]);
    for attempt in 0..3 {
        if attempt > 0 {
            read = c.finish(&watch, []);
            while !read.request()["path"]
                .as_str()
                .unwrap()
                .ends_with("/GetConversation")
            {
                assert!(read.request()["delayMs"].as_u64().unwrap() <= 30_000);
                read = c.finish(&read, []);
            }
        }
        watch = c.receive(&read, state_only(&active_state()));
        assert_eq!(watch.body()["afterOffset"], "opaque");
        watch.assert_message_id(FIRST);
        assert!(watch["snapshot"]["settlement"].is_null());
        assert_eq!(c.act("view")["canStop"], true);
    }
    c.act("stop").assert_message_id(FIRST);
}

#[test]
fn corrupt_batches_keep_the_cursor_but_invalid_events_retain_the_valid_prefix() {
    for (valid_json, expected) in [(false, "1-0"), (true, "2-0")] {
        let (mut c, watch) = running_turn();
        let delta = |offset| json!({"offset":offset, "requestIndex":1, "textDelta":"x"});
        c.stream(&watch, [delta("1-0")]);
        let mut bytes = frame_bytes([delta("2-0"), json!({"textDelta":9})]);
        if !valid_json {
            *bytes.last_mut().unwrap() = b'!';
        }
        let resumed = c.feed_plan(&watch, 200, &bytes, false);
        resumed.assert_stream_offset(expected);
        let replay = c.stream(&resumed, [delta("2-0"), delta("3-0")]);
        assert!(replay["textSlots"].is_null());
        assert_eq!(c.slot_text(0).as_deref(), Some("xxx"));
    }
}

#[test]
fn malformed_watch_and_invalid_admission_never_lose_recovery_plan() {
    let mut c = new_chat();
    let submit = c.act(first_input("m", "a"));
    let watch = c.feed_plan(&submit, 200, b"not-json", true);
    watch.assert_message_id(FIRST);
    let resumed = c.complete(&watch, "0");
    resumed.assert_message_id(FIRST);
    assert_eq!(resumed.request()["delayMs"], 1000);
}

#[test]
fn rate_limited_input_respects_the_shared_receipt_contract() {
    let fixture: Value = serde_json::from_str(include_str!("fixtures/submission.json")).unwrap();
    assert_eq!(fixture["conversationId"], CHAT);
    assert_eq!(fixture["messageId"], FIRST);
    for case in fixture["cases"].as_array().unwrap() {
        let mut c = new_chat();
        let receipt = case["receipt"].as_str().unwrap();
        let mut fields = Vec::new();
        if !receipt.is_empty() {
            fields.push(("admitted_conversation_id", CHAT));
            fields.push(("admitted_message_id", receipt));
        }
        let error = detail(
            "resource_exhausted",
            case["code"].as_str().unwrap(),
            &fields,
        );
        let status = u16::try_from(case["status"].as_u64().unwrap()).unwrap();
        let result = c.reject(first_input("m", "first"), status, error);
        let view = c.act("view");
        match case["expected"].as_str().unwrap() {
            "admitted" => {
                result.assert_message_id(FIRST);
                assert_eq!(result["admitted"], true);
                assert!(view["recoverable"].is_null());
            }
            "rejected" => {
                assert!(result.get("request").is_none());
                assert_eq!(view["recoverable"], "first");
                assert_eq!(view["recoverableId"], FIRST);
            }
            other => panic!("unexpected outcome {other}"),
        }
    }
}

#[test]
fn rate_limited_append_recovers_input_without_replaying_or_interrupting_the_owner() {
    let (mut c, watch) = running_turn();
    c.exchange("history", state_only(&appendable(initialized("1"))));
    let join = c.send_text(SECOND, "also");
    let result = c.http_error(&join, 429, "resource_exhausted");
    assert!(result.get("request").is_none());
    let view = c.act("view");
    assert_eq!(view["recoverable"], "also");
    assert_eq!(view["recoverableId"], SECOND);
    c.assert_active(&watch, true);
}

#[test]
fn rate_limit_uses_server_delay_without_repeating_a_write() {
    let (mut c, watch) = running_turn();
    let detail = ErrorDetail {
        code: "rate_limited".into(),
        retry_after_ms: 5200,
        ..Default::default()
    };
    let error = rpc_error("resource_exhausted", detail);
    let retry = c.http_error(&watch, 429, error);
    assert_eq!(retry.request()["delayMs"], 5200);
    retry.assert_message_id(FIRST);
}

#[test]
fn admission_refreshes_in_parallel_and_late_same_head_read_cannot_drop_a_queue() {
    let (mut c, _) = running_turn();
    let view = c.act(json!({"op":"updates","action":"send","admitted":true}));
    let plan = json!({"request":view["refresh"]});
    plan.assert_check_ids(&[FIRST]);
    let state = active_state();
    c.receive(&plan, recorded(&state));
    let read = c.act("history");
    let observe = c.act("observe");
    let mut changed = state.clone();
    changed["pending"] = json!([{"messageId":SECOND,"text":"more"}]);
    c.finish(&observe, [state_only(&changed)]);
    let tail = c.receive(
        &read,
        json!({"state":state,"unchanged":true,"recordedMessageIds":[SECOND]}),
    );
    assert_eq!(c.act("view")["state"], changed);
    tail.assert_path_suffix("/GetConversation");
    c.receive(&tail, unchanged(&changed));
    c.act("view")
        .assert_fields(json!({"recordedMessageIds": [FIRST, SECOND], "canSend": true}));
}

#[test]
fn saved_identity_and_notice_flags_use_the_entire_commit_group() {
    let mut c = signed_in();
    let state = at_head("5", "9007199254740993");
    let row = |part| json!({"commitIndex":state["headCommitIndex"],"partIndex":part});
    let mut items = vec![
        json!({"pos":row(3),"outcome":"CHAT_OUTCOME_SUCCESS"}),
        json!({"pos":row(4),"failureNotice":"  "}),
    ];
    c.load_chat(json!({"state":state,"items":items}));
    let outcome = &c.act("transcript")["items"][0];
    outcome.assert_fields(json!({"key": "9007199254740993:3", "hasNotice": false}));
    items.push(json!({"pos":row(5),"failureNotice":"failed"}));
    items.push(json!({"tool":{"instanceId":"p"}}));
    c.exchange("history", json!({"state":state, "items":items}));
    let rows = &c.act("transcript")["items"];
    assert_eq!(rows[0]["hasNotice"], true);
    assert_eq!(rows[3]["key"], "tool:p");
    items.push(json!({"user":{"messageId":"x"}}));
    c.exchange("history", json!({"state":state,"items":items}))
        .assert_error("missing_position");
    assert_eq!(&c.act("transcript")["items"], rows);
}

#[test]
fn work_crossing_the_raw_anchor_is_not_repeated() {
    let high = 9_007_199_254_740_993_i64;
    let pos = |index: i64, part| json!({"commitIndex":index.to_string(),"partIndex":part});
    let mut c = signed_in();
    let base = json!({"state":head_only(&high.to_string()),"items":[
        {"pos":pos(high-1,4),"finalText":"previous"},
        {"pos":pos(high,0),"work":{"last":pos(high,1)}},
        {"pos":pos(high,1),"work":{"last":pos(high,2)}}
    ]});
    let head = json!({"state":base["state"], "nextBefore":pos(high,3),
        "items":[{"pos":pos(high,2),"finalText":"latest"}]});
    let mut paged = base.clone();
    paged["nextBefore"] = pos(high, 3);
    let older = json!({"state":head_only(&(high-1).to_string()),"items":[final_text("1","old")]});
    let merged = json!([base["items"][0], base["items"][1], head["items"][0]]);
    for (history, expected) in [
        (base, &merged),
        (paged, &head["items"]),
        (older, &head["items"]),
    ] {
        c.load_chat(history);
        let result = c.exchange("history", head.clone());
        assert_eq!(&result["history"], expected);
    }
}

#[test]
fn a_settled_preview_replaces_a_provisional_tool_until_history_catches_up() {
    let mut c = signed_in();
    let mut state = active_state();
    state["headCommitIndex"] = json!("9007199254740993");
    let mut history = json!({"state": state, "items":[{"tool":{"instanceId":"call"}}]});
    let watch = c.load_chat(history.clone());
    c.stream(&watch, [
        json!({"requestIndex":1,"textDelta":"answer"}),
        json!({"requestIndex":1,"requestCommitIndex":"9007199254740993"}),
        json!({"requestIndex":1,"tool":{"instanceId":"call"}}),
        json!({"requestIndex":1,"tool":{"instanceId":"call","resultJson":"true"},"toolCommitIndex":"9007199254740994"}),
    ]);
    assert_eq!(
        c.act("view")["edits"],
        json!([{"source":"Preview","index":1,"replace":0}])
    );
    history["state"]["headCommitIndex"] = json!("9007199254740994");
    c.exchange("history", history);
    assert_eq!(c.act("view")["edits"], json!([]));
}

#[test]
fn hide_until_fixed_head_is_reached_unless_only_inputs_trail() {
    let mut c = signed_in();
    let mut state = active_state();
    state["pending"] = json!([{"messageId":SECOND}, {"messageId":OTHER}]);
    let input = input_row("3", "input");
    let work = json!({"pos":position("4"),"work":{"last":position("4")}});
    let joined = json!({"pos":position("5"),"user":{"messageId":"joined"}});
    let mut history = json!({
        "state": state, "recordedMessageIds": [OTHER], "items": [input, work, joined]
    });
    let watch = c.load_chat(history.clone());
    let emit =
        |base: &str| json!({"requestIndex":1,"textDelta":"next","requestBaseCommitIndex":base});
    c.stream(&watch, [emit("3")]);
    assert_eq!(
        c.act("view")["edits"],
        json!([{"source":"Pending","index":0,"replace":null}])
    );
    c.stream(&watch, [emit("4")]);
    c.act("view")["edits"].assert_array_len(2);
    history["state"]["headCommitIndex"] = json!("6");
    history["items"] = json!([input, joined]);
    c.exchange("history", history);
    c.act("view")["edits"].assert_array_len(1);
}

#[test]
fn an_unidentified_pending_item_cannot_steal_the_next_inputs_index() {
    let mut c = signed_in();
    let mut state = active_state();
    state["pending"] = json!([{}, {"messageId":SECOND,"text":"next"}]);
    c.load_chat(state_only(&state));
    assert_eq!(c.act("snapshot")["preview"][0]["user"]["messageId"], SECOND);
    assert_eq!(c.act("view")["edits"][0]["index"], 1);
}

#[test]
fn a_late_state_check_must_not_discard_an_observed_append() {
    let mut c = signed_in();
    let state = active_state();
    c.load_chat(state_only(&state));
    let observe = c.act("observe");
    let check = c.act("refreshState");
    let mut updated = state.clone();
    updated["pending"] = json!([{"messageId":SECOND,"text":"more"}]);
    c.stream(&observe, [state_only(&updated)]);
    assert_eq!(c.act("view")["state"], updated);
    let retry = c.receive(&check, state_only(&state));
    assert_eq!(c.act("view")["state"], updated);
    retry.assert_path_suffix("/GetConversationState");
    assert_eq!(c.receive(&retry, state_only(&state))["state"], state);
}

#[test]
fn observed_revision_floor_survives_multi_frame_overlap_with_paging() {
    let mut c = signed_in();
    let mut state = at_head("2", "5");
    c.load_managed(paged_history(&state, json!([final_text("5", "retained")])));
    let older = c.act("older");
    let observe = c.act("follow");
    let newer = revised(state.clone(), "1");
    let newest = revised(newer.clone(), "2");
    let latest = c.finish(&observe, [state_only(&newer), state_only(&newest)]);
    c.act("view")
        .assert_fields(json!({"reading": true, "older": true}));
    let tail = c.receive(&latest, state_only(&newer));
    assert_eq!(c.act("view")["state"], state);
    assert!(!tail["request"].is_null());
    c.receive(&tail, state_only(&newest));
    state["revertClock"] = json!("0");
    c.receive(&older, state_only(&state));
    assert_eq!(c.act("view")["state"], newest);
}

#[test]
fn modern_controls_distinguish_live_config_parked_and_resume() {
    for stage in ["await_pending", "tool_pending", "finished", "running"] {
        let mut c = current_client();
        let mut state = active_state();
        state["stage"] = json!(stage);
        if stage != "running" {
            state["turnOpen"] = json!(false);
            state["activeMessageId"] = json!("");
        }
        c.load_chat(state_only(&state));
        if stage == "running" || stage == "await_pending" {
            for op in ["deleteSession", "revert", "fork", "compact"] {
                c.act(json!({
                    "op":op,"conversationId":CHAT,"messageId":SECOND,
                    "targetConversationId":OTHER,"targetCommitIndex":"1"
                }))
                .assert_error("turn_in_progress");
            }
            if stage == "running" {
                let plan = c.act(live_config());
                assert_eq!(plan.body()["config"]["model"], "m");
                c.admit(&plan, SECOND);
                assert_eq!(c.act("snapshot")["messageId"], FIRST);
            } else {
                assert_eq!(c.act("view")["canStop"], true);
            }
        } else if stage == "tool_pending" {
            c.act(json!({"op":"compact","messageId":SECOND}))
                .assert_error("turn_in_progress");
        } else {
            let resume = c.act(json!({"op":"continueTurn","messageId":SECOND}));
            assert_eq!(resume.body()["resume"], json!({}));
        }
    }
}

#[test]
fn delayed_dispatch_commit_preserves_tool_evidence_and_modern_order() {
    let mut c = current_client();
    let watch = c.start_turn();
    let next = c.finish(
        &watch,
        [
            json!({"textDelta":"answer","outputIndex":"1"}),
            json!({"reasoningDelta":"thought","outputIndex":"2"}),
            json!({"tool":{"instanceId":"a"}}),
            json!({"tool":{"instanceId":"b"},"toolCommitIndex":"18"}),
            json!({"requestCommitIndex":"11"}),
        ],
    );
    assert!(!next["request"].is_null());
    let view = c.act("view");
    let live = &view["live"];
    assert_eq!(live["through"], "18");
    assert!(live["slots"][0]["key"]
        .as_str()
        .unwrap()
        .starts_with("reply:"));
    assert_eq!(live["slots"][2]["commit"], "11");
    assert_eq!(live["slots"][3]["commit"], "18");
}

#[test]
fn latest_extensions_are_kept_and_system_outcomes_replace_legacy_notices() {
    let mut c = current_client();
    let mut state = at_head("1", "6");
    state["pending"] = json!([{"messageId":FIRST}]);
    let page = c.load_chat(json!({"state":state,"items":[
        {"pos":position("2"),"answeredAsk":{"messageId":FIRST}},
        {"pos":position("3"),"work":{"last":position("3"),"openPage":{"items":[{"reasoningText":"visible"}]}}},
        {"pos":position("4"),"externalEvent":{"text":"event"}},
        {"pos":position("5"),"failureNotice":"old"},
        {"pos":{"commitIndex":"5","partIndex":1},"outcome":"CHAT_OUTCOME_CONTENT_FILTER"}]}));
    assert_eq!(
        page["history"][1]["work"]["openPage"]["items"][0]["reasoningText"],
        "visible"
    );
    page["history"].assert_array_len(4);
    assert_eq!(c.act("view")["edits"], json!([]));
}

#[test]
fn directory_preserves_explicit_title_and_reverse_cursor() {
    let mut c = current_client();
    let item = json!({
        "conversationId":CHAT,"title":"real","preview":"old",
        "archivedAt":"2026-05-01T12:00:00Z","waiting":true,"hasPendingAsk":true
    });
    let list = json!({"op":"sessions","pageToken":"z"});
    let page = c.exchange(list, json!({"items":[item],"prevPageToken":"q"}));
    page["directory"]["items"][0]
        .assert_fields(json!({"title": "real", "waiting": true, "hasPendingAsk": true}));
    assert_eq!(page["directory"]["prev_cursor"], "q");
}

#[test]
fn page_and_parent_share_activity_fences_even_before_the_first_read() {
    let (mut c, mut page) = with_chat_page(current_client());
    let watch = page.start_turn();
    c.chat("deleteSession", CHAT)
        .assert_error("turn_in_progress");
    let history = page.complete(&watch, "2");
    let mut sibling = c.fork_chat("a", "t").unwrap();
    sibling.start_turn();
    page.receive(&history, idle_page("2"));
    c.chat("deleteSession", CHAT)
        .assert_error("turn_in_progress");
    drop(sibling);
    assert!(!c.chat("deleteSession", CHAT)["request"].is_null());
}

#[test]
fn host_independent_policies_choose_the_same_auth_and_directory_actions() {
    let mut c = Client::new();
    let mut project = |rule: &str, input: &Value| {
        c.act(json!({"op":"project","rule":rule,"input":input}))["value"].take()
    };
    let admin = json!({"role":"TEAM_ROLE_ADMIN","manage":true});
    let name = json!({"name":"---- Cats & dogs 啊"});
    let fallback = json!({"name":"测试","attempt":1,"suffix":"abc123"});
    let leaving = json!({"target":"t","current":"t","ids":["t","a"]});
    let switch = json!({"keep":[1],"next":"a","switch":true});
    let mut expired = json!({"email":"a@b.c","status":"expired"});
    let pending = json!({"email":"a@b.c","status":"PENDING"});
    let invitations = json!({"email":" A@b.C ","items":[expired,pending]});
    expired["invitation_id"] = json!("expired");
    let by_id = json!({"email":"a@b.c","items":[expired]});
    let methods = json!(["password", "oauth_github"]);
    let profile = json!({"locale":"en","avatar_url":"  "});
    let approval = json!({"user":{"status":"pending_approval"}});
    let login = json!({"id":"u","activeTenantId":"t","returnTo":"/settings"});
    let complete = json!({"complete":true,"tenant":"t","returnTo":"/settings"});
    let sessions = json!({"items":[
        {"sessionId":"one","status":404,"isPinned":true},
        {"sessionId":"two","status":403,"isPinned":false},
        {"sessionId":"three","status":500,"isPinned":true}
    ]});

    for (rule, input, expected) in [
        ("teamRole", json!(" admin "), admin),
        ("teamSlug", name, json!("cats-dogs")),
        ("teamSlug", fallback, json!("team-abc123")),
        ("departure", leaving, switch),
        ("invitation", invitations, json!(1)),
        ("invitation", by_id, Value::Null),
        ("oauth", methods, json!(["GITHUB"])),
        ("profileSteps", profile, json!(["profile", "deleteAvatar"])),
        ("challenge", approval, json!(true)),
        ("finishLogin", login, complete),
        ("prune", sessions, json!(["one"])),
    ] {
        assert_eq!(project(rule, &input), expected, "{rule}({input})");
    }

    let mfa = project("mfa", &json!({"method":"passkey","mfa_token":"ticket"}));
    assert_eq!(mfa["method"], "passkey");
    assert_eq!(
        chat_core::projections::login(&json!({"outcome":0})).unwrap(),
        Value::Null
    );

    let pages = project(
        "pages",
        &json!({
            "teamId":"a","scope":{"teamId":"a","cursorsByBot":{"one":["x"]}},
            "botIds":[" one ","one"],"next":{"one":"y"}
        }),
    );
    assert_eq!(pages["scope"]["cursorsByBot"]["one"], json!(["x", "y"]));
    assert_eq!(pages["descriptors"][0]["poll"], 15000);
    assert_eq!(pages["descriptors"][2]["poll"], false);
}

#[test]
fn remote_changes_invalidate_once_and_open_work_is_consumed_locally() {
    let mut c = current_client();
    let mut state = revised(at_head("1", "8"), "2");
    let range = work_range("1", "7", "2");
    let first = &range["first"];
    let open = json!({"items":[{"reasoningText":"ready"}]});
    let snapshot = c.load_chat(json!({"state":state,"items":[
        {"pos":first,"work":{"first":first,"last":range["last"],"openPage":open}},
        {"pos":position("8"),"externalEvent":{"text":"message"}}
    ]}));
    assert_eq!(snapshot["display"]["1"]["commentary"], "message");
    assert_eq!(c.act(range)["items"], open["items"]);
    c.act(json!({"op":"updates","action":"open"}));
    let observe = c.act("observe");
    state["turnClock"] = json!("2");
    c.finish(&observe, [state_only(&state)]);
    for expected in [true, false] {
        assert_eq!(
            c.act(json!({"op":"updates","action":"follow"}))["invalidateDirectory"] == true,
            expected
        );
    }
}

#[test]
fn session_restore_preserves_the_roster_but_only_advertises_selectable_memberships() {
    let mut c = Client::new();
    let list = c.exchange("restoreSession", user("u"));
    let tenants = json!([
        {"tenant":{"id":"deleted","status":"DELETED","deleteAfter":"past"},"member":{"role":"OWNER"}},
        {"tenant":{"id":"owner","status":"PENDING_DELETION"},"member":{"role":"OWNER"}},
        {"tenant":{"id":"other","status":"PENDING_DELETION"},"member":{"role":"ADMIN"}},
        {"tenant":{"id":"suspended","status":"ACTIVE","suspended":true}},
        {"tenant":{"id":"healthy","status":"ACTIVE"}}
    ]);
    let session = c.receive(&list, json!({"items":tenants}));
    session.assert_fields(json!({
        "tenants": tenants, "activeTenantId": "healthy",
        "items": [tenants[4], tenants[3], tenants[1]]
    }));
    c.select_tenant("deleted").assert_error("not_a_member");
    let result = c.exchange("tenants", json!({"items":tenants}));
    assert_eq!(session["items"], result["items"]);
    assert_eq!(result["memberships"], tenants);
}

#[test]
fn audit_owner_deletion_keeps_recovery_and_invalidates_open_pages() {
    let mut c = signed_in();
    c.exchange(
        "tenants",
        json!({"items":[{"tenant":{"id":"t"},"member":{"role":"owner"}}]}),
    );
    let (mut c, mut page) = with_chat_page(c);
    let pending = json!({"id":"t","status":"pending_deletion"});
    let changed = c.exchange("deleteTenant", json!({"tenant":pending}));
    assert_eq!(c.tenant_id(), "t");
    assert_eq!(changed["scope"], c.scope());
    page.act("snapshot").assert_error("stale_scope");
    c.act("sessions").assert_error("not_a_member");
    let restore = c.act("restoreTenant");
    restore.assert_tenant("t");
    let scope = c.scope();
    for _ in 0..2 {
        let refreshed = c.exchange(
            "tenants",
            json!({"items":[
                {"tenant":{"id":"other"}},
                {"tenant":pending,"member":{"role":"owner"}}
            ]}),
        );
        assert_eq!(refreshed["activeTenantId"], "t");
        assert_eq!(c.scope(), scope);
    }
    assert!(c.receive(&restore, json!({"tenant":{"id":"t","status":"active"}}))["error"].is_null());
    assert!(c.fork_chat("a", "t").is_ok());
}

#[test]
fn overlapping_tenant_pages_cannot_grant_more_access_to_a_child_than_its_parent() {
    let suspended = json!({"tenant":{"id":"t","suspended":true}});
    for (a, b) in [
        (suspended.clone(), membership("t")),
        (membership("t"), suspended),
    ] {
        let (mut c, mut page) = with_chat_page(signed_in());
        let more = c.exchange("tenants", continued(a, "next"));
        assert!(c.fork_chat("a", "t").is_ok());
        c.receive(&more, json!({"items":[b, membership("other")]}))
            .assert_fields(json!({"workspaceCount":1,"activeTenantId":"other"}));
        page.act("snapshot").assert_error("stale_scope");
        assert!(c.fork_management("a", "t").is_err());
        c.act(json!({"op":"sessions","requestTenant":"t"}))
            .assert_error("not_a_member");
        c.exchange("tenants", roster(&["t", "t", "other"]))["items"].assert_array_len(2);
        assert!(c.fork_management("a", "t").is_ok());
        page.act("snapshot").assert_error("stale_scope");
    }
}

#[test]
fn audit_suspension_preserves_selection_without_extending_chat_access() {
    let (mut c, mut page) = with_chat_page(signed_in());
    let mut scope = None;
    for tenant in [
        json!({"id":"t","suspended":true}),
        json!({"id":"t","status":"active","suspended":true}),
    ] {
        let refreshed = c.exchange(
            "tenants",
            json!({"items":[{"tenant":tenant},{"tenant":{"id":"other"}}]}),
        );
        assert_eq!(refreshed["activeTenantId"], "t");
        assert_eq!(refreshed["items"][1]["tenant"]["id"], "t");
        assert_eq!(c.scope(), *scope.get_or_insert(c.scope()));
        assert!(c.fork_chat("a", "t").is_err());
        page.act("snapshot").assert_error("stale_scope");
    }
}

#[test]
fn a_delayed_running_frame_cannot_reopen_or_clear_a_cancelling_queue() {
    let mut c = current_client();
    let mut stopping = active_state();
    stopping["phase"] = json!("cancelling");
    stopping["canAppend"] = json!(false);
    stopping["pending"] = json!([{"messageId":SECOND,"text":"queued"}]);
    c.load_chat(state_only(&stopping));
    let observe = c.act("observe");
    c.stream(&observe, [state_only(&active_state())]);
    assert_eq!(c.act("view")["state"], stopping);
    let next = c.finish(&observe, [state_only(&stopping)]);
    assert!(
        next["request"].is_null() && next["error"].is_null(),
        "{next}"
    );
}

#[test]
fn audit_modern_observe_checks_only_queue_conflicts() {
    let first = json!({"messageId":FIRST});
    let second = json!({"messageId":SECOND});
    let other = json!({"messageId":OTHER});
    for (before, after, stopping, check) in [
        (json!([first]), json!([first, second]), false, false),
        (json!([first, second]), json!([second]), false, false),
        (json!([second]), json!([]), false, true),
        (json!([second]), json!([other, second]), false, true),
        (json!([]), json!([second]), true, true),
    ] {
        let mut c = current_client();
        let mut saved = active_state();
        saved["pending"] = before;
        if stopping {
            saved["phase"] = json!("cancelling");
            saved["canAppend"] = json!(false);
        }
        let mut next = saved.clone();
        next["pending"] = after;
        c.load_chat(state_only(&saved));
        let observe = c.act("observe");
        let plan = c.finish(&observe, [state_only(&next)]);
        if check {
            plan.assert_path_suffix("/GetConversationState");
        } else {
            assert!(plan["request"].is_null(), "{plan}");
        }
        assert_eq!(c.act("view")["state"], if check { saved } else { next });
    }
}

#[test]
fn root_management_removes_only_the_requested_tenants_checkpoint_and_requests() {
    for (removed, retained) in [("other", "t"), ("t", "other")] {
        let mut c = two_workspaces();
        c.chat("new", CHAT);
        c.draft("foreground");
        let scope = c.scope();
        let mut requests = |tenant: &str| {
            [
                c.act(json!({"op":"sessions","requestTenant":tenant})),
                c.manage("detail", tenant),
            ]
        };
        let [list, detail] = requests(retained);
        let stale = requests(removed);
        let del = c.manage("deleteSession", removed);
        del.assert_tenant(removed);
        del.assert_unary(json!({"conversationId":CHAT}));
        let result = c.ack(&del);
        assert_eq!(
            result["checkpointKey"],
            json!(["a", removed, CHAT]).to_string()
        );
        if removed != "t" {
            assert_eq!(c.scope(), scope);
            assert_eq!(c.act("snapshot")["draft"], "foreground");
        } else {
            assert_ne!(c.scope(), scope);
        }
        for p in stale {
            c.ack(&p).assert_error("stale_request");
        }
        let sessions = c.receive(&list, empty_page());
        assert_eq!(sessions["directory"]["items"], json!([]));
        let result = c.receive(&detail, json!({"state":{"conversationId":CHAT}}));
        assert_eq!(result["detail"]["id"], CHAT);
        for op in ["detail", "renameSession", "archiveSession", "deleteSession"] {
            let cmd = |tenant: &str| {
                json!({
                    "op":op,"requestTenant":tenant,"conversationId":CHAT,"title":"ok","archived":true
                })
            };
            c.act(cmd(removed)).assert_error("session_deleted");
            c.act(cmd(retained)).assert_tenant(retained);
        }
    }
}

#[test]
fn root_management_uses_the_targets_activity_not_the_visible_pages() {
    for (busy, idle) in [("t", "other"), ("other", "t")] {
        let (mut c, mut page) = with_management_page(busy);
        let watch = page.start_turn();
        c.manage("deleteSession", busy)
            .assert_error("turn_in_progress");
        let del = c.manage("deleteSession", idle);
        del.assert_tenant(idle);
        assert_eq!(c.ack(&del)["removeCheckpoint"], CHAT);
        page.complete(&watch, "2")
            .assert_path_suffix("/GetConversation");
    }
}

#[test]
fn a_child_delete_fences_late_root_reads_and_edits_for_its_tenant_only() {
    let (mut c, mut b) = with_management_page("other");
    let root_read = c.manage("detail", "other");
    let root_edit = c.act(
        json!({"op":"renameSession","requestTenant":"other","conversationId":CHAT,"title":"later"}),
    );
    let stale_list = c.act(json!({"op":"sessions","requestTenant":"other"}));
    let current_list = c.act("sessions");
    b.delete_and_check_checkpoint();
    let chat = json!({"conversationId":CHAT});
    let reply = json!({"state":chat,"items":[chat]});
    for p in [root_read, root_edit, stale_list] {
        c.receive(&p, reply.clone()).assert_error("stale_request");
    }
    let current = c.receive(&current_list, json!({"items":[chat]}));
    assert_eq!(current["directory"]["items"][0]["id"], CHAT);
    c.manage("detail", "other").assert_error("session_deleted");
}

#[test]
fn child_deletion_closes_only_the_matching_root_view_without_signing_out() {
    let (mut c, mut child) = with_management_page("t");
    let read = c.chat("open", CHAT);
    let scope = c.scope();
    child.delete_and_check_checkpoint();
    assert_eq!(c.user_id(), "a");
    c.receive(&read, json!({"state":{"conversationId":CHAT}}))
        .assert_error("stale_request");
    assert_ne!(scope, c.scope());
    assert_eq!(c.tenant_id(), "t");
    c.chat("open", CHAT).assert_error("session_deleted");
}

#[test]
fn root_management_never_redirects_malformed_or_bound_requests_to_the_active_chat() {
    let mut c = two_workspaces();
    c.load_chat(state_only(&head_only("5")));
    for op in ["fork", "revert", "cancelInput"] {
        c.act(json!({
            "op":op,"requestTenant":"other","conversationId":CHAT,
            "targetConversationId":OTHER,"targetCommitIndex":"2","messageId":FIRST
        }))
        .assert_error("wrong_scope");
    }
    for tenant in [json!(false), json!(["other"]), json!({"id":"other"})] {
        c.manage("deleteSession", tenant)
            .assert_error("wrong_scope");
    }
    c.manage("deleteSession", "unknown")
        .assert_error("not_a_member");
}

#[test]
fn handoff_native_view_reads_authoritative_text_without_copying_history() {
    let (mut c, watch) = running_turn();
    for (offset, text) in [("1-0", "\u{5148}"), ("1-0", "\u{5148}"), ("2-0", "🐾")] {
        let event = json!({"textDelta":text,"outputIndex":"9","offset":offset});
        c.stream(&watch, [event]);
    }
    let light = c.act("view");
    let rendered = c.act(json!({"op":"view","includeText":true}));
    assert!(light["live"]["slots"][0].get("text").is_none());
    assert!(rendered.get("rows").is_none());
    assert_eq!(rendered["live"]["slots"][0]["text"], "\u{5148}🐾");
    let scope = c.scope();
    let identity = c.act("identity");
    assert_eq!(identity, json!({"userId":"a","tenantId":"t","scope":scope}));
    c.chat("new", OTHER);
    c.act(json!({"op":"identity","scope":scope}))
        .assert_error("stale_scope");
}

#[test]
fn handoff_cold_me_verifies_memberships_before_installing_credentials() {
    let mut c = Client::new();
    let list = c.exchange("me", user("a"));
    assert!(c.user_id().is_empty());
    list.assert_path(TENANTS);
    c.receive(&list, roster(&["t"]));
    assert_eq!(c.user_id(), "a");
}

#[test]
fn handoff_large_body_stays_compact_and_streams_advertise_the_decoder() {
    let mut c = current_client();
    let payload = "Q".repeat(1024 * 1024);
    let plan = c.act(json!({"op":"uploadAttachment","data":payload}));
    assert!(plan.request()["bodyBase64"].is_string());
    assert!(plan.to_string().len() < payload.len() * 3 / 2);
    assert_eq!(plan.body()["data"], payload);
    let watch = c.start_turn();
    assert_eq!(
        watch.request()["headers"]["Connect-Accept-Encoding"],
        "identity"
    );
}

#[test]
fn handoff_joined_settings_are_read_back_and_unknown_outcomes_need_confirmation() {
    for status in [200, 503] {
        let mut c = current_client();
        c.load_chat(state_only(&active_state()));
        let config = c.act(live_config());
        let result = if status == 200 {
            c.admit(&config, SECOND)
        } else {
            c.http_error(&config, status, "unavailable")
        };
        result.assert_path(HISTORY);
        assert_eq!(c.act("view")["confirmSettings"], status != 200);
    }
}

#[test]
fn handoff_follow_waits_when_a_history_refresh_is_already_in_flight() {
    let mut c = signed_in();
    c.load_managed(idle_page("1"));
    let read = c.act("history");
    assert_eq!(c.act("follow")["coalesced"], true);
    c.receive(&read, idle_page("1"));
    c.act("follow").assert_path_suffix("/Observe");
}

#[test]
fn handoff_fork_recognizes_answered_questions_as_turn_boundaries() {
    let mut c = current_client();
    c.load_chat(json!({"state":at_head("1", "6"),"items":[
        {"pos":position("1"),"user":{"messageId":FIRST}},
        {"pos":position("2"),"answeredAsk":{"messageId":SECOND}},
        {"pos":position("3"),"work":{"last":position("4")}}
    ]}));
    for (id, expected) in [(FIRST, "1"), (SECOND, "4")] {
        let plan = c.act(json!({"op":"fork","targetMessageId":id,"targetConversationId":OTHER}));
        assert_eq!(plan.body()["targetCommitIndex"], expected);
        c.receive(&plan, json!({"conversationId":OTHER}));
    }
}

#[test]
fn a_late_roster_cannot_evict_a_new_membership() {
    for command in [
        json!({"op":"createTenant","displayName":"New team"}),
        json!({"op":"acceptInvite","token":"example"}),
    ] {
        let mut c = signed_in();
        let old = c.act("tenants");
        c.exchange(command, json!({"membership":membership("new")}));
        c.receive(&old, roster(&["t"]))
            .assert_error("stale_request");
        assert_eq!(c.select_tenant("new")["tenantId"], "new");
        c.exchange("tenants", roster(&["t"]));
        c.select_tenant("new").assert_error("not_a_member");
    }
}

#[test]
fn handoff_transfer_fences_the_old_roster_and_requests_an_authoritative_refresh() {
    let mut c = signed_in();
    let old = c.act("tenants");
    let result = c.exchange(
        json!({"op":"transferTenant","userId":"b"}),
        json!({"member":{"userId":"b","role":"owner"}}),
    );
    assert_eq!(result["refreshTenants"], true);
    assert_eq!(result["member"]["userId"], "b");
    c.receive(&old, empty_page()).assert_error("stale_request");
    assert_eq!(c.tenant_id(), "t");
}

#[test]
fn handoff_display_preserves_public_answers_and_event_context_but_redacts_secrets() {
    let mut c = current_client();
    let answer = json!({
        "messageId":SECOND,
        "form":{"questions":[
            {"id":"public","question":"Color?"},
            {"id":"private","question":"Key?","isSecret":true}
        ]},
        "answers":{
            "public":{"answers":["Red"],"userNote":"Bright"},
            "private":{"answers":["NEVER_SHOW"],"userNote":"HIDDEN"}
        }
    });
    for field in ["answeredAsk", "answered_ask"] {
        let result = c.load_chat(json!({"state":at_head("1", "6"),"items":[
            {"pos":position("1"),(field):answer},
            {"pos":position("2"),"externalEvent":{"source":"Desk","text":"Ping"}},
            {"pos":position("3"),"outcome":"CHAT_OUTCOME_CONTENT_FILTER"}
        ]}));
        result.assert_redacted("NEVER_SHOW");
        result.assert_redacted("HIDDEN");
        let text = result["display"]["0"]["user"]["text"].as_str().unwrap();
        assert!(text.contains("Red") && text.contains("Bright"));
        assert_eq!(result["display"]["1"]["commentary"], "Desk · Ping");
        assert_eq!(result["display"]["2"]["outcome"], 6);
    }
}

#[test]
fn handoff_replay_does_not_regress_redis_cursor_or_replace_a_settled_tool() {
    let (mut c, watch) = running_turn();
    let first = json!({"textDelta":"a","offset":"9007199254740993-9"});
    let second = json!({"textDelta":"b","offset":"9007199254740993-10"});
    let settled =
        json!({"tool":{"instanceId":"one","resultJson":"done"},"offset":"9007199254740994-0"});
    let stale = json!({"tool":{"instanceId":"one"},"offset":"9007199254740993-11"});
    for event in [first.clone(), second.clone(), settled, stale, first, second] {
        c.stream(&watch, [event]);
    }
    let view = c.act(json!({"op":"view","includeText":true}));
    let slots = view["live"]["slots"].as_array().unwrap();
    assert!(slots.iter().any(|slot| slot["text"] == "ab"));
    assert!(slots
        .iter()
        .any(|slot| slot["tool"]["resultJson"] == "done"));
    c.feed_plan(&watch, 0, &[], true)
        .assert_stream_offset("9007199254740994-0");
}

#[test]
fn handoff_site_specific_challenge_uses_only_an_advertised_provider_and_action() {
    let mut c = otp_site(
        json!([{"provider":"fixture","siteKey":"public"}]),
        "custom_otp",
    );
    let mut request = send_code("a@example.invalid");
    let required = c.act(request.clone());
    required.assert_error("captcha_required");
    assert_eq!(required["challenge"]["action"], "custom_otp");
    request["captcha"] = json!({"provider":"wrong","token":"proof","action":"custom_otp"});
    c.act(request.clone()).assert_error("invalid_captcha");
    request["captcha"]["provider"] = json!("fixture");
    let sent = c.act(request);
    sent.assert_captcha("fixture", "proof");
}

#[test]
fn handoff_management_requires_an_account_and_does_not_cache_one_time_credentials() {
    let (mut account, mut page) = with_chat_page(signed_in());
    let scope = account.scope();
    let credential = "iam.v1.CredentialService";
    let provider = "llmrequests.v1.LlmProviderService";
    for (service, method, op, tenant) in [
        (credential, "CreateTenantAPIKey", "createTenantKey", true),
        (
            credential,
            "RotatePersonalAccessToken",
            "rotatePersonalToken",
            false,
        ),
        (provider, "UpdateProvider", "updateProvider", true),
    ] {
        let cmd =
            json!({"op":op,"name":"sample","providerId":"p","tokenId":"one","graceSeconds":0});
        Client::new().act(cmd.clone()).assert_error("signed_out");
        assert!(page.act(cmd.clone())["request"].is_null());
        let plan = account.act(cmd);
        plan.assert_path(&format!("/memoh.{service}/{method}"));
        assert_eq!(
            plan.request()["headers"]["X-Memoh-Tenant-ID"].as_str(),
            tenant.then_some("t")
        );
        assert_eq!(plan.body()["graceSeconds"], 0);
        let response = account.receive(&plan, json!({"rawToken":"temporary-proof"}));
        assert_eq!(response["rawToken"], "temporary-proof");
        account.act("snapshot").assert_redacted("temporary-proof");
    }
    assert_eq!(account.scope(), scope);
    for op in [
        "probeAcpProvider",
        "listAcpEnvironments",
        "transferProviderScope",
        "getAcpClientUsage",
        "setLoginMfa",
        "completeLoginMfaWithRecoveryCode",
        "cliCatalog",
    ] {
        account
            .act(json!({"op":op,"providerId":"p"}))
            .assert_error("unsupported_operation");
    }
    account
        .act(json!({"op":"getProvider","requestTenant":"unknown","providerId":"p"}))
        .assert_error("not_a_member");
}

#[test]
fn handoff_late_key_rotation_cannot_deliver_a_secret_to_a_different_tenant() {
    let mut c = signed_in();
    let rotate = c.act(json!({"op":"rotateTenantKey","keyId":"synthetic"}));
    assert_eq!(c.select_tenant("other")["tenantId"], "other");
    let reply = c.receive(&rotate, json!({"rawKey":"one-time"}));
    assert_eq!(reply, json!({"error":"stale_request"}));
}

#[test]
fn stream_input_wakes_a_parked_turn_without_reconfiguring_it() {
    let (mut c, _) = ownerless_turn("await_pending", false, Some(""));
    assert_eq!(c.act("view")["canSend"], true);
    let send = c.send_text(FIRST, " wake up ");
    send.body()
        .assert_fields(json!({"input": {"text":"wake up"}, "expectedTurnClock": "40"}));
}

#[test]
fn stream_clock_stop_requires_a_known_ownerless_phase_and_refreshes_the_lock() {
    for (stage, running, phase, can_stop) in [
        ("tool_completed", true, "", false),
        ("tool_completed", true, "failed", false),
        ("await_pending", false, "", true),
        ("tool_completed", true, "running", true),
    ] {
        let (mut c, mut state) = ownerless_turn(stage, running, Some(phase));
        assert_eq!(c.act("view")["canStop"], can_stop, "{stage}/{phase}");
        if !can_stop {
            c.act("stop").assert_error("no_turn");
            continue;
        }
        let latest = c.exchange("stop", json!({}));
        latest.assert_path_suffix("/GetConversation");
        state["stage"] = json!("completed_success");
        state["turnOpen"] = json!(false);
        state["phase"] = json!("");
        c.receive(&latest, unchanged(&state));
        c.act("view")
            .assert_fields(json!({"stopping": false, "canSend": true}));
    }
}

#[test]
fn stream_attachment_only_input_preserves_the_receipt_without_persisting_the_file() {
    let mut c = current_client();
    c.chat("new", CHAT);
    let mut command = first_input("m", " ");
    command["attachments"] = json!([]);
    c.act(command.clone()).assert_error("empty_message");
    command["attachments"] = json!([{
        "kind":"file","name":"private","mimeType":"text/plain",
        "sizeBytes":"2","storageKey":"uploaded"
    }]);
    let send = c.act(command.clone());
    assert_eq!(send.body()["input"]["attachments"], command["attachments"]);
    let saved = c.saved_checkpoint();
    saved.assert_redacted("private");
    saved.assert_redacted("uploaded");
    let mut fresh = current_client();
    let history = fresh.recover(&saved);
    history.assert_check_ids(&[FIRST]);
    fresh.receive(&history, idle_page("2"));
    assert_eq!(fresh.act("restoreInput")["attachmentRequired"], true);
    fresh.saved_checkpoint()["inputs"].assert_array_len(0);
    c.http_error(&send, 400, "invalid_argument");
    assert_eq!(c.act("view")["recoverableId"], FIRST);
    assert_eq!(c.act("restoreInput")["attachmentRequired"], true);
    assert!(new_chat().act(command)["request"].is_null());
}

#[test]
fn login_recovery_keeps_the_account_and_cli_catalog_requires_membership() {
    let (mut account, mut chat) = with_chat_page(current_client());
    let open = chat.chat("open", CHAT);
    let recovery = json!({"op":"completeLoginMfaWithRecoveryCode","recoveryCode":"synthetic"});
    account
        .reject_credentials(recovery, "iam.mfa_invalid")
        .assert_error("iam.mfa_invalid");
    assert_eq!(account.user_id(), "a");
    account
        .act(json!({"op":"cliCatalog","requestTenant":"other"}))
        .assert_error("not_a_member");
    chat.assert_active(&open, true);
}

#[test]
fn identity_credential_mistakes_preserve_the_challenge_and_chat_lease() {
    let (mut root, mut chat) = with_chat_page(signed_in());
    let open = chat.chat("open", CHAT);
    for (op, code) in [
        ("changePassword", "iam.invalid_credentials"),
        ("verifyStepUp", "iam.otp_invalid"),
        ("finishPasskeyStepUp", "iam.passkey_invalid"),
        ("verifyStepUp", "iam.mfa_invalid"),
        ("verifyStepUp", "iam.invalid_credentials"),
        ("confirmTotp", "iam.mfa_expired"),
        ("confirmTotp", "iam.otp_invalid"),
        ("finishPasskeyRegistration", "iam.passkey_cloned"),
        ("confirmEmailChange", "iam.otp_challenge_not_found"),
        ("confirmEmailChange", "iam.email_change_invalid"),
    ] {
        let reply = root.reject_credentials(op, code);
        reply.assert_error(code);
        assert_eq!(reply["status"], 401);
        assert_eq!(root.user_id(), "a");
        chat.assert_active(&open, true);
    }
    signed_in()
        .reject_credentials("changePassword", "iam.otp_invalid")
        .assert_error("signed_out");
    root.reject_credentials("changePassword", "unauthenticated")
        .assert_error("signed_out");
    assert!(root.user_id().is_empty());
    assert!(chat.user_id().is_empty());
    for (op, code) in [
        ("verifyMfa", "iam.mfa_invalid"),
        ("verifyCode", "iam.otp_invalid"),
        ("login", "iam.invalid_credentials"),
        ("finishPasskeyMfa", "iam.passkey_not_found"),
        ("magicLink", "iam.otp_invalid"),
        ("pendingSignup", "iam.signup_ticket_invalid"),
        ("finishGoogle", "iam.invalid_credentials"),
    ] {
        let generation = root.scope();
        let request = json!({"op":op,"email":"a@example.invalid","password":"synthetic"});
        root.reject_credentials(request.clone(), code)
            .assert_error(code);
        assert_eq!(root.scope(), generation);
        assert!(root.act(request)["request"].is_object());
        root = Client::new();
    }
}

#[test]
fn identity_public_token_cancel_does_not_open_other_account_operations() {
    let mut c = Client::new();
    let request = c.act(json!({"op":"cancelEmailChange","cancelToken":"synthetic"}));
    request.assert_path("/memoh.iam.v1.AccountService/CancelEmailChange");
    request.assert_unary(json!({"cancelToken":"synthetic"}));
    c.act("abortEmailChange").assert_error("signed_out");
}

#[test]
fn identity_site_policy_protects_additional_routes_without_leaking_tokens() {
    let mut c = with_captcha(
        json!([{"provider":"local","siteKey":"k"}]),
        json!({
            "/memoh.iam.v1.AuthService/BeginPasskeyLogin":"passkey",
            "/memoh.iam.v1.AccountService/CancelEmailChange":"cancel"
        }),
    );
    for (op, action) in [("beginPasskey", "passkey"), ("cancelEmailChange", "cancel")] {
        let mut request = json!({"op":op,"cancelToken":"recovery"});
        assert_eq!(c.act(request.clone())["challenge"]["action"], action);
        request["captcha"] = json!({"provider":"local","action":action,"token":"synthetic"});
        let plan = c.act(request);
        plan.assert_captcha("local", "synthetic");
        let unavailable = c.http_error(
            &plan,
            503,
            failure("captcha.provider_unavailable", "action", action),
        );
        assert_eq!(unavailable["retryCaptcha"], true);
    }
}

#[test]
fn identity_expired_watch_keeps_the_server_owner_stoppable() {
    let mut c = signed_in();
    let watch = c.load_chat(state_only(&active_state()));
    let read = c.http_error(&watch, 404, "not_found");
    c.receive(&read, unchanged(&active_state()));
    assert_eq!(c.act("view")["canStop"], true);
    let stop = c.act("stop");
    stop.assert_message_id(FIRST);
    c.ack(&stop).assert_path_suffix("/GetConversation");
}

#[test]
fn identity_parallel_reads_and_independent_writes_have_separate_lanes() {
    let mut c = current_client();
    c.load_chat(idle_page("8"));
    for (op, exclusive) in [
        ("uploadAttachment", false),
        ("probeProvider", false),
        ("probeAcpProvider", false),
        ("refreshState", false),
        ("renameSession", true),
        ("deleteSession", true),
    ] {
        let mut issue = |id: &str| {
            c.act(json!({
                "op":op,"providerId":id,"data":"eA==","conversationId":id,"title":"Updated"
            }))
        };
        let a = issue(FIRST);
        let b = issue(SECOND);
        assert!(
            a["request"].is_object() && b["request"].is_object(),
            "{op} {a} {b}"
        );
        assert_ne!(a.request()["id"], b.request()["id"]);
        if exclusive {
            issue(FIRST).assert_error("request_in_progress");
        }
        for req in [a, b] {
            c.cancel_request(&req, None);
        }
    }
}

#[test]
fn identity_challenge_rotation_never_replays_a_write_or_reuses_a_stale_proof() {
    let mut c = otp_site(json!([{"provider":"one"},{"provider":"two"}]), "otp");
    let mut submit = send_code("a@example.invalid");
    let ask = c.act(submit.clone());
    assert_eq!(ask["scope"], 0);
    let query = json!({"op":"captcha","intent":"sendCode","tried":["one"]});
    let next = c.act(query.clone());
    assert!(next.get("request").is_none());
    next["challenge"]["providers"].assert_array_len(1);
    assert_eq!(next["challenge"]["providers"][0]["provider"], "two");
    submit["captcha"] = json!({"scope":ask["scope"],"provider":"two","token":"ok","action":"otp"});
    let denied = c.reject(
        submit.clone(),
        403,
        failure("captcha.challenge_invalid", "action", "otp"),
    );
    assert!(denied.get("retryCaptcha").is_none());
    c.act("invalidate");
    c.act(submit).assert_error("stale_scope");
    c.exchange("site", json!({}));
    let declined = c.act(query);
    assert!(declined.get("request").is_none() && declined["challenge"].is_null());
}

#[test]
fn presentation_transcript_splices_live_slots_at_their_committed_positions() {
    let mut c = signed_in();
    let mut state = active_state();
    state["pending"] = json!([{"messageId":SECOND,"text":"later"}]);
    let result = c.load_chat(json!({"state":state,"items":[
        input_row("4", "first"),
        {"pos":{"commitIndex":"5","partIndex":2},"finalText":"previous"},
        {"tool":{"instanceId":"t","name":"search"}}
    ]}));
    let data = frame_bytes([
        search_result(),
        json!({"offset":"2-0","requestIndex":2,"requestBaseCommitIndex":"7","reasoningDelta":"thinking"}),
        json!({"offset":"3-0","requestIndex":2,"requestBaseCommitIndex":"7","textDelta":"answer"}),
    ]);
    c.feed_plan(&result, 200, &data, false);
    c.feed_plan(&result, 200, &data, false);
    let frame = c.act("transcript");
    assert_eq!(frame["total"], 6, "{frame}");
    let rows = &frame["items"];
    assert_eq!(rows[0]["user"]["messageId"], FIRST);
    assert_eq!(rows[1]["key"], "5:2");
    assert_eq!(rows[2]["tool"]["resultJson"], "found");
    assert_eq!(rows[3]["kind"], "reasoning");
    assert_eq!(rows[4]["text"], "answer");
    rows[5].assert_fields(json!({"source": "pending", "text": "later"}));
    let page = c.act(json!({"op":"transcript","limit":2}));
    page.assert_fields(json!({"start": 4, "items": [rows[4], rows[5]]}));
    for (start, limit) in [(0, 1), (1, 3), (2, 1), (3, 2), (5, 10), (6, 1)] {
        let page = c.act(json!({"op":"transcript","start":start,"limit":limit}));
        let expected = &rows.as_array().unwrap()[start..(start + limit).min(6)];
        page.assert_fields(json!({"start":start,"total":6,"items":expected}));
    }
    let before = c.scope();
    c.select_tenant("other");
    c.act(json!({"op":"transcript","scope":before}))
        .assert_error("stale_scope");
}

#[test]
fn presentation_transcript_keeps_the_submitted_input_until_the_echo() {
    let (mut c, _) = running_turn();
    let first = &c.act("transcript")["items"][0];
    first.assert_fields(json!({"source": "submitted", "text": "message"}));
    assert_eq!(first["user"]["messageId"], FIRST);
}

#[test]
fn paging_preserves_newer_tool_positions_and_retains_cross_page_notices() {
    let mut c = current_client();
    let state = active_state();
    let items = json!([
        {"pos":{"commitIndex":"5","partIndex":1},"outcome":1},
        {"tool":{"instanceId":"t","name":"search"}}
    ]);
    let attached = c.enter_window(paged_history(&state, items));
    c.stream(&attached, [search_result()]);
    let reply = c.exchange(
        "older",
        json!({"state":state,"items":[
        {"pos":position("4"),"tool":{"instanceId":"t","name":"previous"}},
        {"pos":position("5"),"failureNotice":"server"}]}),
    );
    assert_eq!(reply["historyCount"], 4);
    let rows = c.act("transcript")["items"].take();
    assert_eq!(rows[0]["tool"]["name"], "previous");
    assert_eq!(rows[2]["hasNotice"], true);
    assert_eq!(rows[3]["tool"]["resultJson"], "found");
}

#[test]
fn suppressed_notice_invalidates_a_previously_published_tail() {
    let mut c = current_client();
    let state = head_only("5");
    let notice = json!({"pos":{"commitIndex":"5","partIndex":1},"failureNotice":"obsolete"});
    c.enter_window(paged_history(&state, json!([notice])));
    let reply = c.exchange(
        "older",
        json!({"state":state,
        "items":[{"pos":position("5"),"outcome":5}]}),
    );
    assert_eq!(reply["historyCount"], 1);
    assert!(reply.get("prepend").is_none());
    assert_eq!(c.act("transcript")["items"][0]["kind"], "outcome");
}

#[test]
fn windowed_history_cannot_outlive_a_sibling_delete() {
    let (mut c, mut child) = with_management_page("t");
    c.enter_window(json!({"state":head_only("5"),"items":[final_text("5", "private")]}));
    let scope = c.scope();
    let window = c.window_id();
    assert!(c
        .history_slice(scope, window, 0)
        .unwrap()
        .contains("private"));
    child.delete_and_check_checkpoint();
    assert!(c.history_slice(scope, window, 0).is_none());
}

#[test]
fn windowed_history_only_reuses_an_unmodified_tail_from_the_previous_window() {
    let mut c = current_client();
    let state = revised(head_only("9"), "1");
    let tail = json!([final_text("8", "eight"), final_text("9", "nine")]);
    let head = c.enter_window(paged_history(&state, tail));
    assert_eq!(head["historyCount"], 2);
    assert!(head.get("prepend").is_none());
    let first = c.window_id();
    let older = json!([
        final_text("6", "six"),
        {"pos":position("7"),"work":{"last":position("8")}}
    ]);
    let next = c.exchange("older", paged_history(&state, older));
    next.assert_fields(json!({"historyCount": 3, "prepend": {"window":first,"count":1}}));
    let window = c.window_id();
    assert!(c.history_slice(c.scope(), first, 0).is_none());
    let slice = |offset| {
        serde_json::from_str::<Value>(&c.history_slice(c.scope(), window, offset).unwrap()).unwrap()
    };
    slice(0).assert_array_len(1);
    assert_eq!(slice(1)[1]["finalText"], "nine");
    let moved = c.exchange(
        "history",
        json!({"state":state,"items":[final_text("9", "edited")]}),
    );
    assert!(moved.get("prepend").is_none());
    assert_eq!(moved["historyCount"], 1);
}

#[test]
fn presentation_streaming_text_uses_only_visible_changed_slots() {
    for compact in [true, false] {
        let (_root, mut c) = with_chat_page(signed_in());
        let page = json!({"state":active_state(),"items":[input_row("5", "hello")]});
        let response = if compact {
            c.enter_window(page)
        } else {
            c.load_managed(page)
        };
        if compact {
            response["snapshot"].assert_fields(json!({"historyCount": 1, "history": []}));
        } else {
            response["snapshot"]["history"].assert_array_len(1);
        }
        let check = |update: &Value, slots: Value, deltas: Value| {
            assert_eq!(update["textSlots"], slots);
            assert!(update.get("state").is_none());
            if compact {
                assert_eq!(update["deltas"], deltas);
                assert!(update.get("changes").is_none());
            } else {
                assert!(update.get("deltas").is_none());
                let patches = update["changes"].as_array().unwrap();
                assert_eq!(patches.len(), deltas.as_array().unwrap().len());
                for (i, patch) in patches.iter().enumerate() {
                    patch.assert_fields(
                        json!({"slot":slots[i],"value":deltas[i],"phase":"streaming"}),
                    );
                    assert!(patch["key"].is_string() && patch["kind"].is_string());
                }
            }
        };
        fixtures! {
            delta(text: &str, base: &str) => {"requestIndex":1,"textDelta":text,"requestBaseCommitIndex":base},
            event(offset: &str, kind: &str, text: &str) =>
                {"offset":offset,"requestIndex":1,(kind):text,"requestBaseCommitIndex":"5"},
        }
        assert!(c.stream(&response, [delta("hey", "5")])["textSlots"].is_null());
        assert_eq!(
            c.act(if compact { "updates" } else { "view" })["live"]["slots"][0]["key"],
            format!("reply:{FIRST}:1:0")
        );
        let next = c.stream(&response, [delta("!", "5")]);
        check(&next, json!([0]), json!(["!"]));
        assert_eq!(c.slot_text(0).unwrap(), "hey!");

        let right = event("7-2", "textDelta", "right");
        let mixed = [
            event("7-0", "textDelta", "left"),
            event("7-1", "reasoningDelta", "note"),
            right.clone(),
        ];
        let mut bytes = frame_bytes(mixed);
        let split = bytes.len() + 3;
        bytes.extend(envelope(right.clone(), false));
        let conversation = c.feed_plan(&response, 200, &bytes[..split], false);
        assert!(conversation.get("textSlots").is_none());
        assert_eq!(conversation["changes"][0]["value"], "left");
        assert_eq!(conversation["changes"][1]["kind"], "reasoningDelta");
        assert_eq!(conversation["changes"][2]["slot"], 0);
        bytes.extend(frame_bytes([
            event("7-3", "reasoningDelta", "s"),
            event("7-4", "textDelta", "!"),
        ]));
        let update = c.feed_plan(&response, 200, &bytes[split..], false);
        check(&update, json!([1, 0]), json!(["s", "!"]));
        assert_eq!(c.slot_text(0).as_deref(), Some("hey!leftright!"));
        assert_eq!(c.slot_text(1).as_deref(), Some("notes"));
        for frame in [
            delta("x", "7"),
            json!({"requestIndex":1,"tool":{"instanceId":"x","name":"search"}}),
            json!({"requestIndex":1,"requestCommitIndex":"8"}),
        ] {
            let result = c.stream(&response, [frame.clone()]);
            assert!(result["textSlots"].is_null());
            let patch = &result["changes"][0];
            assert_eq!(patch["value"], frame[patch["kind"].as_str().unwrap()]);
            assert_eq!(
                patch.get("slot").is_none(),
                frame.get("requestCommitIndex").is_some()
            );
        }
    }
}

#[test]
fn integration_directory_retains_page_membership_deduplicates_and_prunes_only_confirmed_pins() {
    let mut c = signed_in();
    let directory = |pins: &[&str]| json!({"op":"directory","pageSize":2,"pinnedIds":pins});
    let preview = |text: &str| {
        json!({
            "items":[{"conversationId":FIRST,"preview":text}],"nextPageToken":"a"
        })
    };
    let first = c.act(directory(&[FIRST, SECOND, OTHER]));
    first.assert_path("/memoh.agentsession.v1.AgentObservationService/ListConversations");
    first.assert_unary(json!({"pageSize":2}));
    let missing = c.receive(&first, preview("one"));
    assert_eq!(missing.body()["conversationId"], SECOND);
    let slow = c.http_error(&missing, 403, "permission_denied");
    assert_eq!(slow.body()["conversationId"], OTHER);
    let retry = c.http_error(&slow, 503, "unavailable");
    assert!(retry.request()["delayMs"].as_u64().unwrap() > 0);
    let first = c.http_error(&retry, 503, "unavailable");
    first["directory"].assert_fields(json!({
        "removedPins": [SECOND], "failedIds": [OTHER], "pollMs": 15000
    }));
    let more = json!({"op":"directory","more":true,"pageSize":2});
    let next = c.act(more.clone());
    assert_eq!(next.body()["pageToken"], "a");
    let tail = c.receive(
        &next,
        json!({"items":[{"conversationId":FIRST},{"conversationId":CHAT}],"nextPageToken":"a"}),
    );
    tail["directory"]["items"].assert_array_len(2);
    assert_eq!(tail["directory"]["next_cursor"], "");
    assert_eq!(tail["directory"]["items"][0]["title"], "one");
    let head = c.act(directory(&[SECOND]));
    assert!(head.body().get("pageToken").is_none());
    let lookup = c.receive(&head, preview("latest"));
    let refresh = c.receive(
        &lookup,
        json!({"state":{"conversationId":SECOND},"items":[{"user":{"text":"pinned"}}]}),
    );
    let items = &refresh["directory"]["items"];
    assert_eq!(items[0]["title"], "latest");
    assert_eq!(items[1]["id"], CHAT);
    assert_eq!(items[2]["title"], "pinned");
    assert!(c.act(more.clone())["request"].is_null());
    c.select_tenant("other");
    c.act(more).assert_error("directory_not_loaded");
}

#[test]
fn integration_oauth_rejects_cross_origin_or_auth_loop_returns_and_keeps_invites_encoded() {
    let mut c = Client::new();
    let command = |url: &str| {
        json!({
            "op":"oauthStart","provider":" GitHub ","returnTo":url,
            "inviteToken":"a&b","locale":"zh-CN"
        })
    };
    let path = c.act(command("/chat?q=x"))["path"].clone();
    assert_eq!(
        path,
        "/auth/v1/oauth/github/start?return_to=%2Fchat%3Fq%3Dx&invite_token=a%26b&locale=zh-CN"
    );
    for url in [
        "//invalid.example",
        "/login",
        "/a/../auth",
        "/%61uth/next",
        "/memoh.test",
        "/x%5cy",
        "/x%00",
    ] {
        assert_eq!(
            c.act(command(url))["path"],
            "/auth/v1/oauth/github/start?invite_token=a%26b&locale=zh-CN"
        );
    }
    c.act(json!({"op":"oauthStart","provider":"../x"}))
        .assert_error("invalid_provider");
}

#[test]
fn integration_verified_step_up_can_authorize_exactly_one_replay_in_the_original_scope() {
    let mut c = signed_in();
    let write = c.act(json!({"op":"revokeDevice","sessionId":"device","stepUp":true}));
    write.assert_unary(json!({"sessionId":"device"}));
    assert_eq!(c.require_step_up(&write)["stepUp"], true);
    let begin = c.act(json!({"op":"beginStepUp","preferredMethod":"email_otp"}));
    begin.assert_unary(json!({"preferredMethod":"email_otp"}));
    let options = c.receive(&begin, json!({"methods":["email_otp"],"challengeId":OTHER}));
    let answer =
        c.act(json!({"op":"verifyStepUp","challengeId":options["challengeId"],"otpCode":"123456"}));
    answer.assert_unary(json!({"challengeId":OTHER,"otpCode":"123456"}));
    assert_eq!(c.ack(&answer), json!({}));
    let retry = c.act(json!({"op":"revokeDevice","sessionId":"device"}));
    assert_eq!(retry.body(), write.body());
    assert!(c.require_step_up(&retry).get("stepUp").is_none());
}

#[test]
fn integration_cancelled_credential_prompts_cannot_finish_after_logout() {
    let mut c = Client::new();
    let scope = c.scope();
    let begun = c.exchange(
        "beginPasskey",
        json!({"challengeId":"p","optionsJson":"{}"}),
    );
    assert_eq!(begun["challengeId"], "p");
    c.act("invalidate");
    c.act(json!({
        "op":"finishPasskey","scope":scope,"challengeId":"p",
        "credentialAssertionResponseJson":"{}"
    }))
    .assert_error("stale_scope");
}

#[test]
fn mobile_restart_rejects_wrong_slot_and_preserves_the_current_editor() {
    let (mut root, mut page) = with_chat_page(signed_in());
    let key = page.chat("checkpointKey", CHAT);
    assert_eq!(key["checkpointKey"], json!(["a", "t", CHAT]).to_string());
    page.chat("new", CHAT);
    page.draft("草稿 🐾");
    let saved = page.act("checkpoint");
    assert_eq!(key["checkpointKey"], saved["checkpointKey"]);
    assert_eq!(
        saved["hint"],
        json!({"userId":"a","tenantId":"t","version":1})
    );
    let mut restart = root.fork_chat("a", "t").unwrap();
    assert_ne!(
        key["checkpointKey"],
        restart.chat("checkpointKey", OTHER)["checkpointKey"]
    );
    let recover =
        |id: &str| json!({"op":"recover","conversationId":id,"checkpoint":saved["checkpoint"]});
    restart.act(recover(OTHER)).assert_error("wrong_scope");
    assert_eq!(restart.scope(), 0);
    let opened = restart.act(recover(CHAT));
    opened.assert_fields(json!({"draft": "草稿 🐾", "request": null}));
    root.act("logout");
    page.act("checkpoint").assert_error("stale_scope");
}

#[test]
fn explicit_login_retires_anonymous_probe_even_during_roster_discovery() {
    for roster in [false, true] {
        let mut c = Client::new();
        let mut probe = c.act("restoreSession");
        if roster {
            probe = c.receive(&probe, user("old"));
        }
        let registration = c.act("completeSignup");
        assert!(registration["request"].is_object());
        c.http_error(&probe, 401, "unauthenticated")
            .assert_error("stale_request");
        let authenticated = c.receive(&registration, json!({"outcome":1,"user":{"id":"new"}}));
        assert_eq!(authenticated["user"]["id"], "new");
        assert_eq!(c.user_id(), "new");
    }
}

#[test]
fn delete_account_erases_recovery_only_after_confirmation() {
    let mut root = current_client();
    let scope = root.scope();
    let mut page = root.fork_chat("a", "t").unwrap();
    page.chat("new", CHAT);
    page.draft("keep until confirmed");
    let saved = page.act("checkpoint");
    let denied = root.reject("deleteAccount", 403, "permission_denied");
    assert_eq!(denied["status"], 403);
    assert!(denied.get("accountDeleted").is_none());
    assert_eq!(root.scope(), scope);
    assert_eq!(page.act("checkpoint"), saved);

    let delete = root.act("deleteAccount");
    delete.assert_path_suffix("/DeleteMyAccount");
    delete.assert_unary(json!({}));
    assert_eq!(page.act("checkpoint"), saved);
    let receipt = root.ack(&delete);
    assert_ne!(root.scope(), scope);
    receipt.assert_fields(json!({"scope":root.scope(), "signedOut":true, "accountDeleted":true}));
    assert!(root.user_id().is_empty());
    page.act("checkpoint").assert_error("stale_scope");
    root.act(json!({"op":"devices","scope":scope}))
        .assert_error("stale_scope");
    let mut login = password_login("next@example.invalid");
    login["scope"] = receipt["scope"].clone();
    root.act(login).assert_path(LOGIN);
}

#[test]
fn delayed_logout_cannot_cancel_a_new_sign_in() {
    let mut c = signed_in();
    let logout = c.act("logout");
    let login = c.act(password_login("new@example.invalid"));
    c.http_error(&logout, 401, "unauthenticated")
        .assert_error("stale_request");
    let reply = c.receive(&login, json!({"outcome":1,"user":{"id":"new"}}));
    assert_eq!(reply["user"]["id"], "new");
    assert_eq!(c.user_id(), "new");
}

#[test]
fn logout_acknowledges_the_next_cold_scope_without_accepting_the_previous_one() {
    let mut c = signed_in();
    let prior = c.scope();
    let reply = c.exchange("logout", json!({}));
    reply.assert_fields(json!({"scope": c.scope(), "payload": {}}));
    assert_ne!(c.scope(), prior);
    let start = |scope: u32| json!({"op":"sendCode","scope":scope,"email":"a@example.invalid"});
    c.act(start(prior)).assert_error("stale_scope");
    assert!(c.act(start(reply["scope"].as_u64().unwrap() as u32))["request"].is_object());
}

#[test]
fn repeated_prepends_keep_old_snapshots_and_newest_tool_identity() {
    let mut c = current_client();
    let state = active_state();
    let items = json!([
        {"pos":position("5"),"user":{"messageId":FIRST}},
        {"tool":{"instanceId":"x"}}
    ]);
    let page = c.enter_window(paged_history(&state, items));
    let settled = json!({"tool":{"instanceId":"x","resultJson":"settled"},"toolCommitIndex":"6"});
    c.stream(&page, [settled]);
    for n in (1..5).rev() {
        let tool = json!({"pos":{"commitIndex":n},"tool":{"instanceId":"x","name":"earlier"}});
        let page = c.exchange("older", paged_history(&state, json!([tool])));
        assert_eq!(page["prepend"]["count"], 1);
        let items = c.act("transcript")["items"].take();
        assert_eq!(items[0]["tool"]["name"], "earlier");
        assert_eq!(items[6 - n]["tool"]["resultJson"], "settled");
    }
    let snapshot = c.act("snapshot");
    assert_eq!(snapshot["historyCount"], 6);
    c.exchange("older", json!({"state":state,"nextBefore":position("2")}))
        .assert_error("invalid_cursor");
    assert_eq!(c.act("snapshot"), snapshot);
}

#[test]
fn inline_work_tracks_the_whole_span_across_prepends_and_reverts() {
    let mut c = current_client();
    let state = revised(at_head("1", "9"), "2");
    let page =
        json!({"segmented":true,"nextBefore":position("7"),"items":[{"reasoningText":"ready"}]});
    let group = json!({"first":position("4"),"last":position("9"),"openPage":page});
    c.load_chat(paged_history(
        &state,
        json!([{"pos":position("4"),"work":group}]),
    ));
    let mut query = work_range("4", "9", "2");
    c.act(query.clone()).assert_path_suffix("/GetChatWork");
    query["segmented"] = json!(true);
    assert_eq!(c.act(query.clone()), page);
    c.exchange(
        "older",
        json!({"state":state,"items":[input_row("3","earlier")]}),
    );
    assert_eq!(c.act(query.clone()), page);
    let mut next = query.clone();
    next["before"] = page["nextBefore"].clone();
    c.exchange(next, page).assert_error("invalid_cursor");
    let mut split = query.clone();
    split["last"]["partIndex"] = json!(1);
    split["first"]["partIndex"] = json!(1);
    c.act(split).assert_path_suffix("/GetChatWork");
    c.exchange("history", state_only(&revised(at_head("2", "9"), "3")));
    c.act(query.clone()).assert_error("history_changed");
    query["revision"] = json!("3");
    c.act(query).assert_path_suffix("/GetChatWork");
}

#[test]
fn mobile_model_picker_checks_the_saved_pair_outside_the_filtered_results() {
    let mut c = current_client();
    let providers = c.act("providers");
    let reply = c.receive(&providers,
        json!({"items":[
            {"id":"a","displayName":"First","enabled":true,"capabilities":{"transport":1},
             "responses":{},"models":[{"id":"shared","displayName":"My Model",
                "contextWindow":"9007199254740993","maxOutputTokens":"1024",
                "supportsTools":true,"supportsVision":false,"supportsReasoning":true,
                "effort":{"supportedLevels":["low","high"],"defaultLevel":"low"},
                "serviceTiers":["priority"]}]},
            {"id":"b","displayName":"Second","enabled":true,"capabilities":{"transport":1},
             "messages":{},"models":[{"id":"shared","supportsReasoning":false,
                "effort":{"supportedLevels":["high"]}}]},
            {"id":"c","enabled":true,"capabilities":{"transport":1},
             "responses":{"defaultModel":"blocked"},"models":[{"id":"blocked","supportsTools":false}]}
        ]}),
    );
    let models = &reply["models"];
    assert_eq!(models.as_array().unwrap().len(), 2);
    let model = &models[0];
    assert_eq!(model["contextWindow"], "9007199254740993");
    assert_eq!(model["maxOutputTokens"], "1024");
    assert_eq!(model["supportsTools"], true);
    assert_eq!(model["supportsVision"], false);
    assert_eq!(model["supportsReasoning"], true);
    assert_eq!(model["serviceTiers"], json!(["priority"]));
    assert!(models[1]["supportsVision"].is_null());
    assert!(models[1]["effort"].is_null());
    let preferred = json!({"providerId":"a","model":"shared","reasoningEffort":"high"});
    let mut input = json!({"models":models,"query":" SECOND ","preferred":preferred});
    let pick = |input: &Value| {
        let output = Client::project("modelPicker", &input.to_string()).unwrap();
        serde_json::from_str::<Value>(&output).unwrap()
    };
    assert_eq!(
        pick(&input),
        json!({"models":[models[1]],"selection":preferred})
    );
    input["query"] = json!("my model");
    input["preferred"]["reasoningEffort"] = json!("retired");
    assert_eq!(
        pick(&input),
        json!({"models":[model],"selection":{"providerId":"a","model":"shared"}})
    );
    input["query"] = json!("SHARED");
    input["preferred"]["providerId"] = json!("missing");
    assert_eq!(pick(&input), json!({"models":models,"selection":null}));
    input["preferred"] = json!({"providerId":"b","model":"shared","reasoningEffort":"high"});
    assert_eq!(
        pick(&input)["selection"],
        json!({"providerId":"b","model":"shared"})
    );
}

#[test]
fn mobile_provider_settings_survive_update_without_changing_the_catalog_or_secret() {
    let mut c = current_client();
    let settings = json!({"extraModelIds":["custom"],"modelOverrides":[{
        "pattern":"custom","contextWindow":"32768","maxOutputTokens":"4096",
        "effort":{"supportedLevels":["low","high"],"defaultLevel":"low"}
    }]});
    let plan = c.act(json!({"op":"updateProvider","providerId":"a","modelSettings":settings}));
    assert_eq!(
        plan.body(),
        json!({"providerId":"a","modelSettings":settings})
    );
    assert_eq!(plan["request"]["headers"]["X-Memoh-Tenant-ID"], "t");
    let provider = json!({"id":"a","modelSettings":settings});
    assert_eq!(
        c.receive(&plan, json!({"provider":provider}))["provider"],
        provider
    );
}

#[test]
fn mobile_sections_keep_pin_priority_and_apply_one_stable_order_per_group() {
    let mut c = current_client();
    let items = json!([
        {"id":"a","updated_at":"2026-01-01T00:00:00Z","lastPromptedAt":1800000000000_i64},
        {"id":"b","updated_at":"2026-01-01T00:00:00.500Z"},
        {"id":"c","created_at":"2026-01-02T00:00:00Z"},
        {"id":"p1"},{"id":"p2"},{"id":"x"},{"id":"b"}
    ]);
    let mut command = json!({"op":"project","rule":"sessionSections","input":{
        "items":items, "pinnedIds":["p2","not-loaded","p1","p2"],"sort":"updated_at",
        "groups":[{"id":"running","sessionIds":["a","b","c","p1"]},
                  {"id":"pending","sessionIds":["a","x"]},{"id":"idle","sessionIds":[]}]
    }});
    let result = c.act(command.clone());
    assert_eq!(
        result["value"],
        json!([
            {"kind":"pinned","ids":["p2","p1"]},
            {"kind":"group","groupId":"running","ids":["c","b","a"]},
            {"kind":"group","groupId":"pending","ids":["x"]}
        ])
    );
    command["input"]["sort"] = json!("last_prompted");
    assert_eq!(
        c.act(command.clone())["value"][1]["ids"],
        json!(["a", "c", "b"])
    );
    command["input"]["sort"] = json!("manual");
    command["input"]["groups"] = json!([]);
    assert_eq!(
        c.act(command)["value"],
        json!([
            {"kind":"pinned","ids":["p2","p1"]},
            {"kind":"other","ids":["a","b","c","x"]}
        ])
    );
}

#[test]
fn mobile_push_vendor_tokens_stay_with_the_selected_binding() {
    for provider in ["hms", "honor"] {
        let mut c = two_workspaces();
        let register = json!({"op":"registerPushDevice","bindingId":FIRST,
            "provider":provider,"token":"vendor-secret","tenantId":"other"});
        let plan = c.act(register.clone());
        plan.assert_path("/memoh.agentsession.v1.AgentPushService/RegisterPushDevice");
        plan.assert_tenant("t");
        plan.assert_unary(json!({"bindingId":FIRST,"provider":provider,"token":"vendor-secret"}));
        c.act("snapshot").assert_redacted("vendor-secret");
        assert_eq!(
            c.receive(&plan, json!({"token":"vendor-secret"})),
            json!({})
        );
        let mut remove = register.clone();
        remove["op"] = json!("unregisterPushDevice");
        let delete = c.act(remove.clone());
        delete.assert_path("/memoh.agentsession.v1.AgentPushService/UnregisterPushDevice");
        delete.assert_tenant("t");
        delete.assert_unary(json!({"bindingId":FIRST}));
        assert_eq!(c.ack(&delete), json!({}));
        for mut command in [register.clone(), remove] {
            command["requestTenant"] = json!("other");
            c.act(command).assert_error("wrong_scope");
        }
        let pending = c.act(register);
        c.act(json!({"op":"selectTenant","tenantId":"other"}));
        c.ack(&pending).assert_error("stale_request");
    }
}

#[test]
fn mobile_push_vendor_tokens_follow_the_provider_limits() {
    for provider in ["hms", "honor", "apns", "apns_sandbox", "fcm"] {
        let mut c = current_client();
        for token in ["a b", "a\u{80}", "a\u{3000}", &"é".repeat(2049)] {
            c.act(json!({"op":"registerPushDevice","bindingId":FIRST,
                "provider":provider,"token":token}))
                .assert_error("invalid_token");
        }
        let token = "é".repeat(2048);
        let plan = c.act(json!({"op":"registerPushDevice","bindingId":FIRST,
            "provider":provider,"token":token}));
        assert_eq!(plan.body()["token"], token);
    }
}

#[test]
fn mobile_login_mfa_requires_the_current_account_but_no_team() {
    let mut c = two_workspaces();
    let mut child = c.fork_chat("a", "t").unwrap();
    for (op, method, body) in [
        ("setLoginMfa", "SetLoginMFA", json!({"enabled":false})),
        (
            "completeLoginMfaWithRecoveryCode",
            "CompleteLoginMFAWithRecoveryCode",
            json!({"recoveryCode":"one-use"}),
        ),
    ] {
        let mut command = body.clone();
        command["op"] = json!(op);
        Client::new()
            .act(command.clone())
            .assert_error("signed_out");
        signed_in()
            .act(command.clone())
            .assert_error("unsupported_operation");
        assert!(child.act(command.clone()).get("request").is_none());
        for id in [json!("other"), Value::Null] {
            let mut redirected = command.clone();
            redirected["requestTenant"] = id;
            c.act(redirected).assert_error("wrong_scope");
        }
        command["scope"] = json!(c.scope());
        c.act("unselectTenant");
        c.act(command.clone()).assert_error("stale_scope");
        command["scope"] = json!(c.scope());
        command["tenantId"] = json!("other");
        command["password"] = json!("not-on-wire");
        let plan = c.act(command);
        plan.assert_path(&format!("/memoh.iam.v1.AccountService/{method}"));
        assert!(plan.request()["headers"].get("X-Memoh-Tenant-ID").is_none());
        plan.assert_unary(body);
        let expected = if op == "setLoginMfa" {
            json!({"recoveryCodes":[]})
        } else {
            json!({"recoveryCodesRemaining":0})
        };
        assert_eq!(c.ack(&plan), expected);
        c.act(json!({"op":"selectTenant","tenantId":"t"}));
    }
}

#[test]
fn mobile_login_mfa_requires_an_explicit_toggle_and_only_returns_codes_once() {
    let mut c = current_client();
    c.act("setLoginMfa").assert_error("missing_field");
    for enabled in [Value::Null, json!(0), json!("false")] {
        c.act(json!({"op":"setLoginMfa","enabled":enabled}))
            .assert_error("missing_field");
    }
    let disable = c.act(json!({"op":"setLoginMfa","enabled":false,"stepUp":true}));
    disable.assert_unary(json!({"enabled":false}));
    let challenge = c.require_step_up(&disable);
    challenge.assert_error("iam.step_up_required");
    assert_eq!(challenge["stepUp"], true);
    let enable = c.act(json!({"op":"setLoginMfa","enabled":true}));
    enable.assert_unary(json!({"enabled":true}));
    let codes = json!({"recoveryCodes":["show-once"]});
    assert_eq!(c.receive(&enable, codes.clone()), codes);
    c.ack(&enable).assert_error("stale_request");
    c.act("snapshot").assert_redacted("show-once");
    c.exchange(
        json!({"op":"setLoginMfa","enabled":true}),
        json!({"recoveryCodes":[{"token":"private"}]}),
    )
    .assert_error("invalid_response");
    c.reject_credentials(
        json!({"op":"setLoginMfa","enabled":false}),
        "iam.mfa_invalid",
    )
    .assert_error("signed_out");
}

#[test]
fn mobile_login_mfa_recovery_distinguishes_bad_proof_from_an_expired_session() {
    let mut c = current_client();
    let op = "completeLoginMfaWithRecoveryCode";
    c.act(op).assert_error("missing_field");
    for code in [json!(""), json!(" \t"), Value::Null, json!(123)] {
        c.act(json!({"op":op,"recoveryCode":code}))
            .assert_error("missing_field");
    }
    let command = json!({"op":op,"recoveryCode":"secret-code"});
    let rejection = c.reject_credentials(command.clone(), "iam.mfa_invalid");
    rejection.assert_error("iam.mfa_invalid");
    rejection.assert_redacted("secret-code");
    assert_eq!(c.user_id(), "a");
    let plan = c.act(command.clone());
    c.act(command.clone()).assert_error("request_in_progress");
    c.act("snapshot").assert_redacted("secret-code");
    let reply = c.receive(
        &plan,
        json!({"recoveryCodesRemaining":0,"recoveryCode":"secret-code"}),
    );
    assert_eq!(reply, json!({"recoveryCodesRemaining":0}));
    c.act("snapshot").assert_redacted("secret-code");
    let remaining = json!({"recoveryCodesRemaining":7});
    assert_eq!(c.exchange(command.clone(), remaining.clone()), remaining);
    for invalid in [json!(-1), json!(2147483648u32), json!("secret-code")] {
        c.exchange(command.clone(), json!({"recoveryCodesRemaining":invalid}))
            .assert_error("invalid_response");
    }
    c.reject_credentials(command, "iam.session_not_found")
        .assert_error("signed_out");
    assert!(c.user_id().is_empty());
}

#[test]
fn unavailable_push_service_does_not_interrupt_chat_or_report_success() {
    let mut c = current_client();
    let watch = c.start_turn();
    for (status, code) in [(404, "not_found"), (501, "unimplemented")] {
        for op in ["registerPushDevice", "unregisterPushDevice"] {
            let command = json!({"op":op,"bindingId":FIRST,"provider":"fcm","token":"synthetic"});
            let reply = c.reject(command, status, code);
            assert_eq!(reply["status"], status);
            assert!(reply["error"].is_string());
            assert_eq!(c.user_id(), "a");
            c.assert_active(&watch, true);
        }
    }
}

#[test]
fn mobile_push_requires_the_selected_account_and_retires_on_switch() {
    let register = json!({"op":"registerPushDevice","bindingId":FIRST,
        "provider":"fcm","token":"synthetic-token"});
    let remove = json!({"op":"unregisterPushDevice","bindingId":FIRST});
    let mut c = two_workspaces();
    let mut child = c.fork_chat("a", "t").unwrap();
    for command in [&register, &remove] {
        assert_eq!(Client::new().act(command.clone())["error"], "signed_out");
        assert_eq!(
            signed_in().act(command.clone())["error"],
            "unsupported_operation"
        );
        assert!(child.act(command.clone())["request"].is_null());
        let mut redirected = command.clone();
        redirected["requestTenant"] = json!("other");
        assert_eq!(c.act(redirected)["error"], "wrong_scope");
    }
    let mut invalid = register.clone();
    invalid["provider"] = json!("unknown");
    assert_eq!(c.act(invalid)["error"], "invalid_provider");
    let mut malformed = remove.clone();
    malformed["bindingId"] = json!("bad");
    assert_eq!(c.act(malformed)["error"], "invalid_uuid");
    let mut extra = register.clone();
    extra["userId"] = json!("not-on-wire");
    extra["tenantId"] = json!("other");
    let plan = c.act(extra);
    assert_eq!(
        plan["request"]["path"],
        "/memoh.agentsession.v1.AgentPushService/RegisterPushDevice"
    );
    assert_eq!(plan["request"]["headers"]["X-Memoh-Tenant-ID"], "t");
    assert_eq!(
        plan.body(),
        json!({"bindingId":FIRST,"provider":"fcm","token":"synthetic-token"})
    );
    assert_eq!(c.act(remove.clone())["error"], "request_in_progress");
    assert!(!c.act("snapshot").to_string().contains("synthetic-token"));
    assert_eq!(c.receive(&plan, json!({})), json!({}));
    let unregister = c.act(remove.clone());
    assert_eq!(
        unregister["request"]["path"],
        "/memoh.agentsession.v1.AgentPushService/UnregisterPushDevice"
    );
    assert_eq!(unregister.body(), json!({"bindingId":FIRST}));
    assert_eq!(c.receive(&unregister, json!({})), json!({}));
    let pending = c.act(register);
    let old = c.scope();
    c.act(json!({"op":"selectTenant","tenantId":"other"}));
    assert_eq!(c.receive(&pending, json!({}))["error"], "stale_request");
    assert_eq!(
        c.act(json!({"op":"unregisterPushDevice","scope":old,"bindingId":FIRST}))["error"],
        "stale_scope"
    );
}

#[test]
fn mobile_push_route_is_service_qualified_and_scoped() {
    for (method, op) in [
        ("RegisterPushDevice", "registerPushDevice"),
        ("UnregisterPushDevice", "unregisterPushDevice"),
    ] {
        assert_eq!(
            serde_json::from_str::<Value>(&Client::rpc_route(
                "memoh.agentsession.v1.AgentPushService",
                method
            ))
            .unwrap(),
            json!({"op":op,"tenant":true,"aggregate":false})
        );
        assert_eq!(
            Client::rpc_route("memoh.iam.v1.AccountService", method),
            "null"
        );
    }
}

#[test]
fn identity_totp_enrollment_does_not_exempt_other_unauthorized_responses() {
    for (op, error) in [
        ("confirmTotp", json!({"code":"unauthenticated"})),
        (
            "confirmTotp",
            detail(
                "unauthenticated",
                "iam.otp_challenge_not_found",
                &[("action", "verify")],
            ),
        ),
        (
            "mfaStatus",
            detail(
                "unauthenticated",
                "iam.otp_invalid",
                &[("action", "verify")],
            ),
        ),
    ] {
        let mut root = signed_in();
        let chat = root.fork_chat("a", "t").unwrap();
        let plan = root.act(json!({"op":op}));
        let reply = root.http_error(&plan, 401, error);
        assert_eq!(reply["error"], "signed_out", "{op}");
        assert!(root.user_id().is_empty());
        assert!(chat.user_id().is_empty());
    }
}

#[test]
fn mobile_external_events_preserve_files_and_separate_assistant_text() {
    let mut c = current_client();
    let open = c.act(json!({"op":"open","conversationId":CHAT}));
    let file = json!({
        "kind":"file","mimeType":"application/pdf","name":"report.pdf",
        "sizeBytes":"9007199254740993","storageKey":"reports/1"
    });
    let image = json!({
        "kind":"image","mimeType":"image/png","name":"shot.png",
        "url":"data:image/png;base64,iVBORw0KGgo="
    });
    let with_text = json!({
        "source":"execution","eventId":"exec_same","text":"  inspect\nthis  ","attachments":[file]
    });
    let files_only = json!({
        "source":"execution","eventId":"exec_same","attachments":[image,file]
    });
    let snapshot = c.receive(&open,
        json!({
            "state":{"conversationId":CHAT,"initialized":true,"turnClock":"1","headCommitIndex":"5"},
            "items":[
                {"pos":{"commitIndex":"1"},"user":{"messageId":FIRST,"attachments":[image]}},
                {"pos":{"commitIndex":"2"},"commentary":"before"},
                {"pos":{"commitIndex":"3"},"externalEvent":with_text},
                {"pos":{"commitIndex":"4"},"externalEvent":files_only},
                {"pos":{"commitIndex":"5"},"finalText":"after"}
            ]
        }),
    );
    assert_eq!(snapshot["history"][2]["externalEvent"], with_text);
    assert_eq!(snapshot["history"][3]["externalEvent"], files_only);
    let page = c.act("transcript");
    let rows = &page["items"];
    assert_eq!(page["total"], 5);
    assert_eq!(rows[0]["kind"], "user");
    assert_eq!(rows[0]["user"]["attachments"], json!([image]));
    assert!(rows[0].get("externalEvent").is_none());
    assert_eq!(rows[1]["kind"], "commentary");
    assert_eq!(rows[1]["text"], "before");
    assert_eq!(rows[4]["kind"], "reply");
    assert_eq!(rows[4]["text"], "after");
    for (row, key, event) in [(&rows[2], "3:0", with_text), (&rows[3], "4:0", files_only)] {
        assert_eq!(row["key"], key);
        assert_eq!(row["kind"], "externalEvent");
        assert_eq!(row["event"], "externalEvent");
        assert_eq!(row["source"], "history");
        assert_eq!(row["externalEvent"], event);
        assert!(row.get("user").is_none());
        assert!(row.get("text").is_none());
    }
    let slice = c.act(json!({"op":"transcript","start":3,"limit":1}));
    assert_eq!(slice["items"], json!([rows[3]]));
}

#[test]
fn mobile_external_event_without_files_keeps_its_original_source_and_text() {
    for mut c in [signed_in(), current_client()] {
        let open = c.act(json!({"op":"open","conversationId":CHAT}));
        let event = json!({"source":"webhook","text":"notice"});
        c.receive(&open,
            json!({
                "state":{"conversationId":CHAT,"initialized":true,"turnClock":"1","headCommitIndex":"2"},
                "items":[
                    {"pos":{"commitIndex":"1"},"externalEvent":event},
                    {"pos":{"commitIndex":"2"},"finalText":"answer"}
                ]
            }),
        );
        let page = c.act("transcript");
        let rows = &page["items"];
        assert_eq!(rows[0]["externalEvent"], event);
        assert_eq!(rows[0]["event"], "externalEvent");
        assert!(rows[0]["text"].is_null());
        assert_eq!(rows[1]["kind"], "reply");
        assert!(rows[1].get("event").is_none());
        assert!(rows[1].get("externalEvent").is_none());
    }
}

#[test]
fn mobile_append_reconciles_order_and_attachments_without_a_second_watch() {
    let mut c = current_client();
    let open = c.act(json!({"op":"open","conversationId":CHAT}));
    let mut state = active_state();
    let watch = c.receive(&open, json!({"state":state}));
    let append = c.act(json!({"op":"send","messageId":SECOND,"text":"next"}));
    assert_eq!(c.act("view")["appending"], true);
    let ack = c.receive(&append, json!({"conversationId":CHAT,"messageId":SECOND}));
    assert_eq!(ack["admitted"], true);
    assert!(ack.get("request").is_none());
    let file = json!({"kind":"file","mimeType":"text/plain","name":"note","storageKey":"private"});
    let command = json!({"op":"send","messageId":OTHER,"text":"","attachments":[file]});
    let send = c.act(command.clone());
    assert_eq!(send.body()["input"]["attachments"], json!([file]));
    let history = c.http_error(&send, 0, json!({}));
    assert_eq!(
        history.body()["checkMessageIds"],
        json!([FIRST, SECOND, OTHER])
    );
    state["pending"] = json!([
        {"messageId":SECOND,"text":"next"},
        {"messageId":OTHER,"attachments":[file]}
    ]);
    c.receive(&history, json!({"state":state,"unchanged":true}));
    let rows = c.act("transcript");
    assert_eq!(rows["total"], 2);
    assert_eq!(rows["items"][0]["user"]["messageId"], SECOND);
    assert_eq!(rows["items"][1]["user"]["messageId"], OTHER);
    assert_eq!(rows["items"][1]["user"]["attachments"], json!([file]));
    assert_eq!(c.act(command)["error"], "duplicate_message");
    assert_eq!(c.act("view")["live"]["messageId"], FIRST);
    assert_eq!(
        c.act(json!({"op":"active","id":watch["request"]["id"]}))["active"],
        true
    );
    let saved = c.act("checkpoint");
    assert_eq!(saved["checkpoint"]["inputs"][1]["attachmentOnly"], true);
    assert!(!saved.to_string().contains("private"));
}

#[test]
fn mobile_lost_first_receipt_checks_history_instead_of_reopening_a_fresh_draft() {
    let root = current_client();
    let mut page = root.fork_chat("a", "t").unwrap();
    page.act(json!({"op":"new","conversationId":CHAT}));
    page.act(json!({"op":"draft","text":" first \n"}));
    let file = json!({
        "kind":"file","mimeType":"text/plain","storageKey":"private","name":"one.txt","sizeBytes":"3"
    });
    let send = page.act(json!({"op":"send","messageId":FIRST,"text":"first",
            "providerId":"p","model":"m","reasoningEffort":"high","attachments":[file]}));
    assert_eq!(send.body()["input"]["reasoningEffort"], "high");
    let saved = page.act("checkpoint");
    assert_eq!(saved["checkpoint"]["text"], "");
    assert_eq!(
        saved["checkpoint"]["inputs"],
        json!([{"messageId":FIRST,"text":"first"}])
    );
    assert!(!saved.to_string().contains("private"));
    drop(page);
    let mut restart = root.fork_chat("a", "t").unwrap();
    let lookup =
        restart.act(json!({"op":"recover","conversationId":CHAT,"checkpoint":saved["checkpoint"]}));
    assert!(lookup["request"]["path"]
        .as_str()
        .unwrap()
        .ends_with("/GetConversation"));
    assert_eq!(lookup.body()["checkMessageIds"], json!([FIRST]));
    assert_eq!(restart.act("view")["fresh"], false);
    restart.receive(&lookup,
        json!({
            "state":{"conversationId":CHAT,"initialized":true,"turnClock":"1","headCommitIndex":"1"},
            "recordedMessageIds":[FIRST],"items":[{"pos":{"commitIndex":"1"},
                "user":{"messageId":FIRST,"text":"first","attachments":[file]}}]
        }),
    );
    let loaded = restart.act("transcript");
    assert_eq!(loaded["items"][0]["user"]["attachments"], json!([file]));
    assert_eq!(restart.act("checkpoint")["checkpoint"]["inputs"], json!([]));
    restart.act("restoreInput");
    assert_eq!(restart.act("view")["draft"], "");
}
