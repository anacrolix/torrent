package indexed

import (
	g "github.com/anacrolix/generics"
	"github.com/anacrolix/missinggo/v2/panicif"
)

type InsteadOf[R any] func(old, new g.Option[R]) g.Option[R]

type triggerFunc[R any] func(old, new g.Option[R])

type CompareFunc[T any] func(a, b T) int

type Pair[K, V any] struct {
	Left  K
	Right V
}

func NewPair[K, V any](left K, right V) Pair[K, V] {
	return Pair[K, V]{Left: left, Right: right}
}

func (me Pair[K, V]) Flip() Pair[V, K] {
	return Pair[V, K]{Left: me.Right, Right: me.Left}
}

func pairMapRight[K, V any](me Pair[K, V]) V {
	return me.Right
}

// A full index that doesn't require mapping records.
func NewFullIndex[R comparable](from tableInterface[R], cmpFunc CompareFunc[R], minRecord R) (index Index[R]) {
	return NewFullMappedIndex(
		from,
		cmpFunc,
		func(r R) R { return r },
		minRecord,
	)
}

func NewFullIndexEncoded[R comparable](from tableInterface[R], cmpFunc CompareFunc[R], enc EncodeFunc[R], minRecord R) (index Index[R]) {
	return NewFullMappedIndexEncoded(
		from,
		cmpFunc,
		enc,
		func(r R) R { return r },
		minRecord,
	)
}

func NewFullMappedIndexEncoded[F, T comparable](
	from tableInterface[F],
	cmpFunc CompareFunc[T],
	enc EncodeFunc[T],
	mapFunc func(F) T,
	minRecord T,
) Index[T] {
	var index *table[T]
	g.InitNew(&index)
	index.InitEncoded(cmpFunc, enc)
	index.SetMinRecord(minRecord)
	from.addIndex(
		index,
		func(old, new g.Option[F]) {
			index.Change(optionMap(mapFunc, old), optionMap(mapFunc, new))
			panicif.NotEq(from.Len(), index.Len())
		},
	)
	return index
}

// An index on a mapped form of the upstream data. What about cross-table and partial indexes?
func NewFullMappedIndex[F, T comparable](
	from tableInterface[F],
	cmpFunc CompareFunc[T],
	mapFunc func(F) T,
	minRecord T,
) Index[T] {
	var index *table[T]
	g.InitNew(&index)
	index.Init(cmpFunc)
	index.SetMinRecord(minRecord)
	from.addIndex(
		index,
		func(old, new g.Option[F]) {
			index.Change(optionMap(mapFunc, old), optionMap(mapFunc, new))
			panicif.NotEq(from.Len(), index.Len())
		},
	)
	return index
}

//nolint:unused // false positive with generics: implements tableInterface, called via interface
func (me *table[R]) addIndex(_ genericRelation, trigger triggerFunc[R]) {
	me.indexTriggers = append(me.indexTriggers, trigger)
}

// Like generics.Option.Map, which needs Go 1.27 for generic methods. generics/option.Map does the
// same but is deprecated.
//
// TODO: When the minimum Go version is back to 1.27 or later, remove this and switch callers back
// to the generic method form, e.g. old.Map(f) instead of optionMap(f, old).
func optionMap[T, U any](f func(T) U, in g.Option[T]) (out g.Option[U]) {
	if in.Ok {
		out = g.Some(f(in.Value))
	}
	return
}
