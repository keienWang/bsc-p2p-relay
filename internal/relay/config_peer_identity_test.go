// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

func TestStaticPeersMustHaveDistinctIdentities(t *testing.T) {
	identity := func(suffix string) string {
		t.Helper()
		key, err := crypto.HexToECDSA(strings.Repeat("0", 63) + suffix)
		if err != nil {
			t.Fatal(err)
		}
		return enode.NewV4(&key.PublicKey, nil, 0, 0).URLv4()
	}
	firstID, secondID := identity("1"), identity("2")
	first := firstID + "@127.0.0.1:30311"
	other := secondID + "@127.0.0.1:30311"
	for _, tc := range []struct {
		name        string
		noDiscovery bool
		peers       []string
		wantErr     string
	}{
		{"identical URL", true, []string{first, first}, "static peer #2 duplicates the identity of static peer #1"},
		{"different endpoint", true, []string{first, other, firstID + "@[::1]:30312"}, "static peer #3 duplicates the identity of static peer #1"},
		{"deferred hostname", true, []string{first, firstID + "@relay-fixture.invalid:30313"}, "static peer #2 duplicates the identity of static peer #1"},
		{"discovery incomplete and complete", false, []string{firstID, first}, "static peer #2 duplicates the identity of static peer #1"},
		{"same endpoint different identities", true, []string{first, other}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.NoDiscovery, cfg.Peers = tc.noDiscovery, tc.peers
			got := ValidateConfig(cfg)
			n, startupErr := New(cfg) // Prepare only; do not bind or dial.
			if n != nil {
				t.Cleanup(n.Close)
			}
			if tc.wantErr == "" {
				if got != nil || startupErr != nil || n == nil || len(n.server.StaticNodes) != len(tc.peers) {
					t.Fatalf("ValidateConfig=%v, New=%v; want all distinct peers preserved", got, startupErr)
				}
				return
			}
			if n != nil || fmt.Sprint(got) != tc.wantErr || fmt.Sprint(startupErr) != tc.wantErr {
				t.Fatalf("ValidateConfig=%v; New=%v; want %q without peer URL", got, startupErr, tc.wantErr)
			}
		})
	}
}
