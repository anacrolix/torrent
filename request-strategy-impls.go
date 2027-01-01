package torrent

import (
	g "github.com/anacrolix/generics"

	requestStrategy "github.com/anacrolix/torrent/internal/request-strategy"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

type requestStrategyInputCommon struct {
	maxUnverifiedBytes int64
}

func (r requestStrategyInputCommon) MaxUnverifiedBytes() int64 {
	return r.maxUnverifiedBytes
}

type requestStrategyInputMultiTorrent struct {
	requestStrategyInputCommon
	torrents map[metainfo.Hash]*Torrent
	capFunc  storage.TorrentCapacity
}

func (r requestStrategyInputMultiTorrent) Torrent(ih metainfo.Hash) requestStrategy.Torrent {
	return requestStrategyTorrent{g.MapMustGet(r.torrents, ih)}
}

func (r requestStrategyInputMultiTorrent) Capacity() (int64, bool) {
	return (*r.capFunc)()
}

// I don't think we need this for correctness purposes, but it must be faster to look up the Torrent
// input because it's locked to a given Torrent. It would be easy enough to drop in the
// multi-torrent version in this place and compare. TODO: With unique.Handle on infohash, this would
// not be necessary anymore. I don't think it's provided any performance benefit for some time now.
type requestStrategyInputSingleTorrent struct {
	requestStrategyInputCommon
	t *Torrent
}

func (r requestStrategyInputSingleTorrent) Torrent(_ metainfo.Hash) requestStrategy.Torrent {
	return requestStrategyTorrent{r.t}
}

func (r requestStrategyInputSingleTorrent) Capacity() (cap int64, capped bool) {
	return 0, false
}

var _ requestStrategy.Input = requestStrategyInputSingleTorrent{}

// getRequestStrategyInputCommon returns request strategy Input implementation common to all inputs.
func (cl *Client) getRequestStrategyInputCommon() requestStrategyInputCommon {
	return requestStrategyInputCommon{cl.config.MaxUnverifiedBytes}
}

// Wraps a Torrent to provide request-strategy.Torrent interface.
type requestStrategyTorrent struct {
	t *Torrent
}

func (r requestStrategyTorrent) PieceRequest(i int) bool {
	return r.t.piece(i).effectivePriority() > PiecePriorityNone
}

func (r requestStrategyTorrent) PieceCountUnverified(i int) bool {
	p := r.t.piece(i)
	s := p.state()
	return s.check != pieceCheckIdle || p.queuedForHash()
}

func (r requestStrategyTorrent) PieceLength() int64 {
	return r.t.info.PieceLength
}

var _ requestStrategy.Torrent = requestStrategyTorrent{}

// Input for requests to peers, which is subject to Piece.SetRequestWindow.
type peerRequestStrategyInput struct {
	requestStrategy.Input
}

func (r peerRequestStrategyInput) Torrent(ih metainfo.Hash) requestStrategy.Torrent {
	return peerRequestStrategyTorrent{r.Input.Torrent(ih)}
}

type peerRequestStrategyTorrent struct {
	requestStrategy.Torrent
}

// A piece that was stopped before any of it arrived has no unverified bytes, and won't get any. It
// must not use up MaxUnverifiedBytes, or the pieces after it might never be requested.
func (r peerRequestStrategyTorrent) PieceRequest(i int) bool {
	if !r.Torrent.PieceRequest(i) {
		return false
	}
	t := r.Torrent.(requestStrategyTorrent).t
	w, ok := t.pieceRequestWindows[i]
	return !ok || w.begin < w.end || t.piece(i).hasDirtyChunks()
}
