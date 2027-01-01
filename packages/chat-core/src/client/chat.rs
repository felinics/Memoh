//! Chat intents are scoped to the current conversation except for explicit directory operations.
use super::*;
use crate::checkpoint::{self, Input};
use serde::Deserialize;

const SENT_LIMIT: usize = 65_536;

/** Missing or empty fields fail before UUID syntax is checked. */
pub(super) fn uuid_field<'a>(data: &'a Value, key: &str) -> Reply<&'a str> {
    wire::uuid(string(data, key)?)
}

fn draft_text(data: &Value) -> Reply<String> {
    Ok(data["text"].as_str().ok_or("invalid_draft")?.into())
}

impl Client {
    /** Check the target and any recovery data before releasing the currently visible page. */
    fn open_chat(&mut self, op: &str, data: &Value) -> Reply {
        let recover = op == "recover";
        let source = if recover { &data["checkpoint"] } else { data };
        let id = uuid_field(source, "conversationId")?;
        if recover && data.get("conversationId").is_some_and(|v| v != id) {
            return Err("wrong_scope");
        }
        reject_if(self.lease.deleted(id), "session_deleted")?;
        if op == "checkpointKey" {
            return Ok(json!({"checkpointKey":self.checkpoint_key(&self.tenant, id)}));
        }
        let mut chat = Conversation::open(id);
        let tab = op == "enter";
        chat.fresh = op == "new" || tab && data["resume"] != true;
        let mut control = None;
        if tab || recover {
            let user = &self.user_id;
            let restore = |value: &Value| checkpoint::restore(value, user, &self.tenant, id);
            let (saved, mut ids) = if tab {
                chat.draft = draft_text(data).unwrap_or_default();
                let (entries, slot) = self.tab_entries(data, id);
                entries
                    .get(&slot)
                    .and_then(Value::as_str)
                    .and_then(|s| serde_json::from_str(s).ok())
                    .and_then(|value| restore(&value).ok())
                    .unwrap_or_default()
            } else {
                chat.draft = draft_text(source)?;
                chat.fresh = source["fresh"] == true;
                restore(source)?
            };
            chat.joined = saved.inputs;
            if tab && data["inputs"].as_array().is_some_and(|v| !v.is_empty()) {
                chat.joined = Vec::deserialize(&data["inputs"]).map_err(|_| "invalid_draft")?;
                ids = checkpoint::validate(&chat.joined)?;
            }
            reject_if(self.sent.len() + ids.len() >= SENT_LIMIT, "renew_session")?;
            let message = match (tab, &saved.control) {
                (true, value) => value
                    .as_str()
                    .or_else(|| data["control"].as_str())
                    .filter(|id| wire::uuid(id).is_ok())
                    .filter(|id| !chat.joined.iter().any(|p| p.message_id == **id)),
                (false, Value::Null) => None,
                (false, _) => Some(uuid_field(source, "control")?),
            };
            if let Some(id) = message {
                reject_if(!ids.insert(id.to_ascii_lowercase()), "invalid_draft")?;
                control = Some(id.to_owned());
            }
            chat.recoverable = match saved.rejected {
                Value::String(text) if !text.trim().is_empty() => Some(Input::new("", text)),
                _ => None,
            };
            chat.fresh &= ids.is_empty();
            self.sent.extend(ids);
        }
        self.leave_chat();
        self.page.managed |= tab || data["managed"] == true;
        self.page.display_only = (tab || recover) && data["windowed"] == "display";
        self.page.windowed = self.page.display_only || (tab || recover) && data["windowed"] == true;
        self.page.restored_control = control;
        self.chat = chat;
        if self.chat.fresh {
            Ok(self.snapshot(false))
        } else {
            self.latest(false)
        }
    }

