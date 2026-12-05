// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	eth "github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

const maxMessage = 10 * 1024 * 1024
const maxRequestMessage = 2 * 1024 * 1024
const maxPooledRequestHashes = 256
const maxHistoryRequestHashes = 1024
const maxHandshakeMessage = 64 * 1024

var ErrNodeClosed = errors.New("node is closed; create a new node to restart")
var ErrNoPeers = errors.New("no compatible transaction-receiving peer is ready")
var ErrQueuesFull = errors.New("all peer queues are full; retry later")
var ErrAdmissionExpired = errors.New("transaction expired during admission; retry later")

type Config struct {
	Network, ListenAddr              string
	Peers                            []string
	NoDiscovery                      bool
	MaxPeers, CacheCount, CacheBytes int
	CacheTTL                         time.Duration
}

func DefaultConfig() Config {
	return Config{Network: "mainnet", ListenAddr: ":30311", MaxPeers: 20, CacheCount: 1024, CacheBytes: 16 * 1024 * 1024, CacheTTL: 2 * time.Minute}
}

type outbound struct {
	code    uint64
	data    any
	expires time.Time // Zero for protocol responses, fixed cache deadline for transactions.
}

// singleTransaction is still an RLP list. A pointer to the fixed array
// shares one immutable allocation across queues without boxing a slice.
type singleTransaction [1]*types.Transaction

type pooledReply struct {
	requestID uint64
	hashes    []common.Hash
}

// pooledResponse preserves the ETH/68 RLP shape [request ID, transactions]
// without boxing the ID and transaction slice separately.
type pooledResponse struct {
	RequestID    uint64
	Transactions types.Transactions
}

// The zero-length array is always an RLP list, never an empty string.
// Historical replies and pooled misses share this compact wire shape.
type emptyListResponse struct {
	RequestID uint64
	Items     [0]rlp.RawValue
}

// Read and validate each hash without retaining a slice. Block bodies and
// receipts are not stored, so only the request ID is needed by the writer.
type historyHashRequest struct {
	requestID uint64
}

func (q *historyHashRequest) DecodeRLP(s *rlp.Stream) error {
	if _, err := s.List(); err != nil {
		return err
	}
	id, err := s.Uint64()
	if err != nil {
		return err
	}
	if _, err := s.List(); err != nil {
		return err
	}
	var hash common.Hash
	for count := 0; s.MoreDataInList(); count++ {
		if count == maxHistoryRequestHashes {
			return errors.New("too many requested hashes")
		}
		if err := s.ReadBytes(hash[:]); err != nil {
			return err
		}
	}
	if err := s.ListEnd(); err != nil {
		return err
	}
	if err := s.ListEnd(); err != nil {
		return err
	}
	q.requestID = id
	return nil
}

type peerSession struct {
	sentNextSweep   time.Time // Protected by Node.submitMu.
	sentExpiryFloor time.Time // <= every deadline while sent is nonempty; may be stale after a deletion.
	sentExpiryCeil  time.Time // >= every deadline while sent is nonempty; may be stale after a deletion.
	peer            *p2p.Peer
	rw              p2p.MsgReadWriter
	queue           chan outbound
	done            chan struct{}
	receiveTx       bool                      // Set by handshake before registration, immutable while registered.
	sent            map[common.Hash]time.Time // Protected by Node.submitMu; bounded by cache admission + TTL.
}
type Node struct {
	stats           runtimeStats
	submitMu        sync.Mutex
	cfg             Config
	chain           *chainView
	cache           *store
	server          *p2p.Server
	mu              sync.RWMutex
	peers           map[enode.ID]*peerSession
	readyPeers      int // Protected with peers by mu; update via the session helpers.
	stop            chan struct{}
	lifecycleMu     sync.Mutex // Serializes Start, Close, and their terminal state.
	started         bool
	maintenanceDone chan struct{} // Non-nil only after successful Start.
	writes          atomic.Uint64
	writeFailures   atomic.Uint64
}

