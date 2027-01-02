package requestStrategy

import (
	"bytes"
	"cmp"

	"github.com/anacrolix/multiless"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/types"
)

type (
	RequestIndex  uint32
	ChunkIndex    = RequestIndex
	Request       = types.Request
	piecePriority = types.PiecePriority
	// This can be made into a type-param later, will be great for testing.
	ChunkSpec = types.ChunkSpec
)

// Piece request ordering factoring in storage limits, user-assigned priority, network availability.
// Is it missing the random piece affinity assigned per torrent? Can we do that deterministically
// per-client?
func pieceOrderLess(i, j *PieceRequestOrderItem) multiless.Computation {
	return multiless.New().Then(cmp.Compare(
		int(j.State.Priority), int(i.State.Priority),
		// TODO: Should we match on complete here to prevent churn when availability changes? (Answer: Yes).
	)).Bool(
		j.State.Partial, i.State.Partial,
	).Then(cmp.Compare(
		// If this is done with relative availability, do we lose some determinism? If completeness
		// is used, would that push this far enough down? What happens if we have a piece in the
		// order, but it has availability 0?
		i.State.Availability, j.State.Availability,
	)).Then(cmp.Compare(
		i.Key.Index, j.Key.Index,
	)).Lazy(func() multiless.Computation {
		a := i.Key.InfoHash.Value()
		b := j.Key.InfoHash.Value()
		return multiless.New().Then(bytes.Compare(a[:], b[:]))
	})
}

// This did return true if the piece should be considered against the unverified bytes limit. But
// that would cause thrashing on completion: The order should be stable. This is now a 3-tuple
// iterator.
type RequestPieceFunc func(ih metainfo.Hash, pieceIndex int, orderState PieceRequestOrderState) RequestPieceResult

// What the RequestPieceFunc did with a piece.
type RequestPieceResult int

const (
	// Stop iteration.
	RequestPieceStop RequestPieceResult = iota
	// The piece is being considered for requests, so it counts toward the unverified bytes limit.
	RequestPieceConsidered
	// The caller can't make requests for this piece (e.g. the peer doesn't have it), so no
	// unverified bytes will result from it and it doesn't count toward the unverified bytes limit.
	RequestPieceSkipped
)

// Calls f with requestable pieces in order. Returns false if iteration should stop.
func GetRequestablePieces(
	input Input, pro *PieceRequestOrder,
	// Pieces submitted to this callback passed Piece.Request and so are ready for immediate
	// download.
	requestPiece RequestPieceFunc,
) bool {
	// Storage capacity left for this run, keyed by the storage capacity pointer on the storage
	// TorrentImpl. A nil value means no capacity limit.
	var storageLeft *int64
	if cap, ok := input.Capacity(); ok {
		storageLeft = &cap
	}
	var (
		allTorrentsUnverifiedBytes int64
		maxUnverifiedBytes         = input.MaxUnverifiedBytes()
	)
	for item := range pro.tree.Scan {
		// The order is by priority first, so no piece from here on is wanted. Scanning them
		// anyway checks every incomplete piece, under the client lock, on every request update
		// of every peer.
		if item.State.Priority == types.PiecePriorityNone {
			break
		}
		ih := item.Key.InfoHash.Value()
		t := input.Torrent(ih)
		pieceLength := t.PieceLength()
		// Storage limits will always apply against requestable pieces, since we need to keep the
		// highest priority pieces, even if they're complete or in an undesirable state.
		if storageLeft != nil {
			if *storageLeft < pieceLength {
				break
			}
			*storageLeft -= pieceLength
		}
		if t.PieceRequest(item.Key.Index) {
			switch requestPiece(ih, item.Key.Index, item.State) {
			case RequestPieceStop:
				return false
			case RequestPieceSkipped:
				// No blocks are being considered from this piece, so it won't result in
				// unverified bytes.
				continue
			}
		} else if !t.PieceCountUnverified(item.Key.Index) {
			// The piece is pristine, and we're not considering it for requests.
			continue
		}
		allTorrentsUnverifiedBytes += pieceLength
		if maxUnverifiedBytes != 0 && allTorrentsUnverifiedBytes >= maxUnverifiedBytes {
			break
		}
	}
	return true
}

type Input interface {
	Torrent(metainfo.Hash) Torrent
	// Storage capacity, shared among all Torrents with the same storage.TorrentCapacity pointer in
	// their storage.Torrent references.
	Capacity() (cap int64, capped bool)
	// Across all the Torrents. This might be partitioned by storage capacity key now.
	MaxUnverifiedBytes() int64
}