    pub(super) fn chat_command(&mut self, op: &str, data: Value) -> Reply {
        if let Some((_, rpc @ (service, _, _))) = routes::lookup(routes::PAGE_RPC, op) {
            if service != CHAT || self.stream_service {
                return self.request(rpc, data, None);
            }
        }
        if let Some(route) = routes::lookup(routes::CONVERSATION_RPC, op) {
            return self.manage(route, &data);
        }
        let c = &self.chat;
        match op {
            "agents" => Ok(json!({"items":[projections::assistant()]})),
            "directory" => self.directory(data),
            "enter" | "new" | "open" | "recover" | "checkpointKey" => self.open_chat(op, &data),
            "restore" => {
                let draft = &data["draft"];
                if draft["userId"] != self.user_id
                    || draft["tenantId"] != self.tenant
                    || draft["conversationId"] != c.id
                    || c.id.is_empty()
                {
                    return Err("wrong_scope");
                }
                self.chat.draft = draft_text(draft)?;
                Ok(self.snapshot(false))
            }
            _ if c.id.is_empty() && self.is_page => Err("wrong_scope"),
            _ if c.id.is_empty() => Err("no_conversation"),
            "checkpoint" => Ok(
                json!({"checkpointKey": self.checkpoint_key(&self.tenant, &c.id),
                    "hint": self.session_hint(), "checkpoint":self.checkpoint(true)}),
            ),
            "cache" => Ok(self.cache(&data)),
            "updates" => self.updates(&data),
            "transcript" => self.chat.transcript(self.scope, &data),
            "draft" => {
                self.chat.draft = draft_text(&data)?;
                Ok(json!({"draft":self.editor_draft()}))
            }
            "records" | "work" => self.read_range(op, &data),
            "observe" => self.observe_request("Observe"),
            "follow" => self.follow(),
            "confirmSettings" => {
                reject_if(c.typed.turn_open || !c.loaded, "turn_in_progress")?;
                self.page.confirm_settings = false;
                Ok(json!({}))
            }
            "restoreInput" => {
                if c.draft.is_empty() && !c.has_turn() {
                    let recovery =
                        self.chat.recoverable.take().or_else(|| {
                            self.unrecorded_input().map(|i| self.chat.joined.remove(i))
                        });
                    if let Some(input) = recovery {
                        if !crate::visible(&input.text) {
                            return Ok(json!({"attachmentRequired":true}));
                        }
                        self.chat.draft = input.text;
                    }
                }
                Ok(json!({}))
            }
            "refreshState" => self.observe_request("GetConversationState"),
            "history" | "older" => self.latest(op == "older"),
            "send" | "answer" | "config" | "compact" | "continueTurn" => self.submit(op, &data),
            "stop" => {
                reject_if(self.stopping(), "request_in_progress")?;
                let mut body = json!({"conversationId": c.id});
                if self.clock_stop() {
                    body["targetTurn"] = json!({
                        "turnClock": c.typed.turn_clock.to_string(), "revertClock": c.typed.revert_clock.to_string()
                    });
                } else {
                    let local = c.turn.as_ref().map(|turn| turn.owner.as_str());
                    let owner = local.or_else(|| self.owner()).ok_or("no_turn")?;
                    body["messageId"] = owner.into();
                }
                self.issue(CHAT, "StopTurn", body)
            }
            "resume" => {
                reject_if(self.in_progress("SubmitControl"), "request_in_progress")?;
                let turn = c.turn.as_ref().ok_or("no_turn")?;
                if turn.ended() || c.settlement.is_some() {
                    return self.latest(false);
                }
                self.retries = 0;
                self.watch()
            }
            _ if self.is_page => Err("wrong_scope"),
            _ => Err("unsupported_operation"),
        }
    }