type Submission struct {
	Hash        common.Hash    `json:"hash"`
	Sender      common.Address `json:"sender"`
	QueuedPeers int            `json:"queued_peers"`
	Duplicate   bool           `json:"duplicate"`
	Stage       string         `json:"stage"`
}
type Health struct {
	Network              string `json:"network"`
	ChainID              string `json:"chain_id"`
	ReadyPeers           int    `json:"ready_peers"`
	ConnectedPeers       int    `json:"connected_peers"`
	CachedTransactions   int    `json:"cached_transactions"`
	CachedBytes          int    `json:"cached_bytes"`
	WrittenMessages      uint64 `json:"written_messages"`
	WriteFailures        uint64 `json:"write_failures"`
	ConfirmationTracking bool   `json:"confirmation_tracking"`
}

type preparedConfig struct {
	genesis      func() *core.Genesis
	peers, boots []*enode.Node
}

// ValidateConfig checks network, cache limits, and peer syntax without
// creating runtime identities or constructing a chain view or Node.
// Listener address syntax is the caller's responsibility.
func ValidateConfig(cfg Config) error {
	_, err := prepareConfig(cfg)
	return err
}

func prepareConfig(cfg Config) (preparedConfig, error) {
	const invalidLimits = "invalid peer or cache limits: "
	switch {
	case cfg.MaxPeers < 1 || cfg.MaxPeers > 200:
		return preparedConfig{}, errors.New(invalidLimits + "--max-peers must be in 1..200")
	case cfg.CacheCount < 1:
		return preparedConfig{}, errors.New(invalidLimits + "--cache-count must be at least 1")
	case cfg.CacheBytes < MaxRawTransaction:
		return preparedConfig{}, fmt.Errorf(invalidLimits+"--cache-bytes must be at least %d", MaxRawTransaction)
	case cfg.CacheTTL <= 0:
		return preparedConfig{}, errors.New(invalidLimits + "--cache-ttl must be positive")
	}
	genesis, err := genesisConstructor(cfg.Network)
	if err != nil {
		return preparedConfig{}, err
	}
	var peers, boots []*enode.Node
	peerPositions := make(map[enode.ID]int)
	for position, url := range cfg.Peers {
		peer, err := enode.Parse(enode.ValidSchemes, url)
		if err != nil {
			// Upstream URL parse errors can include the entire input.
			// Report the position without copying peer details to logs.
			return preparedConfig{}, fmt.Errorf("invalid peer: --peer #%d must be a valid enode:// URL or enr: record", position+1)
		}
		if cfg.NoDiscovery {
			// An identity-only record needs discovery to resolve it. Complete
			// hostname entries are resolved by the static dialer, not here.
			_, hasTCP := peer.TCPEndpoint()
			if !hasTCP && (peer.Hostname() == "" || peer.TCP() == 0) {
				return preparedConfig{}, errors.New("static peer requires a TCP address and nonzero port when discovery is disabled")
			}
		}
		// The upstream static scheduler keeps only the first endpoint for
		// each identity. Reject ambiguous entries rather than silently count
		// an ignored endpoint as an additional configured peer.
		id := peer.ID()
		if first, exists := peerPositions[id]; exists {
			return preparedConfig{}, fmt.Errorf("static peer #%d duplicates the identity of static peer #%d", position+1, first+1)
		}
		peerPositions[id] = position
		peers = append(peers, peer)
	}
	if !cfg.NoDiscovery && cfg.Network == "mainnet" {
		for _, url := range params.MainnetBootnodes {
			peer, err := enode.Parse(enode.ValidSchemes, url)
			if err != nil {
				return preparedConfig{}, err
			}
			boots = append(boots, peer)
		}
	}
	if cfg.Network == "testnet" && len(peers) == 0 {
		return preparedConfig{}, errors.New("testnet requires at least one explicit --peer; no mainnet bootnodes are used")
	}

	return preparedConfig{genesis: genesis, peers: peers, boots: boots}, nil
}

