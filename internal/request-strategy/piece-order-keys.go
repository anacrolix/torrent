package requestStrategy

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"os"
	"strings"
	"unique"
	"unsafe"

	"github.com/anacrolix/btree"

	"github.com/anacrolix/torrent/metainfo"
)

// Experiment: flatten pieceOrderLess into an order-preserving key computed once per item, and
// order the tree on that key instead of calling multiless on every comparison.

// The fields pieceOrderLess compares, marshalled in that order so that the bytes sort as the items
// do: priority descending, partial first, availability, piece index, infohash. Two bytes of
// padding make it 32 bytes, so it is also four big-endian words.
type pieceOrderKey [1 + 1 + 4 + 4 + 20 + 2]byte

func marshalPieceOrderKey(item *PieceRequestOrderItem) (k pieceOrderKey) {
	k[0] = ^byte(item.State.Priority)
	if !item.State.Partial {
		k[1] = 1
	}
	if int(int32(item.State.Availability)) != item.State.Availability {
		panic(item.State.Availability)
	}
	binary.BigEndian.PutUint32(k[2:], uint32(item.State.Availability)^(1<<31))
	if uint64(item.Key.Index) > 0xffffffff {
		panic(item.Key.Index)
	}
	binary.BigEndian.PutUint32(k[6:], uint32(item.Key.Index))
	ih := item.Key.InfoHash.Value()
	copy(k[10:], ih[:])
	return
}

func (k *pieceOrderKey) item(ih unique.Handle[metainfo.Hash]) PieceRequestOrderItem {
	return PieceRequestOrderItem{
		Key: PieceRequestOrderKey{
			InfoHash: ih,
			Index:    int(binary.BigEndian.Uint32(k[6:])),
		},
		State: PieceRequestOrderState{
			Availability: int(int32(binary.BigEndian.Uint32(k[2:]) ^ (1 << 31))),
			Priority:     piecePriority(^k[0]),
			Partial:      k[1] == 0,
		},
	}
}

// The same key as four big-endian words, compared as integers. Fields, not an array: Go passes
// arrays longer than one element in memory, and anacrolix/btree passes keys to the compare
// function by value.
type pieceOrderWords struct{ w0, w1, w2, w3 uint64 }

func (k *pieceOrderKey) words() pieceOrderWords {
	return pieceOrderWords{
		binary.BigEndian.Uint64(k[0:]),
		binary.BigEndian.Uint64(k[8:]),
		binary.BigEndian.Uint64(k[16:]),
		binary.BigEndian.Uint64(k[24:]),
	}
}

func comparePieceOrderWords(a, b *pieceOrderWords) int {
	if a.w0 != b.w0 {
		return cmp.Compare(a.w0, b.w0)
	}
	if a.w1 != b.w1 {
		return cmp.Compare(a.w1, b.w1)
	}
	if a.w2 != b.w2 {
		return cmp.Compare(a.w2, b.w2)
	}
	return cmp.Compare(a.w3, b.w3)
}

