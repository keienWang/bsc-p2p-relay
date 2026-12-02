// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	eth "github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/rlp"
)

func encodeHistoryRequest(t testing.TB, value any) []byte {
	t.Helper()
	raw, err := rlp.EncodeToBytes(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestHistoryHashRequests(t *testing.T) {
	const id = uint64(0x123456789abcdef)
	n := &Node{}
	for _, codes := range [][2]uint64{{eth.GetBlockBodiesMsg, eth.BlockBodiesMsg}, {eth.GetReceiptsMsg, eth.ReceiptsMsg}} {
		for _, tc := range []struct {
			name  string
			query any
			ok    bool
		}{
			{"empty", []any{id, []common.Hash{}}, true},
			{"one", []any{id, []common.Hash{{1}}}, true},
			{"limit", []any{id, make([]common.Hash, 1024)}, true},
			{"above_limit", []any{id, make([]common.Hash, 1025)}, false},
			{"short_item", []any{id, [][31]byte{{1}}}, false},
			{"non_list_item", []any{id, id}, false},
			{"extra_field", []any{id, []common.Hash{{1}}, id}, false},
		} {
			t.Run(fmt.Sprintf("code_%x/%s", codes[0], tc.name), func(t *testing.T) {
				raw := encodeHistoryRequest(t, tc.query)
				p := &peerSession{queue: make(chan outbound, 1), done: make(chan struct{})}
				err := n.handle(p, p2p.Msg{Code: codes[0], Size: uint32(len(raw)), Payload: bytes.NewReader(raw)})
				if !tc.ok {
					if err == nil || len(p.queue) != 0 {
						t.Fatalf("invalid request returned err=%v and queued %d replies", err, len(p.queue))
					}
					return
				}
				if err != nil || len(p.queue) != 1 {
					t.Fatalf("valid request returned err=%v and queued %d replies", err, len(p.queue))
				}
				reply := <-p.queue
				got := encodeHistoryRequest(t, n.outboundData(reply))
				want := encodeHistoryRequest(t, []any{id, []rlp.RawValue{}})
				if reply.code != codes[1] || !bytes.Equal(got, want) {
					t.Fatalf("code=%x, bytes=%x; want code=%x, bytes=%x", reply.code, got, codes[1], want)
				}
			})
		}
	}
}

// Measure request decoding and one local queue write. No peer traffic, cache
// changes, historical data or response encoding is involved.
func BenchmarkHistoryHashRequest(b *testing.B) {
	for _, count := range []int{1, 128, 1024} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			query := eth.GetBlockBodiesPacket{RequestId: 117, GetBlockBodiesRequest: make(eth.GetBlockBodiesRequest, count)}
			raw := encodeHistoryRequest(b, query)
			n := &Node{}
			p := &peerSession{queue: make(chan outbound, 1), done: make(chan struct{})}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				msg := p2p.Msg{Code: eth.GetBlockBodiesMsg, Size: uint32(len(raw)), Payload: bytes.NewReader(raw)}
				if err := n.handle(p, msg); err != nil {
					b.Fatal(err)
				}
				<-p.queue
			}
		})
	}
}
