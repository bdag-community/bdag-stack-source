package rawdb

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"

	blockdag "github.com/BlockdagNetworkLabs/bdag/blockdag"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/BlockdagNetworkLabs/bdag/core/types"
)

// ReadAdoptionDAGRange returns the hot overrides in a contiguous ID range.
// An absent entry in this completed scan falls back to the freezer.
func ReadAdoptionDAGRange(db ethdb.Iteratee, first, end uint64) (map[uint64][]byte, error) {
	out := make(map[uint64][]byte)
	it := db.NewIterator(dagBlockPrefix, encodeBlockID(first))
	defer it.Release()
	for it.Next() {
		key := it.Key()
		if len(key) != len(dagBlockPrefix)+8 {
			continue
		}
		id := binary.BigEndian.Uint64(key[len(dagBlockPrefix):])
		if id >= end {
			break
		}
		out[id] = bytes.Clone(it.Value())
	}
	return out, it.Error()
}

// ReadRecentAdoptionBodies preloads only the recent unfrozen IDs, in the
// body table's natural storage order. Missing entries take the point-read path.
func ReadRecentAdoptionBodies(db ethdb.Iteratee, frozen, tip uint64) (map[common.Hash][]byte, error) {
	bodies := make(map[common.Hash][]byte)
	first := frozen
	if tip >= 128_000 {
		first = max(first, tip-128_000+1)
	}
	if first > tip {
		return bodies, nil
	}
	wanted := make(map[common.Hash]bool)
	it := db.NewIterator(dagBlockPrefix, encodeBlockID(first))
	for it.Next() {
		key := it.Key()
		if len(key) != len(dagBlockPrefix)+8 {
			continue
		}
		if binary.BigEndian.Uint64(key[len(dagBlockPrefix):]) > tip {
			break
		}
		data := it.Value()
		if len(data) >= 4+common.HashLength {
			wanted[common.BytesToHash(data[4:4+common.HashLength])] = true
		}
	}
	err := it.Error()
	it.Release()
	if err != nil || len(wanted) == 0 {
		return bodies, err
	}
	remaining := 128 << 20
	it = db.NewIterator(blockPrefix, nil)
	defer it.Release()
	for it.Next() {
		key := it.Key()
		if len(key) != len(blockPrefix)+common.HashLength {
			continue
		}
		hash := common.BytesToHash(key[len(blockPrefix):])
		if !wanted[hash] {
			continue
		}
		value := it.Value()
		if len(value) > remaining {
			break
		}
		bodies[hash] = bytes.Clone(value)
		remaining -= len(value)
		delete(wanted, hash)
		if len(wanted) == 0 {
			break
		}
	}
	return bodies, it.Error()
}

// VerifyAdoptionHeaders checks actual hot-header precedence, then verifies
// that normal hash-indexed reads for every remaining header resolve to the
// exact frozen record. The header hash commits to its version and parent root.
func VerifyAdoptionHeaders(db ethdb.Database, expected map[common.Hash]uint64) error {
	if len(expected) == 0 {
		return nil
	}
	log.Info("Checking stored headers for Mainnet DAO adoption", "headers", len(expected))
	it := db.NewIterator(headerPrefix, nil)
	for it.Next() {
		key := it.Key()
		if len(key) != len(headerPrefix)+common.HashLength {
			continue
		}
		hash := common.BytesToHash(key[len(headerPrefix):])
		if _, needed := expected[hash]; !needed {
			continue
		}
		data := it.Value()
		if len(data) == 0 {
			continue
		}
		if !adoptionHeaderMatches(data, hash) {
			it.Release()
			return fmt.Errorf("invalid consensus header for %s", hash)
		}
		delete(expected, hash)
		if len(expected) == 0 {
			break
		}
	}
	err := it.Error()
	it.Release()
	if err != nil || len(expected) == 0 {
		return err
	}
	frozen, err := db.Ancients()
	if err != nil {
		return fmt.Errorf("missing frozen consensus header: %w", err)
	}
	type record struct {
		hash common.Hash
		id   uint64
	}
	records := make([]record, 0, len(expected))
	for hash, id := range expected {
		if id >= frozen {
			return fmt.Errorf("missing consensus header for %s", hash)
		}
		records = append(records, record{hash, id})
	}
	log.Info("Checking frozen header indices for Mainnet DAO adoption", "headers", len(expected))
	if err := VerifyAdoptionBlockIDs(db, expected); err != nil {
		return err
	}
	log.Info("Checking frozen headers for Mainnet DAO adoption", "headers", len(records))
	sort.Slice(records, func(i, j int) bool { return records[i].id < records[j].id })
	var start uint64
	var batch [][]byte
	for _, r := range records {
		if r.id < start || r.id-start >= uint64(len(batch)) {
			start = r.id
			batch, err = db.AncientRange(ChainFreezerHeaderTable, start, min(256, frozen-start), 1<<20)
			if err != nil || len(batch) == 0 {
				return fmt.Errorf("missing frozen consensus header %d", r.id)
			}
		}
		if !adoptionHeaderMatches(batch[r.id-start], r.hash) {
			return fmt.Errorf("invalid frozen consensus header %d (%s)", r.id, r.hash)
		}
	}
	return nil
}

