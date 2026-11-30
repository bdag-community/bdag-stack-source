package blockchain

import (
	"bytes"
	"fmt"
	"time"

	evmparams "github.com/BlockdagNetworkLabs/bdag/bevm/params"
	blockdag "github.com/BlockdagNetworkLabs/bdag/blockdag"
	definitions "github.com/BlockdagNetworkLabs/bdag/consensus/upgrades"
	"github.com/BlockdagNetworkLabs/bdag/core/merkle"
	"github.com/BlockdagNetworkLabs/bdag/core/types"
	"github.com/BlockdagNetworkLabs/bdag/database/rawdb"
	l "github.com/BlockdagNetworkLabs/bdag/log"
	"github.com/BlockdagNetworkLabs/bdag/params"
	"github.com/BlockdagNetworkLabs/bdag/upgrades"
	"github.com/ethereum/go-ethereum/common"
	ethcore "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/ethdb"
	ethparams "github.com/ethereum/go-ethereum/params"
)

// Read the exact native/EVM pair before either chain starts accepting blocks.
// The expensive historical check runs only when geth finds a matching legacy pair.
func (b *BlockChain) mainnetDAOAdoptionProof() *ethcore.MainnetDAOAdoptionProof {
	g := evmparams.BdagMainnetDAO
	if params.ActiveNetParams != &params.MainNetParam || g == nil || b.bd == nil || b.DB() == nil {
		return nil
	}
	_, pending, err := b.pendingBlockApplyRecovery()
	if err != nil || pending {
		return nil
	}
	raw, err := b.DB().GetBestChainState()
	if err != nil || raw == nil {
		return nil
	}
	best, err := DeserializeBestChainState(raw)
	if err != nil {
		return nil
	}
	id, err := b.DB().GetDAGBlockIdByHash(&best.hash)
	if err != nil || id == 0 {
		return nil
	}
	tip, err := b.bd.ReadBlockById(id)
	if err != nil || tip == nil || tip.GetHash() == nil || *tip.GetHash() != best.hash || tip.GetState() == nil {
		return nil
	}
	layer := uint64(tip.GetLayer())
	state := tip.GetState()
	if state.GetEVMHash() == (common.Hash{}) {
		return nil
	}
	proof := &ethcore.MainnetDAOAdoptionProof{NativeLayer: layer, EVMHash: state.GetEVMHash(), EVMRoot: state.GetEVMRoot(), EVMNumber: state.GetEVMNumber()}
	proof.VerifyNoLockIn = func(manifest *ethparams.BDAGMainnetDAOConfig) error {
		if manifest == nil || *manifest != *g {
			return fmt.Errorf("Mainnet DAO adoption manifest mismatch")
		}
		tips, err := b.DB().GetDAGTips()
		if err != nil || len(tips) == 0 || tips[0] != id {
			return fmt.Errorf("stored Mainnet DAO best state and selected DAG tip disagree")
		}
		orderID, err := b.DB().GetBlockIdByOrder(tip.GetOrder())
		if err != nil || orderID != id {
			return fmt.Errorf("stored Mainnet DAO best state and ordered tip index disagree")
		}
		rule, err := definitions.MainnetDAOStakingV2Definition(g.SignalStartLayer, g.ActivationDelayLayers)
		if err != nil {
			return err
		}
		return b.verifyNoHistoricalDAOLockIn(tip, rule)
	}
	return proof
}

// Read adjacent frozen records in bounded chunks. The first record can exceed
// the budget under the freezer API; such a block is still bounded by the wire
// format. Hot records and incomplete archive ranges use the normal DB reader.
type adoptionArchiveRange struct {
	start   uint64
	records [][]byte
	loaded  bool
}

