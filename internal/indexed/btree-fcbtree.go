package indexed

import (
	"iter"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/go-bbtree/fcbtree"
)

// fcbtreeSet keeps each record in an fcbtree under its marshalled sort key. The tree stores the
// key bytes prefix-compressed and compares those; records sit beside them in the leaves.
type fcbtreeSet[R any] struct {
	tree fcbtree.Tree[R]
	enc  EncodeFunc[R]
	// Scratch for keys. The tree copies the key of an insert.
	buf []byte
}

func (me *fcbtreeSet[R]) key(r R) []byte {
	me.buf = me.enc(me.buf[:0], r)
	return me.buf
}

func (me *fcbtreeSet[R]) Delete(r R) (actual R, removed bool) {
	return me.tree.Delete(me.key(r))
}

func (me *fcbtreeSet[R]) Upsert(r R) (_ R, overwrote bool) {
	return me.tree.Set(me.key(r), r)
}

func (me *fcbtreeSet[R]) Contains(r R) bool {
	return me.tree.Has(me.key(r))
}

func (me *fcbtreeSet[R]) Len() int {
	return me.tree.Len()
}

func (me *fcbtreeSet[R]) Iter(yield func(R) bool) {
	me.tree.Values()(yield)
}

func (me *fcbtreeSet[R]) IterFrom(start R) iter.Seq[R] {
	return func(yield func(R) bool) {
		// Not the scratch buffer: the caller may use the table while iterating.
		c := me.tree.Cursor()
		for ok := c.Seek(me.enc(nil, start)); ok; ok = c.Next() {
			if !yield(c.Value()) {
				return
			}
		}
	}
}

func (me *fcbtreeSet[R]) GetGte(start R) (_ g.Option[R]) {
	c := me.tree.Cursor()
	if !c.Seek(me.key(start)) {
		return
	}
	return g.Some(c.Value())
}

func makeFcbtreeSet[R any](enc EncodeFunc[R]) btreeSet[R] {
	return &fcbtreeSet[R]{enc: enc}
}
