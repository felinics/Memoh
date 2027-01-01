//! A history read pins the revision and byte budget across every continuation.
use super::*;
use crate::wire::{clock, position, Position};
use serde_json::Map;
use WorkMode::{All, Segment};

pub(super) struct Read {
    revision: i64,
    budget: usize,
    first: Position,
    last: Position,
    output: Output,
}

enum Output {
    Records(Map<String, Value>, u32),
    Work(Vec<Value>, WorkMode),
}

/** Older servers can return an ordinary forward page even when a segment was requested. */
enum WorkMode {
    All,
    Segment(Option<Position>),
}

/** Work advances by an inclusive position. A descending segment also has an exclusive upper bound. */
fn cursor(
    value: &Value,
    first: Position,
    last: Position,
    before: Option<Position>,
) -> Reply<Position> {
    let next = position(value)?;
    let beyond = next > last || before.is_some_and(|bound| next >= bound);
    reject_if(next <= first || beyond, "invalid_cursor")?;
    Ok(next)
}

impl Client {
    pub(super) fn read_range(&mut self, op: &str, data: &Value) -> Reply {
        let revision = clock(&data["revision"])?;
        let chat = &self.chat;
        let current = chat.loaded && chat.typed.revert_clock == revision;
        reject_if(!current, "history_changed")?;
        let bound = |value| match op {
            "records" => clock(value).map(|commit_index| Position {
                commit_index,
                part_index: 0,
            }),
            _ => position(value),
        };
        let first = bound(&data["first"])?;
        let last = bound(&data["last"])?;
        let beyond = last.commit_index > chat.typed.head_commit_index;
        let invalid = first.commit_index < 1 || first > last || beyond;
        reject_if(invalid, "invalid_range")?;
        let output = if op == "records" {
            Output::Records(Map::new(), 0)
        } else {
            let before = &data["before"];
            let segmented = self.stream_service && data["segmented"] == true;
            if self.stream_service && before.is_null() {
                if let Some(page) = chat.open_work(first, last) {
                    if segmented || (page["nextBefore"].is_null() && page["nextFirst"].is_null()) {
                        return Ok(page);
                    }
                }
            }
            let mode = match (segmented, before) {
                (false, _) => All,
                (true, Value::Null) => Segment(None),
                (true, value) => Segment(Some(cursor(value, first, last, None)?)),
            };
            Output::Work(Vec::new(), mode)
        };
        self.range_page(Box::new(Read {
            revision,
            budget: 64 * 1024 * 1024,
            first,
            last,
            output,
        }))
    }

    fn range_page(&mut self, read: Box<Read>) -> Reply {
        let mut fields =
            json!({"conversationId":self.chat.id,"expectedRevertClock":read.revision.to_string()});
        let plan = match &read.output {
            Output::Records(..) => {
                fields["afterCommitIndex"] = (read.first.commit_index - 1).to_string().into();
                fields["upToCommitIndex"] = read.last.commit_index.to_string().into();
                let body = Value::from_iter([("range", fields)]);
                self.issue(OBSERVATION, "GetConversationHistory", body)?
            }
            Output::Work(_, mode) => {
                if let Segment(before) = mode {
                    fields["segmented"] = true.into();
                    if let Some(pos) = before {
                        fields["before"] = pos.wire();
                    }
                }
                fields["first"] = read.first.wire();
                fields["last"] = read.last.wire();
                self.issue(CHAT, "GetChatWork", fields)?
            }
        };
        self.last_pending()?.range = Some(read);
        Ok(plan)
    }

    pub(super) fn finish_range(
        &mut self,
        mut read: Box<Read>,
        mut page: Value,
        size: usize,
    ) -> Reply {
        if read.revision != self.chat.typed.revert_clock
            || (!page["revertClock"].is_null() && clock(&page["revertClock"])? != read.revision)
        {
            return Err("history_changed");
        }
        read.budget = read.budget.checked_sub(size).ok_or("history_limit")?;
        let mut rows = wire::take_list(&mut page, "items")?;
        if self.stream_service {
            rows.iter_mut()
                .try_for_each(crate::conversation::redact_answers)?;
        }
        let (first, last) = (read.first, read.last);
        match &mut read.output {
            Output::Work(_, Segment(before)) if page["segmented"] == true => {
                if !page["nextBefore"].is_null() {
                    cursor(&page["nextBefore"], first, last, *before)?;
                }
                let mut result = json!({"segmented":true,"nextBefore":page["nextBefore"]});
                result["items"] = Value::Array(rows);
                return Ok(result);
            }
            Output::Work(items, _) => {
                items.extend(rows);
                if page["nextFirst"].is_null() {
                    return Ok(Value::from_iter([("items", std::mem::take(items))]));
                }
                read.first = cursor(&page["nextFirst"], first, last, None)?;
            }
            Output::Records(records, thoughts) => {
                let (start, end) = (first.commit_index, last.commit_index);
                for row in rows {
                    if row["commitType"] == "Work.Reasoning" {
                        *thoughts += 1;
                        continue;
                    }
                    if row["pos"].is_null()
                        || (row["message"].is_null() && row["commitType"] != "Work.CompletedTool")
                    {
                        continue;
                    }
                    let pos = position(&row["pos"])?;
                    let inside = (start..=end).contains(&pos.commit_index);
                    reject_if(!inside, "invalid_position")?;
                    let timestamp = row["createdAt"].as_str().unwrap_or_default();
                    let count = std::mem::take(thoughts);
                    records.insert(pos.key(), json!({"timestamp":timestamp,"thoughts":count}));
                }
                if page["next"].is_null() {
                    return Ok(Value::from_iter([("records", std::mem::take(records))]));
                }
                // Record cursors cover all parts of the last returned commit.
                let after = clock(&page["next"]["afterCommitIndex"])?;
                reject_if(!(start..end).contains(&after), "invalid_cursor")?;
                read.first.commit_index = after + 1;
            }
        }
        self.range_page(read)
    }
}
