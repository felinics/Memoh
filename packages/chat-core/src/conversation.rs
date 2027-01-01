mod transcript;
use crate::checkpoint::Input;
use crate::protocol::chat::ConversationState;
use crate::rows::{Identity, Row};
use crate::wire::{reject_if, string, Position, Reply};
use crate::{Edit, History, Source, Turn};
use indexmap::IndexMap;
use serde::Deserialize;
use serde_json::{json, Value};
use std::collections::{HashMap, HashSet, VecDeque};

/** A state check only resolves conflicts already known when it started. */
#[derive(PartialEq)]
pub(crate) enum Sample {
    Push,
    Fresh,
    Crossed,
}

#[derive(Default)]
pub(crate) struct Conversation {
    pub id: String,
    pub draft: String,
    pub turn: Option<Turn>,
    pub before: Value,
    pub loaded: bool,
    pub window: u32,
    pub prepend: Option<usize>,
    pub retained: usize,
    pub fresh: bool,
    pub submitted: Option<Input>,
    pub settlement: Option<&'static str>,
    pub recoverable: Option<Input>,
    pub state: Value,
    pub typed: ConversationState,
    pub joined: Vec<Input>,
    pub stream_bytes: usize,
    pub retired: Option<String>,
    pub revision_floor: i64,
    pub transient: bool,
    pub hidden_pages: usize,
    pub rows: VecDeque<Row>,
    index: History,
    pub recorded: Vec<String>,
    pub forms: Vec<crate::protocol::chat::PendingAsk>,
}

/** An overlap may split a commit or a work group. Keep only complete earlier
 * groups and never bridge an unread gap in the raw cursor sequence. */
fn boundary(
    head: i64,
    previous: &Value,
    next: &Value,
    latest: &VecDeque<Row>,
) -> Reply<Option<Position>> {
    let cursor =
        |value: &Value| Option::<Position>::deserialize(value).map_err(|_| "invalid_clock");
    let prev = cursor(previous)?;
    let Some(before) = cursor(next)?.filter(|pos| prev < Some(*pos)) else {
        return Ok(None);
    };
    let start = latest
        .front()
        .and_then(|row| row.pos)
        .map_or(before, |p| before.min(p));
    Ok((start.commit_index <= head).then_some(start))
}

impl Conversation {
    pub fn open(id: &str) -> Self {
        Self {
            id: id.into(),
            ..Self::default()
        }
    }

    /** Page-bound commands may omit the ID but must never target a different chat. */
    pub fn check_id(&self, id: Option<&Value>) -> Reply<()> {
        reject_if(id.is_some_and(|v| v != &self.id), "wrong_conversation")
    }

    pub fn initialization_failed(&self) -> bool {
        self.typed.phase == "failed" && self.typed.turn_clock == 0
    }

    pub fn initialized(&self) -> bool {
        self.typed.initialized && self.typed.turn_clock > 0
    }

    pub fn receipts(&self) -> impl Iterator<Item = &str> {
        self.turn
            .iter()
            .map(|t| t.owner.as_str())
            .chain(self.joined.iter().map(|p| p.message_id.as_str()))
    }

    pub fn parked(&self) -> bool {
        !self.typed.turn_open
            && self.typed.turn_clock > 0
            && self.typed.stage == "await_pending"
            && self.typed.outcome == 0
    }

    /** A parked conversation blocks management but can accept a new input. */
    pub fn has_turn(&self) -> bool {
        self.turn.is_some() || self.typed.turn_open
    }

    pub fn busy(&self) -> bool {
        self.has_turn() || self.parked()
    }

