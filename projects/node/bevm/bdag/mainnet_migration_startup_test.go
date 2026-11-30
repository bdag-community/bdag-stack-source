package bdag

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	ethcore "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	ethparams "github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

func TestMainnetDAOStartupNeverSilentlyRewindsPairedHistory(t *testing.T) {
	for _, beforeFloor := range []bool{true, false} {
		t.Run(map[bool]string{true: "before floor installs without rewind", false: "late incompatible profile stops without writes"}[beforeFloor], func(t *testing.T) {
			config := *ethparams.AllEthashProtocolChanges
			config.ChainID = big.NewInt(1404)
			genesis := &ethcore.Genesis{Config: &config, GasLimit: 45_000_000}
			db := rawdb.NewMemoryDatabase()
			t.Cleanup(func() { db.Close() })
			engine := ethash.NewFaker()
			chain, err := ethcore.NewBlockChain(db, nil, genesis, nil, engine, vm.Config{}, nil)
			require.NoError(t, err)
			_, blocks, _ := ethcore.GenerateChainWithGenesis(genesis, engine, 5, nil)
			_, err = chain.InsertChain(blocks)
			require.NoError(t, err)
			chain.Stop()
			oldHead := rawdb.ReadHeadBlockHash(db)
			oldHeader := rawdb.ReadHeadHeaderHash(db)
			oldConfig := rawdb.ReadChainConfig(db, genesis.ToBlock().Hash())
			future := config
			floor := uint64(2)
			if beforeFloor {
				floor = 10
			}
			future.BdagMainnetDAO = &ethparams.BDAGMainnetDAOConfig{Version: 1, ArtifactSHA256: common.HexToHash("0x1234"), SignalStartLayer: 30000000, ActivationDelayLayers: 2000, EarliestEVMBlock: floor,
				ReleaseDistributedAt: 1800000000, NoticePublishedAt: 1803024000, NotBeforeTimestamp: 1803628800, LegacyGenesisTime: 1770760980}
			newGenesis := *genesis
			newGenesis.Config = &future
			opened, err := ethcore.NewBlockChain(db, nil, &newGenesis, nil, engine, vm.Config{}, nil)
			if opened != nil {
				t.Cleanup(opened.Stop)
			}
			if beforeFloor {
				require.NoError(t, err)
				require.NotNil(t, opened)
			} else {
				require.ErrorContains(t, err, "automatic rewind is disabled")
				require.Nil(t, opened)
				require.Equal(t, oldConfig, rawdb.ReadChainConfig(db, genesis.ToBlock().Hash()))
			}
			require.Equal(t, oldHead, rawdb.ReadHeadBlockHash(db))
			require.Equal(t, oldHeader, rawdb.ReadHeadHeaderHash(db))
		})
	}
}

// These are recoverable conditions for a standalone EVM. Repairing just the
// EVM during adoption would invalidate its pairing with the stored native tip.
func TestMainnetDAOFirstLateAdoptionPreservesIncompletePair(t *testing.T) {
	for _, damage := range []string{"missing head body", "missing head trie", "missing canonical head", "ancients ahead of snap head", "missing canonical genesis", "missing genesis header", "missing genesis trie", "missing chain config"} {
		t.Run(damage, func(t *testing.T) {
			legacy := *ethparams.AllEthashProtocolChanges
			legacy.ChainID = big.NewInt(1404)
			genesis := &ethcore.Genesis{Config: &legacy, GasLimit: 45_000_000, Alloc: ethcore.GenesisAlloc{common.HexToAddress("0x1234"): {Balance: big.NewInt(100)}}}
			// A real freezer exercises geth's independent full-head and snap-head
			// checks without mocking its ancient count or its rewind path.
			db, err := rawdb.NewDatabaseWithFreezer(rawdb.NewMemoryDatabase(), t.TempDir(), "", false)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })
			engine := ethash.NewFaker()
			chain, err := ethcore.NewBlockChain(db, nil, genesis, nil, engine, vm.Config{}, nil)
			require.NoError(t, err)
			generated, blocks, receipts := ethcore.GenerateChainWithGenesis(genesis, engine, 5, nil)
			t.Cleanup(func() { generated.Close() })
			_, err = chain.InsertChain(blocks)
			require.NoError(t, err)
			head := chain.CurrentBlock()
			chain.Stop()
			genesisBlock := genesis.ToBlock()
			genesisHash := genesisBlock.Hash()
			height := head.Number.Uint64()
			switch damage {
			case "missing head body":
				rawdb.DeleteBody(db, head.Hash(), height)
			case "missing head trie":
				require.NotEqual(t, genesisBlock.Root(), head.Root)
				require.True(t, rawdb.HasLegacyTrieNode(db, head.Root))
				rawdb.DeleteLegacyTrieNode(db, head.Root)
			case "missing canonical head":
				rawdb.DeleteCanonicalHash(db, height)
			case "ancients ahead of snap head":
				frozenBlocks := append([]*types.Block{genesisBlock}, blocks[:3]...)
				frozenReceipts := append([]types.Receipts{nil}, receipts[:3]...)
				_, err = rawdb.WriteAncientBlocks(db, frozenBlocks, frozenReceipts, genesisBlock.Difficulty())
				require.NoError(t, err)
				rawdb.WriteHeadFastBlockHash(db, blocks[0].Hash())
			case "missing canonical genesis":
				rawdb.DeleteCanonicalHash(db, 0)
			case "missing genesis header":
				rawdb.DeleteHeader(db, genesisHash, 0)
			case "missing genesis trie":
				require.True(t, rawdb.HasLegacyTrieNode(db, genesisBlock.Root()))
				rawdb.DeleteLegacyTrieNode(db, genesisBlock.Root())
			case "missing chain config":
				require.NoError(t, db.Delete(append([]byte("ethereum-config-"), genesisHash.Bytes()...)))
			}
			headPointers := func() []common.Hash {
				return []common.Hash{rawdb.ReadHeadBlockHash(db), rawdb.ReadHeadHeaderHash(db), rawdb.ReadHeadFastBlockHash(db), rawdb.ReadCanonicalHash(db, 0), rawdb.ReadCanonicalHash(db, height)}
			}
			pointers := headPointers()
			oldConfig := rawdb.ReadChainConfig(db, genesisHash)
			frozen, err := db.Ancients()
			require.NoError(t, err)
			future := legacy
			future.BdagMainnetDAO = &ethparams.BDAGMainnetDAOConfig{Version: 1, ArtifactSHA256: common.HexToHash("0x1234"), SignalStartLayer: 30000000, ActivationDelayLayers: 2000, EarliestEVMBlock: 2, LegacyGenesisTime: 1770760980}
			next := *genesis
			next.Config = &future
			proof := &ethcore.MainnetDAOAdoptionProof{NativeLayer: 30200000, EVMHash: head.Hash(), EVMRoot: head.Root, EVMNumber: height, VerifyNoLockIn: func(*ethparams.BDAGMainnetDAOConfig) error { return nil }}
			opened, err := ethcore.NewBlockChain(db, nil, &next, &ethcore.ChainOverrides{MainnetDAOAdoptionProof: proof}, engine, vm.Config{}, nil)
			if opened != nil {
				t.Cleanup(opened.Stop)
			}
			require.Error(t, err)
			require.Nil(t, opened)
			require.Equal(t, pointers, headPointers())
			require.Equal(t, oldConfig, rawdb.ReadChainConfig(db, genesisHash))
			remaining, err := db.Ancients()
			require.NoError(t, err)
			require.Equal(t, frozen, remaining)
		})
	}
}

