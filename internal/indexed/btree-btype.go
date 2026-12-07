//go:build !torrent_tidwall_btree

package indexed

import (
	"iter"

	g "github.com/anacrolix/generics"
	"github.com/tidwall/btype"
)

type btypeBtreeSet[R any] struct {
	inner *btype.Table[R]
}

func (me btypeBtreeSet[R]) Delete(r R) (actual R, removed bool) {
	return me.inner.Delete(r)
}

func (me btypeBtreeSet[R]) Upsert(r R) (_ R, overwrote bool) {
	return me.inner.Set(r)
}

func (me btypeBtreeSet[R]) Contains(r R) bool {
	return me.inner.Contains(r)
}

func (me btypeBtreeSet[R]) Len() int {
	return me.inner.Len()
}

func (me btypeBtreeSet[R]) Iter(yield func(R) bool) {
	me.inner.All()(yield)
}

func (me btypeBtreeSet[R]) IterFrom(start R) iter.Seq[R] {
	return me.inner.Ascend(start)
}

func (me btypeBtreeSet[R]) GetGte(start R) (ret g.Option[R]) {
	ret.Value, ret.Ok = me.inner.Seek(start)
	return
}

func makeBtreeSet[R any](cmp func(R, R) int) btreeSet[R] {
	return btypeBtreeSet[R]{inner: btype.NewTableOptions(btype.TableOptions[R]{Compare: cmp})}
}
