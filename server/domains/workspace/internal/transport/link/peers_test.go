package link

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
	"uuid"

	"google.golang.org/protobuf/encoding/protowire"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type pipeListener struct {
	addr netip.AddrPort
	conn net.Conn
}

func (l *pipeListener) Addr() net.Addr            { return net.TCPAddrFromAddrPort(l.addr) }
func (l *pipeListener) Close() error              { return nil }
func (l *pipeListener) Accept() (net.Conn, error) { return l.conn, nil }

func nodeFixture(t *testing.T, port uint16) spi.Forwarding {
	t.Helper()
	id := uuid.NewV7()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	name := id.String() + ".workspace.internal"
	leaf := &x509.Certificate{Subject: pkix.Name{CommonName: name}, DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return spi.Forwarding{Node: id, Identity: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, Listener: &pipeListener{addr: netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)}}
}

func peerOf(n spi.Forwarding) spi.ForwardPeer {
	return spi.ForwardPeer{Address: netip.MustParseAddrPort(n.Listener.Addr().String()), Certificate: n.Identity.Certificate[0]}
}

func TestForwardingRequiresAnUnchangedWorkloadHeader(t *testing.T) {
	t.Parallel()
	a, b := nodeFixture(t, 13001), nodeFixture(t, 13002)
	a.Peers = map[uuid.UUID]spi.ForwardPeer{b.Node: peerOf(b)}
	raw := rand.Text() + rand.Text()
	for name, value := range map[string]string{
		"trailing line feed": raw + "\n", "embedded carriage return": raw + "\r" + raw,
		"leading space": " " + raw, "trailing space": raw + " ",
		"leading tab": "\t" + raw, "trailing tab": raw + "\t",
		"null": raw + "\x00" + raw, "delete": raw + "\x7f" + raw,
	} {
		if nodes, err := NewNodes(a, config.NewSecret(value)); nodes != nil || !errors.Is(err, errInvalidPeers) {
			t.Errorf("invalid workload header not rejected at assembly: %s", name)
		}
	}
}

func TestForwardedSpawnRequiresRemoteClaimVerdict(t *testing.T) {
	t.Parallel()
	id := domain.NewExecutionID()
	denied := apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "denied")
	offline := apperr.New(apperr.KindPrecondition, public.CodeWorkspaceOffline, "offline")
	verdict := httpkit.BuildConnectErrorFromEnvelope(apperr.Resolve(denied.WithField(deniedBeforeClaim, id.String()), "", ""))
	for name, err := range map[string]error{
		"missing reply": nil,
		"timeout":       context.DeadlineExceeded,
		"local denial":  verdict,
		"offline":       httpkit.BuildConnectErrorFromEnvelope(apperr.Resolve(offline, "", "")).WithRemote(),
		"denied":        httpkit.BuildConnectErrorFromEnvelope(apperr.Resolve(denied, "", "")).WithRemote(),
	} {
		if possible, got := forwardedSpawnFailure(err, id); !possible || !errors.Is(got, public.ErrOutcomeUnknown) {
			t.Errorf("%s was mistaken for a spawn verdict", name)
		}
	}
	if possible, err := forwardedSpawnFailure(verdict.WithRemote(), domain.NewExecutionID()); !possible || !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatal("a denial settled another attempt")
	}
	if possible, err := forwardedSpawnFailure(verdict.WithRemote(), id); possible || !errors.Is(err, process.ErrNotSent) {
		t.Fatal("missing pre-claim rejection")
	}
	failure := apperr.New(apperr.KindPrecondition, public.CodeStartFailed, "failed").WithField(failedStart, id.String())
	failed := httpkit.BuildConnectErrorFromEnvelope(apperr.Resolve(failure, "", "")).WithRemote()
	if possible, err := forwardedSpawnFailure(failed, domain.NewExecutionID()); !possible || !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatal("a failure settled another attempt")
	}
	if possible, err := forwardedSpawnFailure(failed, id); !possible || !errors.Is(err, public.ErrStartFailed) {
		t.Fatal("missing failure for the current attempt")
	}
}