    /** An equal clock alone cannot distinguish pre-admission state from a released owner. */
    pub fn observe(
        &mut self,
        mut frame: Value,
        sample: Sample,
        modern: bool,
    ) -> Reply<&'static str> {
        let state = frame.get_mut("state").ok_or("missing_field")?.take();
        let parsed = self.parse_state(&state)?;
        let revision = parsed.revert_clock;
        if self.behind(&parsed) {
            return Ok("ignore");
        }
        self.revision_floor = revision;
        if !self.same_head(&parsed) {
            return Ok("reload");
        }
        if sample != Sample::Fresh
            && parsed.turn_clock == self.typed.turn_clock
            && crate::rules::conflict(&parsed, &self.typed, sample == Sample::Crossed, modern)
        {
            return Ok("check");
        }
        self.set_state(state, parsed);
        Ok("publish")
    }

    fn same_head(&self, next: &ConversationState) -> bool {
        self.loaded
            && self.typed.revert_clock == next.revert_clock
            && self.typed.head_commit_index == next.head_commit_index
    }

    fn behind(&self, next: &ConversationState) -> bool {
        next.revert_clock < self.revision_floor.max(self.typed.revert_clock)
            || next.turn_clock < self.typed.turn_clock
            || next.revert_clock == self.typed.revert_clock
                && next.head_commit_index < self.typed.head_commit_index
    }

    /** Preserve extension fields for the selected deployment, while validating the pinned state. */
    fn parse_state(&self, value: &Value) -> Reply<ConversationState> {
        if string(value, "conversationId")? != self.id {
            return Err("wrong_conversation");
        }
        ConversationState::deserialize(value).map_err(|_| "invalid_clock")
    }

    fn set_state(&mut self, mut state: Value, mut parsed: ConversationState) {
        let saved = &mut self.typed;
        let same_turn = saved.turn_clock == parsed.turn_clock;
        if saved.phase == "cancelling"
            && parsed.active_message_id == saved.active_message_id
            && (!saved.active_message_id.is_empty()
                || ((parsed.turn_open || parsed.stage == "await_pending") && same_turn))
            && !matches!(parsed.phase.as_str(), "cancelling" | "failed")
            && parsed.revert_clock == saved.revert_clock
        {
            parsed.phase = "cancelling".into();
            parsed.can_append = false;
            state["phase"] = "cancelling".into();
            state["canAppend"] = false.into();
            if parsed.head_commit_index == saved.head_commit_index && same_turn {
                parsed.pending = std::mem::take(&mut saved.pending);
                state["pending"] = match self.state["pending"].take() {
                    Value::Null => json!([]),
                    queue => queue,
                };
            }
        }
        self.typed = parsed;
        self.state = state;
    }

    /** Offsets are stable across prepends. Decode only the matched page, not every group. */
    pub fn open_work(&self, first: Position, last: Position) -> Option<Value> {
        let &(index, field) = self.index.open_pages.get(&(first, last))?;
        Some(self.rows[(index - self.index.start) as usize].value()[field]["openPage"].take())
    }

    fn pending(&self) -> &[Value] {
        self.state["pending"].as_array().map_or(&[], Vec::as_slice)
    }

    pub fn in_flight(&self, message: &str) -> bool {
        self.typed.active_message_id == message
            || self.typed.pending.iter().any(|p| p.message_id == message)
    }

    /** Only a matching echo or receipt can retire an input. A later edit belongs to the composer. */
    pub fn reconcile(&mut self) {
        self.joined
            .retain(|input| !self.index.confirmed(&self.recorded, &input.message_id));
        let Some(t) = &self.turn else { return };
        if self.index.confirmed(&self.recorded, &t.owner) {
            self.submitted = None;
        }
        let matched = self.in_flight(&t.owner);
        if t.ended() {
            self.settlement = Some("completed");
        } else if self.transient && matched && self.settlement == Some("unconfirmed") {
            self.settlement = None;
        }
        self.transient = false;
        if let Some(status) = self.settlement {
            if let Some(input) = self.submitted.take().filter(|_| status != "completed") {
                self.joined.insert(0, input);
            }
            self.retired = Some(t.owner.clone());
            self.turn = None;
        }
    }

    /** Replace a revision atomically. Only splice at the server's exclusive raw boundary. */
    pub fn publish(
        &mut self,
        mut page: crate::rows::Page<'_>,
        older: bool,
        crossed: bool,
        modern: bool,
    ) -> Reply<bool> {
        let incoming = page.rows()?;
        let unchanged = page.unchanged.unwrap_or_default();
        let empty = !unchanged && incoming.is_empty();
        let forms = page
            .pending_asks
            .unwrap_or_default()
            .into_iter()
            .map(|value| crate::wire::response(value.get().as_bytes()).map_err(|_| "invalid_form"))
            .collect::<Reply<_>>()?;
        let state = page.state;
        let parsed = self.parse_state(&state)?;
        let revision = parsed.revert_clock;
        let same = self.same_head(&parsed);
        reject_if(older && self.loaded && !same, "superseded")?;
        reject_if(self.behind(&parsed), "stale_history")?;
        reject_if(unchanged && (older || !same), "invalid_unchanged")?;
        let completed = self.turn.as_ref().and_then(|t| t.completed);
        reject_if(
            completed.is_some_and(|n| parsed.turn_clock < n),
            "history_behind",
        )?;
        if !unchanged {
            let next = page.next_before;
            let head = self.typed.head_commit_index;
            let limit = if !self.loaded || revision != self.typed.revert_clock {
                None
            } else if older {
                boundary(head, &next, &self.before, &self.rows)?
            } else {
                boundary(head, &self.before, &next, &incoming)?
            };
            reject_if(older && limit.is_none(), "invalid_cursor")?;
            self.merge(incoming, older, limit, modern)?;
            if older || limit.is_none() {
                self.before = next;
            }
            self.window = self.window.wrapping_add(1);
        }
        self.loaded = true;
        self.fresh = false;
        if !older {
            if !(crossed && same && parsed.turn_clock == self.typed.turn_clock) {
                self.set_state(state, parsed);
            }
            self.forms = forms;
            if !same {
                self.recorded.clear();
            }
            for id in page.recorded_message_ids.unwrap_or_default() {
                if !self.recorded.contains(&id) {
                    self.recorded.push(id);
                }
            }
            self.reconcile();
        }
        Ok(empty)
    }

    /** A refresh can repeat a suffix of committed history. Reuse it only when every
     * overlapping row matches, including opaque fields and split commit parts. */
    fn merge(
        &mut self,
        mut incoming: VecDeque<Row>,
        older: bool,
        limit: Option<Position>,
        modern: bool,
    ) -> Reply<()> {
        let keep = |row: &Row| limit.is_some_and(|start| row.last.is_some_and(|end| end < start));
        let saved = &mut self.rows;
        let mut extend = older;
        if older {
            incoming.retain(keep);
        } else if limit.is_some() && !self.index.unordered {
            let start = saved.partition_point(keep);
            let overlap = saved.len() - start;
            let suffix = saved.range(start..).map(Row::raw);
            if suffix.eq(incoming.iter().take(overlap).map(Row::raw)) {
                incoming.drain(..overlap);
                extend = true;
            }
        }
        let mut count = if extend { saved.len() } else { 0 };
        let mut bytes = if extend { self.index.bytes } else { 0 };
        let mut suppressed = HashSet::new();
        let mut missing = false;
        let rebuild = !extend && limit.is_some();
        let prefix = saved.iter().take(if rebuild { saved.len() } else { 0 });
        for row in prefix.filter(|row| keep(row)).chain(&incoming) {
            bytes += row.raw().len();
            count += 1;
            missing |= row.pos.is_none() && !matches!(row.identity, Identity::Tool(_));
            if modern && row.supersedes_notice {
                suppressed.extend(row.pos.map(|p| p.commit_index));
            }
        }
        reject_if(count > 100_000 || bytes > 64 * 1024 * 1024, "history_limit")?;
        reject_if(missing, "missing_position")?;
        let visible = |row: &Row| {
            !matches!(row.identity, Identity::Notice(_))
                || !row.pos.is_some_and(|p| {
                    suppressed.contains(&p.commit_index)
                        || extend && modern && self.index.supersedes.contains(&p.commit_index)
                })
        };
        incoming.retain(visible);
        let reuse = extend && (suppressed.is_empty() || saved.iter().all(visible));
        self.retained = limit.filter(|_| !older).map_or(0, |cut| {
            let complete = |r: &Row| r.last.is_some_and(|p| p.commit_index < cut.commit_index);
            if reuse {
                return saved.partition_point(complete);
            }
            let stable = |r: &&Row| complete(r) && visible(r);
            saved.iter().take_while(stable).count()
        });
        if !reuse {
            if limit.is_none() {
                saved.clear();
            } else {
                saved.retain(|row| (extend || keep(row)) && visible(row));
            }
            self.index = History::default();
        }
        self.prepend = (older && reuse).then_some(incoming.len());
        let start = if reuse && !older { saved.len() } else { 0 };
        if older {
            self.index.start -= incoming.len() as i64;
            while let Some(row) = incoming.pop_back() {
                saved.push_front(row);
            }
        } else {
            saved.append(&mut incoming);
        }
        for i in start..self.prepend.unwrap_or(saved.len()) {
            self.index.insert(saved, i);
        }
        Ok(())
    }

    /** Only consecutive inputs at the head can lower the replay boundary.
     * A provisional tool has no position and does not consume a commit. */
    fn replay_head(&self, owner: &str) -> i64 {
        let mut head = self.typed.head_commit_index;
        for row in self.rows.iter().rev() {
            let Some(pos) = row.pos else { continue };
            let Some(id) = row.user_id() else { break };
            if head <= 0 || pos.commit_index != head {
                break;
            }
            if id == owner {
                return 0;
            }
            head -= 1;
        }
        head
    }

    /** Pending messages keep their first position and their latest payload. Edits refer
     * to original pending indices. A projection can address slots directly or
     * build a dense list in display order, including replayed outputs. */
    pub fn edits(
        &self,
        draft: bool,
        project: &mut dyn FnMut(usize, &crate::Slot) -> usize,
    ) -> Vec<Edit> {
        let saved = |id| self.index.confirmed(&self.recorded, id);
        let mut pending = IndexMap::new();
        for (i, user) in self.pending().iter().enumerate() {
            if let Some(id) = user["messageId"].as_str().filter(|id| !saved(id)) {
                pending.insert(id, i);
            }
        }
        let mut edits: Vec<_> = pending
            .values()
            .map(|&i| Edit::append(Source::Pending, i))
            .collect();
        let Some(turn) = &self.turn else {
            return edits;
        };
        let owner = turn.owner.as_str();
        let active = self.typed.active_message_id.as_str();
        let mut queued = pending.get_index_of(owner);
        if draft
            && self.submitted.is_some()
            && queued.is_none()
            && !saved(owner)
            && (self.before.is_null() || active != owner)
        {
            queued = Some(edits.len());
            edits.push(Edit::append(Source::Draft, 0));
        }
        // Only the owning input can move the live reply inside the pending queue.
        let preview_at = queued.map_or(0, |i| i + 1);
        let pending_end = edits.len();
        let replay = if queued.is_some() {
            0
        } else {
            self.replay_head(owner)
        };
        let attached = queued.is_some() || active.is_empty() || active == owner;
        let mut tools = HashMap::new();
        turn.for_each_visible(|index, base| {
            let row = &turn.slots[index];
            let i = project(index, row);
            let hold = turn.failure.is_some() || replay > base;
            if !attached
                || row
                    .commit
                    .map_or(hold, |c| c <= self.typed.head_commit_index)
            {
                return;
            }
            let mut edit = Edit::append(Source::Preview, i);
            if let Some(tool) = &row.tool {
                let id = tool["instanceId"].as_str().unwrap_or_default();
                let settled = tool["resultJson"] != "";
                if let Some(&(pos, provisional)) = self.index.tools.get(id) {
                    if settled && provisional {
                        edit.replace = Some((pos - self.index.start) as usize);
                        edits.push(edit);
                    }
                    return;
                }
                if let Some(&prev) = tools.get(id) {
                    if settled {
                        edits[prev] = edit;
                    }
                    return;
                }
                tools.insert(id, edits.len());
            }
            edits.push(edit);
        });
        edits[preview_at..].rotate_left(pending_end - preview_at);
        if let Some(notice) = &turn.failure {
            if !notice.is_empty()
                && self.index.notices.get(notice.as_str()) <= self.index.users.get(owner)
            {
                edits.push(Edit::append(Source::Notice, 0));
            }
        }
        edits
    }

    pub fn preview(&self) -> Value {
        self.edits(false, &mut |id, _| id)
            .into_iter()
            .filter_map(|edit| {
                Some(match edit.source {
                    Source::Preview => {
                        let slot = &self.turn.as_ref()?.slots[edit.index];
                        let mut row = slot.content();
                        if slot.tool.is_none() {
                            row["reasoning"] = json!(slot.key.starts_with("reasoning:"));
                        }
                        if let Some(index) = edit.replace {
                            row["replace"] = index.into();
                        }
                        row
                    }
                    Source::Notice => json!({"failureNotice":self.turn.as_ref()?.failure}),
                    Source::Pending => json!({"user":self.pending()[edit.index]}),
                    Source::Draft => return None,
                })
            })
            .collect()
    }

    /** Full snapshots retain text fallbacks for clients without typed history slices. */
    pub fn display(&self) -> Value {
        self.rows
            .iter()
            .enumerate()
            .filter(|(_, row)| row.extension)
            .filter_map(|(i, row)| Some((i.to_string(), display_extension(&row.value())?)))
            .collect()
    }

    pub fn snapshot(&self) -> Value {
        let recovery = self
            .recoverable
            .as_ref()
            .map(|v| v.text.as_str())
            .or_else(|| {
                let id = self.retired.as_ref()?;
                self.joined
                    .iter()
                    .find(|v| v.message_id == *id)
                    .map(|v| v.text.as_str())
            });
        let mut snapshot = json!({"conversationId":self.id,"turnClock":self.typed.turn_clock.to_string(),
            "hasOlder":!self.before.is_null(),"draft":self.draft,
            "state":self.state,"pendingAsks":self.forms,"settlement":self.settlement,"recoverable":recovery,
            "localInput":self.submitted.as_ref().map(|v| &v.text),"joined":self.joined,"messageId":self.turn.as_ref().map(|t|&t.owner)});
        snapshot["preview"] = self.preview();
        snapshot
    }
}