func adoptionHeaderMatches(data []byte, hash common.Hash) bool {
	var header types.BlockHeader
	return header.Deserialize(bytes.NewReader(data)) == nil && header.Pow != nil && header.BlockHash() == hash
}

// VerifyAdoptionBlockIDs checks that normal hash-keyed header reads will reach
// the exact frozen records used by the proof. Scanning the index in key order
// avoids a random HDD seek per archived block. Verified entries are consumed.
func VerifyAdoptionBlockIDs(db ethdb.Iteratee, expected map[common.Hash]uint64) error {
	if len(expected) == 0 {
		return nil
	}
	it := db.NewIterator(blockIDPrefix, nil)
	defer it.Release()
	for it.Next() {
		key := it.Key()
		if len(key) != len(blockIDPrefix)+common.HashLength {
			continue
		}
		hash := common.BytesToHash(key[len(blockIDPrefix):])
		if id, wanted := expected[hash]; wanted {
			value := it.Value()
			if len(value) != 8 || binary.BigEndian.Uint64(value) != id {
				return fmt.Errorf("incorrect native block index for archived header %s", hash)
			}
			delete(expected, hash)
			if len(expected) == 0 {
				return nil
			}
		}
	}
	if err := it.Error(); err != nil {
		return err
	}
	return fmt.Errorf("%d archived headers are missing their native block index", len(expected))
}

func ReadBodyRaw(db ethdb.Reader, hash *common.Hash) []byte {
	var data []byte
	data, _ = db.Get(blockKey(hash))
	if len(data) > 0 {
		return data
	}
	blockID := ReadBlockID(db, hash)
	if blockID == nil {
		return nil
	}

	db.ReadAncients(func(reader ethdb.AncientReaderOp) error {
		data, _ = reader.Ancient(ChainFreezerBlockTable, *blockID)
		return nil
	})
	return data
}

func ReadBody(db ethdb.Reader, hash *common.Hash) *types.SerializedBlock {
	data := ReadBodyRaw(db, hash)
	if len(data) == 0 {
		return nil
	}
	block, err := types.NewBlockFromBytes(data)
	if err != nil {
		log.Error(err.Error())
		return nil
	}
	return block
}

func ReadBodyRawByID(db ethdb.Reader, id uint64) []byte {
	var data []byte

	db.ReadAncients(func(reader ethdb.AncientReaderOp) error {
		data, _ = reader.Ancient(ChainFreezerBlockTable, id)
		return nil
	})
	if len(data) > 0 {
		return data
	}
	bh, err := ReadBlockHashByID(db, id)
	if err != nil {
		log.Error(err.Error())
		return nil
	}
	if bh == nil {
		return nil
	}

	data, _ = db.Get(blockKey(bh))
	return data
}

func ReadBodyByID(db ethdb.Reader, id uint64) *types.SerializedBlock {
	data := ReadBodyRawByID(db, id)
	if len(data) == 0 {
		return nil
	}
	block, err := types.NewBlockFromBytes(data)
	if err != nil {
		log.Error(err.Error())
		return nil
	}
	return block
}

