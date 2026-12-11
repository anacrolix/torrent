package indexed

import (
	"iter"

	g "github.com/anacrolix/generics"
	bbtree "github.com/anacrolix/go-bbtree"
)

// bbtreeSet stores each record as both key and value. go-bbtree keeps the first key stored for
// keys that compare equal, and doesn't return keys from Set or Delete, but the table needs the
// record actually stored. Records are compared by key alone, so the value is the authoritative
// copy.
type bbtreeSet[R any] struct {
	inner *bbtree.Map[R, R]
}

func (me bbtreeSet[R]) Delete(r R) (actual R, removed bool) {
	return me.inner.Delete(r)
}

func (me bbtreeSet[R]) Upsert(r R) (_ R, overwrote bool) {
	return me.inner.Set(r, r)
}

func (me bbtreeSet[R]) Contains(r R) bool {
	return me.inner.Has(r)
}

func (me bbtreeSet[R]) Len() int {
	return me.inner.Len()
}

func (me bbtreeSet[R]) Iter(yield func(R) bool) {
	for _, r := range me.inner.All() {
		if !yield(r) {
			return
		}
	}
}

func (me bbtreeSet[R]) IterFrom(start R) iter.Seq[R] {
	return func(yield func(R) bool) {
		for _, r := range me.inner.Ascend(start) {
			if !yield(r) {
				return
			}
		}
	}
}

func (me bbtreeSet[R]) GetGte(start R) (_ g.Option[R]) {
	it := me.inner.Iter()
	if !it.Seek(start) {
		return
	}
	return g.Some(it.Value())
}

func makeBtreeSet[R any](cmp func(R, R) int) btreeSet[R] {
	return bbtreeSet[R]{inner: bbtree.NewFunc[R, R](func(a, b *R) int {
		return cmp(*a, *b)
	})}
}
