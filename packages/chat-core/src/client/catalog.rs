//! A native directory is one first-page subscription plus retained cursor pages.
//! The in-flight request owns the staged update so cancellation cannot publish half a refresh.
use super::*;
use crate::projections::{items, session_failure, SessionIndex, DEFAULT_ASSISTANT as BOT};
use std::collections::VecDeque;

#[derive(Clone, Default)]
pub(super) struct Directory {
    version: usize,
    query: Value,
    pages: Vec<Arc<Value>>,
    next: String,
}

#[derive(Default)]
pub(super) struct Load {
    cache: Directory,
    missing: VecDeque<String>,
    removed: Vec<String>,
    failed: Vec<String>,
    items: Vec<Value>,
    more: bool,
    retry_delay: u32,
}

impl Client {
    /** Duplicate live pins still count against the limit, but require only one lookup. */
    pub(super) fn directory(&mut self, data: Value) -> Reply {
        let loading = self.pending.values().any(|r| r.catalog.is_some());
        reject_if(loading, "request_in_progress")?;
        let version = self.lease.deletion_count()?;
        let mut query = json!({});
        if let Some(size) = data.get("pageSize") {
            query["pageSize"] = size.clone();
        }
        if self.stream_service && data["includeArchived"] == true {
            query["includeArchived"] = true.into();
        }
        let mut load = Box::<Load>::default();
        load.more = data["more"] == true;
        if self.directory.version == version && self.directory.query == query {
            if load.more {
                if self.directory.next.is_empty() {
                    return Ok(json!({"end":true}));
                }
                query["pageToken"] = self.directory.next.clone().into();
            }
            load.cache = self.directory.clone();
        } else if load.more {
            return Err("directory_not_loaded");
        } else {
            load.cache.version = version;
            load.cache.query = query.clone();
        }
        let mut seen = HashSet::new();
        let mut live_pins = 0;
        for value in items(&data["pinnedIds"]) {
            let id = wire::uuid(value.as_str().ok_or("invalid_uuid")?)?;
            reject_if(live_pins >= 256, "directory_limit")?;
            if self.lease.deleted(id) {
                load.removed.push(id.to_owned());
                continue;
            }
            live_pins += 1;
            if seen.insert(id) {
                load.missing.push_back(id.to_owned());
            }
        }
        self.next_directory(load, Some(query))
    }

    pub(super) fn directory_page(
        &mut self,
        mut load: Box<Load>,
        action: Option<Operation>,
        body: Value,
    ) -> Reply {
        if let Some(detail @ Operation::Detail(_)) = action {
            let mut response = self.managed_response(detail, &self.tenant.clone(), body)?;
            load.items.push(response["detail"].take());
            load.missing.pop_front();
            load.retry_delay = 0;
        } else {
            let mut page = wire::directory(&body, BOT)?;
            if let Some(items) = page["items"].as_array_mut() {
                items.retain(|v| !self.lease.deleted(v["id"].as_str().unwrap_or_default()));
            }
            if load.more {
                page["cursor"] = std::mem::take(&mut load.cache.next).into();
            }
            let pages = &mut load.cache.pages;
            let page = Arc::new(page);
            if load.more || pages.is_empty() {
                pages.push(page);
            } else {
                pages[0] = page;
            }
            reject_if(pages.len() > 1000, "directory_limit")?;
            let mut index = SessionIndex::default();
            for page in pages.iter() {
                index.advance(BOT, &page["cursor"], &page["next_cursor"]);
                let rows = items(&page["items"]);
                for item in rows.filter(|&row| index.insert(&row["id"]).is_some()) {
                    reject_if(load.items.len() >= 100_000, "directory_limit")?;
                    load.items.push(item.clone());
                }
            }
            load.cache.next = index.next.remove(BOT).unwrap_or_default().to_owned();
            load.missing.retain(|id| !index.ids.contains(id.as_str()));
        }
        self.next_directory(load, None)
    }

    pub(super) fn directory_failure(
        &mut self,
        mut load: Box<Load>,
        status: u16,
        backoff: u32,
    ) -> Reply {
        self.lease.check_version(load.cache.version)?;
        let retried = std::mem::take(&mut load.retry_delay) > 0;
        let target = match session_failure(status, retried.into()).as_str() {
            "prune" => &mut load.removed,
            "retry" => {
                load.retry_delay = match backoff {
                    0 => rules::retry_delay(1),
                    ms => ms,
                };
                return self.next_directory(load, None);
            }
            _ => &mut load.failed,
        };
        target.push(load.missing.pop_front().ok_or("invalid_directory")?);
        self.next_directory(load, None)
    }

    /** Only the initial request lists pages. Publish after every missing pin has settled. */
    fn next_directory(&mut self, load: Box<Load>, query: Option<Value>) -> Reply {
        let plan = if let Some(query) = query {
            self.issue(OBSERVATION, "ListConversations", query)?
        } else if let Some(id) = load.missing.front() {
            let detail = routes::lookup(routes::CONVERSATION_RPC, "detail")
                .ok_or("unsupported_operation")?;
            self.manage(detail, &json!({"conversationId":id}))?
        } else {
            self.directory = load.cache;
            let mut result = json!({"scope": self.scope, "directory": {
                "next_cursor": self.directory.next, "prev_cursor": self.directory.pages[0]["prev_cursor"],
                "pollMs": crate::directory::POLL_MS
            }});
            let directory = &mut result["directory"];
            directory["items"] = Value::Array(load.items);
            directory["removedPins"] = load.removed.into();
            directory["failedIds"] = load.failed.into();
            return Ok(result);
        };
        let next = self.last_pending()?;
        next.directory_version = Some(load.cache.version);
        let delay = load.retry_delay;
        next.catalog = Some(load);
        delayed(Ok(plan), delay)
    }
}
