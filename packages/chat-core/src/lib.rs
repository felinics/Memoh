use crate::wire::reject_if;
use indexmap::IndexMap;
use protocol::chat::{watch_turn_response::Event, ChatTool, WatchTurnResponse};
use serde_json::{json, value::RawValue, Value};
use std::{
    cell::RefCell,
    collections::{BTreeMap, HashMap, HashSet, VecDeque},
    rc::Rc,
};

/** Legacy subscriptions group reasoning first. Streams interleave by output index,
 * breaking ties in favour of reasoning in both protocols. */
#[derive(Eq, PartialEq, Ord, PartialOrd)]
enum OutputKey {
    ByKind(bool, i64),
    ByIndex(i64, bool),
}

#[derive(Default)]
struct Request {
    base: i64,
    commit: Option<i64>,
    outputs: BTreeMap<OutputKey, usize>,
    tools: IndexMap<String, usize>,
}

/** JS trim treats BOM as whitespace but preserves NEXT LINE. */
fn js_space(c: char) -> bool {
    (c.is_whitespace() && c != '\u{85}') || c == '\u{feff}'
}

fn visible(text: &str) -> bool {
    text.chars().any(|c| !js_space(c))
}

struct Change {
    phase: &'static str,
    kind: &'static str,
    value: Value,
    slot: Option<usize>,
    text_only: bool,
}

/** A render may read a prefix after the stream advanced or the subscription closed. */
pub struct Snapshot {
    text: Rc<RefCell<String>>,
    end: usize,
}

impl Snapshot {
    pub fn read(self) -> String {
        self.text.borrow()[..self.end].to_owned()
    }
}

#[derive(Default)]
struct Slot {
    key: String,
    text: Rc<RefCell<String>>,
    tool: Option<Value>,
    visible: bool,
    commit: Option<i64>,
}

impl Slot {
    fn push(slots: &mut Vec<Self>, key: String, commit: Option<i64>) -> usize {
        let index = slots.len();
        slots.push(Self {
            key,
            commit,
            ..Self::default()
        });
        index
    }

    /** Renderers share one normalized invocation. The patch retains unknown fields,
     * while the view preserves only the verified deadline with its original precision. */
    fn set_tool(&mut self, t: ChatTool, patch: &Value) {
        let mut tool = json!({
            "instanceId":t.instance_id, "name":t.name, "argumentsJson":t.arguments_json,
            "resultJson":t.result_json, "isError":t.is_error
        });
        if !t.title.is_empty() {
            tool["title"] = t.title.into();
        }
        if t.timeout_at.is_some() && patch["timeoutAt"].is_string() {
            tool["timeoutAt"] = patch["timeoutAt"].clone();
        }
        self.tool = Some(tool);
    }

    fn content(&self) -> Value {
        match &self.tool {
            Some(tool) => json!({"key":self.key,"tool":tool}),
            None => json!({"key":self.key,"text":self.text.borrow().as_str()}),
        }
    }

    fn snapshot(&self) -> Snapshot {
        Snapshot {
            text: self.text.clone(),
            end: self.text.borrow().len(),
        }
    }
}

/** A subscription owns its cursor and output slots for the entire reconnect cycle. */
#[derive(Default)]
struct Turn {
    modern: bool,
    owner: String,
    offset: String,
    // First arrival reserves the position, even for an empty delta.
    requests: IndexMap<i32, Request>,
    slots: Vec<Slot>,
    through: i64,
    completed: Option<i64>,
    applied: bool,
    control: bool,
    failure: Option<String>,
}

impl Turn {
    fn ended(&self) -> bool {
        self.completed.is_some() || self.applied
    }

    fn subscription(owner: String, modern: bool, control: bool) -> Self {
        Self {
            modern,
            owner,
            control,
            ..Self::default()
        }
    }

    /** A dispatch marker covers subsequent requests, never the earlier siblings of a late tool. */
    fn for_each_visible(&self, mut emit: impl FnMut(usize, i64)) {
        let mut through = 0;
        for request in self.requests.values() {
            let base = if self.modern {
                through.max(request.base)
            } else {
                self.through
            };
            through = base.max(request.commit.unwrap_or_default());
            for &index in request.outputs.values().chain(request.tools.values()) {
                let slot = &self.slots[index];
                through = through.max(slot.commit.unwrap_or_default());
                if slot.visible || slot.tool.is_some() {
                    emit(index, base);
                }
            }
        }
    }

