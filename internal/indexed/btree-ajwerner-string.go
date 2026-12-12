package indexed

import (
	"iter"
	"strings"
	"unsafe"

	"github.com/anacrolix/btree"
	g "github.com/anacrolix/generics"
)

// Appends to b an encoding of r whose bytes order as the table's compare function orders records.
type EncodeFunc[R any] func(b []byte, r R) []byte

type stringKeyed[R any] struct {
	key string
	r   R
}

// stringKeyedSet stores each record beside its marshalled sort key, and orders the anacrolix/btree
// with strings.Compare instead of calling the table's compare function.
type stringKeyedSet[R any] struct {
	inner btree.Set[stringKeyed[R]]
	enc   EncodeFunc[R]
	// Scratch for lookups. The tree doesn't keep the key of a lookup or a delete.
	buf *[]byte
}

func (me *stringKeyedSet[R]) scratch(r R) stringKeyed[R] {
	*me.buf = me.enc((*me.buf)[:0], r)
	return stringKeyed[R]{unsafe.String(unsafe.SliceData(*me.buf), len(*me.buf)), r}
}

func (me *stringKeyedSet[R]) Delete(r R) (actual R, removed bool) {
	k, _, removed := me.inner.Map.Delete(me.scratch(r))
	return k.r, removed
}

func (me *stringKeyedSet[R]) Upsert(r R) (_ R, overwrote bool) {
	*me.buf = me.enc((*me.buf)[:0], r)
	old, overwrote := me.inner.Upsert(stringKeyed[R]{string(*me.buf), r})
	return old.r, overwrote
}

func (me *stringKeyedSet[R]) Contains(r R) bool {
	_, ok := me.inner.Get(me.scratch(r))
	return ok
}

func (me *stringKeyedSet[R]) Len() int {
	return me.inner.Len()
}

func (me *stringKeyedSet[R]) Iter(yield func(R) bool) {
	it := me.inner.Iterator()
	for it.First(); it.Valid(); it.Next() {
		if !yield(it.Cur().r) {
			return
		}
	}
}

func (me *stringKeyedSet[R]) IterFrom(start R) iter.Seq[R] {
	return func(yield func(R) bool) {
		// Not the scratch buffer: the caller may use the table while iterating.
		it := me.inner.Iterator()
		it.SeekGE(stringKeyed[R]{key: string(me.enc(nil, start))})
		for ; it.Valid(); it.Next() {
			if !yield(it.Cur().r) {
				return
			}
		}
	}
}

func (me *stringKeyedSet[R]) GetGte(start R) (_ g.Option[R]) {
	it := me.inner.Iterator()
	it.SeekGE(me.scratch(start))
	if !it.Valid() {
		return
	}
	return g.Some(it.Cur().r)
}

func makeEncodedBtreeSet[R any](enc EncodeFunc[R]) btreeSet[R] {
	return &stringKeyedSet[R]{
		inner: btree.MakeSet(func(a, b stringKeyed[R]) int {
			return strings.Compare(a.key, b.key)
		}),
		enc: enc,
		buf: new([]byte),
	}
}