    /** A live configuration can join a remote turn even when appending text is disabled.
     * A parked turn can accept input but cannot run a control. */
    fn joins_turn(&self, op: &str) -> Reply<Option<Join>> {
        self.ensure_no_revert()?;
        reject_if(self.page.confirm_settings, "confirm_settings")?;
        reject_if(self.stopping(), "turn_in_progress")?;
        let c = &self.chat;
        let stage = c.typed.stage.as_str();
        let join = match op {
            "send" => self.can_join().then_some(Join::Input),
            "answer" => self.can_join().then_some(Join::Answer),
            "continueTurn" if !self.stream_service => return Err("unsupported_operation"),
            _ if !self.stream_service => None,
            _ if c.parked() => return Err("turn_in_progress"),
            "config" => (c.typed.turn_open
                && c.turn.as_ref().is_none_or(|t| !t.control && !t.ended()))
            .then_some(Join::Config),
            "compact" if stage == "tool_pending" => return Err("turn_in_progress"),
            _ if matches!(stage, "" | "empty" | "await_pending") => return Err("turn_in_progress"),
            _ => None,
        };
        reject_if(join.is_none() && c.has_turn(), "turn_in_progress")?;
        reject_if(!c.loaded && !c.fresh, "awaiting_history")?;
        let creating = c.fresh && op == "send";
        reject_if(!creating && !c.initialized(), "not_initialized")?;
        Ok(join)
    }

    /** Only the first input and explicit configuration may change the model or workspace.
     * Omission preserves a preference on the same model. An empty tier explicitly clears it. */
    fn settings(&self, data: &Value, config: bool) -> Reply {
        let mut action = json!({});
        if config {
            action["resume"] = false.into();
        }
        let select = config || self.chat.fresh;
        if select {
            let provider = string(data, "providerId").is_ok();
            let model = data["model"].as_str().is_some_and(crate::visible);
            reject_if(!provider || !model, "missing_model")?;
            for key in ["providerId", "model", "reasoningEffort", "serviceTier"] {
                if data[key].is_string() {
                    action[key] = data[key].clone();
                }
            }
        }
        if !self.stream_service {
            return Ok(action);
        }
        let workspace = data["workspaceId"].as_str().filter(|s| !s.is_empty());
        let directory = data["workingDirectory"].as_str();
        let clear = data["clearWorkspace"] == true;
        match (workspace, directory, clear) {
            (None, None, false) => {}
            (None, None, true) if config => action["clearWorkspace"] = true.into(),
            (Some(id), directory, false) if select => {
                action["workspaceId"] = id.into();
                if let Some(dir) = directory {
                    action["workingDirectory"] = dir.into();
                }
            }
            _ => return Err("invalid_workspace"),
        }
        Ok(action)
    }

    /** Validate the attachment list before allowing a file-only message. */
    fn message_input(&self, data: &Value) -> Reply {
        use crate::protocol::chat::ChatAttachment;
        let files: Vec<ChatAttachment> = if let Some(raw) = data.get("attachments") {
            reject_if(!self.stream_service, "invalid_attachment")?;
            Vec::deserialize(raw).map_err(|_| "invalid_attachment")?
        } else {
            Vec::new()
        };
        for file in &files {
            let missing = file.storage_key.is_empty() && file.url.is_empty();
            reject_if(file.size_bytes < 0 || missing, "invalid_attachment")?;
        }
        let text = data["text"]
            .as_str()
            .unwrap_or(&self.chat.draft)
            .trim_matches(crate::js_space);
        reject_if(text.is_empty() && files.is_empty(), "empty_message")?;
        let mut input = self.settings(data, false)?;
        input["text"] = text.into();
        if !files.is_empty() {
            input["attachments"] = json!(files);
        }
        Ok(input)
    }

