// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"bytes"
	"fmt"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	eth "github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
	"io"
	"testing"
	"time"
)

type captureRW struct{ codes chan uint64 }

func (rw *captureRW) ReadMsg() (p2p.Msg, error)  { return p2p.Msg{}, io.EOF }
func (rw *captureRW) WriteMsg(msg p2p.Msg) error { _ = msg.Discard(); rw.codes <- msg.Code; return nil }

func TestWriterDoesNotWriteQueuedControlAfterStop(t *testing.T) {
	for _, target := range []string{"peer", "node"} {
		t.Run(target, func(t *testing.T) {
			// Repeated ready-queue/cancellation choices exercise either branch of
			// the select without sleeps, messages on a wire, or timing assumptions.
			n := bareNode(t)
			if target == "node" {
				close(n.stop)
			}
			for range 64 {
				rw := &captureRW{codes: make(chan uint64, 1)}
				p := &peerSession{rw: rw, queue: make(chan outbound, 1), done: make(chan struct{})}
				p.queue <- outbound{code: eth.BlockHeadersMsg, data: []any{uint64(7), []uint64{}}}
				if target == "peer" {
					close(p.done)
				}
				n.writer(p)
				select {
				case code := <-rw.codes:
					t.Fatalf("shutdown writer emitted queued control code %d", code)
				default:
				}
			}
			if n.writes.Load() != 0 || n.writeFailures.Load() != 0 {
				t.Fatal("shutdown writer recorded transport activity")
			}
		})
	}
}

