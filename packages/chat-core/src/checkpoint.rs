//! A checkpoint stores only user input. Offset-only recovery would lose the prefix of a live reply.
use crate::wire::{self, reject_if, Reply};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::HashSet;

pub(super) const PENDING_LIMIT: usize = 128;

#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Saved {
    version: u8,
    user_id: String,
    tenant_id: String,
    conversation_id: String,
    pub inputs: Vec<Input>,
    #[serde(default)]
    pub control: Value,
    #[serde(default)]
    pub rejected: Value,
}

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Input {
    pub message_id: String,
    pub text: String,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    attachment_only: bool,
}

impl Input {
    pub fn new(message_id: &str, text: String) -> Self {
        Self {
            message_id: message_id.into(),
            attachment_only: !crate::visible(&text),
            text,
        }
    }
}

pub(super) fn restore(
    value: &Value,
    user: &str,
    tenant: &str,
    conversation: &str,
) -> Reply<(Saved, HashSet<String>)> {
    let saved = Saved::deserialize(value).map_err(|_| "invalid_draft")?;
    if saved.version != 1
        || user.is_empty()
        || tenant.is_empty()
        || saved.user_id != user
        || saved.tenant_id != tenant
        || saved.conversation_id != conversation
    {
        return Err("wrong_scope");
    }
    let ids = validate(&saved.inputs)?;
    Ok((saved, ids))
}

pub(super) fn validate(inputs: &[Input]) -> Reply<HashSet<String>> {
    reject_if(inputs.len() > PENDING_LIMIT, "pending_limit")?;
    let mut seen = HashSet::with_capacity(inputs.len());
    for entry in inputs {
        if crate::visible(&entry.text) == entry.attachment_only
            || !seen.insert(wire::uuid(&entry.message_id)?.to_ascii_lowercase())
        {
            return Err("invalid_draft");
        }
    }
    Ok(seen)
}
