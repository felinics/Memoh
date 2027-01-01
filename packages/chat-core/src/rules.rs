//! Shared decisions for Connect errors and out-of-order observations.
use crate::protocol::chat::ConversationState;

/** The browser SDK counts attempts from zero. The client counts consecutive failed reads from one. */
pub(crate) fn retry_delay(failures: u32) -> u32 {
    match failures {
        0 => 0,
        1..=5 => 1_000 << (failures - 1),
        _ => 30_000,
    }
}

fn queue(state: &ConversationState) -> impl Iterator<Item = &str> {
    state.pending.iter().map(|input| input.message_id.as_str())
}

/** Acknowledging the owner does not advance the head. Only follow-ups are ordered. */
pub(crate) fn conflict(
    next: &ConversationState,
    saved: &ConversationState,
    checking: bool,
    modern: bool,
) -> bool {
    let owner = next.active_message_id.as_str();
    if owner != saved.active_message_id
        || next.turn_open != saved.turn_open
        || (checking && queue(next).ne(queue(saved)))
    {
        return true;
    }
    if owner.is_empty() {
        return (next.phase == "failed") != (saved.phase == "failed");
    }
    let stopping = next.phase == "cancelling";
    if stopping != (saved.phase == "cancelling") {
        return false;
    }
    if !stopping && next.can_append != saved.can_append {
        return true;
    }
    if checking || !modern {
        return false;
    }
    let mut incoming = queue(next).filter(|id| *id != owner);
    queue(saved)
        .filter(|id| *id != owner)
        .any(|id| incoming.next() != Some(id))
        || (stopping && incoming.next().is_some())
}

/** A transport failure after sending a command does not prove that it was rejected. */
pub fn admission(
    conversation: &str,
    message: &str,
    admitted_conversation: &str,
    admitted_message: &str,
    code: &str,
    kind: &str,
) -> &'static str {
    if !message.is_empty()
        && !conversation.is_empty()
        && conversation == admitted_conversation
        && message == admitted_message
    {
        "admitted"
    } else if code == "agentcore.wakeup_enqueue_failed"
        || matches!(
            kind,
            "network"
                | "timeout"
                | "dependency"
                | "internal"
                | "canceled"
                | "unavailable"
                | "deadline_exceeded"
        )
    {
        "unknown"
    } else {
        "rejected"
    }
}

pub fn watch_outcome(message: &str, settled: &str, code: &str) -> &'static str {
    if message.is_empty() || message != settled {
        return "unconfirmed";
    }
    match code {
        "rpc.canceled" => "cancelled",
        "agentcore.interrupted" => "interrupted",
        _ => "failed",
    }
}