func TestMainnetDAOLateAdoptionRequiresExactPreActivationPair(t *testing.T) {
	for _, name := range []string{"valid pair", "different EVM hash", "different EVM root", "different EVM number", "at native anchor", "late valid proof", "late ambiguous history", "late mismatched EVM pair", "missing proof"} {
		t.Run(name, func(t *testing.T) {
			config := *ethparams.AllEthashProtocolChanges
			config.ChainID = big.NewInt(1404)
			genesis := &ethcore.Genesis{Config: &config, GasLimit: 45_000_000}
			db := rawdb.NewMemoryDatabase()
			t.Cleanup(func() { db.Close() })
			engine := ethash.NewFaker()
			chain, err := ethcore.NewBlockChain(db, nil, genesis, nil, engine, vm.Config{}, nil)
			require.NoError(t, err)
			_, blocks, _ := ethcore.GenerateChainWithGenesis(genesis, engine, 5, nil)
			_, err = chain.InsertChain(blocks)
			require.NoError(t, err)
			head := chain.CurrentBlock()
			chain.Stop()
			oldHead := rawdb.ReadHeadBlockHash(db)
			oldConfig := rawdb.ReadChainConfig(db, genesis.ToBlock().Hash())
			future := config
			future.BdagMainnetDAO = &ethparams.BDAGMainnetDAOConfig{Version: 1, ArtifactSHA256: common.HexToHash("0x1234"), SignalStartLayer: 30000000, ActivationDelayLayers: 2000, EarliestEVMBlock: 2, LegacyGenesisTime: 1770760980}
			next := *genesis
			next.Config = &future
			proof := &ethcore.MainnetDAOAdoptionProof{NativeLayer: 30000000, EVMHash: head.Hash(), EVMRoot: head.Root, EVMNumber: head.Number.Uint64()}
			verified := false
			switch name {
			case "late valid proof", "late ambiguous history", "late mismatched EVM pair":
				proof.NativeLayer = 30200000
				proof.VerifyNoLockIn = func(g *ethparams.BDAGMainnetDAOConfig) error {
					verified = true
					require.Equal(t, *future.BdagMainnetDAO, *g)
					if name == "late ambiguous history" {
						return errors.New("inconclusive native history")
					}
					return nil
				}
				if name == "late mismatched EVM pair" {
					proof.EVMRoot = common.HexToHash("0x1234")
				}
			case "different EVM hash":
				proof.EVMHash = common.HexToHash("0x1234")
			case "different EVM root":
				proof.EVMRoot = common.HexToHash("0x1234")
			case "different EVM number":
				proof.EVMNumber++
			case "at native anchor":
				proof.NativeLayer = 30000000 + 99999 + 2000
			case "missing proof":
				proof = nil
			}
			opened, err := ethcore.NewBlockChain(db, nil, &next, &ethcore.ChainOverrides{MainnetDAOAdoptionProof: proof}, engine, vm.Config{}, nil)
			if opened != nil {
				t.Cleanup(opened.Stop)
			}
			require.Equal(t, name == "late valid proof" || name == "late ambiguous history", verified)
			if name == "valid pair" || name == "late valid proof" {
				require.NoError(t, err)
				require.NotNil(t, opened)
				require.Equal(t, future.BdagMainnetDAO, rawdb.ReadChainConfig(db, genesis.ToBlock().Hash()).BdagMainnetDAO)
			} else {
				require.ErrorContains(t, err, "automatic rewind is disabled")
				require.Nil(t, opened)
				require.Equal(t, oldConfig, rawdb.ReadChainConfig(db, genesis.ToBlock().Hash()))
			}
			require.Equal(t, oldHead, rawdb.ReadHeadBlockHash(db))
		})
	}
}
