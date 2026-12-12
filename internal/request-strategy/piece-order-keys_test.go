package requestStrategy

import (
	"bytes"
	"math/rand"
	"testing"
	"unique"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/types"
)

func sign(i int) int {
	switch {
	case i < 0:
		return -1
	case i > 0:
		return 1
	}
	return 0
}

// The flattened keys must order exactly as pieceOrderLess does, and round-trip.
func TestPieceOrderKeysMatchLess(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	gen := func() PieceRequestOrderItem {
		var ih metainfo.Hash
		ih[r.Intn(20)] = byte(r.Intn(3))
		return PieceRequestOrderItem{
			Key: PieceRequestOrderKey{InfoHash: unique.Make(ih), Index: r.Intn(4) << uint(8*r.Intn(4))},
			State: PieceRequestOrderState{
				Availability: (r.Intn(5) - 2) << uint(8*r.Intn(4)),
				Priority:     piecePriority(r.Intn(int(types.PiecePriorityNow) + 1)),
				Partial:      r.Intn(2) == 0,
			},
		}
	}
	for range 200000 {
		a, b := gen(), gen()
		want := sign(pieceOrderLess(&a, &b).OrderingInt())
		if got := pieceOrderCompare(&a, &b); sign(got) != want {
			t.Fatalf("%+v vs %+v: less says %v, hand compare %v", a, b, want, got)
		}
		ka, kb := marshalPieceOrderKey(&a), marshalPieceOrderKey(&b)
		if got := bytes.Compare(ka[:], kb[:]); got != want {
			t.Fatalf("%+v vs %+v: less says %v, keys say %v", a, b, want, got)
		}
		wa, wb := ka.words(), kb.words()
		if got := comparePieceOrderWords(&wa, &wb); got != want {
			t.Fatalf("%+v vs %+v: less says %v, words say %v", a, b, want, got)
		}
		if back := ka.item(a.Key.InfoHash); back != a {
			t.Fatalf("%+v round-tripped to %+v", a, back)
		}
		pa, pb := makePackedItem(&a), makePackedItem(&b)
		if got := comparePackedItems(&pa, &pb); sign(got) != want {
			t.Fatalf("%+v vs %+v: less says %v, packed says %v", a, b, want, got)
		}
		if back := pa.item(); back != a {
			t.Fatalf("%+v round-tripped packed to %+v", a, back)
		}
		wi := makeWordsKeyedItem(&a)
		if back := wi.item(); back != a {
			t.Fatalf("%+v round-tripped words to %+v", a, back)
		}
	}
}

func forEachKind(b *testing.B, f func(b *testing.B, newBtree func() Btree)) {
	for _, kind := range PieceOrderKinds {
		b.Run("key="+kind, func(b *testing.B) {
			f(b, func() Btree { return NewBtreeKind(kind) })
		})
	}
}

func BenchmarkPieceOrderKeys(b *testing.B) {
	b.Run("Churn", func(b *testing.B) {
		forEachKind(b, func(b *testing.B, newBtree func() Btree) {
			benchmarkPieceRequestOrder(b, newBtree, func(int) {}, 2000)
		})
	})
	// Many torrents sharing one order (shared storage capacity): the infohash tiebreak matters.
	b.Run("ChurnManyTorrents", func(b *testing.B) {
		forEachKind(b, func(b *testing.B, newBtree func() Btree) {
			b.ReportAllocs()
			const numTorrents, numPieces = 64, 256
			ihs := make([]unique.Handle[metainfo.Hash], numTorrents)
			for i := range ihs {
				var h metainfo.Hash
				h[0], h[19] = byte(i), byte(i*7)
				ihs[i] = unique.Make(h)
			}
			for b.Loop() {
				pro := NewPieceOrder(newBtree(), numTorrents*numPieces)
				for avail := range 3 {
					for p := range numPieces {
						for _, ih := range ihs {
							pro.Add(PieceRequestOrderKey{ih, p}, PieceRequestOrderState{Availability: avail, Priority: 1})
						}
					}
				}
				for p := range numPieces {
					for _, ih := range ihs {
						pro.Delete(PieceRequestOrderKey{ih, p})
					}
				}
			}
		})
	})
	b.Run("ScanAll", func(b *testing.B) {
		forEachKind(b, func(b *testing.B, newBtree func() Btree) {
			ih := unique.Make(metainfo.Hash{})
			pro := NewPieceOrder(newBtree(), 0)
			for i := range 20000 {
				pro.Add(PieceRequestOrderKey{InfoHash: ih, Index: i}, PieceRequestOrderState{Priority: 1, Availability: i % 7})
			}
			b.ReportAllocs()
			for b.Loop() {
				n := 0
				pro.tree.Scan(func(item PieceRequestOrderItem) bool {
					n += item.Key.Index + int(item.State.Priority)
					return true
				})
				if n == 0 {
					b.Fatal()
				}
			}
		})
	})
	b.Run("Streaming", func(b *testing.B) {
		forEachKind(b, func(b *testing.B, newBtree func() Btree) {
			ih := unique.Make(metainfo.Hash{})
			pro := NewPieceOrder(newBtree(), 0)
			for i := range 20000 {
				priority := types.PiecePriorityNone
				if i >= 10000 && i < 10016 {
					priority = types.PiecePriorityReadahead
				}
				pro.Add(PieceRequestOrderKey{InfoHash: ih, Index: i}, PieceRequestOrderState{Priority: priority, Availability: 1})
			}
			input := testInput{&testTorrent{}}
			b.ReportAllocs()
			for b.Loop() {
				input.t.checked = input.t.checked[:0]
				GetRequestablePieces(input, pro, func(metainfo.Hash, int, PieceRequestOrderState) bool {
					return true
				})
			}
		})
	})
}
