package torrent

import (
	"github.com/anacrolix/torrent/storage"
)

// ForgetChunks tells the Client that the chunks overlapping the byte range [begin, end) of the
// piece are no longer in storage, so that they count as not having arrived. The rest of the piece
// is kept: a responsive Reader can still read it, and if the piece is wanted only the forgotten
// chunks are requested again. A complete piece stops being complete, and is hash checked again
// when the chunks have come back.
//
// This is for storage that keeps less than a whole piece, such as a small cache in front of
// pieces of many megabytes. Dropping a whole piece needs nothing more than storage that reports
// it incomplete, and Piece.UpdateCompletion.
//
// release, if not nil, is called once the Client has forgotten the chunks, and before any of them
// can arrive again: that is where storage should let go of the bytes. It is called with the Client
// locked, so it must be quick and must not call into the Client. Storage that frees the bytes
// before or after this call instead races with chunks that arrive in between.
//
// It returns false, having changed nothing and without calling release, if the range covers no
// chunk, if the piece is being written to or hash checked, or if storage can't mark a complete
// piece as not complete. Try again later. It's always false for a complete piece if its storage
// isn't a storage.IncompleteDataKeeper: marking the piece not complete could lose the rest of it.
func (p Piece) ForgetChunks(begin, end int64, release func()) bool {
	p.t.cl.lock()
	defer p.t.cl.unlock()
	return p.t.forgetPieceChunks(p.Index(), begin, end, release)
}

func (t *Torrent) forgetPieceChunks(piece pieceIndex, begin, end int64, release func()) bool {
	if !t.haveInfo() || t.closed.IsSet() || t.storage == nil {
		return false
	}
	p := t.piece(piece)
	chunkSize := int64(t.chunkSize)
	numChunks := t.pieceNumChunks(piece)
	pieceLength := int64(t.pieceLength(piece))
	begin = max(begin, 0)
	end = min(end, pieceLength)
	if end <= begin {
		return false
	}
	firstChunk := chunkIndexType(begin / chunkSize)
	endChunk := numChunks
	if end < pieceLength {
		endChunk = chunkIndexType((end + chunkSize - 1) / chunkSize)
	}
	// A write in flight has its chunk marked as arrived already, and a check reads the whole
	// piece: neither may find the bytes gone.
	if p.pendingWritesCount() != 0 ||
		t.pieceQueuedForHash(piece) ||
		p.state().check != pieceCheckIdle {
		return false
	}
	pieceBegin := t.pieceRequestIndexBegin(piece)
	forgetBegin := uint64(pieceBegin + firstChunk)
	forgetEnd := uint64(pieceBegin + endChunk)
	if !t.pieceComplete(piece) {
		t.dirtyChunks.RemoveRange(forgetBegin, forgetEnd)
		if release != nil {
			release()
		}
		t.updatePieceRequestOrderPiece(piece)
		t.updatePeerRequestsForPiece(piece, "piece chunks forgotten")
		t.deferPublishPieceStateChange(piece)
		return true
	}
	// A complete piece has no chunk state: it becomes an incomplete one with every chunk arrived
	// but those forgotten.
	ps := p.Storage()
	if k, ok := ps.PieceImpl.(storage.IncompleteDataKeeper); !ok || !k.KeepsDataWhenNotComplete() {
		return false
	}
	if err := ps.MarkNotComplete(); err != nil {
		t.slogger().Error("marking piece not complete to forget chunks", "piece", piece, "err", err)
		return false
	}
	if c := t.pieceCompleteUncached(piece); c.Err != nil || !c.Ok || c.Complete {
		return false
	}
	t.dirtyChunks.AddRange(uint64(pieceBegin), uint64(pieceBegin+numChunks))
	t.dirtyChunks.RemoveRange(forgetBegin, forgetEnd)
	// Takes the piece out of the completed set, and has peers asked for it if it's wanted.
	t.updatePieceCompletion(piece)
	if release != nil {
		release()
	}
	return true
}
