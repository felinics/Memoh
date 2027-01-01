//! Preserve the original protocol bytes. Only fields used by the history index are
//! decoded eagerly. Full messages are decoded for a visible transcript slice on demand.
use crate::{
    conversation::redact_answers,
    protocol::chat::{ChatOutcome, ChatPosition},
    wire::{reject_if, Reply},
};
use serde::{Deserialize, Serialize};
use serde_json::{value::RawValue, Value};
use std::rc::Rc;

/** Reject malformed decisions before replacing a published window. State keeps
 * its wire shape for platform extensions. Only the visible row headers are indexed. */
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(crate) struct Page<'a> {
    #[serde(borrow)]
    items: Option<Vec<&'a RawValue>>,
    pub state: Value,
    pub next_before: Value,
    pub unchanged: Option<bool>,
    pub recorded_message_ids: Option<Vec<String>>,
    pub pending_asks: Option<Vec<&'a RawValue>>,
}

#[derive(Deserialize)]
struct User {
    #[serde(rename = "messageId", alias = "message_id")]
    message: Option<String>,
}

#[derive(Deserialize)]
struct Tool {
    #[serde(rename = "instanceId", alias = "instance_id")]
    id: Option<String>,
}

#[derive(Deserialize)]
struct Work {
    last: Option<ChatPosition>,
    #[serde(rename = "openPage")]
    open: Option<serde::de::IgnoredAny>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Header {
    pos: Option<ChatPosition>,
    work: Option<Work>,
    progress_work: Option<Work>,
    user: Option<User>,
    tool: Option<Tool>,
    failure_notice: Option<String>,
    outcome: Option<Value>,
    #[serde(alias = "answered_ask")]
    answered_ask: Option<User>,
    #[serde(
        rename = "schedule",
        alias = "externalEvent",
        alias = "compactionRejected",
        alias = "workEvent",
        alias = "subagentEvent"
    )]
    event: Option<serde::de::IgnoredAny>,
}

/** Index entries and rows share the same identifier across page merges. Most rows have none. */
pub(crate) enum Identity {
    User(Rc<str>),
    Tool(Rc<str>),
    Notice(Rc<str>),
    Other,
}

pub(crate) struct Row {
    data: Box<RawValue>,
    pub pos: Option<ChatPosition>,
    pub last: Option<ChatPosition>,
    pub identity: Identity,
    pub has_open_page: bool,
    pub extension: bool,
    pub supersedes_notice: bool,
}

impl Serialize for Row {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        self.data.serialize(serializer)
    }
}

impl Row {
    fn parse(raw: &RawValue) -> Reply<Self> {
        let h: Header = crate::wire::response(raw.get().as_bytes())?;
        let pos = h.pos;
        let last = h.work.as_ref().map_or(pos, |group| group.last);
        let outcome = h
            .outcome
            .and_then(|v| ChatOutcome::deserialize(v).ok())
            .map(|o| o as i32)
            .unwrap_or_default();
        let extension = h.answered_ask.is_some()
            || h.event.is_some()
            || outcome > ChatOutcome::Interrupted as i32;
        let data = if h.answered_ask.is_some() {
            let mut value = serde_json::from_str(raw.get()).map_err(|_| "invalid_form")?;
            redact_answers(&mut value)?;
            serde_json::value::to_raw_value(&value).map_err(|_| "invalid_form")?
        } else {
            raw.to_owned()
        };
        let identity = if let Some(id) = h.user.or(h.answered_ask).and_then(|v| v.message) {
            Identity::User(id.into())
        } else if let Some(id) = h.tool.and_then(|v| v.id) {
            Identity::Tool(id.into())
        } else if let Some(notice) = h.failure_notice {
            Identity::Notice(notice.into())
        } else {
            Identity::Other
        };
        let supersedes_notice = matches!(outcome, 5..=7);
        Ok(Self {
            data,
            pos,
            last,
            identity,
            has_open_page: h
                .work
                .iter()
                .chain(&h.progress_work)
                .any(|w| w.open.is_some()),
            extension,
            supersedes_notice,
        })
    }

    pub fn user_id(&self) -> Option<&str> {
        match &self.identity {
            Identity::User(id) => Some(id),
            _ => None,
        }
    }

    pub fn raw(&self) -> &str {
        self.data.get()
    }

    pub fn value(&self) -> Value {
        serde_json::from_str(self.raw()).unwrap_or_default()
    }
}

impl Page<'_> {
    pub fn rows(&mut self) -> Reply<std::collections::VecDeque<Row>> {
        let raw = self.items.take().unwrap_or_default();
        reject_if(raw.len() > 100_000, "history_limit")?;
        raw.into_iter().map(Row::parse).collect()
    }
}
