package ownercontract

import (
	json "encoding/json/v2"
	"errors"
	"strings"
	"testing"
)

func TestWorkspaceStatusResponseStrictJSON(t *testing.T) {
	want := WorkspaceStatusResponse{
		WorkspaceID:          "wks_01j9bjq7rkf0tbgt3a5c7w2ncd",
		TenantID:             "tnt_01j9bjq7rkf0tbgt3a5c7w2nce",
		OwnerScope:           "tenant",
		ServerOrigin:         "https://api.example.com",
		ConnectorOrigin:      "https://conn.example.com",
		RegistrationState:    RegistrationStateRegistered,
		Bound:                true,
		CredentialID:         "wcr_01j9bjq7rkf0tbgt3a5c7w2ncf",
		LinkTenantID:         "tnt_01j9bjq7rkf0tbgt3a5c7w2nce",
		LinkState:            LinkStateReady,
		ConnectionGeneration: 7,
		Ready:                true,
		SessionID:            "sess_01j9bjq7rkf0tbgt3a5c7w2ncg",
		Revision:             12,
	}

	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal WorkspaceStatusResponse: %v", err)
	}
	var got WorkspaceStatusResponse
	if err = json.Unmarshal(raw, &got, json.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("unmarshal WorkspaceStatusResponse: %v", err)
	}
	if got != want {
		t.Fatalf("round-trip = %+v, want %+v", got, want)
	}

	var unknown WorkspaceStatusResponse
	err = json.Unmarshal([]byte(`{"registration_state":"none","bound":false,"link_state":"standby","connection_generation":0,"ready":false,"revision":0,"extra":1}`), &unknown, json.RejectUnknownMembers(true))
	if !errors.Is(err, json.ErrUnknownName) {
		t.Fatalf("unknown field error = %v, want json.ErrUnknownName", err)
	}
}

func TestLinkBindingRequestOptionalFields(t *testing.T) {
	minimal := LinkBindingRequest{
		WorkspaceID:      "wks_1",
		CredentialID:     "wcr_1",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://conn.example.com",
		ExpectedRevision: 3,
	}
	rawMinimal, err := json.Marshal(minimal)
	if err != nil {
		t.Fatalf("marshal minimal LinkBindingRequest: %v", err)
	}
	if strings.Contains(string(rawMinimal), "link_tenant_id") || strings.Contains(string(rawMinimal), "force_verify") {
		t.Fatalf("expected optional fields omitted, got %s", rawMinimal)
	}

	full := minimal
	full.LinkTenantID = "tnt_1"
	full.ForceVerify = true
	rawFull, err := json.Marshal(full)
	if err != nil {
		t.Fatalf("marshal full LinkBindingRequest: %v", err)
	}
	var got LinkBindingRequest
	if err = json.Unmarshal(rawFull, &got, json.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("unmarshal full LinkBindingRequest: %v", err)
	}
	if got != full {
		t.Fatalf("round-trip = %+v, want %+v", got, full)
	}
}

func TestDaemonUpgradeRequiredProtocolError(t *testing.T) {
	err := NewProtocolError(CodeDaemonUpgradeRequired)
	if err.Code != CodeDaemonUpgradeRequired {
		t.Fatalf("code = %q, want %q", err.Code, CodeDaemonUpgradeRequired)
	}
	if !errors.Is(err, ErrDaemonUpgradeRequired) {
		t.Fatalf("errors.Is(err, ErrDaemonUpgradeRequired) = false for %v", err)
	}
	if !strings.Contains(err.Error(), string(CodeDaemonUpgradeRequired)) {
		t.Fatalf("error string %q missing code", err.Error())
	}
}