func TestForwardingPinsBothNodes(t *testing.T) {
	t.Parallel()
	a, b, other := nodeFixture(t, 13001), nodeFixture(t, 13002), nodeFixture(t, 13003)
	a.Peers = map[uuid.UUID]spi.ForwardPeer{b.Node: peerOf(b)}
	b.Peers = map[uuid.UUID]spi.ForwardPeer{a.Node: peerOf(a)}
	secret := config.NewSecret(rand.Text() + rand.Text())
	client, err := NewNodes(a, secret)
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewNodes(b, secret)
	if err != nil {
		t.Fatal(err)
	}
	checkForwardingHandshake(t, a, b, other, client, server)
	for _, bad := range []spi.ForwardPeer{peerOf(a), {Address: netip.MustParseAddrPort("192.0.2.8:44"), Certificate: b.Identity.Certificate[0]}, {Address: peerOf(b).Address, Certificate: other.Identity.Certificate[0]}} {
		a.Peers[b.Node] = bad
		if _, err = NewNodes(a, secret); err == nil {
			t.Fatal("invalid peer inventory was enabled")
		}
	}
}

func TestForwardingWithOutboundOnlyBusinessAPI(t *testing.T) {
	t.Parallel()
	a, b, other := nodeFixture(t, 13001), nodeFixture(t, 13002), nodeFixture(t, 13003)
	secret := config.NewSecret(rand.Text() + rand.Text())
	a.Peers = map[uuid.UUID]spi.ForwardPeer{b.Node: peerOf(b)}
	b.ClientPins = map[uuid.UUID][]byte{a.Node: a.Identity.Certificate[0]}
	if _, err := NewClientNodes(a, secret); !errors.Is(err, errInvalidPeers) {
		t.Fatal("outbound caller accepted a listener", err)
	}
	apiPeer := peerOf(a)
	a.Listener = nil
	client, err := NewClientNodes(a, secret)
	if err != nil || client.Listener != nil || len(client.pins) != 0 || len(client.Clients) != 1 || client.Clients[b.Node] == nil {
		t.Fatal("unexpected business endpoint inventory", err)
	}
	server, err := NewNodes(b, secret)
	if err != nil || server.Listener == nil || len(server.Clients) != 0 {
		t.Fatal("an inbound-only caller was treated as a holder", err)
	}
	checkForwardingHandshake(t, a, b, other, client, server)
	if _, err = NewNodes(a, secret); !errors.Is(err, errInvalidPeers) {
		t.Fatal("holder accepted a missing listener", err)
	}
	if _, err = NewClientNodes(a, config.Secret{}); !errors.Is(err, errInvalidPeers) {
		t.Fatal("caller accepted missing workload authentication", err)
	}
	a.ClientPins = map[uuid.UUID][]byte{other.Node: other.Identity.Certificate[0]}
	if _, err = NewClientNodes(a, secret); !errors.Is(err, errInvalidPeers) {
		t.Fatal("outbound caller accepted inbound identities", err)
	}
	b.Peers = map[uuid.UUID]spi.ForwardPeer{a.Node: apiPeer}
	if _, err = NewNodes(b, secret); !errors.Is(err, errInvalidPeers) {
		t.Fatal("an inbound-only caller was also accepted as a holder", err)
	}
}

func checkForwardingHandshake(t *testing.T, a, b, other spi.Forwarding, client, server *Nodes) {
	t.Helper()
	for _, mode := range []string{"valid", "other sender", "other destination", "no client certificate"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			left, right := net.Pipe()
			defer func() { _ = left.Close(); _ = right.Close() }()
			pipe, ok := b.Listener.(*pipeListener)
			if !ok {
				t.Fatal("missing test pipe")
			}
			pipe.conn = right
			raw, e := server.Listener.Accept()
			if e != nil {
				t.Fatal(e)
			}
			cfg := client.transports[0].TLSClientConfig.Clone()
			switch mode {
			case "other sender":
				cfg.Certificates = []tls.Certificate{other.Identity}
			case "other destination":
				cfg.ServerName = other.Node.String() + ".workspace.internal"
			case "no client certificate":
				cfg.Certificates = nil
			}
			done := make(chan error, 1)
			go func() { done <- tls.Client(left, cfg).HandshakeContext(ctx); _ = left.Close() }()
			conn, ok := raw.(*tls.Conn)
			if !ok {
				t.Fatal("non-TLS listener")
			}
			serverErr := conn.HandshakeContext(ctx)
			_ = right.Close()
			clientErr := <-done
			if mode != "valid" {
				if serverErr == nil || ctx.Err() != nil {
					t.Fatal("invalid peer accepted or handshake stalled", mode, serverErr, clientErr)
				}
				return
			}
			if serverErr != nil || clientErr != nil {
				t.Fatal(serverErr, clientErr)
			}
			state := conn.ConnectionState()
			handler := server.Authenticated(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			for _, trusted := range []bool{false, true} {
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
				req.Header.Set("X-Forwarded-Client-Cert", a.Node.String())
				if trusted {
					req.TLS = &state
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if (rec.Code == http.StatusNoContent) != trusted {
					t.Fatalf("trusted=%v: %d", trusted, rec.Code)
				}
			}
		})
	}
}

