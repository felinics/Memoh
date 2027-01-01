use base64::{
    engine::general_purpose::{STANDARD, STANDARD_NO_PAD},
    Engine,
};
use prost::Message;
use serde_json::{json, Value};

use crate::protocol::common as protocol;

/** Do not expose arbitrary error descriptions or server metadata to the UI. */
pub(crate) struct Failure {
    pub code: String,
    pub kind: String,
    detail: protocol::ErrorDetail,
}

impl Failure {
    /** Connect interceptors already decoded the error. Only import the machine-readable fields. */
    pub fn decoded(kind: &str, code: &str) -> Self {
        Self {
            code: code.to_owned(),
            kind: kind.to_owned(),
            detail: Default::default(),
        }
    }

    pub fn parse(error: &Value) -> Self {
        let mut detail = crate::projections::items(&error["details"])
            .find_map(|entry| {
                if entry["type"] != "memoh.common.v1.ErrorDetail" {
                    return None;
                }
                let value = entry["value"].as_str()?;
                let bytes = STANDARD
                    .decode(value)
                    .or_else(|_| STANDARD_NO_PAD.decode(value))
                    .ok()?;
                protocol::ErrorDetail::decode(bytes.as_slice()).ok()
            })
            .unwrap_or_default();
        let kind = error["code"].as_str().unwrap_or_default().to_string();
        let code = if detail.code.is_empty() {
            match kind.as_str() {
                "unauthenticated" => "signed_out",
                "permission_denied" => "forbidden",
                "not_found" => "not_found",
                "unavailable" | "deadline_exceeded" => "disconnected",
                _ => "http_error",
            }
            .to_owned()
        } else {
            std::mem::take(&mut detail.code)
        };
        Self { code, kind, detail }
    }

    pub fn metadata(&self, key: &str) -> &str {
        self.detail.metadata.get(key).map_or("", String::as_str)
    }

    pub fn unauthenticated(&self, status: u16) -> bool {
        status == 401 || self.kind == "unauthenticated"
    }

    pub fn retry_after(&self) -> u32 {
        self.detail.retry_after_ms.clamp(0, i32::MAX.into()) as u32
    }

    pub fn result(&self, status: u16) -> Value {
        json!({"error":self.code,"status":status,"kind":self.kind,"retryable":self.detail.retryable,
            "retryAfterMs":self.detail.retry_after_ms.max(0),"action":self.detail.metadata.get("action"),
            "fields":self.detail.field_violations.iter().map(|v|json!({"field":v.field,"code":v.code})).collect::<Vec<_>>()})
    }
}
