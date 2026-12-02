// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"bytes"
	"fmt"
	"io"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/forkid"
	eth "github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
)

type profileTransport struct {
	status, upgrade []byte
	read            int
	record          func(p2p.Msg) error
}

func (p *profileTransport) ReadMsg() (p2p.Msg, error) {
	p.read++
	switch p.read {
	case 1:
		return p2p.Msg{Code: eth.StatusMsg, Size: uint32(len(p.status)), Payload: bytes.NewReader(p.status)}, nil
	case 2:
		return p2p.Msg{Code: eth.UpgradeStatusMsg, Size: uint32(len(p.upgrade)), Payload: bytes.NewReader(p.upgrade)}, nil
	default:
		return p2p.Msg{}, io.EOF
	}
}

func (p *profileTransport) WriteMsg(msg p2p.Msg) error {
	if p.record != nil {
		return p.record(msg)
	}
	_, err := io.Copy(io.Discard, msg.Payload)
	return err
}

func profileFixture(t testing.TB, chain *chainView, wrongFork bool) ([]byte, []byte) {
	t.Helper()
	hash := chain.genesis.Hash()
	id := forkid.NewIDWithChain(chain)
	if wrongFork {
		id.Hash[0] ^= 0xff
		if forkid.NewStaticFilter(chain.config, chain.genesis)(id) == nil {
			t.Fatal("fixture must be incompatible with the upstream filter")
		}
	}
	status, err := rlp.EncodeToBytes(&eth.StatusPacket68{
		ProtocolVersion: 68, NetworkID: chain.config.ChainID.Uint64(), TD: big.NewInt(1),
		Head: hash, Genesis: hash, ForkID: id,
	})
	if err != nil {
		t.Fatal(err)
	}
	extension, err := (&eth.UpgradeStatusExtension{DisablePeerTxBroadcast: true}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	upgrade, err := rlp.EncodeToBytes(&eth.UpgradeStatusPacket{Extension: extension})
	if err != nil {
		t.Fatal(err)
	}
	return status, upgrade
}

func TestParallelGenesisHandshakeProfiles(t *testing.T) {
	for _, name := range []string{"mainnet", "testnet"} {
		t.Run(name, func(t *testing.T) {
			chain, err := network(name)
			if err != nil {
				t.Fatal(err)
			}
			n := &Node{chain: chain}
			status, upgrade := profileFixture(t, chain, false)
			wrongStatus, _ := profileFixture(t, chain, true)
			for i := 0; i < 12; i++ {
				t.Run("", func(t *testing.T) {
					t.Parallel()
					inbound := status
					wrong := i%3 == 0
					if wrong {
						inbound = wrongStatus
					}
					var writes int
					rw := &profileTransport{status: inbound, upgrade: upgrade}
					if !wrong {
						rw.record = func(msg p2p.Msg) error {
							writes++
							want := status
							if msg.Code == eth.UpgradeStatusMsg {
								want = upgrade
							}
							got, err := io.ReadAll(msg.Payload)
							if err == nil && !bytes.Equal(got, want) {
								return fmt.Errorf("message %d: got %x, want %x", msg.Code, got, want)
							}
							return err
						}
					}
					p := &peerSession{rw: rw}
					err := n.handshake(p)
					// On an error the local write can still be finishing; only
					// read its counters after both exchanges succeeded.
					if wrong {
						if err != forkid.ErrLocalIncompatibleOrStale {
							t.Errorf("wrong fork got %v; want rejection", err)
						}
						return
					}
					if err != nil {
						t.Fatalf("valid handshake failed: %v", err)
					}
					if writes != 2 || p.receiveTx {
						t.Errorf("valid handshake: writes=%d receive=%t", writes, p.receiveTx)
					}
				})
			}
		})
	}
}

func BenchmarkGenesisHandshake(b *testing.B) {
	chain, err := network("mainnet")
	if err != nil {
		b.Fatal(err)
	}
	status, upgrade := profileFixture(b, chain, false)
	n := &Node{chain: chain}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p := &peerSession{rw: &profileTransport{status: status, upgrade: upgrade}}
		if err := n.handshake(p); err != nil {
			b.Fatal(err)
		}
	}
}

func TestIncompatiblePeerNeverRegisters(t *testing.T) {
	chain, err := network("mainnet")
	if err != nil {
		t.Fatal(err)
	}
	status, _ := profileFixture(t, chain, true)
	n := &Node{chain: chain, peers: make(map[enode.ID]*peerSession)}
	peer := p2p.NewPeer(enode.ID{1}, "incompatible-fork-fixture", nil)
	if err := n.runPeer(peer, &profileTransport{status: status}); err != forkid.ErrLocalIncompatibleOrStale {
		t.Fatalf("incompatible peer: got %v", err)
	}
	if len(n.peers) != 0 || n.readyPeers != 0 || n.writes.Load() != 0 {
		t.Fatal("failed handshake registered or started the session writer")
	}
}

func BenchmarkIncompatiblePeerSession(b *testing.B) {
	chain, err := network("mainnet")
	if err != nil {
		b.Fatal(err)
	}
	status, _ := profileFixture(b, chain, true)
	n := &Node{chain: chain, peers: make(map[enode.ID]*peerSession)}
	peer := p2p.NewPeer(enode.ID{1}, "incompatible-fork-fixture", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := n.runPeer(peer, &profileTransport{status: status}); err != forkid.ErrLocalIncompatibleOrStale {
			b.Fatalf("incompatible peer: got %v", err)
		}
	}
}
