package torrent

import (
	"fmt"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/anacrolix/torrent/internal/amortize"
	requestStrategy "github.com/anacrolix/torrent/internal/request-strategy"
)

// It's probably possible to track whether the piece moves around in the btree to be more efficient
// about triggering request updates.
func (t *Torrent) updatePieceRequestOrderPiece(pieceIndex int) (changed bool) {
	pro := t.getPieceRequestOrder()
	if pro == nil {
		return false
	}
	key := t.pieceRequestOrderKey(pieceIndex)
	// TODO: This might eject a piece that could count toward being unverified?
	pending := !t.ignorePieceForRequests(pieceIndex)
	if pending {
		newState := t.requestStrategyPieceOrderState(pieceIndex)
		old := pro.Add(key, newState)
		return old.Ok && old.Value != newState
	}
	return pro.Delete(key)
}

func (t *Torrent) deletePieceRequestOrder() {
	t.requestOrder = nil
}

func (t *Torrent) initPieceRequestOrder() {
	if t.storage == nil {
		return
	}
	// Only pending pieces are in the order, so don't reserve for all of them.
	t.requestOrder = requestStrategy.NewPieceOrder(requestStrategy.NewAjwernerBtree(), 0)
	t.initCapacityClamp()
}

func (t *Torrent) addRequestOrderPiece(i int) {
	pro := t.getPieceRequestOrder()
	if pro == nil {
		return
	}
	if !t.ignorePieceForRequests(i) {
		pro.Add(t.pieceRequestOrderKey(i), t.requestStrategyPieceOrderState(i))
	}
}

func (t *Torrent) getPieceRequestOrder() *requestStrategy.PieceRequestOrder {
	return t.requestOrder
}

func (t *Torrent) checkPendingPiecesMatchesRequestOrder() {
	if !amortize.Try() {
		return
	}
	t.assertPendingPiecesMatchRequestOrder()
}

// Panics if the pending pieces aren't the pieces wanted from the piece request order.
func (t *Torrent) assertPendingPiecesMatchRequestOrder() {
	if t.dataDownloadDisallowed.IsSet() {
		// Pending pieces are tracked by priority, but dataDownloadDisallowed makes
		// ignorePieceForRequests true for all of them, so they're dropped from the request
		// order while staying pending. The two legitimately diverge here.
		return
	}
	pro := t.getPieceRequestOrder()
	if pro == nil {
		// Not set up yet: v2 piece layers are applied while the info is still being set.
		return
	}
	short := *t.canonicalShortInfohash()
	var proBitmap roaring.Bitmap
	for item := range pro.Iter {
		if item.Key.InfoHash.Value() != short {
			continue
		}
		if item.State.Priority == PiecePriorityNone {
			continue
		}
		if t.ignorePieceForRequests(item.Key.Index) {
			continue
		}
		proBitmap.Add(uint32(item.Key.Index))
	}
	// Pieces without a hash stay pending so their v2 hashes are fetched, but can't be requested.
	pending := t._pendingPieces.Clone()
	t._pendingPieces.Iterate(func(i pieceIndex) bool {
		if !t.piece(i).haveHash() {
			pending.Remove(i)
		}
		return true
	})
	if !proBitmap.Equals(&pending.Bitmap) {
		intersection := roaring.And(&proBitmap, &pending.Bitmap)
		exclPro := roaring.AndNot(&proBitmap, intersection)
		exclPending := roaring.AndNot(&pending.Bitmap, intersection)
		panic(fmt.Sprintf("piece request order has %v and pending pieces has %v", exclPro.String(), exclPending.String()))
	}
}