    /** Commit the ID and consume the draft only after issuing the request.
     * Joined submissions keep the existing watch and its owner. */
    fn submit(&mut self, op: &str, data: &Value) -> Reply {
        let join = self.joins_turn(op)?;
        let id = uuid_field(data, "messageId")?;
        reject_if(self.sent.len() >= SENT_LIMIT, "renew_session")?;
        let key = id.to_ascii_lowercase();
        let c = &self.chat;
        let duplicate = self.sent.contains(&key) || c.receipts().any(|item| item == id);
        reject_if(duplicate, "duplicate_message")?;
        let pending = c.joined.len() + usize::from(c.submitted.is_some());
        reject_if(pending >= checkpoint::PENDING_LIMIT, "pending_limit")?;
        let mut body = json!({
            "conversationId": c.id, "messageId": id, "expectedTurnClock": c.typed.turn_clock.to_string()
        });
        match op {
            "send" => body["input"] = self.message_input(data)?,
            "answer" => body["submitAskResponse"] = self.answer(data)?,
            "continueTurn" => body["resume"] = json!({}),
            "config" => body[op] = self.settings(data, true)?,
            "compact" => body[op] = json!({"resume":false}),
            _ => return Err("unsupported_operation"),
        }
        let plan = self.issue(CHAT, "SubmitControl", body)?;
        if let Some(kind) = join {
            self.last_pending()?.joined = Some((id.into(), kind));
        }
        self.sent.insert(key);
        let chat = &mut self.chat;
        let input = (op == "send").then(|| {
            let text = match data["text"].as_str() {
                Some(text) if text != chat.draft => {
                    if text.trim_matches(crate::js_space)
                        == chat.draft.trim_matches(crate::js_space)
                    {
                        chat.draft.clear();
                    }
                    text.to_owned()
                }
                _ => std::mem::take(&mut chat.draft),
            };
            Input::new(id, text)
        });
        if join.is_some() {
            chat.joined.extend(input);
            return Ok(plan);
        }
        if let Some(input) = input {
            self.page.local_owner = Some(id.into());
            chat.submitted = Some(input);
            chat.recoverable = None;
        }
        self.page.accepted = false;
        self.page.failed = false;
        self.page.target = if data["model"].is_string() && data["providerId"].is_string() {
            json!({"providerId":data["providerId"],"model":data["model"]})
        } else {
            chat.state["settings"].clone()
        };
        self.begin_turn(id.into(), matches!(op, "config" | "compact"));
        Ok(plan)
    }

    /** Deleting a directory entry may target a tenant other than the visible one. */
    pub(super) fn checkpoint_key(&self, tenant: &str, id: &str) -> String {
        json!([self.user_id, tenant, id]).to_string()
    }

    fn editor_draft(&self) -> Value {
        json!({"userId":self.user_id,"tenantId":self.tenant,
            "conversationId":self.chat.id,"text":self.chat.draft})
    }

    /** A file-only submission still needs an ID for reconciliation. Never persist inline data or storage keys. */
    pub(super) fn checkpoint(&self, editor: bool) -> Value {
        let c = &self.chat;
        let active = c.turn.as_ref().filter(|t| t.control).map(|t| &t.owner);
        let retired = c.retired.as_ref().filter(|_| self.page.confirm_settings);
        let control = self.page.restored_control.as_ref().or(active).or(retired);
        let mut saved = json!({"version":1,"userId":self.user_id,"tenantId":self.tenant,
            "conversationId":c.id,"fresh":c.fresh,"control":control,"rejected":c.recoverable.as_ref().map(|v| &v.text)});
        if editor {
            saved["text"] = c.draft.clone().into();
        }
        saved["inputs"] = c
            .submitted
            .iter()
            .chain(&c.joined)
            .map(|v| json!(v))
            .collect();
        saved
    }

    /** Roll back an unsent draft only if the editor is still empty. A server
     * rejection stays recoverable until the user chooses to restore it. */
    pub(super) fn reject_input(&mut self, request: &Pending, unsent: bool) {
        let chat = &mut self.chat;
        let rejected = if let Some((id, _)) = &request.joined {
            let index = chat.joined.iter().position(|input| input.message_id == *id);
            index.map(|i| chat.joined.remove(i))
        } else {
            chat.turn = None;
            chat.submitted.take()
        };
        if let Some(input) = rejected {
            if unsent && request.joined.is_none() && chat.draft.is_empty() {
                chat.draft = input.text;
            } else {
                chat.recoverable = Some(input);
            }
        }
    }
}
