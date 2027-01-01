//! A page gets a separate request namespace. The account retains ownership of authentication.
use super::*;
use crate::Snapshot;
use serde_json::Map;

#[derive(Default)]
pub(super) struct Page {
    pub activity: Option<Arc<str>>,
    pub managed: bool,
    pub windowed: bool,
    pub display_only: bool,
    pub last_activity: Option<(i64, i64, bool)>,
    pub generation: u64,
    pub trailing: bool,
    pub local_owner: Option<String>,
    pub reads: u32,
    pub observations: u32,
    pub target: Value,
    pub phase: &'static str,
    pub accepted: bool,
    pub missing: bool,
    pub confirm_settings: bool,
    pub restored_control: Option<String>,
    pub stopping: bool,
    pub failed: bool,
}

impl Client {
    /** Bind only after authentication and membership selection. Never copy a pending credential or request. */
    pub fn fork_chat(&self, user: &str, tenant: &str) -> Result<Client, String> {
        reject_if(self.tenant != tenant, "wrong_scope")?;
        self.child(user, tenant, self.lease.clone())
    }

    pub fn knows_tenant(&self, tenant: &str) -> bool {
        !self.revoked() && self.memberships.contains_key(tenant)
    }

    /** Management can read the target head without changing the visible tenant or chat. */
    pub fn fork_management(&mut self, user: &str, tenant: &str) -> Result<Client, String> {
        if self.tenant == tenant {
            return self.fork_chat(user, tenant);
        }
        reject_if(!self.knows_tenant(tenant), "not_a_member")?;
        let lease = self.lease_for(tenant).clone();
        self.child(user, tenant, lease)
    }

    /** The caller owns the rendered snapshot. Bound the return buffer independently
     * of history length and reject reads from an earlier page or revision. */
    pub fn history_slice(&self, scope: u32, window: u32, start: usize) -> Option<String> {
        let page = &self.chat;
        if self.scope != scope
            || page.window != window
            || !self.page.windowed
            || !self.can_read_chat()
        {
            return None;
        }
        let end = page
            .prepend
            .filter(|&n| start < n)
            .unwrap_or(page.rows.len());
        if start > end {
            return None;
        }
        let rows = page.rows.range(start..end.min(start + 256));
        serde_json::to_string(&rows.collect::<Vec<_>>()).ok()
    }

    /** Copy the current value without retaining the live slot. */
    pub fn slot_text(&self, index: usize) -> Option<String> {
        Some(self.slot(index)?.text.borrow().clone())
    }

    /** Read on demand. A retained row always sees the prefix from the frame that created it. */
    pub fn read_slot(&self, index: usize) -> Option<Snapshot> {
        Some(self.slot(index)?.snapshot())
    }

    fn can_read_chat(&self) -> bool {
        !self.revoked() && (self.is_page || !self.lease.deleted(&self.chat.id))
    }

    fn slot(&self, index: usize) -> Option<&crate::Slot> {
        self.can_read_chat().then_some(())?;
        self.chat.turn.as_ref()?.slots.get(index)
    }

    /** Only the original protocol used the queue head as an implicit stream owner.
     * A system turn has no message stream, even after accepting follow-up input. */
    pub(super) fn owner(&self) -> Option<&str> {
        let c = &self.chat;
        let state = &c.typed;
        if !state.turn_open || c.initialization_failed() {
            return None;
        }
        let id = if !self.stream_service && state.active_message_id.is_empty() {
            &state.pending.first()?.message_id
        } else {
            &state.active_message_id
        };
        (!id.is_empty()).then_some(id)
    }

    pub(super) fn can_join(&self) -> bool {
        let c = &self.chat;
        let s = &c.typed;
        c.settlement.is_none()
            && s.turn_open
            && s.can_append
            && s.turn_clock > 0
            && !matches!(s.phase.as_str(), "failed" | "cancelling")
            && match &c.turn {
                Some(t) => t.owner == s.active_message_id && !t.control && !t.ended(),
                None => self.stream_service && s.active_message_id.is_empty(),
            }
    }

    pub(super) fn stopping(&self) -> bool {
        self.page.stopping || self.chat.typed.phase == "cancelling" || self.in_progress("StopTurn")
    }