func WriteBody(db ethdb.KeyValueWriter, block *types.SerializedBlock) error {
	data, err := block.Bytes()
	if err != nil {
		log.Error(err.Error())
		return err
	}
	key := blockKey(block.Hash())
	err = db.Put(key, data)
	if err != nil {
		log.Error(err.Error())
		return err
	}
	return nil
}

func DeleteBody(db ethdb.KeyValueWriter, hash *common.Hash) {
	if err := db.Delete(blockKey(hash)); err != nil {
		log.Crit("Failed to delete hash to block mapping", "err", err)
	}
}

func HasBody(db ethdb.Reader, hash *common.Hash) bool {
	if has, err := db.Has(blockKey(hash)); !has || err != nil {
		return false
	}
	blockID := ReadBlockID(db, hash)
	return blockID != nil
}

func WriteBlock(db ethdb.KeyValueWriter, block *types.SerializedBlock) error {
	// write header first
	err := WriteHeader(db, &block.Block().Header)
	if err != nil {
		return err
	}
	return WriteBody(db, block)
}

func WriteAncientBlocks(db ethdb.AncientWriter, blocks []*types.SerializedBlock, dagblocks []blockdag.IBlock) (int64, error) {
	return db.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		for i, block := range blocks {
			if err := writeAncientBlock(op, block, dagblocks[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func writeAncientBlock(op ethdb.AncientWriteOp, block *types.SerializedBlock, dagblock blockdag.IBlock) error {
	data, err := block.Bytes()
	if err != nil {
		return err
	}
	err = op.AppendRaw(ChainFreezerBlockTable, uint64(dagblock.GetID()), data)
	if err != nil {
		return err
	}
	err = op.AppendRaw(ChainFreezerDAGBlockTable, uint64(dagblock.GetID()), dagblock.Bytes())
	if err != nil {
		return err
	}
	var headerBuf bytes.Buffer
	err = block.Block().Header.Serialize(&headerBuf)
	if err != nil {
		return err
	}
	data = headerBuf.Bytes()
	return op.AppendRaw(ChainFreezerHeaderTable, uint64(dagblock.GetID()), data)
}

// header
func ReadHeaderRaw(db ethdb.Reader, hash *common.Hash) []byte {
	var data []byte
	data, _ = db.Get(headerKey(hash))
	if len(data) > 0 {
		return data
	}
	blockID := ReadBlockID(db, hash)
	if blockID == nil {
		return nil
	}
	db.ReadAncients(func(reader ethdb.AncientReaderOp) error {
		data, _ = reader.Ancient(ChainFreezerHeaderTable, *blockID)
		return nil
	})
	return data
}

func HasHeader(db ethdb.Reader, hash *common.Hash) bool {
	if has, err := db.Has(headerKey(hash)); !has || err != nil {
		return false
	}
	blockID := ReadBlockID(db, hash)
	return blockID != nil
}

func ReadHeader(db ethdb.Reader, hash *common.Hash) *types.BlockHeader {
	data := ReadHeaderRaw(db, hash)
	if len(data) == 0 {
		return nil
	}
	var header types.BlockHeader
	err := header.Deserialize(bytes.NewReader(data))
	if err != nil {
		log.Error(err.Error())
		return nil
	}
	return &header
}

func WriteHeader(db ethdb.KeyValueWriter, header *types.BlockHeader) error {
	var headerBuf bytes.Buffer
	err := header.Serialize(&headerBuf)
	if err != nil {
		return err
	}
	data := headerBuf.Bytes()
	h := header.BlockHash()
	key := headerKey(&h)
	err = db.Put(key, data)
	if err != nil {
		return err
	}
	return nil
}

func DeleteHeader(db ethdb.KeyValueWriter, hash *common.Hash) {
	if err := db.Delete(headerKey(hash)); err != nil {
		log.Crit("Failed to delete hash to header mapping", "err", err)
	}
}

func DeleteBlock(db ethdb.KeyValueWriter, hash *common.Hash) {
	DeleteHeader(db, hash)
	DeleteBody(db, hash)
}