// pieceOrderLess written out by hand: no multiless, the infohash only compared on a tie.
func pieceOrderCompare(a, b *PieceRequestOrderItem) int {
	if a.State.Priority != b.State.Priority {
		return cmp.Compare(b.State.Priority, a.State.Priority)
	}
	if a.State.Partial != b.State.Partial {
		if a.State.Partial {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(a.State.Availability, b.State.Availability); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Key.Index, b.Key.Index); c != 0 {
		return c
	}
	if a.Key.InfoHash == b.Key.InfoHash {
		return 0
	}
	ah := a.Key.InfoHash.Value()
	bh := b.Key.InfoHash.Value()
	return bytes.Compare(ah[:], bh[:])
}

// Concrete trees per stored form: callbacks through func values or type parameters make the
// scanned items escape, which costs an allocation per item.

// Items ordered by pieceOrderCompare.
type handCompareBtree struct {
	set btree.Set[PieceRequestOrderItem]
}

func NewHandCompareBtree() Btree {
	return &handCompareBtree{btree.MakeSet(func(a, b PieceRequestOrderItem) int {
		return pieceOrderCompare(&a, &b)
	})}
}

func (me *handCompareBtree) Contains(item PieceRequestOrderItem) bool {
	_, ok := me.set.Get(item)
	return ok
}

func (me *handCompareBtree) Delete(item PieceRequestOrderItem) {
	mustValue(me.set.Delete(item), item)
}

func (me *handCompareBtree) Add(item PieceRequestOrderItem) {
	_, overwrote := me.set.Upsert(item)
	mustValue(!overwrote, item)
}

func (me *handCompareBtree) Scan(f func(PieceRequestOrderItem) bool) {
	it := me.set.Iterator()
	for it.First(); it.Valid(); it.Next() {
		if !f(it.Cur()) {
			break
		}
	}
}

// The infohash handle is kept beside the key so a scan needn't intern the hash again.
type bytesKeyedItem struct {
	key pieceOrderKey
	ih  unique.Handle[metainfo.Hash]
}

func makeBytesKeyedItem(item *PieceRequestOrderItem) bytesKeyedItem {
	return bytesKeyedItem{marshalPieceOrderKey(item), item.Key.InfoHash}
}

// Items ordered by bytes.Compare on pieceOrderKey.
type bytesKeyBtree struct{ set btree.Set[bytesKeyedItem] }

func NewBytesKeyBtree() Btree {
	return &bytesKeyBtree{btree.MakeSet(func(a, b bytesKeyedItem) int {
		return bytes.Compare(a.key[:], b.key[:])
	})}
}

func (me *bytesKeyBtree) Contains(item PieceRequestOrderItem) bool {
	_, ok := me.set.Get(makeBytesKeyedItem(&item))
	return ok
}

func (me *bytesKeyBtree) Delete(item PieceRequestOrderItem) {
	mustValue(me.set.Delete(makeBytesKeyedItem(&item)), item)
}

func (me *bytesKeyBtree) Add(item PieceRequestOrderItem) {
	_, overwrote := me.set.Upsert(makeBytesKeyedItem(&item))
	mustValue(!overwrote, item)
}

func (me *bytesKeyBtree) Scan(f func(PieceRequestOrderItem) bool) {
	it := me.set.Iterator()
	for it.First(); it.Valid(); it.Next() {
		cur := it.Cur()
		if !f(cur.key.item(cur.ih)) {
			break
		}
	}
}

type wordsKeyedItem struct {
	key pieceOrderWords
	ih  unique.Handle[metainfo.Hash]
}

func makeWordsKeyedItem(item *PieceRequestOrderItem) wordsKeyedItem {
	k := marshalPieceOrderKey(item)
	return wordsKeyedItem{k.words(), item.Key.InfoHash}
}

func (t *wordsKeyedItem) item() PieceRequestOrderItem {
	w0, w1 := t.key.w0, t.key.w1
	return PieceRequestOrderItem{
		Key: PieceRequestOrderKey{
			InfoHash: t.ih,
			Index:    int(uint32(w0)<<16 | uint32(w1>>48)),
		},
		State: PieceRequestOrderState{
			Availability: int(int32(uint32(w0>>16) ^ (1 << 31))),
			Priority:     piecePriority(^byte(w0 >> 56)),
			Partial:      byte(w0>>48) == 0,
		},
	}
}

// Items ordered by comparing pieceOrderKey as four uint64s.
type wordsKeyBtree struct{ set btree.Set[wordsKeyedItem] }

func NewWordsKeyBtree() Btree {
	return &wordsKeyBtree{btree.MakeSet(func(a, b wordsKeyedItem) int {
		return comparePieceOrderWords(&a.key, &b.key)
	})}
}

func (me *wordsKeyBtree) Contains(item PieceRequestOrderItem) bool {
	_, ok := me.set.Get(makeWordsKeyedItem(&item))
	return ok
}

func (me *wordsKeyBtree) Delete(item PieceRequestOrderItem) {
	mustValue(me.set.Delete(makeWordsKeyedItem(&item)), item)
}

func (me *wordsKeyBtree) Add(item PieceRequestOrderItem) {
	_, overwrote := me.set.Upsert(makeWordsKeyedItem(&item))
	mustValue(!overwrote, item)
}

func (me *wordsKeyBtree) Scan(f func(PieceRequestOrderItem) bool) {
	it := me.set.Iterator()
	for it.First(); it.Valid(); it.Next() {
		cur := it.Cur()
		if !f(cur.item()) {
			break
		}
	}
}

// The key as a string: two words in the node instead of 32 bytes, but an allocation per Add.
type stringKeyedItem struct {
	key string
	ih  unique.Handle[metainfo.Hash]
}

func lookupStringKeyedItem(item *PieceRequestOrderItem, buf *pieceOrderKey) stringKeyedItem {
	*buf = marshalPieceOrderKey(item)
	return stringKeyedItem{unsafe.String(&buf[0], len(buf)), item.Key.InfoHash}
}

// Items ordered by strings.Compare on pieceOrderKey.
type stringKeyBtree struct{ set btree.Set[stringKeyedItem] }

func NewStringKeyBtree() Btree {
	return &stringKeyBtree{btree.MakeSet(func(a, b stringKeyedItem) int {
		return strings.Compare(a.key, b.key)
	})}
}

func (me *stringKeyBtree) Contains(item PieceRequestOrderItem) bool {
	var buf pieceOrderKey
	_, ok := me.set.Get(lookupStringKeyedItem(&item, &buf))
	return ok
}

func (me *stringKeyBtree) Delete(item PieceRequestOrderItem) {
	var buf pieceOrderKey
	mustValue(me.set.Delete(lookupStringKeyedItem(&item, &buf)), item)
}

func (me *stringKeyBtree) Add(item PieceRequestOrderItem) {
	k := marshalPieceOrderKey(&item)
	_, overwrote := me.set.Upsert(stringKeyedItem{string(k[:]), item.Key.InfoHash})
	mustValue(!overwrote, item)
}

func (me *stringKeyBtree) Scan(f func(PieceRequestOrderItem) bool) {
	it := me.set.Iterator()
	for it.First(); it.Valid(); it.Next() {
		cur := it.Cur()
		k := (*pieceOrderKey)(unsafe.Pointer(unsafe.StringData(cur.key)))
		if !f(k.item(cur.ih)) {
			break
		}
	}
}

// pieceOrderKey packed into two integers, with only the first four bytes of the infohash. The
// rest of the infohash is compared only on a tie there. 24 bytes in the node, against 32 for
// PieceRequestOrderItem and 40 for the whole key plus the handle.
type packedItem struct {
	// Priority descending, partial first, availability.
	hi uint64
	// Piece index, then the infohash prefix.
	lo uint64
	ih unique.Handle[metainfo.Hash]
}

func makePackedItem(item *PieceRequestOrderItem) packedItem {
	if int(int32(item.State.Availability)) != item.State.Availability {
		panic(item.State.Availability)
	}
	if uint64(item.Key.Index) > 0xffffffff {
		panic(item.Key.Index)
	}
	hi := uint64(^byte(item.State.Priority))<<40 | uint64(uint32(item.State.Availability)^(1<<31))
	if !item.State.Partial {
		hi |= 1 << 32
	}
	ih := item.Key.InfoHash.Value()
	lo := uint64(item.Key.Index)<<32 | uint64(binary.BigEndian.Uint32(ih[:]))
	return packedItem{hi, lo, item.Key.InfoHash}
}

func (t *packedItem) item() PieceRequestOrderItem {
	return PieceRequestOrderItem{
		Key: PieceRequestOrderKey{InfoHash: t.ih, Index: int(t.lo >> 32)},
		State: PieceRequestOrderState{
			Availability: int(int32(uint32(t.hi) ^ (1 << 31))),
			Priority:     piecePriority(^byte(t.hi >> 40)),
			Partial:      t.hi&(1<<32) == 0,
		},
	}
}

func comparePackedItems(a, b *packedItem) int {
	if a.hi != b.hi {
		return cmp.Compare(a.hi, b.hi)
	}
	if a.lo != b.lo {
		return cmp.Compare(a.lo, b.lo)
	}
	if a.ih == b.ih {
		return 0
	}
	ah := a.ih.Value()
	bh := b.ih.Value()
	return bytes.Compare(ah[4:], bh[4:])
}

// Items ordered by comparePackedItems.
type packedBtree struct{ set btree.Set[packedItem] }

func NewPackedBtree() Btree {
	return &packedBtree{btree.MakeSet(func(a, b packedItem) int {
		return comparePackedItems(&a, &b)
	})}
}

func (me *packedBtree) Contains(item PieceRequestOrderItem) bool {
	_, ok := me.set.Get(makePackedItem(&item))
	return ok
}

func (me *packedBtree) Delete(item PieceRequestOrderItem) {
	mustValue(me.set.Delete(makePackedItem(&item)), item)
}

func (me *packedBtree) Add(item PieceRequestOrderItem) {
	_, overwrote := me.set.Upsert(makePackedItem(&item))
	mustValue(!overwrote, item)
}

func (me *packedBtree) Scan(f func(PieceRequestOrderItem) bool) {
	it := me.set.Iterator()
	for it.First(); it.Valid(); it.Next() {
		cur := it.Cur()
		if !f(cur.item()) {
			break
		}
	}
}

// The key bytes live outside the node: the tree holds 8-byte pointers to entries. Entries freed
// by Delete are reused by the next Add, so updates (a Delete then an Add) don't allocate.
type pieceOrderEntry struct {
	key pieceOrderKey
	ih  unique.Handle[metainfo.Hash]
}

type pointerKeyBtree struct {
	set  btree.Set[*pieceOrderEntry]
	free []*pieceOrderEntry
	// For lookups: a local would escape through the compare callback, allocating each time.
	scratch pieceOrderEntry
}

func NewPointerKeyBtree() Btree {
	return &pointerKeyBtree{set: btree.MakeSet(func(a, b *pieceOrderEntry) int {
		return bytes.Compare(a.key[:], b.key[:])
	})}
}

func (me *pointerKeyBtree) Contains(item PieceRequestOrderItem) bool {
	me.scratch = pieceOrderEntry{marshalPieceOrderKey(&item), item.Key.InfoHash}
	_, ok := me.set.Get(&me.scratch)
	return ok
}

func (me *pointerKeyBtree) Delete(item PieceRequestOrderItem) {
	me.scratch = pieceOrderEntry{marshalPieceOrderKey(&item), item.Key.InfoHash}
	stored, _, ok := me.set.Map.Delete(&me.scratch)
	mustValue(ok, item)
	me.free = append(me.free, stored)
}

func (me *pointerKeyBtree) Add(item PieceRequestOrderItem) {
	var e *pieceOrderEntry
	if n := len(me.free); n != 0 {
		e = me.free[n-1]
		me.free = me.free[:n-1]
	} else {
		e = new(pieceOrderEntry)
	}
	e.key = marshalPieceOrderKey(&item)
	e.ih = item.Key.InfoHash
	_, overwrote := me.set.Upsert(e)
	mustValue(!overwrote, item)
}

func (me *pointerKeyBtree) Scan(f func(PieceRequestOrderItem) bool) {
	it := me.set.Iterator()
	for it.First(); it.Valid(); it.Next() {
		e := it.Cur()
		if !f(e.key.item(e.ih)) {
			break
		}
	}
}

// Like pointerKeyBtree, but the entry holds the packed integers instead of the key bytes.
type pointerPackedBtree struct {
	set     btree.Set[*packedItem]
	free    []*packedItem
	scratch packedItem
}

func NewPointerPackedBtree() Btree {
	return &pointerPackedBtree{set: btree.MakeSet(comparePackedItems)}
}

func (me *pointerPackedBtree) Contains(item PieceRequestOrderItem) bool {
	me.scratch = makePackedItem(&item)
	_, ok := me.set.Get(&me.scratch)
	return ok
}

func (me *pointerPackedBtree) Delete(item PieceRequestOrderItem) {
	me.scratch = makePackedItem(&item)
	stored, _, ok := me.set.Map.Delete(&me.scratch)
	mustValue(ok, item)
	me.free = append(me.free, stored)
}

func (me *pointerPackedBtree) Add(item PieceRequestOrderItem) {
	var e *packedItem
	if n := len(me.free); n != 0 {
		e = me.free[n-1]
		me.free = me.free[:n-1]
	} else {
		e = new(packedItem)
	}
	*e = makePackedItem(&item)
	_, overwrote := me.set.Upsert(e)
	mustValue(!overwrote, item)
}

func (me *pointerPackedBtree) Scan(f func(PieceRequestOrderItem) bool) {
	it := me.set.Iterator()
	for it.First(); it.Valid(); it.Next() {
		if !f(it.Cur().item()) {
			break
		}
	}
}

// Selects the tree used for each client piece request order, for comparing in benchmarks.
var PieceOrderKind = os.Getenv("TORRENT_PIECE_ORDER_KIND")

func NewBtree() Btree {
	return NewBtreeKind(PieceOrderKind)
}

func NewBtreeKind(kind string) Btree {
	switch kind {
	case "", "multiless":
		return NewAjwernerBtree()
	case "hand":
		return NewHandCompareBtree()
	case "bytes":
		return NewBytesKeyBtree()
	case "words":
		return NewWordsKeyBtree()
	case "string":
		return NewStringKeyBtree()
	case "packed":
		return NewPackedBtree()
	case "ptrbytes":
		return NewPointerKeyBtree()
	case "ptrpacked":
		return NewPointerPackedBtree()
	case "fcbtree":
		return NewFcbtree()
	case "bbtree":
		return NewBbtreeFunc()
	case "bbtree-string":
		return NewBbtreeString()
	}
	panic(kind)
}

var PieceOrderKinds = []string{"multiless", "hand", "bytes", "words", "string", "packed", "ptrbytes", "ptrpacked", "fcbtree", "bbtree", "bbtree-string"}