    /** A clock alone does not identify a stoppable system turn. Unknown owners must be refreshed first. */
    pub(super) fn clock_stop(&self) -> bool {
        let c = &self.chat;
        self.stream_service
            && c.turn.is_none()
            && self.owner().is_none()
            && c.typed.turn_clock > 0
            && (c.parked() || c.typed.turn_open && !matches!(c.typed.phase.as_str(), "" | "failed"))
    }

    pub(super) fn follow(&mut self) -> Reply {
        if self.chat.fresh && self.page.accepted && !self.pending.values().any(Pending::history) {
            return self.latest(false);
        }
        if self.reading(false) {
            return Ok(json!({"coalesced":true}));
        }
        if !self.chat.loaded
            || self.in_progress("Observe")
            || self.in_progress("GetConversationState")
        {
            return Ok(json!({}));
        }
        let delay = rules::retry_delay(self.page.observations);
        delayed(self.observe_request("Observe"), delay)
    }

    pub(super) fn resume_observation(&mut self) -> Reply {
        self.page.observations = self.page.observations.saturating_add(1);
        let mut plan = self.follow()?;
        plan["scope"] = self.scope.into();
        if plan["request"].is_null() {
            plan["ended"] = true.into();
        }
        Ok(plan)
    }

    /** A lagging read replica may be behind a receipt. Only reads get retried, never a submission. */
    pub(super) fn retry_history(&mut self, older: bool) -> Reply {
        self.page.reads += 1;
        delayed(self.latest(older), rules::retry_delay(self.page.reads))
    }

    /** A missing echo permits an explicit restore only after the read has finished.
     * Keep the original ID in the checkpoint until the user actually chooses to restore. */
    pub(super) fn unrecorded_input(&self) -> Option<usize> {
        let c = &self.chat;
        if (!c.loaded && !self.page.missing)
            || c.has_turn()
            || self
                .pending
                .values()
                .any(|p| p.history() || p.method == "SubmitControl")
        {
            return None;
        }
        c.joined.iter().rposition(|p| !c.in_flight(&p.message_id))
    }

    /** Keep render data independent of the size of the saved transcript. */
    pub(super) fn view(&self, include_text: bool) -> Value {
        let c = &self.chat;
        let history = self.reading(false);
        let active = c.turn.as_ref();
        let stopping = self.stopping();
        let busy = stopping
            || self.in_progress("SubmitControl")
            || self.page.confirm_settings
            || self.page.missing
            || history
            || !(c.fresh || c.loaded && c.initialized())
            || (c.has_turn() && !self.can_join());
        let mut slots = Vec::with_capacity(active.map_or(0, |turn| turn.slots.len()));
        let edits = c.edits(true, &mut |index, slot| {
            let mut value = json!({
                "index":index,"key":slot.key,"tool":slot.tool,
                "commit":slot.commit.map(|n|n.to_string())
            });
            if include_text && slot.tool.is_none() {
                value["text"] = slot.text.borrow().as_str().into();
            }
            slots.push(value);
            slots.len() - 1
        });
        let live = active.map(|turn| {
            let phase = if turn.ended() || c.settlement.is_some() {"syncing"}
                else if self.retries>0 {"reconnecting"}
                else if !self.page.phase.is_empty() {self.page.phase}
                else if self.page.accepted {"queued"} else {"submitting"};
            let mut live = json!({"messageId":turn.owner,"phase":phase,"accepted":self.page.accepted,
                "configuring":turn.control,"through":turn.through.to_string(),
                "failureNotice":turn.failure,"text":c.submitted.as_ref().map(|v| &v.text),"target":self.page.target});
            live["slots"] = Value::Array(slots);
            live
        });
        let can_stop = self.clock_stop()
            || (active.is_none() && self.owner().is_some())
            || active.is_some_and(|turn| {
                !turn.control && !turn.ended() && (self.page.accepted || c.typed.turn_open)
            });
        let recoverable = c
            .recoverable
            .as_ref()
            .or_else(|| self.unrecorded_input().map(|index| &c.joined[index]));
        let mut view = json!({"scope":self.scope,"edits":edits,"appending":self.pending.values().any(|p|p.joined.is_some()),"state":c.state,"pendingAsks":c.forms,"nextBefore":c.before,"recordedMessageIds":c.recorded,
            "draft":c.draft,"recoverable":recoverable.map(|v| &v.text),
            "recoverableId":recoverable.map(|v| &v.message_id),"settlement":c.settlement,"retired":c.retired,
            "stopping":stopping,"canSend":!busy,"canStop":can_stop,"reading":history,
            "older":self.reading(true),"missing":self.page.missing,
            "confirmSettings":self.page.confirm_settings,"failed":self.page.failed,
            "window":c.window,"loaded":c.loaded,"fresh":c.fresh});
        view["live"] = live.unwrap_or_default();
        view
    }

