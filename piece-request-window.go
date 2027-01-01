package torrent

// The chunks of a piece that may be requested from peers, as a half-open range of chunk indexes
// within the piece.
type pieceRequestWindow struct {
	begin, end chunkIndexType
}

// SetRequestWindow limits requests to peers for this piece to the chunks that overlap the byte
// range [begin, end) of the piece. Chunks outside the window are not requested, and requests
// already made for them are cancelled. The chunks inside it are requested in order from begin, as
// usual.
//
// This is for callers that read a piece before it is complete (see Reader.SetResponsive) and know
// which part of it they need: a seek into the middle of a large piece then waits for the chunk
// under the reader, not for everything before it. It decides nothing about priority: the piece
// must still be wanted, by a Reader, File or Piece priority, for its window to be requested.
//
// A piece whose window leaves chunks out never completes, and so is never hash checked, until the
// window is widened. Readers that are not responsive will block on such a piece. The window is the
// caller's to maintain: it stays until it is set again, wherever any Reader has moved to since. It
// does not apply to web seeds.
//
// A window with begin >= end stops all requests for the piece, and cancels those made. One that
// covers the whole piece is the same as none.
func (p Piece) SetRequestWindow(begin, end int64) {
	p.t.cl.lock()
	defer p.t.cl.unlock()
	p.t.setPieceRequestWindow(p.Index(), begin, end)
}

func (t *Torrent) setPieceRequestWindow(piece pieceIndex, begin, end int64) {
	if !t.haveInfo() {
		return
	}
	chunkSize := int64(t.chunkSize)
	numChunks := t.pieceNumChunks(piece)
	pieceLength := int64(t.pieceLength(piece))
	begin = min(max(begin, 0), pieceLength)
	end = min(end, pieceLength)
	w := pieceRequestWindow{begin: numChunks, end: numChunks}
	if begin < pieceLength {
		w.begin = chunkIndexType(begin / chunkSize)
	}
	if end <= begin {
		w.end = w.begin
	} else if end < pieceLength {
		w.end = chunkIndexType((end + chunkSize - 1) / chunkSize)
	}
	old, had := t.pieceRequestWindows[piece]
	if w.begin == 0 && w.end == numChunks {
		// The whole piece: the same as no window.
		if !had {
			return
		}
		delete(t.pieceRequestWindows, piece)
	} else {
		if had && old == w {
			return
		}
		if t.pieceRequestWindows == nil {
			t.pieceRequestWindows = make(map[pieceIndex]pieceRequestWindow)
		}
		t.pieceRequestWindows[piece] = w
		// Nothing cancels a request because it stopped being desired, so do it here.
		first := t.pieceRequestIndexBegin(piece)
		for chunk := chunkIndexType(0); chunk < numChunks; chunk++ {
			if chunk < w.begin || chunk >= w.end {
				t.cancelRequest(first + chunk)
			}
		}
	}
	t.pieceRequestWindowChanged(piece)
}

// Has peers that could serve the piece reconsider what they are asking for, if they have nothing
// outstanding. A peer with requests out picks up the change when it next runs dry: updating it
// now would add a few requests to a full pipeline, and the pipeline is sized by how many one
// update adds.
func (t *Torrent) pieceRequestWindowChanged(piece pieceIndex) {
	t.updatePeerRequestsForPiece(piece, "piece request window changed")
}

// The request indexes of the piece that may be requested: all of them, unless
// Piece.SetRequestWindow narrowed it.
func (t *Torrent) pieceRequestIndexWindow(piece pieceIndex) (begin, end RequestIndex) {
	begin = t.pieceRequestIndexBegin(piece)
	if w, ok := t.pieceRequestWindows[piece]; ok {
		return begin + w.begin, begin + w.end
	}
	return begin, begin + t.pieceNumChunks(piece)
}
