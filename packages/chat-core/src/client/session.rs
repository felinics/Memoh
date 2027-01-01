//! A credential lives in its origin's platform container. No cached identifier is proof of a login.
use super::*;

#[derive(Default)]
pub(super) struct Restore {
    expected: Option<String>,
    pub(super) tenant: String,
    pub(super) user: Value,
}

impl Client {
    pub(super) fn session_hint(&self) -> Value {
        json!({"version":1,"userId":self.user_id,"tenantId":self.tenant})
    }

    pub(super) fn restore_session(&mut self, data: &Value) -> Reply {
        reject_if(!self.user_id.is_empty(), "already_signed_in")?;
        let restoring = |p: &Pending| p.restore.is_some() || p.service == AUTH;
        reject_if(self.pending.values().any(restoring), "request_in_progress")?;
        let (source, expected) = match &data["hint"] {
            Value::Null => (data, None),
            hint if hint["version"] == 1 => (hint, Some(string(hint, "userId")?.into())),
            _ => return Err("invalid_session_hint"),
        };
        let plan = self.issue(ACCOUNT, "GetMe", json!({}))?;
        self.last_pending()?.restore = Some(Box::new(Restore {
            expected,
            tenant: source["tenantId"].as_str().unwrap_or_default().into(),
            ..Restore::default()
        }));
        Ok(plan)
    }

    /** The pending request owns the staged response. Cancellation drops the whole transaction. */
    pub(super) fn continue_session(&mut self, mut stage: Box<Restore>, mut body: Value) -> Reply {
        let user = string(&body["user"], "id")?;
        let wrong_user = stage.expected.as_deref().is_some_and(|id| id != user);
        reject_if(wrong_user, "account_changed")?;
        stage.user = body["user"].take();
        let plan = self.issue(TENANT, "ListMyTenants", json!({}))?;
        self.last_pending()?.restore = Some(stage);
        Ok(plan)
    }

    /** Commit a verified identity only once its full tenant roster is available. */
    pub(super) fn authenticated(
        &mut self,
        user: Value,
        tenants: Vec<Value>,
        preferred: &str,
    ) -> Reply {
        let id = string(&user, "id")?;
        self.reset();
        self.user_id = id.to_owned();
        let mut result = self.tenant_directory(&tenants, true);
        self.tenant = landing(&self.memberships, preferred);
        result["activeTenantId"] = self.tenant.clone().into();
        result["kind"] = json!("authenticated");
        result["user"] = user;
        result["tenants"] = Value::Array(tenants);
        Ok(result)
    }
}
