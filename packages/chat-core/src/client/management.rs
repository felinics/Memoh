//! Newer servers split the stream service and expose session management.
//! Select that contract once, before sign-in. Never probe by retrying a write.
use super::chat::uuid_field;
use super::*;
use crate::{projections::items, wire::clock};

pub(super) enum Operation {
    Detail(String),
    Edit(String),
    Delete(String),
    Fork(String),
    Revert,
    Cancel(String),
}

impl Operation {
    pub(super) fn admit(&self, lease: &TenantLease) -> Result<(), &'static str> {
        use Operation::*;
        let (Detail(id) | Edit(id) | Delete(id)) = self else {
            return Ok(());
        };
        reject_if(lease.deleted(id), "session_deleted")?;
        if matches!(self, Delete(_)) {
            reject_if(lease.in_use(id), "turn_in_progress")?;
            reject_if(lease.deletion_count()? >= 4096, "renew_session")?;
        }
        Ok(())
    }
}

impl Client {
    pub(super) fn ensure_no_revert(&self) -> Reply<()> {
        let reverting = self.in_progress("RevertConversation");
        reject_if(reverting, "request_in_progress")
    }

    /** Answers must identify the revision. Branch commands may pin the current one by omission. */
    fn expected_revision(&self, data: &Value, required: bool) -> Reply<i64> {
        let revision = self.chat.typed.revert_clock;
        match data.get("expectedRevertClock") {
            None if required => Err("missing_field"),
            Some(value) if clock(value)? != revision => Err("history_changed"),
            _ => Ok(revision),
        }
    }

    /** Directory operations can address another tenant. Turn operations are bound to the open chat.
     * A message-based fork includes collapsed work through the last row before the next user input. */
    pub(super) fn manage(&mut self, (op, rpc): routes::Route, data: &Value) -> Reply {
        use Operation::*;
        let legacy = !self.stream_service;
        reject_if(legacy && op != "detail", "unsupported_operation")?;
        let c = &self.chat;
        let tenant = data.get("requestTenant");
        let mut body = json!({});
        let id = match op {
            "detail" | "renameSession" | "archiveSession" | "deleteSession" => {
                let id = uuid_field(data, "conversationId")?;
                if let Some(tenant) = tenant {
                    body["requestTenant"] = tenant.clone();
                }
                id
            }
            _ => {
                reject_if(tenant.is_some_and(|t| t != &self.tenant), "wrong_scope")?;
                reject_if(!c.loaded || c.id.is_empty(), "awaiting_history")?;
                c.check_id(data.get("conversationId"))?;
                c.id.as_str()
            }
        };
        body["conversationId"] = id.into();
        let operation = match op {
            "detail" => Detail(id.into()),
            "renameSession" => {
                let title = data["title"].as_str().ok_or("missing_field")?;
                body["title"] = title.trim_matches(crate::js_space).into();
                Edit(id.into())
            }
            "archiveSession" => {
                body["archived"] = data["archived"].as_bool().ok_or("missing_field")?.into();
                Edit(id.into())
            }
            "deleteSession" => Delete(id.into()),
            "cancelInput" => {
                let message = uuid_field(data, "messageId")?;
                let pending = items(&c.state["pending"]).any(|p| p["messageId"] == message);
                reject_if(!pending, "not_pending")?;
                body["messageId"] = message.into();
                Cancel(message.into())
            }
            _ => {
                reject_if(c.busy() || self.lease.in_use(id), "turn_in_progress")?;
                self.ensure_no_revert()?;
                let revision = self.expected_revision(data, false)?;
                body["expectedRevertClock"] = revision.to_string().into();
                let target = if op == "fork" && !data["targetMessageId"].is_null() {
                    let message = uuid_field(data, "targetMessageId")?;
                    let mut rows = c.rows.iter();
                    let Some(first) = rows.find(|row| row.user_id() == Some(message)) else {
                        return if c.before.is_null() {
                            Err("turn_not_found")
                        } else {
                            Ok(json!({"requiresOlder":true}))
                        };
                    };
                    let last = rows
                        .take_while(|row| row.user_id().is_none())
                        .last()
                        .unwrap_or(first);
                    Some(last.last.ok_or("missing_position")?.commit_index)
                } else if op == "revert" || !data["targetCommitIndex"].is_null() {
                    let commit = data.get("targetCommitIndex").ok_or("missing_field")?;
                    Some(clock(commit)?)
                } else {
                    None
                };
                if let Some(target) = target {
                    let valid = 0..=c.typed.head_commit_index;
                    reject_if(!valid.contains(&target), "invalid_range")?;
                    body["targetCommitIndex"] = target.to_string().into();
                }
                if op == "fork" {
                    let target = uuid_field(data, "targetConversationId")?;
                    reject_if(target.eq_ignore_ascii_case(id), "wrong_conversation")?;
                    body["targetConversationId"] = target.into();
                    Fork(target.into())
                } else {
                    body["resume"] = (data["resume"] == true).into();
                    Revert
                }
            }
        };
        self.request(rpc, body, Some(operation))
    }