func New(cfg Config) (*Node, error) {
	prepared, err := prepareConfig(cfg)
	if err != nil {
		return nil, err
	}
	chain := chainFromGenesis(prepared.genesis())
	identity, err := newStatsIdentity(cryptorand.Reader)
	if err != nil {
		return nil, err
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		return nil, err
	}
	n := &Node{stats: runtimeStats{identity: identity}, cfg: cfg, chain: chain, cache: newStore(cfg.CacheCount, cfg.CacheBytes, cfg.CacheTTL), peers: make(map[enode.ID]*peerSession), stop: make(chan struct{})}
	n.server = &p2p.Server{Config: p2p.Config{PrivateKey: key, Name: "bsc-p2p-relay/0.1.0", MaxPeers: cfg.MaxPeers, MaxPeersPerIP: 4, MaxPendingPeers: 8, DialRatio: 1, ListenAddr: cfg.ListenAddr, NoDiscovery: cfg.NoDiscovery, DiscoveryV4: !cfg.NoDiscovery, BootstrapNodes: prepared.boots, StaticNodes: prepared.peers, NodeDatabase: "", Protocols: []p2p.Protocol{{Name: "eth", Version: 68, Length: 17, Run: n.runPeer}}}}
	return n, nil
}

// Start starts a single-use node. A closed node or a failed start cannot be
// retried: create a new Node instead. A second Start while running returns an
// error without stopping the existing server.
func (n *Node) Start() error {
	n.lifecycleMu.Lock()
	defer n.lifecycleMu.Unlock()
	select {
	case <-n.stop:
		return ErrNodeClosed
	default:
	}
	if n.started {
		return errors.New("node already running")
	}
	if err := n.server.Start(); err != nil {
		// The upstream server can start background work before returning an
		// error and explicitly does not support reuse after stopping.
		n.closeLocked()
		// On a failed Start, the server's run loop never owns the database
		// cleanup. Stop signals/waits for startup workers and closes the
		// listener, but does not close this failed-start database.
		if local := n.server.LocalNode(); local != nil {
			local.Database().Close()
		}
		return err
	}
	n.started = true
	n.maintenanceDone = make(chan struct{})
	go func() {
		defer close(n.maintenanceDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		n.maintenanceLoop(ticker.C)
	}()
	return nil
}

func (n *Node) maintenanceLoop(ticks <-chan time.Time) {
	for {
		select {
		case _, ok := <-ticks:
			if !ok {
				return
			}
			// A queued tick can win the outer select even after stop closes.
			// Avoid starting another cache and peer sweep during shutdown.
			select {
			case <-n.stop:
				return
			default:
			}
			// A tick can describe an older scheduled instant after a stall.
			// Evaluate expiry at the start of the actual maintenance pass.
			n.prune(time.Now())
		case <-n.stop:
			return
		}
	}
}

// Close is idempotent and terminal, including before Start. It delegates
// transport shutdown, waits for local maintenance, and releases the cache.
func (n *Node) Close() {
	n.lifecycleMu.Lock()
	defer n.lifecycleMu.Unlock()
	n.closeLocked()
}

// closeLocked requires lifecycleMu. Holding it through shutdown also makes
// concurrent Close callers wait for the same completed shutdown.
func (n *Node) closeLocked() {
	select {
	case <-n.stop:
		return
	default:
	}
	close(n.stop)
	n.server.Stop()
	if n.maintenanceDone != nil {
		<-n.maintenanceDone
	}
	// An admission already past its stop check can still touch the cache.
	// Wait for it before dropping storage; later admissions see n.stop.
	n.submitMu.Lock()
	n.cache.release()
	n.submitMu.Unlock()
}
func (n *Node) Enode() string { return n.server.Self().URLv4() }

// setPeerLocked registers a handshaken session. It also tolerates replacement
// of the same ID without counting both sessions. The caller must hold n.mu.
func (n *Node) setPeerLocked(id enode.ID, session *peerSession) {
	if old := n.peers[id]; old != nil && old.receiveTx {
		n.readyPeers--
	}
	n.peers[id] = session
	if session.receiveTx {
		n.readyPeers++
	}
}

// removePeerLocked removes only the exact session that is leaving. A late
// cleanup must not remove or decrement its replacement. The caller holds n.mu.
func (n *Node) removePeerLocked(id enode.ID, session *peerSession) {
	if current := n.peers[id]; current == nil || current != session {
		return
	}
	delete(n.peers, id)
	if session.receiveTx {
		n.readyPeers--
	}
}

func (n *Node) Health() Health {
	n.mu.RLock()
	ready, connected := n.readyPeers, len(n.peers)
	// Shutdown stops new admissions before transport deregisters sessions.
	// Mask the observation, not the raw count used by peer cleanup.
	if ready != 0 {
		select {
		case <-n.stop:
			ready = 0
		default:
		}
	}
	n.mu.RUnlock()
	count, bytes := n.cache.stats()
	return Health{n.cfg.Network, n.chain.chainIDText, ready, connected, count, bytes, n.writes.Load(), n.writeFailures.Load(), false}
}

// Submit reports bounded local queue admission, never peer acceptance/inclusion.
func (n *Node) Submit(raw []byte) (Submission, error) {
	result, err, outcome := n.submit(raw)
	// A panic or unfinished call never reaches this normal-completion recorder.
	n.stats.record(outcome)
	return result, err
}

func (n *Node) submit(raw []byte) (Submission, error, submitOutcome) {
	tx, sender, err := validateWithSigner(raw, n.chain.submitSigner)
	if err != nil {
		return Submission{}, err, submitRejectedValidation
	}
	result := Submission{Hash: tx.Hash(), Sender: sender, Stage: "queued"}
	n.submitMu.Lock()
	defer n.submitMu.Unlock()
	n.mu.RLock()
	defer n.mu.RUnlock()
	// The upstream server can still be removing peers after Close signals
	// stop. Reject before cache/queue work; this does not cancel a call that
	// already passed this admission check.
	select {
	case <-n.stop:
		return result, ErrNodeClosed, submitOther
	default:
	}
	// This is the negotiated receive capability, not queue capacity or a
	// guarantee that the registered session has not begun closing.
	if n.readyPeers == 0 {
		return result, ErrNoPeers, submitRejectedNoPeers
	}
	fresh, expires, err := n.cache.addWithExpiry(tx, time.Now())
	if err != nil {
		outcome := submitOther
		if errors.Is(err, ErrCacheFull) {
			outcome = submitRejectedCacheFull
		}
		return result, err, outcome
	}
	result.Duplicate = !fresh
	now := time.Now()
	// Maintenance may have removed this lifetime since admission. A fresh
	// clock read (and the writer's deadline check) still excludes expired items.
	if expires.IsZero() || !now.Before(expires) {
		return result, ErrAdmissionExpired, submitRejectedAdmissionExpired
	}
	alreadyQueued := 0
	eligible := 0
	var message outbound
	for _, p := range n.peers {
		if !p.receiveTx {
			continue
		}
		select {
		case <-p.done:
			continue
		default:
		}
		// Sweep at most once per second, unless the hard count bound needs
		// space. The target entry is still checked exactly on every access.
		if !now.Before(p.sentNextSweep) {
			p.pruneSent(now)
		}
		if deadline, ok := p.sent[result.Hash]; ok {
			if now.Before(deadline) {
				alreadyQueued++
				continue
			}
			delete(p.sent, result.Hash)
		}
		eligible++
		// Only a new admission needs capacity. A valid duplicate above must
		// not rescan a full map on every call.
		if len(p.sent) >= n.cfg.CacheCount {
			p.pruneSent(now)
		}
		if len(p.sent) >= n.cfg.CacheCount {
			continue
		}
		if message.data == nil {
			message = outbound{code: eth.TransactionsMsg, data: &singleTransaction{tx}, expires: expires}
		}
		select {
		case p.queue <- message:
			p.recordSent(result.Hash, expires)
			result.QueuedPeers++
		default:
		}
	}
	if result.QueuedPeers == 0 {
		result.Stage = "cached"
		if eligible > 0 || alreadyQueued == 0 {
			if fresh {
				n.cache.remove(result.Hash)
			}
			return result, ErrQueuesFull, submitRejectedQueueUnavailable
		}
		result.Duplicate = true
	}
	if fresh {
		return result, nil, submitAcceptedNew
	}
	return result, nil, submitAcceptedCached
}

func (n *Node) handshake(p *peerSession) error {
	local := &n.chain.genesisStatus
	var remote eth.StatusPacket68
	if err := exchange(p, eth.StatusMsg, local, &remote); err != nil {
		return err
	}
	if remote.ProtocolVersion != 68 || remote.NetworkID != local.NetworkID || remote.Genesis != local.Genesis {
		return errors.New("incompatible network, genesis or protocol")
	}
	if remote.TD == nil || remote.TD.BitLen() > 100 {
		return errors.New("invalid total difficulty")
	}
	if err := n.chain.forkFilter(remote.ForkID); err != nil {
		return err
	}
	extension, err := (&eth.UpgradeStatusExtension{DisablePeerTxBroadcast: true}).Encode()
	if err != nil {
		return err
	}
	var upgrade eth.UpgradeStatusPacket
	if err := exchange(p, eth.UpgradeStatusMsg, &eth.UpgradeStatusPacket{Extension: extension}, &upgrade); err != nil {
		return err
	}
	remoteExtension, err := upgrade.GetExtension()
	if err != nil {
		return err
	}
	p.receiveTx = !remoteExtension.DisablePeerTxBroadcast
	return nil
}

func exchange(p *peerSession, code uint64, local, remote any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	results := make(chan error, 2)
	go func() { results <- p2p.Send(p.rw, code, local) }()
	go func() {
		msg, err := p.rw.ReadMsg()
		if err != nil {
			results <- err
			return
		}
		if msg.Size > maxHandshakeMessage {
			results <- errors.New("handshake message too large")
			return
		}
		defer msg.Discard()
		if msg.Code != code {
			results <- fmt.Errorf("expected handshake code %d, got %d", code, msg.Code)
			return
		}
		results <- msg.Decode(remote)
	}()
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			if err != nil {
				return err
			}
		case <-ctx.Done():
			p.peer.Disconnect(p2p.DiscReadTimeout)
			return ctx.Err()
		}
	}
	return nil
}
func (n *Node) runPeer(peer *p2p.Peer, rw p2p.MsgReadWriter) error {
	p := &peerSession{peer: peer, rw: rw}
	if err := n.handshake(p); err != nil {
		return err
	}
	// A failed handshake cannot send or receive application traffic. Reserve
	// the writer queue and lifetime signal only before publishing the session.
	p.queue = make(chan outbound, 64)
	p.done = make(chan struct{})
	n.mu.Lock()
	n.setPeerLocked(peer.ID(), p)
	n.mu.Unlock()
	defer func() {
		close(p.done)
		n.mu.Lock()
		n.removePeerLocked(peer.ID(), p)
		n.mu.Unlock()
	}()
	go n.writer(p)
	for {
		msg, err := rw.ReadMsg()
		if err != nil {
			return err
		}
		if msg.Size > maxMessage {
			return errors.New("peer message exceeds eth 10 MiB limit")
		}
		err = n.handle(p, msg)
		_ = msg.Discard()
		if err != nil {
			return err
		}
	}
}
func (n *Node) writer(p *peerSession) {
	for {
		select {
		case <-p.done:
			return
		case <-n.stop:
			return
		case out := <-p.queue:
			// The outer select may choose a ready queue even when cancellation is
			// already visible. Recheck before encoding/writing that message; this
			// does not cancel work already admitted to the write path.
			select {
			case <-p.done:
				return
			case <-n.stop:
				return
			default:
			}
			if out.code == eth.TransactionsMsg && (out.expires.IsZero() || !time.Now().Before(out.expires)) {
				continue
			}
			if err := p2p.Send(p.rw, out.code, n.outboundData(out)); err != nil {
				n.writeFailures.Add(1)
				p.peer.Disconnect(p2p.DiscNetworkError)
				return
			}
			n.writes.Add(1)
		}
	}
}
func enqueue(p *peerSession, code uint64, value any) error {
	select {
	case p.queue <- outbound{code: code, data: value}:
		return nil
	case <-p.done:
		return errors.New("peer disconnected")
	default:
		return errors.New("peer response queue full")
	}
}