func (r *adoptionArchiveRange) get(db ethdb.Database, table string, id, frozen uint64) []byte {
	if id >= frozen {
		return nil
	}

	const recordsPerBatch = 256
	start := id / recordsPerBatch * recordsPerBatch
	if !r.loaded || r.start != start {
		records, err := db.AncientRange(table, start, min(recordsPerBatch, frozen-start), 1<<20)
		if err != nil {
			return nil
		}
		r.start, r.records, r.loaded = start, records, true
	}
	if id-start >= uint64(len(r.records)) {
		return nil
	}
	return r.records[id-start]
}

// Count an upper bound across *all* parent paths of the stored tip. A vote
// present on several branches counts once per layer. If this union stays below
// threshold in every completed window, no selected-parent path in this past
// could have locked in. An inconclusive upper bound requires paired replay.
// Descending layer order lets us discard finished layers and windows.
func (b *BlockChain) verifyNoHistoricalDAOLockIn(tip blockdag.IBlock, rule *upgrades.UpgradeDefinition) error {
	stored, _, err := b.loadPersistedUpgradeState(rule.Name)
	if err != nil || stored != (upgradeState{}) {
		return fmt.Errorf("legacy Mainnet DAO history has unreadable or nonzero upgrade state")
	}
	now := uint64(tip.GetLayer())
	l.Info("Checking legacy Mainnet DAO adoption history", "tip_layer", now, "start_layer", rule.StartLayer)
	progress := time.Now()
	pending := map[uint64]map[uint]blockdag.IBlock{now: {tip.GetID(): tip}}
	// Frozen bodies are indexed by native block ID. A hash lookup per edge on
	// an archive disk turns a sequential traversal into random I/O.
	store, ok := b.DB().(interface{ DB() ethdb.Database })
	if !ok {
		return fmt.Errorf("native adoption proof requires access to stored block bodies")
	}
	db := store.DB()
	frozen, _ := db.Ancients()
	// Unfrozen bodies are hash-keyed. Reading that small recent table in disk
	// order avoids an HDD seek per layer before reaching the freezer.
	hot, err := rawdb.ReadRecentAdoptionBodies(db, frozen, uint64(tip.GetID()))
	if err != nil {
		return fmt.Errorf("cannot read stored Mainnet DAO adoption bodies: %w", err)
	}
	var hotMeta map[uint64][]byte
	var metaStart uint64
	l.Info("Loaded recent bodies for legacy Mainnet DAO adoption", "cached_bodies", len(hot), "frozen_records", frozen)
	var bodies, metadata adoptionArchiveRange
	requiredHeaders := make(map[common.Hash]uint64)
	var votes uint64
	for layer := now; layer >= rule.StartLayer; layer-- {
		blocks := pending[layer]
		if len(blocks) == 0 {
			return fmt.Errorf("missing Mainnet DAO history at layer %d", layer)
		}
		delete(pending, layer)
		if time.Since(progress) >= 30*time.Second {
			l.Info("Checking legacy Mainnet DAO adoption history", "current_layer", layer, "start_layer", rule.StartLayer)
			progress = time.Now()
		}
		windowStart := layer - (layer-rule.StartLayer)%rule.WindowSize
		signalled := false
		for id, child := range blocks {
			hash := *child.GetHash()
			var block *types.SerializedBlock
			if data, found := hot[hash]; found {
				delete(hot, hash)
				block, err = types.NewBlockFromBytes(data)
			} else if data := bodies.get(db, rawdb.ChainFreezerBlockTable, uint64(id), frozen); data != nil {
				block, err = types.NewBlockFromBytes(data)
			} else {
				block = rawdb.ReadBodyByID(db, uint64(id))
			}
			if err != nil || block == nil {
				return fmt.Errorf("missing Mainnet DAO adoption block %s at layer %d", hash, layer)
			}
			msg := block.Block()
			if msg == nil || msg.Header.Pow == nil || msg.BlockHash() != hash || len(msg.Parents) == 0 || len(msg.Parents) > types.MaxParentsPerBlock {
				return fmt.Errorf("invalid Mainnet DAO adoption block %s", hash)
			}
			// Check the separate consensus header store in storage order, in batches.
			requiredHeaders[hash] = uint64(id)
			if len(requiredHeaders) >= 500_000 {
				if err := rawdb.VerifyAdoptionHeaders(db, requiredHeaders); err != nil {
					return err
				}
			}
			expected := make(map[common.Hash]struct{}, len(msg.Parents))
			for _, parent := range msg.Parents {
				if parent == nil {
					return fmt.Errorf("missing Mainnet DAO parent of %s", hash)
				}
				expected[*parent] = struct{}{}
			}
			roots := merkle.BuildParentsMerkleTreeStore(msg.Parents)
			if *roots[len(roots)-1] != msg.Header.ParentRoot {
				return fmt.Errorf("Mainnet DAO parent commitment mismatch for %s", hash)
			}
			signalled = signalled || msg.Header.Version&rule.BitMask != 0
			var maxParentLayer uint64
			indexed := child.GetParents()
			if indexed == nil || indexed.Size() != len(msg.Parents) || len(expected) != len(msg.Parents) {
				return fmt.Errorf("inconsistent Mainnet DAO parent count for %s", hash)
			}
			selectedID := child.GetMainParent()
			if !indexed.Has(selectedID) {
				return fmt.Errorf("missing indexed Mainnet DAO selected parent of %s", hash)
			}
			for parentID := range indexed.GetMap() {
				var meta blockdag.IBlock
				first := uint64(parentID) / 256 * 256
				if hotMeta == nil || first != metaStart {
					hotMeta, err = rawdb.ReadAdoptionDAGRange(db, first, first+256)
					if err != nil {
						return fmt.Errorf("cannot read Mainnet DAO parent metadata: %w", err)
					}
					metaStart = first
				}
				data := hotMeta[uint64(parentID)]
				if len(data) == 0 {
					data = metadata.get(db, rawdb.ChainFreezerDAGBlockTable, uint64(parentID), frozen)
				}
				if len(data) != 0 {
					meta = &blockdag.PhantomBlock{Block: &blockdag.Block{}}
					err = meta.Decode(bytes.NewReader(data))
				} else {
					meta, err = b.bd.ReadBlockById(parentID)
				}
				if err != nil || meta == nil || meta.GetID() != parentID || meta.GetHash() == nil {
					return fmt.Errorf("missing Mainnet DAO parent metadata for ID %d", parentID)
				}
				parent := meta.GetHash()
				if parentID == selectedID && *parent != *msg.Parents[0] {
					return fmt.Errorf("Mainnet DAO selected parent differs from first committed parent of %s", hash)
				}
				if _, matches := expected[*parent]; !matches {
					return fmt.Errorf("Mainnet DAO index disagrees with committed parents of %s", hash)
				}
				delete(expected, *parent)
				parentLayer := uint64(meta.GetLayer())
				if parentLayer >= layer {
					return fmt.Errorf("invalid Mainnet DAO parent layer for %s", parent)
				}
				maxParentLayer = max(maxParentLayer, parentLayer)
				if parentLayer >= rule.StartLayer {
					if pending[parentLayer] == nil {
						pending[parentLayer] = make(map[uint]blockdag.IBlock)
					}
					pending[parentLayer][parentID] = meta
				}
			}
			if maxParentLayer+1 != layer {
				return fmt.Errorf("inconsistent Mainnet DAO layer for %s", hash)
			}
		}
		if signalled && upgradeWindowComplete(windowStart, rule.WindowSize, now) {
			votes++
			if votes >= rule.Threshold {
				return fmt.Errorf("cannot exclude Mainnet DAO lock-in in window starting at layer %d", windowStart)
			}
		}
		if layer == windowStart {
			votes = 0
		}
	}
	return rawdb.VerifyAdoptionHeaders(db, requiredHeaders)
}
