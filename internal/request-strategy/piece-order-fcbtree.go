package requestStrategy

import (
	"unsafe"

	"github.com/anacrolix/go-bbtree"
	"github.com/anacrolix/go-bbtree/fcbtree"
)

// The bytes of pieceOrderKey that matter: it is padded to 32.
const pieceOrderKeyLen = 30

// Items in an fcbtree under pieceOrderKey. The tree keeps the key bytes prefix-compressed and
// compares those; the items themselves sit beside them in the leaves, so a scan reads items and
// no keys.
type fcbtreeOrder struct {
	tree fcbtree.Tree[PieceRequestOrderItem]
}

func NewFcbtree() Btree {
	return &fcbtreeOrder{}
}

func (me *fcbtreeOrder) Contains(item PieceRequestOrderItem) bool {
	k := marshalPieceOrderKey(&item)
	return me.tree.Has(k[:pieceOrderKeyLen])
}

func (me *fcbtreeOrder) Delete(item PieceRequestOrderItem) {
	k := marshalPieceOrderKey(&item)
	_, ok := me.tree.Delete(k[:pieceOrderKeyLen])
	mustValue(ok, item)
}

func (me *fcbtreeOrder) Add(item PieceRequestOrderItem) {
	k := marshalPieceOrderKey(&item)
	_, replaced := me.tree.Set(k[:pieceOrderKeyLen], item)
	mustValue(!replaced, item)
}

func (me *fcbtreeOrder) Scan(f func(PieceRequestOrderItem) bool) {
	me.tree.Values()(f)
}

// Items in a go-bbtree under pieceOrderKey as a string: the same marshalled key, in a tree that
// keeps eight bytes of each key inline and searches those.
type bbtreeStringOrder struct {
	m *bbtree.Map[string, PieceRequestOrderItem]
}

func NewBbtreeString() Btree {
	return &bbtreeStringOrder{bbtree.New[string, PieceRequestOrderItem]()}
}

func (me *bbtreeStringOrder) Contains(item PieceRequestOrderItem) bool {
	k := marshalPieceOrderKey(&item)
	return me.m.Has(unsafe.String(&k[0], pieceOrderKeyLen))
}

func (me *bbtreeStringOrder) Delete(item PieceRequestOrderItem) {
	k := marshalPieceOrderKey(&item)
	_, ok := me.m.Delete(unsafe.String(&k[0], pieceOrderKeyLen))
	mustValue(ok, item)
}

func (me *bbtreeStringOrder) Add(item PieceRequestOrderItem) {
	k := marshalPieceOrderKey(&item)
	_, replaced := me.m.Set(string(k[:pieceOrderKeyLen]), item)
	mustValue(!replaced, item)
}

func (me *bbtreeStringOrder) Scan(f func(PieceRequestOrderItem) bool) {
	for _, item := range me.m.All() {
		if !f(item) {
			break
		}
	}
}

// Items in a go-bbtree ordered by pieceOrderLess, with no marshalling.
type bbtreeFuncOrder struct {
	m *bbtree.Map[PieceRequestOrderItem, struct{}]
}

func NewBbtreeFunc() Btree {
	return bbtreeFuncOrder{bbtree.NewFunc[PieceRequestOrderItem, struct{}](func(a, b PieceRequestOrderItem) int {
		return pieceOrderLess(&a, &b).OrderingInt()
	})}
}

func (me bbtreeFuncOrder) Contains(item PieceRequestOrderItem) bool { return me.m.Has(item) }

func (me bbtreeFuncOrder) Delete(item PieceRequestOrderItem) {
	_, removed := me.m.Delete(item)
	mustValue(removed, item)
}

func (me bbtreeFuncOrder) Add(item PieceRequestOrderItem) {
	_, replaced := me.m.Set(item, struct{}{})
	mustValue(!replaced, item)
}

func (me bbtreeFuncOrder) Scan(f func(PieceRequestOrderItem) bool) {
	for item := range me.m.All() {
		if !f(item) {
			return
		}
	}
}