// Empty responses honestly represent data this relay does not possess.
func (n *Node) handle(p *peerSession, msg p2p.Msg) error {
	if (msg.Code == eth.GetBlockHeadersMsg || msg.Code == eth.GetBlockBodiesMsg || msg.Code == eth.GetReceiptsMsg || msg.Code == eth.GetPooledTransactionsMsg) && msg.Size > maxRequestMessage {
		return errors.New("request exceeds 2 MiB decode limit")
	}
	switch msg.Code {
	case eth.GetBlockHeadersMsg:
		var q eth.GetBlockHeadersPacket
		if err := msg.Decode(&q); err != nil {
			return err
		}
		return enqueue(p, eth.BlockHeadersMsg, emptyListResponse{RequestID: q.RequestId})
	case eth.GetBlockBodiesMsg, eth.GetReceiptsMsg:
		var q historyHashRequest
		if err := msg.Decode(&q); err != nil {
			return err
		}
		code := uint64(eth.BlockBodiesMsg)
		if msg.Code == eth.GetReceiptsMsg {
			code = eth.ReceiptsMsg
		}
		return enqueue(p, code, emptyListResponse{RequestID: q.requestID})
	case eth.GetPooledTransactionsMsg:
		var q struct {
			RequestID uint64
			Hashes    []common.Hash
		}
		if err := msg.Decode(&q); err != nil {
			return err
		}
		if len(q.Hashes) > maxPooledRequestHashes {
			return errors.New("too many requested transactions")
		}
		return enqueue(p, eth.PooledTransactionsMsg, pooledReply{requestID: q.RequestID, hashes: q.Hashes})
	case eth.StatusMsg, eth.UpgradeStatusMsg:
		return errors.New("unexpected repeated handshake")
	case eth.NewBlockHashesMsg, eth.TransactionsMsg, eth.BlockHeadersMsg, eth.BlockBodiesMsg, eth.NewBlockMsg, eth.NewPooledTransactionHashesMsg, eth.PooledTransactionsMsg, eth.ReceiptsMsg:
		// No peer payload is cached, acted upon, or represented as verified.
		return nil
	default:
		return fmt.Errorf("unsupported eth/68 message code %d", msg.Code)
	}
}