func TestForwardingTargetRequiresKnownFieldsAndCredential(t *testing.T) {
	t.Parallel()
	workspace := public.NewWorkspaceID()
	target := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 7, Epoch: 11}
	req := encodeTarget(target, workspace)
	if got, id, ok := decodeTarget(req); !ok || got != target || id != workspace {
		t.Fatal("lost the selected connection")
	}
	req.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1))
	if _, _, ok := decodeTarget(req); ok {
		t.Fatal("accepted an unknown target field")
	}
	for _, credential := range []string{"", "wcr_00000000000000000000000000", target.Credential.UUID().String(), workspace.String()} {
		bad := encodeTarget(target, workspace)
		bad.CredentialId = credential
		if _, _, ok := decodeTarget(bad); ok {
			t.Fatalf("accepted invalid credential ID %q", credential)
		}
	}
	if _, _, ok := decodeTarget(encodeTarget(target, public.WorkspaceID{})); ok {
		t.Fatal("accepted a target without a workspace")
	}
	holder, boot, epoch := target, target, target
	holder.Holder = uuid.Nil()
	boot.Start = 0
	epoch.Epoch = domain.MaxBootSequence + 1
	for _, bad := range []shared.Route{holder, boot, epoch} {
		if _, _, ok := decodeTarget(encodeTarget(bad, workspace)); ok {
			t.Fatalf("accepted invalid connection: %+v", bad)
		}
	}
}

func TestForwardingSealsRequireOriginalConnection(t *testing.T) {
	t.Parallel()
	keys, workspace := forwardingKeys(t), public.NewWorkspaceID()
	target := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 7, Epoch: 11}
	call := holderCall{
		ID: uuid.NewV7(), Expires: time.Now().Add(time.Second).UnixMilli(),
		Access:  clientExecutionAccess(uuid.NewV7(), 0),
		Payload: holderOutput{Limit: 64}, Execution: domain.NewExecutionID(), ProcessBoot: 7,
	}
	raw, err := sealCall(keys, call, workspace, target)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := openCall(keys, raw, workspace, target)
	if err != nil || opened.Execution != call.Execution || opened.ProcessBoot != call.ProcessBoot || !opened.matchesRoute(target) {
		t.Fatal("retained output lost its original execution or boot", err)
	}
	// Keep a valid request and connection, changing only the binding namespace.
	binding := callBinding(workspace, target)
	var body forwardingv1.Call
	if err = openPayload(keys, raw, binding, &body); err != nil {
		t.Fatal(err)
	}
	otherNamespace, err := sealPayload(keys, &body, strings.Replace(binding, "workspace.holder.v3:", "workspace.holder.v2:", 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = openCall(keys, otherNamespace, workspace, target); !errors.Is(err, process.ErrCommandUnreadable) {
		t.Fatal("accepted a request from a different binding namespace", err)
	}
	start := shared.ForwardedSpawn{
		TenantID: call.Access.Tenant, ExecutionID: domain.NewExecutionID(), ExpiresAt: call.Expires,
		Command: shared.SpawnCommand{Initiator: call.Access.Principal, InitiatorType: "customer", Scope: call.Access.Scope, Script: "once"},
	}
	job, err := SealSpawn(keys, target, workspace, start)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := openSpawn(keys, target, workspace, job); err != nil || got.ExecutionID != start.ExecutionID {
		t.Fatal("spawn lost its original execution", err)
	}
	holder, credential, boot, epoch := target, target, target, target
	holder.Holder = uuid.NewV7()
	credential.Credential = domain.NewCredentialID()
	boot.Start++
	epoch.Epoch++
	for _, other := range []shared.Route{holder, credential, boot, epoch} {
		if _, err := openCall(keys, raw, workspace, other); !errors.Is(err, process.ErrCommandUnreadable) {
			t.Fatalf("call opened on a different connection: %+v, %v", other, err)
		}
		// Match the outer target so only the sealed binding can reject the change.
		job.Target = encodeTarget(other, workspace)
		if _, err := openSpawn(keys, other, workspace, job); !errors.Is(err, process.ErrCommandUnreadable) {
			t.Fatalf("spawn opened on a different connection: %+v, %v", other, err)
		}
	}
}
