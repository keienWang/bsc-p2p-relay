// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

func fixtureTx(t testing.TB, chain int64, nonce uint64, typed bool) *types.Transaction {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	to := common.HexToAddress("0x0000000000000000000000000000000000000001")
	var tx *types.Transaction
	if typed {
		tx = types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(chain), Nonce: nonce, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2), Gas: 21000, To: &to, Value: big.NewInt(0)})
	} else {
		tx = types.NewTx(&types.LegacyTx{Nonce: nonce, GasPrice: big.NewInt(1), Gas: 21000, To: &to, Value: big.NewInt(0)})
	}
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(big.NewInt(chain)), key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}
func rawFixture(t testing.TB, tx *types.Transaction) []byte {
	t.Helper()
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func bareNode(t testing.TB) *Node {
	t.Helper()
	chain, err := network("mainnet")
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	return &Node{stats: runtimeStats{identity: testStatsIdentity(t)}, cfg: cfg, chain: chain, cache: newStore(4, 1024*1024, time.Minute), peers: make(map[enode.ID]*peerSession), stop: make(chan struct{})}
}
func addFakePeer(n *Node, receive bool, capacity int) *peerSession {
	p := &peerSession{receiveTx: receive, queue: make(chan outbound, capacity), done: make(chan struct{})}
	n.setPeerLocked(enode.ID{1}, p)
	return p
}

func TestValidateSignedTransactions(t *testing.T) {
	for _, typed := range []bool{false, true} {
		tx := fixtureTx(t, 56, 1, typed)
		got, sender, err := validate(rawFixture(t, tx), big.NewInt(56))
		if err != nil || got.Hash() != tx.Hash() || sender == (common.Address{}) {
			t.Fatalf("validation: %v", err)
		}
	}
}
func TestValidateFixedGasPriceBounds(t *testing.T) {
	key, err := crypto.ToECDSA(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	chainID := big.NewInt(56)
	signer := types.LatestSignerForChainID(chainID)
	to := common.Address{19: 1}
	overflow := new(big.Int).Lsh(big.NewInt(1), 256)
	maximum := new(big.Int).Sub(overflow, big.NewInt(1))
	zero := big.NewInt(0)
	for _, tc := range []struct {
		name         string
		value, price *big.Int
		wantWide     bool
	}{
		{"zero", zero, zero, false},
		{"uint256_max", maximum, maximum, false},
		{"price_overflow", zero, overflow, true},
		{"value_overflow", overflow, zero, true},
	} {
		for _, fixture := range []struct {
			name  string
			inner types.TxData
		}{
			{"legacy", &types.LegacyTx{To: &to, Gas: 21000, Value: tc.value, GasPrice: tc.price}},
			{"access_list", &types.AccessListTx{ChainID: chainID, To: &to, Gas: 21000, Value: tc.value, GasPrice: tc.price}},
		} {
			t.Run(fixture.name+"/"+tc.name, func(t *testing.T) {
				signed, err := types.SignNewTx(key, signer, fixture.inner)
				if err != nil {
					t.Fatal(err)
				}
				got, sender, err := validateWithSigner(rawFixture(t, signed), signer)
				if tc.wantWide {
					if err == nil || err.Error() != "transaction value or fee exceeds uint256" || got != nil || sender != (common.Address{}) {
						t.Fatalf("validate = (%v, %v, %v), want uint256 rejection", got, sender, err)
					}
				} else if err != nil || got == nil || got.Hash() != signed.Hash() || sender != crypto.PubkeyToAddress(key.PublicKey) {
					t.Fatalf("validate = (%v, %v, %v), want the original transaction and sender", got, sender, err)
				}
			})
		}
	}
}

func TestValidateDynamicFeeBoundsAndOrdering(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	chainID := big.NewInt(56)
	signer := types.LatestSignerForChainID(chainID)
	to := common.Address{19: 1}
	overflow := new(big.Int).Lsh(big.NewInt(1), 256)
	maximum := new(big.Int).Sub(overflow, big.NewInt(1))
	zero, one := big.NewInt(0), big.NewInt(1)
	const wide = "transaction value or fee exceeds uint256"
	for _, tc := range []struct {
		name, want      string
		value, fee, tip *big.Int
	}{
		{"equal_at_maximum", "", maximum, maximum, maximum},
		{"equal_at_zero", "", zero, zero, zero},
		{"tip_above_fee", "max priority fee exceeds max fee", zero, zero, one},
		{"value_overflow", wide, overflow, one, one},
		{"fee_overflow", wide, zero, overflow, one},
		{"tip_overflow_precedes_ordering", wide, zero, one, overflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// This signed fixture is decoded locally only; never submitted.
			tx := types.NewTx(&types.DynamicFeeTx{ChainID: chainID, To: &to, Gas: 21000,
				Value: tc.value, GasFeeCap: tc.fee, GasTipCap: tc.tip})
			signed, err := types.SignTx(tx, signer, key)
			if err != nil {
				t.Fatal(err)
			}
			got, sender, err := validate(rawFixture(t, signed), chainID)
			if tc.want != "" {
				if err == nil || err.Error() != tc.want || got != nil || sender != (common.Address{}) {
					t.Fatalf("validate = (%v, %v, %v), want no transaction/sender and error %q", got, sender, err, tc.want)
				}
			} else if err != nil || got == nil || got.Hash() != signed.Hash() || sender != crypto.PubkeyToAddress(key.PublicKey) {
				t.Fatalf("validate = (%v, %v, %v), want the original transaction and recovered sender", got, sender, err)
			}
		})
	}
}

func TestValidateRejectsWrongChainAndMalformed(t *testing.T) {
	for _, raw := range [][]byte{nil, {1, 2, 3}, bytes.Repeat([]byte{0}, MaxRawTransaction+1), rawFixture(t, fixtureTx(t, 97, 1, false))} {
		if _, _, err := validate(raw, big.NewInt(56)); err == nil {
			t.Fatal("accepted invalid transaction")
		}
	}
}
func TestValidateRejectsUnsignedAndUnprotected(t *testing.T) {
	tx := types.NewTransaction(0, common.Address{}, big.NewInt(0), 21000, big.NewInt(1), nil)
	if _, _, err := validate(rawFixture(t, tx), big.NewInt(56)); err == nil {
		t.Fatal("accepted unsigned")
	}
	key, _ := crypto.GenerateKey()
	signed, _ := types.SignTx(tx, types.HomesteadSigner{}, key)
	if _, _, err := validate(rawFixture(t, signed), big.NewInt(56)); err == nil {
		t.Fatal("accepted unprotected")
	}
}
func TestStoreLimitsExpiryAndDedup(t *testing.T) {
	now := time.Now()
	a, b := fixtureTx(t, 56, 1, false), fixtureTx(t, 56, 2, false)
	s := newStore(1, MaxRawTransaction, time.Second)
	if fresh, err := s.add(a, now); !fresh || err != nil {
		t.Fatal(err)
	}
	if fresh, err := s.add(a, now); fresh || err != nil {
		t.Fatal("not idempotent")
	}
	if _, err := s.add(b, now); !errors.Is(err, ErrCacheFull) {
		t.Fatal("count limit")
	}
	if s.get(a.Hash(), now.Add(time.Second)) != nil {
		t.Fatal("expired retained")
	}
	if _, err := s.add(b, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	s = newStore(10, 1, time.Second)
	if _, err := s.add(a, now); !errors.Is(err, ErrCacheFull) {
		t.Fatal("byte limit")
	}
}
func TestSubmitAdmissionAndQueueBounds(t *testing.T) {
	n := bareNode(t)
	raw := rawFixture(t, fixtureTx(t, 56, 0, true))
	if _, err := n.Submit(raw); !errors.Is(err, ErrNoPeers) {
		t.Fatal(err)
	}
	p := addFakePeer(n, true, 1)
	got, err := n.Submit(raw)
	if err != nil || got.QueuedPeers != 1 || got.Stage != "queued" {
		t.Fatalf("%+v %v", got, err)
	}
	again, err := n.Submit(raw)
	if err != nil || !again.Duplicate || again.QueuedPeers != 0 {
		t.Fatalf("dedup: %+v %v", again, err)
	}
	other := rawFixture(t, fixtureTx(t, 56, 1, false))
	if _, err = n.Submit(other); !errors.Is(err, ErrQueuesFull) {
		t.Fatal(err)
	}
	<-p.queue
	if retried, err := n.Submit(other); err != nil || retried.Duplicate || retried.QueuedPeers != 1 {
		t.Fatalf("retry: %+v %v", retried, err)
	}
}
func TestSubmitRespectsDisableBroadcast(t *testing.T) {
	n := bareNode(t)
	addFakePeer(n, false, 10)
	if _, err := n.Submit(rawFixture(t, fixtureTx(t, 56, 0, false))); !errors.Is(err, ErrNoPeers) {
		t.Fatal(err)
	}
}
func TestConcurrentDuplicateSubmission(t *testing.T) {
	n := bareNode(t)
	p := addFakePeer(n, true, 64)
	raw := rawFixture(t, fixtureTx(t, 56, 0, false))
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := n.Submit(raw); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(p.queue) != 1 {
		t.Fatal("duplicate queued more than once")
	}
}
func TestLoopbackOnly(t *testing.T) {
	for _, address := range []string{"127.0.0.1:8787", "[::1]:8787"} {
		if err := LoopbackAddress(address); err != nil {
			t.Fatal(err)
		}
	}
	for _, address := range []string{":8787", "0.0.0.0:8787", "localhost:8787", "192.168.0.1:8787"} {
		if LoopbackAddress(address) == nil {
			t.Fatalf("unsafe bind %s", address)
		}
	}
}
func TestHTTPReadinessAndGuards(t *testing.T) {
	n := bareNode(t)
	h := n.Handler()
	for _, tc := range []struct {
		method, path, body, host, origin, content string
		status                                    int
	}{
		{"GET", "/healthz", "", "localhost", "", "", 200},
		{"GET", "/readyz", "", "127.0.0.1:8787", "", "", 503},
		{"GET", "/healthz", "", "attacker.example", "", "", 403},
		{"POST", "/v1/transactions", "{}", "localhost", "https://attacker.example", "application/json", 403},
		{"POST", "/v1/transactions", "{}", "localhost", "", "text/plain", 415},
		{"POST", "/v1/transactions", "{\"secret\":\"no\"}", "localhost", "", "application/json", 400},
		{"POST", "/v1/transactions", "{} {}", "localhost", "", "application/json", 400},
		{"POST", "/v1/transactions", "{\"raw_tx\":\"0xqq\"}", "localhost", "", "application/json", 400},
		{"DELETE", "/v1/transactions", "", "localhost", "", "", 405},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Host = tc.host
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Content-Type", tc.content)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}
func TestHTTPValidSignedTransaction(t *testing.T) {
	n := bareNode(t)
	addFakePeer(n, true, 64)
	raw := rawFixture(t, fixtureTx(t, 56, 0, false))
	r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/transactions", strings.NewReader(`{"raw_tx":"0x`+hex.EncodeToString(raw)+`"}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	n.Handler().ServeHTTP(w, r)
	if w.Code != 202 || !strings.Contains(w.Body.String(), `"queued_peers":1`) {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestCachedSubmissionRetriesNewPeer(t *testing.T) {
	n := bareNode(t)
	old := addFakePeer(n, true, 1)
	raw := rawFixture(t, fixtureTx(t, 56, 0, false))
	if _, err := n.Submit(raw); err != nil {
		t.Fatal(err)
	}
	close(old.done)
	replacement := addFakePeer(n, true, 1)
	got, err := n.Submit(raw)
	if err != nil || !got.Duplicate || got.QueuedPeers != 1 || len(replacement.queue) != 1 {
		t.Fatalf("retry to new peer: %+v %v", got, err)
	}
}

func TestExpiredCacheDoesNotSuppressRequeue(t *testing.T) {
	n := bareNode(t)
	p := addFakePeer(n, true, 2)
	tx := fixtureTx(t, 56, 0, false)
	raw := rawFixture(t, tx)
	if _, err := n.Submit(raw); err != nil {
		t.Fatal(err)
	}
	// Advance both synchronized expiration records without a wall-clock sleep.
	expired := time.Now().Add(-time.Second)
	setCacheExpiryForTest(t, n.cache, expired, tx.Hash())
	p.recordSent(tx.Hash(), expired)
	got, err := n.Submit(raw)
	if err != nil || got.Duplicate || got.QueuedPeers != 1 || len(p.queue) != 2 {
		t.Fatalf("expired requeue: %+v %v", got, err)
	}
}

// Exercise the public validation-and-sender-recovery path without queueing
// anything or connecting to peers.
func BenchmarkSubmitValidationNoPeers(b *testing.B) {
	chainID, fee, tip := big.NewInt(56), big.NewInt(2), big.NewInt(1)
	to := common.Address{19: 1}
	for _, tc := range []struct {
		name  string
		inner types.TxData
	}{
		{"legacy", &types.LegacyTx{Nonce: 1, GasPrice: tip, Gas: 21000, To: &to}},
		{"access_list", &types.AccessListTx{ChainID: chainID, Nonce: 1, GasPrice: tip, Gas: 21000, To: &to}},
		{"dynamic_fee", &types.DynamicFeeTx{ChainID: chainID, Nonce: 1, GasTipCap: tip, GasFeeCap: fee, Gas: 21000, To: &to}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			n := bareNode(b)
			// Keep baseline and candidate input bytes identical.
			key, err := crypto.ToECDSA(bytes.Repeat([]byte{1}, 32))
			if err != nil {
				b.Fatal(err)
			}
			tx, err := types.SignNewTx(key, n.chain.submitSigner, tc.inner)
			if err != nil {
				b.Fatal(err)
			}
			raw := rawFixture(b, tx)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := n.Submit(raw); err != ErrNoPeers {
					b.Fatalf("validated no-peer rejection: %v", err)
				}
			}
		})
	}
}

func TestSubmitValidationUsesSelectedChain(t *testing.T) {
	mainnet, testnet := bareNode(t), bareNode(t)
	chain, err := network("testnet")
	if err != nil {
		t.Fatal(err)
	}
	testnet.chain = chain
	for _, tc := range []struct {
		name         string
		chainID      int64
		valid, wrong *Node
	}{{"mainnet", 56, mainnet, testnet}, {"testnet", 97, testnet, mainnet}} {
		for _, fixture := range []struct {
			name  string
			typed bool
		}{
			{"legacy", false}, {"dynamic_fee", true},
		} {
			t.Run(tc.name+"/"+fixture.name, func(t *testing.T) {
				t.Parallel()
				tx := fixtureTx(t, tc.chainID, 1, fixture.typed)
				raw := rawFixture(t, tx)
				sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(tc.chainID)), tx)
				if err != nil {
					t.Fatal(err)
				}
				got, err := tc.valid.Submit(raw)
				if !errors.Is(err, ErrNoPeers) || got.Sender != sender || got.Hash != tx.Hash() {
					t.Fatalf("expected validated no-peer result with sender, got %+v, %v", got, err)
				}
				if _, err := tc.wrong.Submit(raw); err == nil || !strings.Contains(err.Error(), "configured chain ID") {
					t.Fatalf("cross-network transaction did not fail validation: %v", err)
				}
			})
		}
	}
}

func validate(raw []byte, chainID *big.Int) (*types.Transaction, common.Address, error) {
	return validateWithSigner(raw, types.LatestSignerForChainID(chainID))
}
