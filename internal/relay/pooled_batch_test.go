// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"bytes"
	"runtime"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	eth "github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/rlp"
)

func TestPooledReplyPreservesOrderExpiryAndFirstSizeOverflow(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"exact_byte_limit", MaxRawTransaction},
		{"later_small_item_would_fit", MaxRawTransaction - 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := protocolNode(t)
			t.Cleanup(n.Close)
			// These ordinary encoding fixtures stay in memory and are never sent.
			tx := func(nonce uint64, data int) *types.Transaction {
				return types.NewTx(&types.LegacyTx{Nonce: nonce, Data: make([]byte, data)})
			}
			// For these large payloads, the number of bytes in the RLP
			// length prefix stays fixed when adjusting the body length.
			probe := tx(1, tc.size-64)
			dataSize := tc.size - (int(probe.Size()) - (tc.size - 64))
			large, other := tx(1, dataSize), tx(2, dataSize)
			if large.Size() != uint64(tc.size) || other.Size() != uint64(tc.size) {
				t.Fatalf("large fixture sizes = %d/%d, want %d", large.Size(), other.Size(), tc.size)
			}
			expired, overflow, small := tx(3, 0), tx(4, MaxRawTransaction-64), tx(5, 0)
			if overflow.Size() <= 8192 || small.Size() >= 8192 {
				t.Fatal("fixtures must straddle the partial case's remaining byte allowance")
			}
			now := time.Now()
			for _, fixture := range []*types.Transaction{large, other, overflow, small, expired} {
				inserted := now
				if fixture == expired {
					// Insert at an earlier clock time *after* the live items.
					inserted = now.Add(-n.cfg.CacheTTL - time.Second)
				}
				if fresh, err := n.cache.add(fixture, inserted); !fresh || err != nil {
					t.Fatalf("cache fixture: fresh=%v err=%v", fresh, err)
				}
			}
			want := []common.Hash{large.Hash(), other.Hash(), large.Hash(), large.Hash(),
				other.Hash(), large.Hash(), other.Hash(), large.Hash()}
			hashes := append([]common.Hash{{31: 255}, expired.Hash()}, want...)
			hashes = append(hashes, overflow.Hash(), small.Hash())
			req := &eth.GetPooledTransactionsPacket{RequestId: 827, GetPooledTransactionsRequest: hashes}
			payload, err := rlp.EncodeToBytes(req)
			if err != nil {
				t.Fatal(err)
			}
			p := &peerSession{queue: make(chan outbound, 1), done: make(chan struct{})}
			if err := n.handle(p, p2p.Msg{Code: eth.GetPooledTransactionsMsg, Size: uint32(len(payload)), Payload: bytes.NewReader(payload)}); err != nil {
				t.Fatal(err)
			}
			out := <-p.queue
			payload, err = rlp.EncodeToBytes(n.outboundData(out))
			if err != nil {
				t.Fatal(err)
			}
			var got eth.PooledTransactionsPacket
			if err := rlp.DecodeBytes(payload, &got); err != nil {
				t.Fatal(err)
			}
			items, err := got.List.Items()
			if err != nil || len(items) != len(want) || got.RequestId != req.RequestId || out.code != eth.PooledTransactionsMsg {
				t.Fatalf("response code=%d id=%d count=%d err=%v", out.code, got.RequestId, len(items), err)
			}
			for i, item := range items {
				if item.Hash() != want[i] {
					t.Fatalf("response did not preserve request order and duplicates at index %d", i)
				}
			}
			if !n.cache.expiry(expired.Hash()).IsZero() {
				t.Fatal("lookup did not remove the requested expired entry")
			}
		})
	}
}