    /** Consume transient effects separately from repeatable snapshots. An append never takes ownership of a reply. */
    pub(super) fn updates(&mut self, data: &Value) -> Reply {
        let mut view = self.view(false);
        if self.chat.loaded {
            let state = &self.chat.typed;
            let current = (state.revert_clock, state.turn_clock, state.turn_open);
            let previous = self.page.last_activity.replace(current);
            if previous.is_some_and(|prev| prev != current) {
                view["invalidateDirectory"] = true.into();
            }
        }
        let action = data["action"].as_str().unwrap_or_default();
        let published = data["published"] == true;
        let failed = data["failed"] == true;
        let changed = published || failed || data["scheduled"] == true;
        if changed {
            let slot = match action {
                "older" | "stop" => action,
                "follow" if !published => "observation",
                "config" | "compact" => "control",
                "send" if !published => "turn",
                _ => "history",
            };
            view["errorSlot"] = slot.into();
        }
        view["persist"] =
            json!(changed || matches!(action, "draft" | "restoreInput" | "confirmSettings"));
        if data["admitted"] == true {
            view["invalidateDirectory"] = true.into();
            if !published && (self.chat.fresh || self.can_join()) && !self.reading(false) {
                view["refresh"] = self.latest(false)?["request"].take();
            }
        }
        if let (Some(owner), Some(status)) = (&self.page.local_owner, self.chat.settlement) {
            if self.chat.retired.as_ref() == Some(owner) {
                if matches!(status, "completed" | "failed") {
                    view["reply"] = json!({"messageId":owner,"status":status});
                }
                view["invalidateDirectory"] = true.into();
                self.page.local_owner = None;
            }
        }
        if published && !failed {
            if let Some(request) = self.follow()?.get_mut("request") {
                view["observe"] = request.take();
            }
        }
        Ok(view)
    }

    pub(super) fn tab_entries(&self, data: &Value, id: &str) -> (Map<String, Value>, String) {
        let entries = data["storage"]
            .as_str()
            .and_then(|s| serde_json::from_str(s).ok())
            .unwrap_or_default();
        (entries, self.checkpoint_key(&self.tenant, id))
    }

    /** The regular editor draft is stored by the host. One tab entry owns the rest of a recovery unit. */
    pub(super) fn cache(&self, data: &Value) -> Value {
        let (mut entries, slot) = self.tab_entries(data, &self.chat.id);
        let mut saved = self.checkpoint(false);
        if saved["inputs"].as_array().is_some_and(Vec::is_empty)
            && saved["control"].is_null()
            && saved["rejected"].is_null()
        {
            entries.remove(&slot);
        } else {
            entries.insert(slot, Value::String(saved.to_string()));
        }
        let storage = if entries.is_empty() {
            String::new()
        } else {
            Value::Object(entries).to_string()
        };
        let mut output = Value::from_iter([("storage", storage)]);
        output["inputs"] = saved["inputs"].take();
        output
    }

    fn child(&self, user: &str, tenant: &str, lease: Arc<TenantLease>) -> Result<Self, String> {
        if self.is_page
            || self.revoked()
            || user.is_empty()
            || tenant.is_empty()
            || self.user_id != user
            || self.tier(tenant) != Some(0)
        {
            return Err("wrong_scope".into());
        }
        let mut client = Self {
            is_page: true,
            stream_service: self.stream_service,
            lease,
            revoked: self.revoked.clone(),
            user_id: user.into(),
            tenant: tenant.into(),
            ..Self::default()
        };
        client.page.managed = true;
        Ok(client)
    }
}
