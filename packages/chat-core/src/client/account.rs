//! Authentication, account and tenant transitions share one credential scope.
use super::*;
use crate::protocol::site::{CaptchaConfig, CaptchaProvider};
use serde::Deserialize;

/** Resolve service-qualified paths once per site response. A refresh replaces all
 * actions together. Keep the advertised provider order, never the user's proof. */
pub(super) struct Challenges {
    actions: HashMap<&'static str, String>,
    providers: Vec<CaptchaProvider>,
}

impl Client {
    pub(super) fn challenge(&self, op: &str) -> Option<(&str, &[CaptchaProvider])> {
        let c = self.captcha.as_ref()?;
        Some((c.actions.get(op)?, &c.providers))
    }

    pub(super) fn captcha_headers<'a>(
        &self,
        op: &str,
        proof: &'a Value,
    ) -> Reply<(&'a str, &'a str)> {
        let protected = self.challenge(op);
        let stale = proof.get("scope").is_some_and(|v| *v != self.scope);
        reject_if(stale, "stale_scope")?;
        let expected = match (protected, op) {
            (Some((action, _)), _) => action,
            (None, "sendCode") if self.captcha.is_none() => "send_email_otp",
            (None, "register") if self.captcha.is_none() => "register_with_password",
            _ => return Err("invalid_captcha"),
        };
        let provider = string(proof, "provider")?;
        let token = string(proof, "token")?;
        let unknown =
            protected.is_some_and(|(_, list)| list.iter().all(|p| p.provider != provider));
        reject_if(unknown || proof["action"] != expected, "invalid_captcha")?;
        let valid = |s: &str| s.bytes().all(|b| b.is_ascii_graphic());
        reject_if(!valid(provider) || !valid(token), "invalid_captcha")?;
        Ok((provider, token))
    }

    pub(super) fn account_command(&mut self, op: &str, mut data: Value) -> Reply {
        use routes::Rule::*;
        let signed_out = self.user_id.is_empty();
        match op {
            "oauthStart" => return Ok(json!({"path":projections::oauth_start(&data)?})),
            "restoreSession" => return self.restore_session(&data),
            "me" if signed_out => return self.restore_session(&data),
            "logout" => self.reset(),
            _ => {}
        }
        let Some((_, rpc @ (service, _, rules))) = routes::lookup(routes::ACCOUNT_RPC, op) else {
            return match op {
                _ if signed_out => Err("signed_out"),
                "sessionHint" => Ok(self.session_hint()),
                "selectTenant" => self.select_tenant(string(&data, "tenantId")?),
                "unselectTenant" => self.select_tenant(""),
                _ if self.tenant.is_empty() && data["requestTenant"].is_null() => {
                    Err("select_tenant")
                }
                _ => self.chat_command(op, data),
            };
        };
        if rules.contains(&SignedOut) {
            reject_if(!signed_out, "already_signed_in")?;
            if matches!(op, "login" | "register" | "sendCode" | "verifyCode") {
                data["email"] = json!(string(&data, "email")?.trim());
                string(&data, "email")?;
            }
            if matches!(op, "login" | "register") {
                string(&data, "password")?;
            }
            if matches!(op, "register" | "completeSignup") {
                if data.get("acceptedAgreements").is_none() {
                    data["acceptedAgreements"] = json!([]);
                }
                let consent = if op == "register" {
                    &self.site_consent
                } else {
                    &self.consent
                };
                consent.validate(&data["acceptedAgreements"])?;
            }
        } else if signed_out && !rules.contains(&Guest) {
            return Err("signed_out");
        }
        if rules.contains(&StreamOnly) && !self.stream_service {
            return Err("unsupported_operation");
        }
        if service == routes::PUSH {
            data = self.push_binding(op, &data)?;
        } else if rules.contains(&Empty) {
            data = json!({});
        } else if data.get("requestTenant").is_some()
            && !rules.contains(&SignedOut)
            && !routes::scoped(service, rules)
        {
            return Err("wrong_scope");
        } else if op == "revokePersonalToken" {
            // A device grant can precede GetMe. The server authenticates the bearer
            // and checks ownership even when local session restoration failed.
            let body = json!({"tokenId":chat::uuid_field(&data, "tokenId")?});
            let plan = self.request(rpc, body, None)?;
            self.last_pending()?.retire_bearer = data["retireBearer"] == true;
            return Ok(plan);
        } else if op == "setLoginMfa" {
            let enabled = data["enabled"].as_bool().ok_or("missing_field")?;
            data = json!({"enabled":enabled});
        } else if op == "completeLoginMfaWithRecoveryCode" {
            let code = string(&data, "recoveryCode")?.trim();
            reject_if(code.is_empty(), "missing_field")?;
            data = json!({"recoveryCode":code});
        }
        self.request(rpc, data, None)
    }

    /** Keep renewal and opt-out in order for the selected login. The token and
     * binding must never follow an explicit tenant override. */
    fn push_binding(&self, op: &str, data: &Value) -> Reply {
        reject_if(data.get("requestTenant").is_some(), "wrong_scope")?;
        reject_if(
            self.pending.values().any(|p| p.service == routes::PUSH),
            "request_in_progress",
        )?;
        let id = chat::uuid_field(data, "bindingId")?;
        if op == "unregisterPushDevice" {
            return Ok(json!({"bindingId":id}));
        }
        let provider = string(data, "provider")?;
        reject_if(
            !matches!(provider, "apns" | "apns_sandbox" | "fcm" | "hms" | "honor"),
            "invalid_provider",
        )?;
        let token = string(data, "token")?;
        reject_if(
            token.len() > 4096 || token.chars().any(|c| c.is_whitespace() || c.is_control()),
            "invalid_token",
        )?;
        Ok(json!({"bindingId":id, "provider":provider, "token":token}))
    }

    fn select_tenant(&mut self, id: &str) -> Reply {
        let mut result = json!({});
        if !id.is_empty() {
            self.tier(id).ok_or("not_a_member")?;
            result["tenantId"] = id.into();
        }
        if self.tenant != id {
            self.change_tenant(id);
        }
        result["scope"] = self.scope.into();
        Ok(result)
    }

    pub(super) fn account_response(&mut self, mut pending: Pending, mut body: Value) -> Reply {
        if let Some(list) = &mut pending.list {
            list.items.extend(wire::take_list(&mut body, "items")?);
            reject_if(list.items.len() > 100_000, "directory_limit")?;
            let token = Option::<String>::deserialize(body["nextPageToken"].take())
                .map_err(|_| "invalid_response")?;
            if let Some(token) = token.filter(|s| !s.is_empty()) {
                let mut query = list.query.take();
                query["pageToken"] = token.into();
                pending.bytes.clear();
                pending.proved = false;
                pending.step_up = false;
                return self.enqueue(pending, query);
            }
            let items = std::mem::take(&mut list.items);
            if let Some(stage) = pending.restore {
                let profile = projections::profile(&stage.user)?;
                let mut result = self.authenticated(stage.user, items, &stage.tenant)?;
                result["profile"] = profile;
                return Ok(result);
            }
            let mut result = match pending.method {
                "ListProviders" => Value::from_iter([("models", projections::models(&items))]),
                "ListSessions" => projections::devices(&items),
                "ListMyTenants" => {
                    let mut result = self.tenant_directory(&items, list.complete);
                    result["memberships"] = Value::Array(items);
                    return Ok(result);
                }
                _ => json!({}),
            };
            result["items"] = Value::Array(items);
            return Ok(result);
        }
        if let Some(stage) = pending.restore {
            return self.continue_session(stage, body);
        }
        // A read started before a membership change cannot establish the new access rights.
        if pending.rules.contains(&Rule::ChangesRoster) {
            self.pending.retain(|_, p| p.method != "ListMyTenants");
        }
        match pending.method {
            "RevokePersonalAccessToken" => {
                if !pending.retire_bearer {
                    return Ok(json!({}));
                }
                // The account can switch teams while this grant is being revoked.
                // Retire the session with the receipt, without replaying an old scope.
                self.reset();
                return Ok(json!({"retiredBearer":true, "scope":self.scope}));
            }
            "RegisterPushDevice" | "UnregisterPushDevice" => return Ok(json!({})),
            "SetLoginMFA" => {
                let codes = wire::take_list(&mut body, "recoveryCodes")?;
                reject_if(
                    codes.iter().any(|code| !code.is_string()),
                    "invalid_response",
                )?;
                return Ok(Value::from_iter([("recoveryCodes", Value::Array(codes))]));
            }
            "CompleteLoginMFAWithRecoveryCode" => {
                let remaining = Option::<i32>::deserialize(&body["recoveryCodesRemaining"])
                    .map_err(|_| "invalid_response")?
                    .unwrap_or_default();
                reject_if(remaining < 0, "invalid_response")?;
                return Ok(json!({"recoveryCodesRemaining":remaining}));
            }
            "ListConversations" => {
                if let Some(bot) = pending.directory_bot {
                    body["directory"] = wire::directory(&body, &bot)?;
                }
            }
            "Logout" => return Ok(json!({"scope":self.scope, "signedOut":true, "payload":body})),
            "GetSiteMeta" => {
                self.captcha = Option::<CaptchaConfig>::deserialize(&body["captcha"])
                    .map_err(|_| "invalid_response")?
                    .map(|config| Challenges {
                        providers: config.providers,
                        actions: config
                            .protected_procedures
                            .into_iter()
                            .filter_map(|(path, action)| {
                                let (service, method) =
                                    path.strip_prefix("/memoh.")?.split_once('/')?;
                                Some((routes::challenge_intent(service, method)?, action))
                            })
                            .collect(),
                    });
                self.site_consent
                    .update(&body["capabilities"]["requiredLegalDocuments"])?;
            }
            "RestoreTenant" | "UpdateTenant" | "ScheduleTenantDeletion" => {
                reject_if(body["tenant"]["id"] != pending.tenant, "wrong_scope")?;
                let member = self
                    .memberships
                    .get_mut(&pending.tenant)
                    .ok_or("not_a_member")?;
                let previous = member.tier;
                member.update(&body["tenant"]);
                if previous != member.tier {
                    self.access_changed(&pending.tenant);
                }
                return Ok(json!({
                    "scope": self.scope, "tenant": body["tenant"], "refreshTenants": true
                }));
            }
            _ if pending.rules.contains(&Rule::Authenticates) => {
                let kind = wire::outcome(&body)?;
                let mut payload = projections::login_payload(&body, kind)?;
                if kind != "authenticated" {
                    return Ok(json!({
                        "kind": kind, "payload": payload,
                        "mfaTicket": body["mfaTicket"], "mfaMethods": body["mfaMethods"]
                    }));
                }
                let tenants = wire::take_list(&mut body, "tenants")?;
                let mut result = self.authenticated(
                    body["user"].take(),
                    tenants,
                    body["activeTenantId"].as_str().unwrap_or_default(),
                )?;
                payload["activeTenantId"] = self.tenant.clone().into();
                result["payload"] = payload;
                return Ok(result);
            }
            "GetMe" | "UpdateMyProfile" | "UploadMyAvatar" | "DeleteMyAvatar" => {
                let user = string(&body["user"], "id")?;
                if self.user_id != user {
                    self.reset();
                    return Err("account_changed");
                }
                let mut result =
                    json!({"scope":self.scope,"stepUpExpiresAt":body["stepUpExpiresAt"]});
                result["profile"] = projections::profile(&body["user"])?;
                result["user"] = body["user"].take();
                return Ok(result);
            }
            "GetPendingSignup" => {
                self.consent
                    .update(&body["pendingSignup"]["requiredLegalDocuments"])?;
            }
            "CancelPendingSignup" => self.consent = Consent::default(),
            "DeleteMyAccount" => {
                self.reset();
                return Ok(json!({"scope":self.scope, "signedOut":true, "accountDeleted":true}));
            }
            "TransferTenantOwnership" => {
                // The member in the response is the new owner. Only a fresh roster can attest our role.
                if let Some(entry) = self.memberships.get_mut(&pending.tenant) {
                    entry.owner = false;
                }
                body["refreshTenants"] = true.into();
            }
            "LeaveTenant" => {
                self.withdraw(&pending.tenant);
                self.memberships.shift_remove(&pending.tenant);
                if self.tenant == pending.tenant {
                    self.change_tenant("");
                }
                return Ok(json!({"scope":self.scope,"refreshTenants":true}));
            }
            "CreateTenant" | "AcceptTenantInvitation" => {
                let (id, entry) = Membership::read(&body["membership"]);
                if entry.tier.is_some() {
                    self.memberships.shift_remove(&id);
                    self.memberships.insert(id, entry);
                }
            }
            _ => {}
        }
        Ok(body)
    }

    /** A filtered page can populate the selector but cannot revoke an existing lease. */
    pub(super) fn tenant_directory(&mut self, rows: &[Value], complete: bool) -> Value {
        let mut tiers = [vec![], vec![], vec![]];
        let mut entries = Roster::with_capacity(rows.len());
        let mut unique = Vec::with_capacity(rows.len());
        // A page boundary can repeat a tenant. Conflicting grants must not depend on page order.
        for row in rows {
            let (id, member) = Membership::read(row);
            let saved = entries.entry(id).or_insert_with(|| {
                unique.push(row);
                member
            });
            if *saved != member {
                *saved = Membership::default();
            }
        }
        for (entry, row) in entries.values().zip(unique) {
            if let Some(tier) = entry.tier {
                tiers[usize::from(tier)].push(row);
            }
        }
        let [mut items, suspended, recoverable] = tiers;
        let count = items.len();
        items.extend(suspended.into_iter().chain(recoverable));
        if complete {
            for (id, old) in std::mem::replace(&mut self.memberships, entries) {
                if old.tier.is_some() && self.tier(&id) != old.tier {
                    self.access_changed(&id);
                }
            }
        }
        json!({"scope":self.scope, "activeTenantId":self.tenant, "items":items, "workspaceCount":count})
    }

    fn withdraw(&mut self, tenant: &str) {
        if let Some(lease) = self.background.remove(tenant) {
            lease.withdrawn.store(true, Ordering::Release);
        }
        self.pending.retain(|_, p| p.tenant != tenant);
    }

    pub(super) fn tier(&self, id: &str) -> Option<u8> {
        self.memberships.get(id)?.tier
    }

    /** A suspended owner can keep the selection for recovery but never a chat lease. */
    fn access_changed(&mut self, id: &str) {
        self.withdraw(id);
        if id != self.tenant {
            return;
        }
        if self.tier(id).is_none() {
            self.change_tenant(&landing(&self.memberships, ""));
        } else {
            self.leave_tenant();
        }
    }
}
