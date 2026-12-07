package requestStrategy

import (
	"github.com/tidwall/btype"
)

type btypeBtree struct {
	table *btype.Table[PieceRequestOrderItem]
}

func (a *btypeBtree) Contains(item PieceRequestOrderItem) bool {
	return a.table.Contains(item)
}

var _ Btree = (*btypeBtree)(nil)

func NewBtypeBtree() *btypeBtree {
	return &btypeBtree{
		table: btype.NewTableOptions(btype.TableOptions[PieceRequestOrderItem]{
			Compare: func(t, t2 PieceRequestOrderItem) int {
				return pieceOrderLess(&t, &t2).OrderingInt()
			},
		}),
	}
}

func mustValue[V any](b bool, panicValue V) {
	if !b {
		panic(panicValue)
	}
}

func (a *btypeBtree) Delete(item PieceRequestOrderItem) {
	_, deleted := a.table.Delete(item)
	mustValue(deleted, item)
}

func (a *btypeBtree) Add(item PieceRequestOrderItem) {
	_, overwrote := a.table.Set(item)
	mustValue(!overwrote, item)
}

func (a *btypeBtree) Scan(f func(PieceRequestOrderItem) bool) {
	a.table.All()(f)
}
