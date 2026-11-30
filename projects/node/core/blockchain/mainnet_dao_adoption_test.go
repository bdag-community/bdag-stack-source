package blockchain

import (
	"bytes"
	"math/big"
	"testing"
	"time"

	"github.com/BlockdagNetworkLabs/bdag/core/merkle"
	"github.com/BlockdagNetworkLabs/bdag/core/types"
	"github.com/BlockdagNetworkLabs/bdag/core/types/pow"
	"github.com/BlockdagNetworkLabs/bdag/database/rawdb"
	"github.com/BlockdagNetworkLabs/bdag/upgrades"

	evmparams "github.com/BlockdagNetworkLabs/bdag/bevm/params"
	blockdag "github.com/BlockdagNetworkLabs/bdag/blockdag"
	"github.com/BlockdagNetworkLabs/bdag/params"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestMainnetDAOAdoptionProofReadsStoredNativeTip(t *testing.T) {
	previous := params.ActiveNetParams
	params.ActiveNetParams = &params.MainNetParam
	t.Cleanup(func() { params.ActiveNetParams = previous })
	f := newLocalRecoveryFixture(t)
	require.Nil(t, f.bc.mainnetDAOAdoptionProof(), "genesis alone is not a paired adoption proof")
	data := rollbackTestBlockData{hash: common.BigToHash(big.NewInt(99)), parents: []*common.Hash{f.genesis.GetHash()}, mainParent: f.genesis.GetHash(), timestamp: 2}
	_, _, child, _ := f.bc.bd.AddBlock(data)
	require.NotNil(t, child)
	f.commit(t, child)
	// Match startup: reconstruct the DAG object without loading it into memory.
	f.bc.bd = blockdag.New(blockdag.PHANTOM, -1, f.db, nil)
	proof := f.bc.mainnetDAOAdoptionProof()
	require.NotNil(t, proof)
	require.EqualValues(t, 1, proof.NativeLayer)
	require.Equal(t, f.reader.head.Hash(), proof.EVMHash)
	require.Equal(t, f.reader.head.Root, proof.EVMRoot)
	require.Equal(t, f.reader.head.Number.Uint64(), proof.EVMNumber)
	require.NoError(t, rawdb.WriteDAGTips(f.db.DB(), []uint64{0}))
	require.ErrorContains(t, proof.VerifyNoLockIn(evmparams.BdagMainnetDAO), "selected DAG tip")
	params.ActiveNetParams = &params.TestNetParam
	require.Nil(t, f.bc.mainnetDAOAdoptionProof())
}

type adoptionTestSelectedParent struct {
	blockdag.IBlock
	selected uint
}

func (b adoptionTestSelectedParent) GetMainParent() uint { return b.selected }

func TestMainnetDAOAdoptionCountsCompleteWindowsAcrossAllParents(t *testing.T) {
	rule := &upgrades.UpgradeDefinition{Name: upgrades.MainnetDAOStakingV2Name, StartLayer: 2, WindowSize: 4, Threshold: 3, BitMask: 0x80}
	for _, name := range []string{"below", "equal", "second window", "incomplete", "missing body", "stale lock-in", "duplicate fork votes", "votes across branches", "missing selected parent", "wrong selected parent", "missing header", "wrong header"} {
		t.Run(name, func(t *testing.T) {
			f := newLocalRecoveryFixture(t)
			var nonce uint32
			add := func(yes bool, store bool, parents ...blockdag.IBlock) blockdag.IBlock {
				nonce++
				block := &types.Block{Header: types.BlockHeader{Timestamp: time.Unix(int64(nonce)+1, 0), Pow: pow.GetInstance(pow.SCRYPT, 0, nonce, nil)}}
				if yes {
					block.Header.Version |= rule.BitMask
				}
				for _, parent := range parents {
					block.Parents = append(block.Parents, parent.GetHash())
				}
				mainParent, orderedParents := f.bc.bd.GetMainParentAndList(block.Parents)
				block.Parents = orderedParents
				roots := merkle.BuildParentsMerkleTreeStore(block.Parents)
				block.Header.ParentRoot = *roots[len(roots)-1]
				s := types.NewBlock(block)
				data := rollbackTestBlockData{hash: *s.Hash(), parents: block.Parents, mainParent: mainParent.GetHash(), timestamp: int64(nonce) + 1}
				_, _, child, _ := f.bc.bd.AddBlock(data)
				require.NotNil(t, child)
				f.commit(t, child)
				if store {
					require.NoError(t, f.db.PutBlock(s))
				}
				return child
			}
			tip := add(false, true, f.genesis)
			switch name {
			case "duplicate fork votes", "votes across branches", "wrong selected parent":
				a := add(true, true, tip)
				b := add(name == "duplicate fork votes", true, tip)
				a = add(false, true, a)
				b = add(true, true, b)
				tip = add(name == "votes across branches", true, a, b)
				if name == "wrong selected parent" {
					for id := range tip.GetParents().GetMap() {
						if id != tip.GetMainParent() {
							tip = adoptionTestSelectedParent{tip, id}
							break
						}
					}
				} else {
					tip = add(false, true, tip)
				}
			default:
				for layer := 2; layer <= 9; layer++ {
					yes := layer == 2 || layer == 3 || layer == 6 || layer == 7
					yes = yes || (name == "equal" && layer == 4) || ((name == "second window" || name == "incomplete") && layer == 8)
					tip = add(yes, name != "missing body" || layer != 3, tip)
					if name == "incomplete" && layer == 8 {
						break
					}
				}
			}
			if name == "missing header" {
				rawdb.DeleteHeader(f.db.DB(), tip.GetHash())
			}
			if name == "wrong header" {
				var buf bytes.Buffer
				header := newProcessContextTestBlock(0).Block().Header
				require.NoError(t, header.Serialize(&buf))
				require.NoError(t, f.db.DB().Put(append([]byte("h"), tip.GetHash().Bytes()...), buf.Bytes()))
			}
			if name == "missing selected parent" {
				tip = adoptionTestSelectedParent{tip, blockdag.MaxId}
			}
			// A new process starts with an empty DAG cache.
			f.bc.bd = blockdag.New(blockdag.PHANTOM, -1, f.db, nil)
			if name == "stale lock-in" {
				stale := *rule
				stale.LockedIn = true
				require.NoError(t, f.bc.persistUpgradeState(rule.Name, &stale))
			}
			before := f.databaseBytes(t)
			err := f.bc.verifyNoHistoricalDAOLockIn(tip, rule)
			require.Equal(t, before, f.databaseBytes(t))
			switch name {
			case "equal", "second window", "votes across branches":
				require.ErrorContains(t, err, "cannot exclude")
			case "missing header", "wrong header":
				require.ErrorContains(t, err, "consensus header")
			case "missing selected parent", "wrong selected parent":
				require.ErrorContains(t, err, "selected parent")
			case "stale lock-in":
				require.ErrorContains(t, err, "nonzero upgrade state")
			case "missing body":
				require.ErrorContains(t, err, "missing")
			default:
				require.NoError(t, err)
			}
		})
	}
}

// Frozen headers are addressed by ID. The normal consensus lookup starts with
// the hash, so an orphaned or misdirected index cannot support adoption.
func TestMainnetDAOAdoptionVerifiesFrozenHeaderIndex(t *testing.T) {
	f := newLocalRecoveryFixture(t)
	hash := common.HexToHash("0xbeef")
	need := func() map[common.Hash]uint64 { return map[common.Hash]uint64{hash: 7} }
	require.ErrorContains(t, rawdb.VerifyAdoptionBlockIDs(f.db.DB(), need()), "missing")
	rawdb.WriteBlockID(f.db.DB(), &hash, 8)
	require.ErrorContains(t, rawdb.VerifyAdoptionBlockIDs(f.db.DB(), need()), "incorrect")
	rawdb.WriteBlockID(f.db.DB(), &hash, 7)
	require.NoError(t, rawdb.VerifyAdoptionBlockIDs(f.db.DB(), need()))
}
