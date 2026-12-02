// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/core/types"
	eth "github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/params"
)

// chainView deliberately advertises genesis, not an unverified peer's head.
// Genesis construction uses only transient memory, never a persistent chain DB.
type chainView struct {
	config       *params.ChainConfig
	genesis      *types.Block
	chainIDText  string       // Immutable display value of the configured chain ID.
	submitSigner types.Signer // Immutable signature recovery policy for this view.
	// Shared by handshakes, read-only (including the status TD pointer).
	genesisStatus eth.StatusPacket68
	forkFilter    forkid.Filter
}

func (c *chainView) Config() *params.ChainConfig  { return c.config }
func (c *chainView) Genesis() *types.Block        { return c.genesis }
func (c *chainView) CurrentHeader() *types.Header { return c.genesis.Header() }
func genesisConstructor(name string) (func() *core.Genesis, error) {
	switch name {
	case "mainnet":
		return core.DefaultBSCGenesisBlock, nil
	case "testnet":
		return core.DefaultChapelGenesisBlock, nil
	default:
		return nil, fmt.Errorf("network must be mainnet or testnet")
	}
}

func chainFromGenesis(g *core.Genesis) *chainView {
	return newChainView(g.Config, g.ToBlock())
}

func network(name string) (*chainView, error) {
	genesis, err := genesisConstructor(name)
	if err != nil {
		return nil, err
	}
	return chainFromGenesis(genesis()), nil
}

// Network configuration is fixed for the lifetime of a chainView. Construct a
// new view when selecting another chain, rather than mutating its config.
func newChainView(config *params.ChainConfig, genesis *types.Block) *chainView {
	chain := &chainView{
		config: config, genesis: genesis, chainIDText: config.ChainID.String(),
		submitSigner: types.LatestSignerForChainID(config.ChainID),
	}
	// The relay never changes its advertised tip or fork schedule. Compute
	// fork IDs and the read-only filter here, not on every connection.
	hash := genesis.Hash()
	chain.genesisStatus = eth.StatusPacket68{
		ProtocolVersion: 68, NetworkID: config.ChainID.Uint64(), TD: big.NewInt(1),
		Head: hash, Genesis: hash, ForkID: forkid.NewIDWithChain(chain),
	}
	chain.forkFilter = forkid.NewStaticFilter(config, genesis)
	return chain
}