/** Retain only answers explicitly identified as public by the form, even if the server
 * unexpectedly includes submitted secrets. Apply this to raw history before caching. */
pub(super) fn redact_answers(row: &mut Value) -> Reply<()> {
    if let Some(answer) = row.as_object_mut().and_then(|m| m.remove("answered_ask")) {
        reject_if(!row["answeredAsk"].is_null(), "invalid_form")?;
        row["answeredAsk"] = answer;
    }
    if row["answeredAsk"].is_null() {
        return Ok(());
    }
    let answer = crate::protocol::chat::AnsweredAsk::deserialize(&row["answeredAsk"])
        .map_err(|_| "invalid_form")?;
    if let Some(answers) = row["answeredAsk"]["answers"].as_object_mut() {
        let questions = answer
            .form
            .as_ref()
            .map_or(&[][..], |form| form.questions.as_slice());
        answers.retain(|id, value| {
            let Some(question) = questions.iter().find(|q| q.id == *id) else {
                return false;
            };
            if question.is_secret {
                *value = json!({"skipped":value["skipped"]==true});
            }
            true
        });
    }
    Ok(())
}

const EVENT_TEXT: &[(&str, &[&str])] = &[
    ("externalEvent", &["source", "text"]),
    ("schedule", &["description", "message"]),
    ("subagentEvent", &["childName", "role", "summary"]),
    ("workEvent", &["status", "message"]),
];