    pub(super) fn managed_response(
        &mut self,
        operation: Operation,
        tenant: &str,
        body: Value,
    ) -> Reply {
        use Operation::*;
        let state = &body["state"];
        let mut result = match operation {
            Detail(id) | Edit(id) if self.lease_for(tenant).deleted(&id) => {
                return Err("stale_request");
            }
            Detail(id) => {
                reject_if(state["conversationId"] != id, "wrong_conversation")?;
                let title = body["title"]
                    .as_str()
                    .or_else(|| items(&body["items"]).find_map(|row| row["user"]["text"].as_str()));
                let mut result = json!({"id":id, "turnOpen":state["turnOpen"], "title":title});
                result["detail"] = result.clone();
                result["detail"]["hasPendingAsk"] = body["pendingAsks"]
                    .as_array()
                    .is_some_and(|asks| !asks.is_empty())
                    .into();
                result["detail"]["type"] = "chat".into();
                result["detail"]["channel_type"] = "web".into();
                return Ok(result);
            }
            Edit(id) => json!({"conversationId":id}),
            Delete(id) => {
                if tenant == self.tenant && self.chat.id.eq_ignore_ascii_case(&id) {
                    self.leave_chat();
                }
                self.lease_for(tenant)
                    .deleted_ids
                    .write()
                    .map_err(|_| "stale_scope")?
                    .insert(id.to_ascii_lowercase());
                self.pending.retain(|_, p| {
                    p.tenant != tenant || (p.method != "ListConversations"
                        && !matches!(&p.operation, Some(Detail(v) | Edit(v)) if v.eq_ignore_ascii_case(&id)))
                });
                json!({
                    "scope": self.scope, "removeCheckpoint": id,
                    "checkpointKey": self.checkpoint_key(tenant, &id)
                })
            }
            Fork(id) => {
                if body["conversationId"] != id
                    || (!state.is_null() && state["conversationId"] != id)
                {
                    return Err("wrong_conversation");
                }
                json!({"conversationId":id, "state":state})
            }
            Revert => {
                self.chat.check_id(Some(&state["conversationId"]))?;
                let revision = clock(&state["revertClock"])?;
                reject_if(revision <= self.chat.typed.revert_clock, "history_changed")?;
                let mut chat = Conversation::open(&self.chat.id);
                chat.draft = std::mem::take(&mut self.chat.draft);
                chat.typed.revert_clock = revision;
                self.leave_chat();
                self.chat = chat;
                let mut plan = self.latest(false)?;
                plan["scope"] = self.scope.into();
                plan
            }
            Cancel(id) => {
                if body["removed"] == true {
                    self.chat.joined.retain(|input| input.message_id != id);
                }
                let mut plan = self.reconcile()?;
                plan["removed"] = (body["removed"] == true).into();
                return Ok(plan);
            }
        };
        result["invalidateDirectory"] = true.into();
        Ok(result)
    }

    pub(super) fn answer(&self, data: &Value) -> Reply {
        reject_if(!self.stream_service, "unsupported_operation")?;
        let revision = self.expected_revision(data, true)?;
        let ask = clock(&data["askId"])?;
        let forms = &self.chat.forms;
        let form = forms
            .iter()
            .find(|v| ask > 0 && v.ask_id == ask)
            .ok_or("not_pending")?;
        use crate::protocol::chat::SubmitAskResponse;
        use serde::Deserialize;
        let answers = data.get("answers").ok_or("missing_field")?;
        let response = SubmitAskResponse {
            ask_id: ask,
            expected_revert_clock: Some(revision),
            answers: Deserialize::deserialize(answers).map_err(|_| "invalid_form")?,
        };
        let questions = &form.questions;
        if questions.is_empty()
            || questions.len() != response.answers.len()
            || questions
                .iter()
                .any(|q| q.id.is_empty() || !response.answers.contains_key(&q.id))
        {
            return Err("invalid_form");
        }
        serde_json::to_value(response).map_err(|_| "invalid_form")
    }
}