    /** Stream positions contain two unsigned 64-bit components. A retry may start
     * before the last applied position. Keep exact equality for opaque cursors. */
    fn replayed(&self, offset: &str) -> bool {
        fn position(value: &str) -> Option<(u64, u64)> {
            let (time, sequence) = value.split_once('-')?;
            if [time, sequence]
                .iter()
                .any(|s| s.len() > 20 || s.starts_with('+'))
            {
                return None;
            }
            Some((time.parse().ok()?, sequence.parse().ok()?))
        }
        !offset.is_empty()
            && (self.offset == offset
                || matches!((position(offset),position(&self.offset)),(Some(next),Some(last)) if next<=last))
    }

    /** Dispatch on the protocol oneof. Only advance the cursor after validation.
     * Opaque host patches retain the wire spelling of deadlines and int64 values. */
    fn apply(&mut self, raw: &RawValue) -> wire::Reply<Option<Change>> {
        let frame: WatchTurnResponse =
            serde_json::from_str(raw.get()).map_err(|_| "invalid_event")?;
        if self.replayed(&frame.offset) {
            return Ok(None);
        }
        let field = |key: &str| -> wire::Reply<Value> {
            let mut event: Value = serde_json::from_str(raw.get()).map_err(|_| "invalid_event")?;
            Ok(event[key].take())
        };
        let request = frame.request_index;
        let reply = matches!(frame.event, Some(Event::TextDelta(_)));
        let mut slot = None;
        let mut text_only = false;
        let patch = match frame.event {
            Some(Event::TextDelta(text) | Event::ReasoningDelta(text)) => {
                let output = self.requests.entry(request).or_default();
                (!text.is_empty()).then(|| {
                    let base = frame.request_base_commit_index;
                    let index = frame.output_index;
                    let key = if self.modern {
                        OutputKey::ByIndex(index, reply)
                    } else {
                        OutputKey::ByKind(reply, index)
                    };
                    let i = *output.outputs.entry(key).or_insert_with(|| {
                        let prefix = if reply { "reply" } else { "reasoning" };
                        let key = format!("{prefix}:{}:{request}:{index}", self.owner);
                        Slot::push(&mut self.slots, key, output.commit)
                    });
                    let row = &mut self.slots[i];
                    text_only = base <= output.base && row.visible;
                    output.base = output.base.max(base);
                    self.through = self.through.max(base);
                    row.text.borrow_mut().push_str(&text);
                    row.visible |= visible(&text);
                    slot = Some(i);
                    let kind = if reply { "textDelta" } else { "reasoningDelta" };
                    ("streaming", kind, Value::String(text))
                })
            }
            Some(Event::RequestCommitIndex(clock)) => {
                let value = field("requestCommitIndex")?;
                let output = self.requests.entry(request).or_default();
                output.commit = Some(clock);
                for &i in output.tools.values() {
                    self.slots[i].commit.get_or_insert(clock);
                }
                for &i in output.outputs.values() {
                    self.slots[i].commit = Some(clock);
                }
                self.through = self.through.max(clock);
                Some(("streaming", "requestCommitIndex", value))
            }
            Some(Event::Tool(t)) => {
                let value = field("tool")?;
                let output = self.requests.entry(request).or_default();
                let tool = output.tools.entry(t.instance_id.clone());
                let i = *tool.or_insert_with(|| {
                    let key = format!("tool:{}", t.instance_id);
                    Slot::push(&mut self.slots, key, output.commit)
                });
                let row = &mut self.slots[i];
                row.set_tool(t, &value);
                let clock = frame.tool_commit_index;
                if clock != 0 {
                    self.through = self.through.max(clock);
                    row.commit = Some(clock);
                }
                slot = Some(i);
                Some(("executing", "tool", value))
            }
            Some(Event::FailureNotice(notice)) => {
                self.failure = Some(notice.clone());
                Some(("syncing", "failureNotice", Value::String(notice)))
            }
            Some(Event::ControlApplied(_)) => {
                self.applied = true;
                None
            }
            Some(Event::CompletedTurnClock(n)) => {
                reject_if(n <= 0, "invalid_turn_clock")?;
                self.completed = Some(n);
                None
            }
            None => None,
        };
        if !frame.offset.is_empty() {
            self.offset = frame.offset;
        }
        Ok(patch.map(|(phase, kind, value)| Change {
            phase,
            kind,
            value,
            slot,
            text_only,
        }))
    }