/** Decode event text only for legacy snapshots and the requested native viewport. */
fn display_extension(row: &Value) -> Option<Value> {
    use crate::protocol::chat::{AnsweredAsk, ChatOutcome};
    let replacement = if let Ok(outcome) = ChatOutcome::deserialize(&row["outcome"]) {
        json!({"outcome":outcome as i32})
    } else if let Ok(answer) = AnsweredAsk::deserialize(&row["answeredAsk"]) {
        let mut lines = vec![];
        for q in answer.form.into_iter().flat_map(|form| form.questions) {
            lines.push(q.question);
            if let Some(a) = answer
                .answers
                .get(&q.id)
                .filter(|a| !q.is_secret && !a.skipped)
            {
                lines.extend(a.answers.iter().cloned());
                lines.extend(a.user_note.iter().cloned());
            }
        }
        json!({"user":{"messageId":answer.message_id,"text":lines.join("\n")}})
    } else if let Some(reason) = row["compactionRejected"]["reason"].as_str() {
        json!({"failureNotice":reason})
    } else {
        let (event, keys) = EVENT_TEXT
            .iter()
            .find_map(|(name, keys)| Some((row.get(*name)?, *keys)))?;
        let mut parts = Vec::new();
        for part in keys.iter().filter_map(|key| event[*key].as_str()) {
            if !part.is_empty() && !parts.contains(&part) {
                parts.push(part);
            }
        }
        if parts.is_empty() {
            return None;
        }
        json!({"commentary":parts.join(" · ")})
    };
    Some(replacement)
}