// Resolve requested transactions only when the writer is ready, so response
// queues do not retain transaction bodies or send entries expired while waiting.
func (n *Node) outboundData(out outbound) any {
	reply, ok := out.data.(pooledReply)
	if !ok {
		return out.data
	}
	txs := n.cache.pooledTransactions(reply.hashes, time.Now(), maxRequestMessage/2)
	if len(txs) == 0 {
		return emptyListResponse{RequestID: reply.requestID}
	}
	return pooledResponse{RequestID: reply.requestID, Transactions: txs}
}

// Periodic maintenance also releases expired per-peer hash metadata while idle.
func (n *Node) prune(now time.Time) {
	n.cache.prune(now)
	n.submitMu.Lock()
	defer n.submitMu.Unlock()
	n.mu.RLock()
	defer n.mu.RUnlock()
	for _, p := range n.peers {
		p.pruneSent(now)
	}
}

// recordSent requires the owning node's submitMu.
func (p *peerSession) recordSent(hash common.Hash, deadline time.Time) {
	if p.sent == nil {
		p.sent = make(map[common.Hash]time.Time)
	}
	if len(p.sent) == 0 {
		p.sentExpiryFloor = deadline
		p.sentExpiryCeil = deadline
	} else {
		if deadline.Before(p.sentExpiryFloor) {
			p.sentExpiryFloor = deadline
		}
		if deadline.After(p.sentExpiryCeil) {
			p.sentExpiryCeil = deadline
		}
	}
	p.sent[hash] = deadline
}

// pruneSent requires the owning node's submitMu.
func (p *peerSession) pruneSent(now time.Time) {
	p.sentNextSweep = now.Add(time.Second)
	if len(p.sent) == 0 || now.Before(p.sentExpiryFloor) {
		return
	}
	if !now.Before(p.sentExpiryCeil) {
		clear(p.sent) // Retain capacity for the next cohort, as with individual deletes.
		p.sentExpiryFloor = time.Time{}
		p.sentExpiryCeil = time.Time{}
		return
	}
	var earliest time.Time
	haveSurvivor := false
	for hash, deadline := range p.sent {
		if !now.Before(deadline) {
			delete(p.sent, hash)
			continue
		}
		if !haveSurvivor || deadline.Before(earliest) {
			earliest = deadline
		}
		haveSurvivor = true
	}
	p.sentExpiryFloor = earliest
	if !haveSurvivor {
		p.sentExpiryCeil = time.Time{} // The retained upper bound may have been stale.
	}
}
