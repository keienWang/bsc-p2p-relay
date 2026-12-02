// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"bytes"
	"io"
	"testing"

	eth "github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/rlp"
)

func BenchmarkEmptyHistoryReply(b *testing.B) {
	query := &eth.GetBlockHeadersPacket{RequestId: 0x123456789abcdef, GetBlockHeadersRequest: &eth.GetBlockHeadersRequest{
		Origin: eth.HashOrNumber{Number: 1}, Amount: 1,
	}}
	raw, err := rlp.EncodeToBytes(query)
	if err != nil {
		b.Fatal(err)
	}
	n := &Node{}
	p := &peerSession{queue: make(chan outbound, 1), done: make(chan struct{})}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := n.handle(p, p2p.Msg{Code: eth.GetBlockHeadersMsg, Size: uint32(len(raw)), Payload: bytes.NewReader(raw)}); err != nil {
			b.Fatal(err)
		}
		out := <-p.queue
		if err := rlp.Encode(io.Discard, n.outboundData(out)); err != nil {
			b.Fatal(err)
		}
	}
}
