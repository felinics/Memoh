package toolipc

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func testCredential(b byte) string {
	raw := bytes.Repeat([]byte{b}, CredentialSize)
	encoded, ok := EncodeCredential(raw)
	if !ok {
		panic("failed to encode test credential")
	}
	return encoded
}

func validTestGrant() Grant {
	return Grant{
		BaseURL:     "https://api.memoh.example",
		Credential:  testCredential(0x42),
		ExecutionID: "exec_01test",
		WorkspaceID: "wrk_01test",
		TenantID:    "tnt_01test",
	}
}

func TestGrantValidation(t *testing.T) {
	t.Parallel()
	good := validTestGrant()
	if !good.Valid() {
		t.Fatalf("expected valid grant: %+v", good)
	}
	for _, baseURL := range []string{
		"https://api.memoh.example",
		"https://api.memoh.example:8443",
		"http://127.0.0.1:18080",
		"http://localhost:18080",
		"http://[::1]:18080",
		"http://192.168.1.50:18080",
		"http://api.memoh.example",
	} {
		g := good
		g.BaseURL = baseURL
		if !g.Valid() {
			t.Errorf("rejected valid base URL %q", baseURL)
		}
	}
	for _, bad := range []Grant{
		{BaseURL: "http://0.0.0.0:18080", Credential: good.Credential, ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: "ftp://api.memoh.example", Credential: good.Credential, ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: "https://user:pass@api.memoh.example", Credential: good.Credential, ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: "https://api.memoh.example/path", Credential: good.Credential, ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: "https://api.memoh.example?a=b", Credential: good.Credential, ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: "https://api.memoh.example#frag", Credential: good.Credential, ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: "https://api.memoh.example/", Credential: good.Credential, ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: good.BaseURL, Credential: "mc_wk_not_a_tool_cred", ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: good.BaseURL, Credential: CredentialPrefix + base64.RawURLEncoding.EncodeToString(make([]byte, CredentialSize)), ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: good.BaseURL, Credential: good.Credential + "=", ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: good.BaseURL, Credential: CredentialPrefix + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, CredentialSize-1)), ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: good.BaseURL, Credential: good.Credential, ExecutionID: "", WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
		{BaseURL: good.BaseURL, Credential: good.Credential, ExecutionID: good.ExecutionID, WorkspaceID: "", TenantID: good.TenantID},
		{BaseURL: good.BaseURL, Credential: good.Credential, ExecutionID: good.ExecutionID, WorkspaceID: good.WorkspaceID, TenantID: ""},
		{BaseURL: good.BaseURL, Credential: good.Credential, ExecutionID: "exec bad", WorkspaceID: good.WorkspaceID, TenantID: good.TenantID},
	} {
		if bad.Valid() {
			t.Errorf("accepted invalid grant %+v", bad)
		}
	}
}

func TestFetchRejectsBadSocketPaths(t *testing.T) {
	t.Parallel()
	for _, socket := range []string{"", "https://untrusted.invalid", "@untrusted", "/tmp/untrusted/cli", dirPrefix + "untrusted/../cli"} {
		g, err := Fetch(t.Context(), socket)
		if !errors.Is(err, ErrUnavailable) || g != (Grant{}) || strings.Contains(err.Error(), "untrusted") {
			t.Fatalf("Fetch(%q) = (%+v, %v), want empty and ErrUnavailable", socket, g, err)
		}
	}
}

func TestValidArgsAndReadInputLimits(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		make([]string, MaxArgs+1),
		{"untrusted", strings.Repeat("x", MaxArgBytes)},
		{"untrusted\x00"},
		{"untrusted\xff"},
	} {
		if ValidArgs(args) {
			t.Errorf("accepted invalid args (len=%d)", len(args))
		}
	}
	long := strings.NewReader(strings.Repeat("x", MaxStream+2))
	for _, stdin := range []io.Reader{nil, long, iotest.ErrReader(errors.New("untrusted input"))} {
		if data, ok := ReadInput(t.Context(), stdin); ok || data != nil {
			t.Errorf("ReadInput accepted invalid reader: ok=%t len=%d", ok, len(data))
		}
	}
	if long.Len() != 1 {
		t.Fatal("read past the first excess byte")
	}
}

func TestReadInputCancelsWhenBlocked(t *testing.T) {
	t.Parallel()
	r, w := io.Pipe()
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	go func() {
		_, _ = io.WriteString(w, "list\n")
		cancel()
	}()
	if data, ok := ReadInput(ctx, r); ok || data != nil || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("blocked input: data=%q ok=%t err=%v", data, ok, ctx.Err())
	}
}
