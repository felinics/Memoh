package workspace_test

import (
	"crypto/tls"
	"net/netip"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace"
)

func TestForwardingConfigRoleAndEndpointValidation(t *testing.T) {
	t.Parallel()
	const (
		api       = "92834e6b-1381-4fc2-b87e-05c9af144808"
		connector = "ad20c0dc-040d-48e6-a87d-f527bfb819b8"
		address   = "10.0.0.12:19093"
	)

	if (workspace.ForwardingConfig{}).Configured() {
		t.Fatal("empty ForwardingConfig must not report Configured")
	}
	if err := (workspace.ForwardingConfig{}).Validate(true); err != nil {
		t.Fatalf("empty ForwardingConfig.Validate(true) = %v", err)
	}

	holder := workspace.ForwardingConfig{
		Node:     connector,
		CertFile: "/run/connector.crt",
		KeyFile:  "/run/connector.key",
		Listen:   address,
		Clients:  []workspace.ForwardingClientConfig{{Node: api, CertFile: "/run/api.crt"}},
	}
	if err := holder.Validate(true); err != nil {
		t.Fatalf("valid holder config failed: %v", err)
	}
	if err := holder.Validate(false); err == nil {
		t.Fatal("business API role accepted an inbound listener/client inventory")
	}

	connectorClient := workspace.ForwardingClientConfig{Node: connector, CertFile: "/run/connector.crt"}
	outbound := workspace.ForwardingConfig{
		Node:     api,
		CertFile: "/run/api.crt",
		KeyFile:  "/run/api.key",
		Peers: []workspace.ForwardingPeerConfig{{
			ForwardingClientConfig: connectorClient,
			Address:                address,
		}},
	}
	if err := outbound.Validate(false); err != nil {
		t.Fatalf("valid outbound config failed: %v", err)
	}
	if err := outbound.Validate(true); err == nil {
		t.Fatal("holder role accepted config without private listener")
	}

	for _, endpoint := range []string{"connector:19093", "https://10.0.0.12:19093", "8.8.8.8:19093", "0.0.0.0:19093", "10.0.0.12:0"} {
		bad := outbound
		bad.Peers = []workspace.ForwardingPeerConfig{{
			ForwardingClientConfig: outbound.Peers[0].ForwardingClientConfig,
			Address:                endpoint,
		}}
		if bad.Validate(false) == nil {
			t.Errorf("accepted dynamic or non-private endpoint %q", endpoint)
		}
	}

	holder.Peers = []workspace.ForwardingPeerConfig{{
		ForwardingClientConfig: holder.Clients[0],
		Address:                "10.0.0.13:19093",
	}}
	if holder.Validate(true) == nil {
		t.Fatal("accepted duplicate API identity as holder peer")
	}

	dupID := uuid.NewV7()
	addr := netip.MustParseAddrPort("10.0.0.14:19093")
	if _, err := workspace.BuildForwarding(
		uuid.NewV7(),
		tls.Certificate{},
		nil,
		workspace.ForwardingPeer{Node: dupID, Address: addr},
		workspace.ForwardingPeer{Node: dupID, Address: addr},
	); err == nil {
		t.Fatal("BuildForwarding accepted duplicate peer node")
	}
}
