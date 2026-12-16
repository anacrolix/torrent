package indexed

import (
	"iter"
	"unsafe"

	g "github.com/anacrolix/generics"
	bbtree "github.com/anacrolix/go-bbtree"
)

// bbtreeSet keeps records in a go-bbtree ordered by the table's compare function. Each record is
// both key and value: go-bbtree keeps the first key stored for keys that compare equal, and the
// table needs the record actually stored.
type bbtreeSet[R any] struct {
	inner *bbtree.Map[R, R]
}

func (me bbtreeSet[R]) Delete(r R) (actual R, removed bool) { return me.inner.Delete(r) }
func (me bbtreeSet[R]) Upsert(r R) (_ R, overwrote bool)    { return me.inner.Set(r, r) }
func (me bbtreeSet[R]) Contains(r R) bool                   { return me.inner.Has(r) }
func (me bbtreeSet[R]) Len() int                            { return me.inner.Len() }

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

func makeBbtreeSet[R any](cmp func(R, R) int) btreeSet[R] {
	return bbtreeSet[R]{inner: bbtree.NewFunc[R, R](cmp)}
}

// bbtreeStringSet keeps records in a go-bbtree under their marshalled sort keys as strings.
type bbtreeStringSet[R any] struct {
	inner *bbtree.Map[string, R]
	enc   EncodeFunc[R]
	buf   []byte
}

// A key for lookups, which the tree doesn't keep.
func (me *bbtreeStringSet[R]) scratch(r R) string {
	me.buf = me.enc(me.buf[:0], r)
	return unsafe.String(unsafe.SliceData(me.buf), len(me.buf))
}

func (me *bbtreeStringSet[R]) Delete(r R) (actual R, removed bool) {
	return me.inner.Delete(me.scratch(r))
}

func (me *bbtreeStringSet[R]) Upsert(r R) (_ R, overwrote bool) {
	if me.inner.Has(me.scratch(r)) {
		// The tree keeps the key it has.
		return me.inner.Set(me.scratch(r), r)
	}
	return me.inner.Set(string(me.buf), r)
}

func (me *bbtreeStringSet[R]) Contains(r R) bool { return me.inner.Has(me.scratch(r)) }
func (me *bbtreeStringSet[R]) Len() int          { return me.inner.Len() }

func (me *bbtreeStringSet[R]) Iter(yield func(R) bool) {
	for _, r := range me.inner.All() {
		if !yield(r) {
			return
		}
	}
}

func (me *bbtreeStringSet[R]) IterFrom(start R) iter.Seq[R] {
	return func(yield func(R) bool) {
		for _, r := range me.inner.Ascend(string(me.enc(nil, start))) {
			if !yield(r) {
				return
			}
		}
	}
}

func (me *bbtreeStringSet[R]) GetGte(start R) (_ g.Option[R]) {
	it := me.inner.Iter()
	if !it.Seek(me.scratch(start)) {
		return
	}
	return g.Some(it.Value())
}

func makeBbtreeStringSet[R any](enc EncodeFunc[R]) btreeSet[R] {
	return &bbtreeStringSet[R]{inner: bbtree.New[string, R](), enc: enc}
}
