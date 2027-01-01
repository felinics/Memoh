//! Resolve sparse edits into a bounded display window for native views.
use super::*;
use crate::Edit;

impl Conversation {
    /** Default to the newest rows. A replacement consumes a saved slot, never a new index.
     * Stable keys and decimal positions allow the host to preserve its scroll anchor. */
    pub(crate) fn transcript(&self, scope: u32, data: &Value) -> Reply {
        let bound = |key: &str, default| {
            Option::<usize>::deserialize(&data[key])
                .map(|n| n.unwrap_or(default))
                .map_err(|_| "invalid_range")
        };
        let limit = bound("limit", 100)?;
        reject_if(!(1..=500).contains(&limit), "invalid_range")?;
        let edits = self.edits(true, &mut |id, _| id);
        let mut tail = self.rows.len();
        let total = tail + edits.iter().filter(|e| e.replace.is_none()).count();
        let start = bound("start", total.saturating_sub(limit))?.min(total);
        let mut items = vec![Value::Null; limit.min(total - start)];
        // Apply live rows first. Never decode a saved tool that a settled result replaces.
        for edit in &edits {
            let at = edit.replace.unwrap_or(tail);
            tail += usize::from(edit.replace.is_none());
            if (start..start + items.len()).contains(&at) {
                items[at - start] = self.edit_item(edit)?;
            }
        }
        for (i, item) in items.iter_mut().enumerate() {
            if item.is_null() {
                *item = self.saved_item(start + i);
            }
        }
        let mut result = json!({"scope":scope,"window":self.window,"start":start,"total":total});
        result["items"] = Value::Array(items);
        Ok(result)
    }

    /** Keep the external input as a reply boundary before formatting other
     * extensions as commentary. Native readers need its source and files. */
    fn saved_item(&self, index: usize) -> Value {
        let saved = &self.rows[index];
        let mut row = saved.value();
        let mut item = match (saved.pos, &saved.identity) {
            (Some(pos), _) => json!({
                "key":pos.key(), "pos":pos.wire(),
                "hasNotice":!row["outcome"].is_null() && self.index.failed.contains(&pos.commit_index)
            }),
            (None, Identity::Tool(id)) => json!({"key":format!("tool:{id}"),"pos":row["pos"]}),
            _ => json!({"key":"","pos":row["pos"]}),
        };
        item["source"] = "history".into();
        if row["externalEvent"].is_object() {
            item["kind"] = "externalEvent".into();
            item["event"] = "externalEvent".into();
            item["externalEvent"] = row["externalEvent"].take();
            return item;
        }
        if saved.extension {
            let mut names = ["answeredAsk", "compactionRejected"]
                .into_iter()
                .chain(EVENT_TEXT.iter().map(|e| e.0));
            item["event"] = names.find(|key| row.get(*key).is_some()).into();
        }
        let projection = saved.extension.then(|| display_extension(&row)).flatten();
        let mut take = |field: &str| row.get_mut(field).filter(|v| !v.is_null()).map(Value::take);
        let tool = take("tool");
        let outcome = take("outcome");
        if let Some(work) = take("work").or_else(|| take("progressWork")) {
            item["work"] = work;
        }
        let mut formatted = projection.unwrap_or(row);
        let kind = if let Some(user) = formatted.get_mut("user") {
            item["text"] = user["text"].clone();
            item["user"] = user.take();
            "user"
        } else if let Some(tool) = tool {
            item["tool"] = tool;
            "tool"
        } else if let Some(outcome) = outcome {
            item["outcome"] = match outcome {
                Value::String(_) => outcome,
                value => value.to_string().into(),
            };
            "outcome"
        } else if let Some((field, kind)) = [
            ("finalText", "reply"),
            ("commentary", "commentary"),
            ("failureNotice", "failureNotice"),
            ("reasoningText", "reasoning"),
            ("progress", "progress"),
        ]
        .into_iter()
        .find(|(field, _)| formatted[*field].is_string())
        {
            item["text"] = formatted[field].take();
            kind
        } else if !item["work"].is_null() {
            "work"
        } else {
            "unknown"
        };
        item["kind"] = kind.into();
        item
    }

    fn edit_item(&self, edit: &Edit) -> Reply {
        let turn = || self.turn.as_ref().ok_or("no_turn");
        match edit.source {
            Source::Pending | Source::Draft => {
                let (source, user) = match edit.source {
                    Source::Pending => ("pending", self.pending()[edit.index].clone()),
                    _ => ("submitted", json!(self.submitted)),
                };
                let id = string(&user, "messageId")?;
                let mut item = json!({"key":format!("user:{id}"),"kind":"user","source":source,"text":user["text"]});
                item["user"] = user;
                Ok(item)
            }
            Source::Notice => {
                let turn = turn()?;
                Ok(
                    json!({"key":format!("notice:{}",turn.owner),"kind":"failureNotice","source":"live","text":turn.failure}),
                )
            }
            Source::Preview => {
                let slot = &turn()?.slots[edit.index];
                let mut row = slot.content();
                row["source"] = json!("live");
                row["kind"] = json!(if slot.tool.is_some() {
                    "tool"
                } else if slot.key.starts_with("reasoning:") {
                    "reasoning"
                } else {
                    "reply"
                });
                if let Some(commit) = slot.commit {
                    row["pos"] = json!({"commitIndex":commit.to_string()})
                }
                Ok(row)
            }
        }
    }
}