    fn clear(&mut self) {
        self.requests.clear();
        self.slots.clear();
    }
}

/** Only identity and boundary information crosses from the durable page. */
#[derive(Default)]
struct History {
    // Absolute indices stay fixed when older pages arrive. Only edits use visible indices.
    start: i64,
    unordered: bool,
    open_pages: HashMap<(wire::Position, wire::Position), (i64, &'static str)>,
    users: HashMap<Rc<str>, i64>,
    tools: HashMap<Rc<str>, (i64, bool)>,
    notices: HashMap<Rc<str>, i64>,
    failed: HashSet<i64>,
    supersedes: HashSet<i64>,
    bytes: usize,
}

impl History {
    /** Stable signed offsets let both ends grow without renumbering saved entries. */
    fn insert(&mut self, rows: &VecDeque<rows::Row>, i: usize) {
        fn newest<T: Copy + Ord>(map: &mut HashMap<Rc<str>, T>, key: &Rc<str>, entry: T) {
            let saved = map.entry(key.clone()).or_insert(entry);
            *saved = entry.max(*saved);
        }
        use rows::Identity::*;
        let at = self.start + i as i64;
        let row = &rows[i];
        self.unordered |= row.last.is_none()
            || i > 0 && rows[i - 1].last > row.last
            || rows.get(i + 1).is_some_and(|next| next.last < row.last);
        self.bytes += row.raw().len();
        if row.supersedes_notice {
            self.supersedes.extend(row.pos.map(|p| p.commit_index));
        }
        if row.has_open_page {
            let value = row.value();
            for field in ["progressWork", "work"] {
                let group = &value[field];
                if !group["openPage"].is_object() {
                    continue;
                }
                let start = wire::position(&group["first"]);
                let end = wire::position(&group["last"]);
                if let (Ok(a), Ok(b)) = (start, end) {
                    let page = self.open_pages.entry((a, b)).or_insert((at, field));
                    if at <= page.0 {
                        *page = (at, field);
                    }
                }
            }
        }
        match &row.identity {
            User(id) => newest(&mut self.users, id, at),
            Tool(id) => newest(&mut self.tools, id, (at, row.pos.is_none())),
            Notice(text) => {
                if let Some(pos) = row.pos.filter(|_| visible(text)) {
                    self.failed.insert(pos.commit_index);
                }
                newest(&mut self.notices, text, at);
            }
            Other => {}
        }
    }

    fn confirmed(&self, recorded: &[String], id: &str) -> bool {
        self.users.contains_key(id) || recorded.iter().any(|s| s == id)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, serde::Serialize)]
enum Source {
    Preview,
    Pending,
    Draft,
    Notice,
}

#[derive(Debug, PartialEq, Eq, serde::Serialize)]
struct Edit {
    source: Source,
    index: usize,
    replace: Option<usize>,
}

impl Edit {
    fn append(source: Source, index: usize) -> Self {
        Self {
            source,
            index,
            replace: None,
        }
    }
}

mod checkpoint;
mod client;
mod conversation;
mod directory;
pub mod projections;
mod remote;
mod rows;
pub mod rules;
mod wire;

#[cfg(test)]
#[path = "../tests/unit/turn.rs"]
mod turn_tests;
pub use client::{rpc_route, Client};

mod ffi;

/** Generated schema types are also available to embedded native hosts. */
pub mod protocol {
    include!(concat!(env!("OUT_DIR"), "/google.protobuf.rs"));

    macro_rules! schema {
        ($name:ident, $package:literal) => {
            pub mod $name {
                include!(concat!(env!("OUT_DIR"), "/memoh.", $package, ".v1.rs"));
                include!(concat!(
                    env!("OUT_DIR"),
                    "/memoh.",
                    $package,
                    ".v1.serde.rs"
                ));
            }
        };
    }
    schema!(chat, "agentsession");
    schema!(common, "common");
    schema!(site, "site");
    schema!(iam, "iam");
    schema!(provider, "llmrequests");
}