func TestPooledReplyBatchAllocations(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cache := newStore(256, 1<<20, time.Minute)
	hashes := make([]common.Hash, 256)
	for i := range hashes {
		tx := types.NewTx(&types.LegacyTx{Nonce: uint64(i)})
		hashes[i] = tx.Hash()
		if i < 128 {
			if fresh, err := cache.add(tx, now); !fresh || err != nil {
				t.Fatalf("cache fixture: fresh=%v err=%v", fresh, err)
			}
		}
	}
	for _, tc := range []struct {
		hashes         []common.Hash
		hits           int
		maxAllocations float64
	}{
		{hashes, 128, 1},
		{hashes[:1], 1, 1},
		{hashes[128:], 0, 0},
	} {
		allocs := testing.AllocsPerRun(30, func() {
			got := cache.pooledTransactions(tc.hashes, now, 1<<20)
			if len(got) != tc.hits || (tc.hits == 0 && got != nil) {
				t.Fatalf("pooled reply length=%d, want %d (nil when empty)", len(got), tc.hits)
			}
			runtime.KeepAlive(got)
		})
		if allocs > tc.maxAllocations {
			t.Errorf("hits=%d: %.2f reply allocations, want at most %.0f", tc.hits, allocs, tc.maxAllocations)
		}
	}
}

func TestEmptyPooledReplyPreservesWire(t *testing.T) {
	for _, id := range []uint64{0, 1, 0x123456789abcdef, ^uint64(0)} {
		n := loadNode(t, 512, 0, 1)
		request := &eth.GetPooledTransactionsPacket{RequestId: id, GetPooledTransactionsRequest: []common.Hash{{1}, {2}}}
		raw, err := rlp.EncodeToBytes(request)
		if err != nil {
			t.Fatal(err)
		}
		p := &peerSession{queue: make(chan outbound, 1), done: make(chan struct{})}
		if err := n.handle(p, p2p.Msg{Code: eth.GetPooledTransactionsMsg, Size: uint32(len(raw)), Payload: bytes.NewReader(raw)}); err != nil {
			t.Fatal(err)
		}
		out := <-p.queue
		wire, err := rlp.EncodeToBytes(n.outboundData(out))
		if err != nil {
			t.Fatal(err)
		}
		before, err := rlp.EncodeToBytes(pooledResponse{RequestID: id})
		if err != nil || !bytes.Equal(wire, before) {
			t.Fatalf("id=%d: different wire bytes: %x vs %x (err=%v)", id, wire, before, err)
		}
		var packet eth.PooledTransactionsPacket
		if err := rlp.DecodeBytes(wire, &packet); err != nil {
			t.Fatal(err)
		}
		items, err := packet.List.Items()
		if out.code != eth.PooledTransactionsMsg || packet.RequestId != id || err != nil || len(items) != 0 {
			t.Fatalf("code=%d id=%d decoded request=%d length=%d err=%v", out.code, id, packet.RequestId, len(items), err)
		}
	}
}

func TestEmptyPooledReplyAssemblyAllocationBudget(t *testing.T) {
	n := loadNode(t, 512, 0, 1)
	out := outbound{code: eth.PooledTransactionsMsg, data: pooledReply{
		requestID: 0x123456789abcdef, hashes: []common.Hash{{1}, {2}},
	}}
	var wire any // Force the assembled value to survive the timed closure.
	got := testing.AllocsPerRun(100, func() { wire = n.outboundData(out) })
	if empty, ok := wire.(emptyListResponse); !ok || empty.RequestID != 0x123456789abcdef {
		t.Fatal("empty reply must retain only the request ID")
	}
	runtime.KeepAlive(wire)
	if got > 1 {
		t.Fatalf("empty pooled reply assembly allocated %.0f times, want at most 1", got)
	}
}

func BenchmarkPooledReplyAssembly(b *testing.B) {
	for _, tc := range []struct {
		name  string
		count int
		hits  int
	}{
		{"one_hit", 1, 1},
		{"mixed_256", 256, 128},
		{"all_miss_256", 256, 0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			n := loadNode(b, 512, 0, 1)
			hashes := make([]common.Hash, tc.count)
			now := time.Now()
			for i := range hashes {
				tx := types.NewTx(&types.LegacyTx{Nonce: uint64(i)})
				hashes[i] = tx.Hash()
				if i < tc.hits {
					if fresh, err := n.cache.add(tx, now); !fresh || err != nil {
						b.Fatalf("cache fixture: fresh=%v err=%v", fresh, err)
					}
				}
			}
			out := outbound{code: eth.PooledTransactionsMsg, data: pooledReply{requestID: 0x123456789abcdef, hashes: hashes}}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				runtime.KeepAlive(n.outboundData(out))
			}
		})
	}
}
