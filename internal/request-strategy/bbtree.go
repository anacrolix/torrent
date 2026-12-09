package requestStrategy

import (
	bbtree "github.com/anacrolix/go-bbtree"
)

// bbtreeSet is a Btree on github.com/anacrolix/go-bbtree. Items are keys with no value.
type bbtreeSet struct {
	m *bbtree.Map[PieceRequestOrderItem, struct{}]
}

var _ Btree = bbtreeSet{}

func NewBbtree() bbtreeSet {
	return bbtreeSet{
		m: bbtree.NewFunc[PieceRequestOrderItem, struct{}](func(a, b PieceRequestOrderItem) int {
			return pieceOrderLess(&a, &b).OrderingInt()
		}),
	}
}

func mustValue[V any](b bool, panicValue V) {
	if !b {
		panic(panicValue)
	}
}

func (me bbtreeSet) Contains(item PieceRequestOrderItem) bool {
	return me.m.Has(item)
}

func (me bbtreeSet) Delete(item PieceRequestOrderItem) {
	_, removed := me.m.Delete(item)
	mustValue(removed, item)
}

func (me bbtreeSet) Add(item PieceRequestOrderItem) {
	_, replaced := me.m.Set(item, struct{}{})
	mustValue(!replaced, item)
}

func (me bbtreeSet) Scan(f func(PieceRequestOrderItem) bool) {
	for item := range me.m.All() {
		if !f(item) {
			return
		}
	}
}
