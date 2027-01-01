use crate::{protocol::Timestamp, remote::Failure, Change, Turn};
use serde::Deserialize;
use serde_json::{json, Value};

pub(crate) type Reply<T = Value> = Result<T, &'static str>;

/** Reject values outside google.protobuf.Timestamp before Prost can normalize them. */
fn checked_timestamp(seconds: i64, nanos: i32) -> Result<prost_types::Timestamp, &'static str> {
    if !(-62_135_596_800..=253_402_300_799).contains(&seconds)
        || !(0..1_000_000_000).contains(&nanos)
    {
        return Err("out of range timestamp");
    }
    Ok(prost_types::Timestamp { seconds, nanos })
}

impl<'de> Deserialize<'de> for Timestamp {
    /** Prost also accepts bare dates and local times. RPC timestamps require an explicit zone. */
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let text = String::deserialize(deserializer)?;
        let bytes = text.as_bytes();
        if bytes.len() < 20
            || !bytes[0].is_ascii_digit()
            || !matches!(
                bytes,
                [.., b'Z' | b'z'] | [.., b'+' | b'-', _, _, b':', _, _]
            )
        {
            return Err(serde::de::Error::custom("expected an RFC 3339 timestamp"));
        }
        let prost_types::Timestamp { seconds, nanos } =
            text.parse().map_err(serde::de::Error::custom)?;
        checked_timestamp(seconds, nanos).map_err(serde::de::Error::custom)?;
        Ok(Self { seconds, nanos })
    }
}

impl serde::Serialize for Timestamp {
    /** Preserve the UTC offset spelling used by existing native replies. */
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let stamp =
            checked_timestamp(self.seconds, self.nanos).map_err(serde::ser::Error::custom)?;
        serializer.serialize_str(&stamp.to_string().replace('Z', "+00:00"))
    }
}

pub(crate) fn reject_if(invalid: bool, code: &'static str) -> Reply<()> {
    if invalid {
        Err(code)
    } else {
        Ok(())
    }
}

/** A JSON sequence can deserialize as a positional Rust struct, but an RPC message
 * must be an object, including when its fields are all optional. */
pub(crate) fn response<'a, T: Deserialize<'a>>(bytes: &'a [u8]) -> Reply<T> {
    let bytes = bytes.trim_ascii_start();
    reject_if(!bytes.starts_with(b"{"), "invalid_response")?;
    serde_json::from_slice(bytes).map_err(|_| "invalid_response")
}

/** An omitted or null repeated field is empty in ProtoJSON. A malformed page must
 * never act as an authoritative empty roster or replace a readable history. */
pub(crate) fn take_list(body: &mut Value, key: &str) -> Reply<Vec<Value>> {
    match body.as_object_mut().ok_or("invalid_response")?.remove(key) {
        None | Some(Value::Null) => Ok(Vec::new()),
        Some(Value::Array(items)) => Ok(items),
        _ => Err("invalid_response"),
    }
}

pub(crate) fn string<'a>(value: &'a Value, key: &str) -> Reply<&'a str> {
    value[key]
        .as_str()
        .filter(|s| !s.is_empty())
        .ok_or("missing_field")
}

pub(crate) fn clock(value: &Value) -> Reply<i64> {
    match value {
        Value::Null => Ok(0),
        Value::String(s) => s.parse().map_err(|_| "invalid_clock"),
        _ => value.as_i64().ok_or("invalid_clock"),
    }
}

pub(crate) use crate::protocol::chat::ChatPosition as Position;

impl Position {
    pub(crate) fn key(self) -> String {
        format!("{}:{}", self.commit_index, self.part_index)
    }

    /** History cursors and native rows include part zero even when ProtoJSON would omit it. */
    pub(crate) fn wire(self) -> Value {
        json!({"commitIndex":self.commit_index.to_string(),"partIndex":self.part_index})
    }
}

pub(crate) fn position(value: &Value) -> Reply<Position> {
    let commit_index = clock(&value["commitIndex"])?;
    let part = clock(&value["partIndex"])?;
    reject_if(commit_index <= 0 || part < 0, "invalid_position")?;
    let part_index = i32::try_from(part).map_err(|_| "invalid_position")?;
    Ok(Position {
        commit_index,
        part_index,
    })
}

pub(crate) fn encode(result: Reply) -> String {
    result
        .unwrap_or_else(|error| json!({"error": error}))
        .to_string()
}