func TestWriterDropsExpiredTransactions(t *testing.T) {
	n := bareNode(t)
	rw := &captureRW{codes: make(chan uint64, 2)}
	p := &peerSession{rw: rw, queue: make(chan outbound, 3), done: make(chan struct{})}
	defer close(p.done)
	p.queue <- outbound{code: eth.TransactionsMsg, data: types.Transactions{fixtureTx(t, 56, 0, false)}, expires: time.Now().Add(-time.Second)}
	p.queue <- outbound{code: eth.TransactionsMsg, data: types.Transactions{fixtureTx(t, 56, 1, false)}}
	p.queue <- outbound{code: eth.BlockHeadersMsg, data: []any{uint64(7), []uint64{}}}
	go n.writer(p)
	select {
	case code := <-rw.codes:
		if code != eth.BlockHeadersMsg {
			t.Fatalf("expired transaction emitted: %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("writer failed to drain control message")
	}
	select {
	case code := <-rw.codes:
		t.Fatalf("unexpected write: %d", code)
	default:
	}
}
func TestLargeDiscardedBlockIsNotDecoded(t *testing.T) {
	n := bareNode(t)
	msg := p2p.Msg{Code: eth.NewBlockMsg, Size: 3 * 1024 * 1024, Payload: nil}
	if err := n.handle(&peerSession{}, msg); err != nil {
		t.Fatal("legal large block must be discarded, not reject peer", err)
	}
	msg.Code = eth.GetBlockHeadersMsg
	if err := n.handle(&peerSession{}, msg); err == nil {
		t.Fatal("large request must be rejected before decoding")
	}
}

func TestPooledReplyRechecksCacheAtWrite(t *testing.T) {
	n := bareNode(t)
	tx := fixtureTx(t, 56, 0, false)
	if _, err := n.cache.add(tx, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := outbound{code: eth.PooledTransactionsMsg, data: pooledReply{requestID: 99, hashes: []common.Hash{tx.Hash()}}}
	n.cache.remove(tx.Hash())
	raw, err := rlp.EncodeToBytes(n.outboundData(out))
	if err != nil {
		t.Fatal(err)
	}
	var got eth.PooledTransactionsPacket
	if err := rlp.DecodeBytes(raw, &got); err != nil {
		t.Fatal(err)
	}
	items, err := got.List.Items()
	if err != nil || len(items) != 0 || got.RequestId != 99 {
		t.Fatalf("expired pooled response: %d %d %v", got.RequestId, len(items), err)
	}
}

func TestAdmissionSharesImmutablePayloadAcrossPeerQueues(t *testing.T) {
	n := bareNode(t)
	peers := make([]*peerSession, 4)
	for i := range peers {
		p := &peerSession{receiveTx: true, queue: make(chan outbound, 1), done: make(chan struct{})}
		n.setPeerLocked(enode.ID{byte(i + 1)}, p)
		peers[i] = p
	}
	tx := fixtureTx(t, 56, 1, true)
	result, err := n.Submit(rawFixture(t, tx))
	if err != nil || result.QueuedPeers != len(peers) {
		t.Fatalf("submit = %+v, %v", result, err)
	}
	first := <-peers[0].queue
	want := first.data.(*singleTransaction)
	if first.code != eth.TransactionsMsg || first.expires.IsZero() || len(want) != 1 || want[0].Hash() != tx.Hash() {
		t.Fatalf("first queue item did not preserve transaction or expiry: %+v", first)
	}
	for _, p := range peers[1:] {
		out := <-p.queue
		list := out.data.(*singleTransaction)
		if out.code != first.code || out.expires != first.expires || len(list) != 1 || list != want {
			t.Fatal("one admission must share the same immutable payload and expiry across peer queues")
		}
	}
}

func TestSingleTransactionMatchesBroadcastWire(t *testing.T) {
	for _, tc := range []struct {
		name  string
		typed bool
	}{
		{"legacy", false},
		{"typed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := bareNode(t)
			p := &peerSession{receiveTx: true, queue: make(chan outbound, 1), done: make(chan struct{})}
			n.setPeerLocked(enode.ID{1}, p)
			tx := fixtureTx(t, 56, 1, tc.typed)
			if res, err := n.Submit(rawFixture(t, tx)); err != nil || res.QueuedPeers != 1 {
				t.Fatalf("submit = %+v, %v", res, err)
			}
			out := <-p.queue
			if out.code != eth.TransactionsMsg {
				t.Fatalf("message code = %d", out.code)
			}
			got, err := rlp.EncodeToBytes(n.outboundData(out))
			if err != nil {
				t.Fatal(err)
			}
			want, err := rlp.EncodeToBytes(types.Transactions{tx})
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("broadcast wire changed: got %x, want %x, err %v", got, want, err)
			}
			var packet eth.TransactionsPacket
			if err := rlp.DecodeBytes(got, &packet); err != nil {
				t.Fatal(err)
			}
			decoded, err := packet.RawList.Items()
			if err != nil || len(decoded) != 1 || decoded[0].Hash() != tx.Hash() {
				t.Fatalf("official ETH packet decode: len=%d, err=%v", len(decoded), err)
			}
		})
	}
}

func BenchmarkAdmissionFanout(b *testing.B) {
	for _, count := range []int{1, 20} {
		b.Run(fmt.Sprintf("peers-%d", count), func(b *testing.B) {
			chain, err := network("mainnet")
			if err != nil {
				b.Fatal(err)
			}
			n := &Node{cfg: DefaultConfig(), chain: chain, cache: newStore(4, MaxRawTransaction, time.Hour), peers: make(map[enode.ID]*peerSession), stop: make(chan struct{})}
			peers := make([]*peerSession, count)
			for i := range peers {
				p := &peerSession{receiveTx: true, queue: make(chan outbound, 1), done: make(chan struct{})}
				n.setPeerLocked(enode.ID{byte(i + 1)}, p)
				peers[i] = p
			}
			txs, raws := loadFixtures(b, 1)
			raw, hash := raws[0], txs[0].Hash()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				result, err := n.Submit(raw)
				if err != nil || result.QueuedPeers != count {
					b.Fatalf("submit = %+v, %v", result, err)
				}
				for _, p := range peers {
					<-p.queue
					delete(p.sent, hash)
				}
			}
		})
	}
}
