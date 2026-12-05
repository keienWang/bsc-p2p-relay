// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"net"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

func TestValidateConfigAndNewShareChecks(t *testing.T) {
	key, err := crypto.HexToECDSA(strings.Repeat("0", 63) + "1")
	if err != nil {
		t.Fatal(err)
	}
	peer := enode.NewV4(&key.PublicKey, net.IPv4(127, 0, 0, 1), 30311, 30311).URLv4()
	cases := []struct {
		name    string
		change  func(*Config)
		wantErr string
		chainID string
		peers   int
		boots   bool
	}{
		{"default mainnet", func(*Config) {}, "", "56", 0, true},
		{"mainnet without discovery", func(c *Config) { c.NoDiscovery = true }, "", "56", 0, false},
		{"testnet explicit peer", func(c *Config) { c.Network, c.Peers = "testnet", []string{peer} }, "", "97", 1, false},
		{"testnet without peer", func(c *Config) { c.Network = "testnet" }, "testnet requires", "", 0, false},
		{"unknown network", func(c *Config) { c.Network = "invalid" }, "network must be", "", 0, false},
		{"invalid peer after valid one", func(c *Config) { c.Peers = []string{peer, "invalid"} }, "invalid peer:", "", 0, false},
		{"peer ceiling", func(c *Config) { c.MaxPeers = 201 }, "--max-peers must be in 1..200", "", 0, false},
		{"peer floor", func(c *Config) { c.MaxPeers = 0 }, "--max-peers must be in 1..200", "", 0, false},
		{"cache count floor", func(c *Config) { c.CacheCount = 0 }, "--cache-count must be at least 1", "", 0, false},
		{"cache bytes floor", func(c *Config) { c.CacheBytes = MaxRawTransaction - 1 }, "--cache-bytes must be at least 131072", "", 0, false},
		{"zero cache TTL", func(c *Config) { c.CacheTTL = 0 }, "--cache-ttl must be positive", "", 0, false},
		{"negative cache TTL", func(c *Config) { c.CacheTTL = -1 }, "--cache-ttl must be positive", "", 0, false},
		{"minimum limits", func(c *Config) { c.MaxPeers, c.CacheCount, c.CacheBytes, c.CacheTTL = 1, 1, MaxRawTransaction, 1 }, "", "56", 0, true},
		{"peer limit ceiling", func(c *Config) { c.MaxPeers = 200 }, "", "56", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.change(&cfg)
			checked := ValidateConfig(cfg)
			n, err := New(cfg)
			if tc.wantErr != "" {
				if n != nil || checked == nil || err == nil || checked.Error() != err.Error() ||
					!strings.Contains(checked.Error(), tc.wantErr) {
					t.Fatalf("ValidateConfig = %v, New error = %v, want shared diagnostic %q", checked, err, tc.wantErr)
				}
				return
			}
			if checked != nil || err != nil {
				t.Fatalf("ValidateConfig = %v, New error = %v, want successful preparation", checked, err)
			}
			t.Cleanup(n.Close)
			// No node or peer is started. Inspect the resulting runtime wiring.
			if got := n.Health().ChainID; got != tc.chainID {
				t.Errorf("chain ID = %s, want %s", got, tc.chainID)
			}
			if len(n.server.StaticNodes) != tc.peers || (len(n.server.BootstrapNodes) != 0) != tc.boots {
				t.Errorf("configured peers=%d, bootstrap nodes=%d", len(n.server.StaticNodes), len(n.server.BootstrapNodes))
			}
			if tc.peers > 0 && n.server.StaticNodes[0].URLv4() != peer {
				t.Error("startup dropped the explicitly validated peer")
			}
		})
	}
}

func TestInvalidStaticPeerDiagnosticDoesNotEchoInput(t *testing.T) {
	key, err := crypto.HexToECDSA(strings.Repeat("0", 63) + "1")
	if err != nil {
		t.Fatal(err)
	}
	first := enode.NewV4(&key.PublicKey, net.IPv4(127, 0, 0, 1), 30311, 30311).URLv4()
	for _, bad := range []string{"enode://synthetic-private-endpoint@[::", "enr:synthetic-private-endpoint!"} {
		cfg := DefaultConfig()
		cfg.NoDiscovery, cfg.Peers = true, []string{first, bad}
		const want = "invalid peer: --peer #2 must be a valid enode:// URL or enr: record"
		checkErr := ValidateConfig(cfg)
		n, startErr := New(cfg)
		if n != nil {
			n.Close()
		}
		if n != nil || checkErr == nil || startErr == nil || checkErr.Error() != want || startErr.Error() != want {
			t.Fatalf("expected the same indexed, non-echoing diagnostic from offline validation and construction; got %v / %v", checkErr, startErr)
		}
	}
}

func TestNoDiscoveryRequiresStaticPeerDialAddress(t *testing.T) {
	key, err := crypto.HexToECDSA(strings.Repeat("0", 63) + "1")
	if err != nil {
		t.Fatal(err)
	}
	identity := enode.NewV4(&key.PublicKey, nil, 0, 0).URLv4()
	const want = "static peer requires a TCP address and nonzero port when discovery is disabled"
	for _, tc := range []struct {
		name, suffix string
		valid        bool
	}{
		{"identity only", "", false},
		{"missing host", "@:30311", false},
		{"TCP zero but UDP present", "@127.0.0.1:0?discport=30311", false},
		{"IPv4 unspecified", "@0.0.0.0:30311", false},
		{"IPv6 unspecified", "@[::]:30311", false},
		{"IPv4 loopback", "@127.0.0.1:30311?discport=0", true},
		{"IPv6 loopback", "@[::1]:30311", true},
		{"DNS deferred", "@relay-fixture.invalid:30311", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Network, cfg.NoDiscovery, cfg.Peers = "testnet", true, []string{identity + tc.suffix}
			checked := ValidateConfig(cfg)
			n, newErr := New(cfg) // Verify preparation only; never bind or dial.
			if tc.valid {
				if checked != nil || newErr != nil || n == nil {
					t.Fatalf("ValidateConfig = %v; New = %v", checked, newErr)
				}
				n.Close()
				return
			}
			if n != nil {
				n.Close()
			}
			if checked == nil || newErr == nil || checked.Error() != newErr.Error() ||
				!strings.Contains(checked.Error(), want) {
				t.Fatalf("ValidateConfig = %v; New = %v; want shared %q", checked, newErr, want)
			}
		})
	}
	cfg := DefaultConfig()
	cfg.Peers = []string{identity}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("discovery-enabled identity resolution should remain allowed: %v", err)
	}
}