pub(crate) fn outcome(data: &Value) -> Reply<&'static str> {
    use crate::protocol::iam::AuthOutcome;
    match AuthOutcome::deserialize(&data["outcome"]).map_err(|_| "unknown_outcome")? {
        AuthOutcome::Authenticated => Ok("authenticated"),
        AuthOutcome::WaitlistRequired => Ok("waitlist"),
        AuthOutcome::InviteRequired => Ok("invitation"),
        AuthOutcome::MfaRequired => Ok("mfa"),
        AuthOutcome::SignupRequired => Ok("signup"),
        AuthOutcome::Unspecified => Err("unknown_outcome"),
    }
}

pub(crate) fn directory(page: &Value, agent: &str) -> Reply {
    let page = crate::protocol::chat::ListConversationsResponse::deserialize(page)
        .map_err(|_| "invalid_directory")?;
    let mut sessions = Vec::with_capacity(page.items.len());
    for item in page.items {
        reject_if(item.conversation_id.is_empty(), "missing_field")?;
        let title = item.title.trim_matches(crate::js_space);
        let mut row = json!({
            "bot_id":agent, "id":item.conversation_id,
            "title": if title.is_empty() { &item.preview } else { title },
            "waiting":item.waiting, "archivedAt":item.archived_at, "archived":item.archived_at.is_some(),
            "turnClock":item.turn_clock.to_string(), "turnOpen":item.turn_open,
            "hasPendingAsk":item.has_pending_ask,
            "deletionBlocked":item.turn_open || item.waiting || item.active_child_count > 0,
            "type":"chat","channel_type":"web","created_at":item.created_at,"updated_at":item.updated_at,
        });
        if item.has_pending_ask {
            row["attention_kind"] = "needs_input".into();
        }
        sessions.push(row);
    }
    let mut result = json!({"prev_cursor":page.prev_page_token,"next_cursor":page.next_page_token});
    result["items"] = Value::Array(sessions);
    Ok(result)
}

impl Change {
    pub fn patch(self, turn: &Turn) -> Value {
        let mut patch = json!({"phase": self.phase, "kind": self.kind});
        patch["value"] = self.value;
        if let Some(slot) = self.slot {
            patch["key"] = Value::String(turn.slots[slot].key.clone());
            patch["slot"] = slot.into();
        }
        patch
    }
}

#[derive(Default)]
pub(crate) struct StreamStatus {
    pub error: Option<Failure>,
    pub ended: bool,
    pub consumed: usize,
}

/** Validate the batch before moving the cursor. Watch borrows the raw payload for
 * verbatim patches, while Observe decodes each state directly. EOF never settles a turn. */
pub(crate) fn consume<'a, T: Deserialize<'a>>(
    buffer: &'a [u8],
    ended: bool,
) -> Reply<(Vec<T>, StreamStatus)> {
    let mut frames = Vec::new();
    let mut status = StreamStatus {
        ended,
        ..Default::default()
    };
    while let Some([flag, a, b, c, d, rest @ ..]) = buffer.get(status.consumed..) {
        let size = u32::from_be_bytes([*a, *b, *c, *d]) as usize;
        reject_if(size > 16 * 1024 * 1024, "frame_too_large")?;
        let Some(payload) = rest.get(..size) else {
            break;
        };
        status.consumed += 5 + size;
        match flag {
            0 => frames.push(serde_json::from_slice(payload).map_err(|_| "invalid_frame")?),
            2 => {
                reject_if(size != rest.len(), "trailing_stream_data")?;
                status.ended = true;
                let event: Value = serde_json::from_slice(payload).map_err(|_| "invalid_frame")?;
                status.error = event
                    .get("error")
                    .filter(|v| !v.is_null())
                    .map(Failure::parse);
                break;
            }
            _ => return Err("unsupported_frame"),
        }
    }
    Ok((frames, status))
}

pub(crate) fn uuid(value: &str) -> Reply<&str> {
    if value.len() != 36
        || !value.bytes().enumerate().all(|(i, c)| match i {
            8 | 13 | 18 | 23 => c == b'-',
            _ => c.is_ascii_hexdigit(),
        })
        || value == "00000000-0000-0000-0000-000000000000"
    {
        return Err("invalid_uuid");
    }
    Ok(value)
}
