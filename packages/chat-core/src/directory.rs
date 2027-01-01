use crate::wire::{reject_if, Reply};
use serde::Deserialize;
use serde_json::{json, Value};
use std::collections::{HashMap, HashSet};

pub(crate) const POLL_MS: u32 = 15_000;

/** The server supplies ProtoJSON timestamps, while prompt times come from the device
 * in milliseconds. Fractional RFC 3339 timestamps do not sort lexicographically. */
fn timestamp_ms(value: &Value) -> Option<i64> {
    let timestamp = crate::protocol::Timestamp::deserialize(value).ok()?;
    Some(timestamp.seconds * 1000 + i64::from(timestamp.nanos / 1_000_000))
}

#[derive(Deserialize)]
struct Group<'a> {
    id: &'a str,
    #[serde(borrow, rename = "sessionIds")]
    sessions: Vec<&'a str>,
}

/** Each loaded session appears once. A pin keeps its own order across sort modes,
 * and the first matching group owns an unpinned session during a state transition. */
pub(super) fn sections(input: &Value) -> Reply {
    let items = input["items"].as_array().ok_or("invalid_directory")?;
    let mut loaded = HashSet::new();
    let mut rows = Vec::new();
    for item in items {
        let id = crate::wire::string(item, "id")?;
        if loaded.insert(id) {
            rows.push((id, item));
        }
    }
    let mut sections = Vec::new();
    let pins: Vec<_> = input["pinnedIds"]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(Value::as_str)
        .filter(|id| loaded.remove(*id))
        .collect();
    if !pins.is_empty() {
        sections.push(json!({"kind":"pinned","ids":pins}));
    }
    rows.retain(|(id, _)| loaded.contains(*id));
    let sort = input["sort"].as_str().unwrap_or("updated_at");
    match sort {
        "manual" => {}
        "title" => rows.sort_by_cached_key(|(_, row)| {
            row["title"].as_str().unwrap_or_default().to_lowercase()
        }),
        "updated_at" | "updated" | "created" | "last_prompted" => {
            rows.sort_by_cached_key(|(id, row)| {
                use std::cmp::Reverse;
                let updated = timestamp_ms(&row["updated_at"])
                    .or_else(|| timestamp_ms(&row["created_at"]))
                    .unwrap_or_default();
                let key = match sort {
                    "created" => timestamp_ms(&row["created_at"]),
                    "last_prompted" => row["lastPromptedAt"].as_i64(),
                    _ => None,
                };
                (Reverse(key.unwrap_or(updated)), Reverse(updated), *id)
            });
        }
        _ => return Err("invalid_sort"),
    }
    let groups = Option::<Vec<Group>>::deserialize(&input["groups"])
        .map_err(|_| "invalid_groups")?
        .unwrap_or_default();
    let mut membership = HashMap::new();
    let mut grouped = vec![Vec::new(); groups.len()];
    let mut other = Vec::new();
    for (index, group) in groups.iter().enumerate() {
        for id in &group.sessions {
            membership.entry(*id).or_insert(index);
        }
    }
    for (id, _) in rows {
        if let Some(&index) = membership.get(id) {
            grouped[index].push(id);
        } else {
            other.push(id);
        }
    }
    for (group, ids) in groups.iter().zip(grouped) {
        if !ids.is_empty() {
            sections.push(json!({"kind":"group","groupId":group.id,"ids":ids}));
        }
    }
    if !other.is_empty() {
        sections.push(json!({"kind":"other","ids":other}));
    }
    Ok(Value::Array(sections))
}

#[derive(Default)]
pub(super) struct Consent {
    required: Vec<crate::protocol::site::LegalDocument>,
    pub refresh: bool,
}

impl Consent {
    pub fn update(&mut self, documents: &Value) -> Reply<()> {
        self.refresh = true;
        self.required = Option::<Vec<_>>::deserialize(documents)
            .map_err(|_| "invalid_policy")?
            .unwrap_or_default();
        self.refresh = false;
        Ok(())
    }

    pub fn validate(&self, accepted: &Value) -> Reply<()> {
        reject_if(self.refresh, "refresh_agreements")?;
        let values = accepted.as_array().ok_or("agreements_required")?;
        for doc in &self.required {
            let matches = |a: &Value| a["type"] == doc.r#type && a["version"] == doc.version;
            reject_if(!values.iter().any(matches), "agreements_required")?;
        }
        Ok(())
    }
}

/** Only the access decision and ownership outlive the response. Keep the server
 * order, including inaccessible tenants which remain known to management. */
pub(super) type Roster = indexmap::IndexMap<String, Membership>;

#[derive(Clone, Copy, Default, PartialEq)]
pub(super) struct Membership {
    pub tier: Option<u8>,
    pub owner: bool,
}

impl Membership {
    pub fn read(item: &Value) -> (String, Self) {
        let row = crate::protocol::iam::TenantMembership::deserialize(item).ok();
        let owner = row
            .as_ref()
            .and_then(|m| m.member.as_ref())
            .is_some_and(|m| m.role.eq_ignore_ascii_case("owner"));
        let id = item["tenant"]["id"].as_str().unwrap_or_default().into();
        let tier = row.and_then(|m| Self::rank(m.tenant?, owner));
        (id, Self { tier, owner })
    }

    fn rank(t: crate::protocol::iam::Tenant, owner: bool) -> Option<u8> {
        if t.id.is_empty() {
            return None;
        }
        let active = t.status.is_empty() || t.status.eq_ignore_ascii_case("active");
        if t.status.eq_ignore_ascii_case("pending_deletion") || (active && t.delete_after.is_some())
        {
            return (!t.suspended && owner).then_some(2);
        }
        active.then_some(u8::from(t.suspended))
    }

    pub fn update(&mut self, tenant: &Value) {
        self.tier = crate::protocol::iam::Tenant::deserialize(tenant)
            .ok()
            .and_then(|t| Self::rank(t, self.owner));
    }
}

pub(super) fn landing(items: &Roster, preferred: &str) -> String {
    items
        .iter()
        .filter_map(|(id, m)| Some((m.tier?, id)))
        .min_by_key(|&(tier, id)| (tier, id != preferred))
        .map(|(_, id)| id.clone())
        .unwrap_or_default()
}
