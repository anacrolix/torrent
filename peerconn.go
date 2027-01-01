package torrent

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/bits"
	"math/rand"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/anacrolix/chansync"
	g "github.com/anacrolix/generics"
	"github.com/anacrolix/log"
	"github.com/anacrolix/missinggo/v2/panicif"
	"github.com/anacrolix/multiless"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/internal/fast"
	peerWire "github.com/anacrolix/torrent/internal/peer-wire"
	requestStrategy "github.com/anacrolix/torrent/internal/request-strategy"

	"github.com/anacrolix/torrent/merkle"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/mse"
	pp "github.com/anacrolix/torrent/peer_protocol"
	utHolepunch "github.com/anacrolix/torrent/peer_protocol/ut-holepunch"
)

type PeerStatus struct {
	Id  PeerID
	Ok  bool
	Err string // see https://github.com/golang/go/issues/5161
}

// Maintains the state of a BitTorrent-protocol based connection with a peer.
type PeerConn struct {
	// First for the alignment of its stats.
	chunkSourceState
	closedState

	cl *Client
	t  *Torrent

	callbacks *Callbacks

	RemoteAddr PeerRemoteAddr
	Discovery  PeerSource
	trusted    bool

	logger  log.Logger
	slogger *slog.Logger

	// Set for peers that can be banned by address.
	bannableAddr g.Option[bannableAddr]

	outgoing bool
	Network  string
	// The local address as observed by the remote peer. WebRTC seems to get this right without needing hints from the
	// config.
	localPublicAddr peerLocalPublicAddr
	// True if the connection is operating over MSE obfuscation.
	headerEncrypted bool
	cryptoMethod    mse.CryptoMethod

	lastMessageReceived time.Time
	completedHandshake  time.Time
	lastChunkSent       time.Time

	// Stuff controlled by the local peer.
	needRequestUpdate    updateRequestReason
	updateRequestsTimer  *releasedTimer
	lastRequestUpdate    time.Time
	peakRequests         maxRequests
	pacing               requestPacing
	lastBecameInterested time.Time
	priorInterest        time.Duration

	// What the peer told us in its extended handshake. Embedded so its fields, like
	// PeerExtensionIDs and PeerPrefersEncryption, keep their selectors on PeerConn.
	peerExtendedHandshake

	// The torrent whose download limiter limits this connection's reads (torrent-rate.go). Set
	// with t, and read by the reading goroutine, which can't take the client lock.
	limitedBy atomic.Pointer[Torrent]

	protocolLogger log.Logger

	// BEP 52
	v2 bool

	// BEP 16. We only tell the peer about one piece at a time (superSeedOffer), see superseed.go.
	superSeeding   bool
	superSeedOffer g.Option[pieceIndex]

	// A string that should identify the PeerConn's net.Conn endpoints. The net.Conn could
	// be wrapping WebRTC, uTP, or TCP etc. Used in writing the conn status for peers.
	connString string

	// What the peer sent in its BEP 3 handshake: PeerID and PeerExtensionBytes.
	peerHandshake

	// What we know about the peer from the BitTorrent messages exchanged with it: choke and
	// interest, claimed pieces, allowed fast, requests in both directions etc. It's nil once the
	// connection closes (see onWireClosed), so recording anything after that panics, and getters
	// like PeerPieces report nothing.
	wireState *peerWire.State

	// The local extended protocols to advertise in the extended handshake, and to support receiving
	// from the peer. This will point to the Client default when the PeerConnAdded callback is
	// invoked. Do not modify this, point it to your own instance. Do not modify the destination
	// after returning from the callback.
	LocalLtepProtocolMap *LocalLtepProtocolMap

	// The actual Conn, used for closing, and setting socket options. Do not use methods on this
	// while holding any mutexes.
	conn net.Conn
	// The Reader and Writer for this Conn, with hooks installed for stats,
	// limiting, deadlines etc.
	w io.Writer
	r io.Reader

	messageWriter peerConnMsgWriter

	uploadTimer *time.Timer
	pex         pexConnState

	// Our outstanding requests and cancels awaiting replies, by RequestIndex, for the request
	// strategy. wireState has the same requests as sent on the wire. Use requestIndexes.
	requestState requestStrategy.PeerRequestState

	// Outstanding peer requests (see wireState) are either waiting to be read from storage, or ready to
	// be uploaded.
	unreadPeerRequests map[Request]struct{}
	readyPeerRequests  map[Request]peerRequestData
	// Total peer request data buffered has decreased, so the server can read more.
	peerRequestDataAllocDecreased chansync.BroadcastCond
	// A routine is handling buffering peer request data.
	peerRequestServerRunning bool

	// Set true after we've added our ConnStats generated during handshake to other ConnStat
	// instances as determined when the *Torrent became known.
	reconciledHandshakeStats bool
}

func (cn *PeerConn) lastWriteUploadRate() float64 {
	cn.messageWriter.mu.Lock()
	defer cn.messageWriter.mu.Unlock()
	return cn.messageWriter.dataUploadRate
}

func (cn *PeerConn) pexStatus() string {
	if !cn.bitExtensionEnabled(pp.ExtensionBitLtep) {
		return "extended protocol disabled"
	}
	if cn.PeerExtensionIDs == nil {
		return "pending extended handshake"
	}
	if !cn.supportsExtension(pp.ExtensionNamePex) {
		return "unsupported"
	}
	return fmt.Sprintf(
		"%v conns, %v unsent events",
		cn.wireState.NumPeerPexLiveConns(),
		cn.pex.numPending(),
	)
}

func (cn *PeerConn) writeStatus(w io.Writer) {
	// \t isn't preserved in <pre> blocks?
	if cn.closed.IsSet() {
		fmt.Fprint(w, "CLOSED: ")
	}
	fmt.Fprintln(w, strings.Join(cn.statusLines(), "\n"))
	cn.writeConnStatus(w)
	cn.chunkSourceState.writeStatus(w)
}

func (cn *PeerConn) source() *chunkSourceState {
	return &cn.chunkSourceState
}

func (cn *PeerConn) Stats() (ret PeerStats) {
	l := cn.locker()
	l.RLock()
	defer l.RUnlock()
	ret = cn.baseStats()
	ret.LastWriteUploadRate = cn.lastWriteUploadRate()
	ret.RemotePieceCount = cn.remotePieceCount()
	return
}

func (cn *PeerConn) Close() error {
	l := cn.locker()
	l.Lock()
	defer l.Unlock()
	cn.close()
	return nil
}

// Returns the PeerConn from a ChunkSource if it is one. Always succeeds on a PeerConn.
func (cn *PeerConn) TryAsPeerConn() (*PeerConn, bool) { return cn, true }

func (cn *PeerConn) statusLines() []string {
	return []string{
		cn.connString,
		fmt.Sprintf("peer id: %+q", cn.PeerID),
		fmt.Sprintf("extensions: %v", cn.PeerExtensionBytes),
		fmt.Sprintf("ltep extensions: %v", cn.PeerExtensionIDs),
		fmt.Sprintf("pex: %s", cn.pexStatus()),
		fmt.Sprintf(
			"reqq: %d+%v/(%d/%d):%d/%d, flags: %s",
			cn.requestIndexes().Requests.GetCardinality(),
			cn.requestIndexes().Cancelled.GetCardinality(),
			cn.nominalMaxRequests(),
			cn.PeerMaxRequests,
			cn.numPeerRequests(),
			localClientReqq,
			cn.statusFlags(),
		),
	}
}

// Returns true if the connection is over IPv6.
func (cn *PeerConn) ipv6() bool {
	ip := cn.remoteIp()
	if ip.To4() != nil {
		return false
	}
	return len(ip) == net.IPv6len
}

// Returns true the if the dialer/initiator has the higher client peer ID. See
// https://github.com/arvidn/libtorrent/blame/272828e1cc37b042dfbbafa539222d8533e99755/src/bt_peer_connection.cpp#L3536-L3557.
// As far as I can tell, Transmission just keeps the oldest connection.
func (cn *PeerConn) isPreferredDirection() bool {
	// True if our client peer ID is higher than the remote's peer ID.
	return bytes.Compare(cn.PeerID[:], cn.t.cl.peerID[:]) < 0 == cn.outgoing
}

// Returns whether the left connection should be preferred over the right one,
// considering only their networking properties. If ok is false, we can't
// decide.
func (l *PeerConn) hasPreferredNetworkOver(r *PeerConn) bool {
	var ml multiless.Computation
	ml = ml.Bool(r.isPreferredDirection(), l.isPreferredDirection())
	ml = ml.Bool(l.utp(), r.utp())
	ml = ml.Bool(r.ipv6(), l.ipv6())
	return ml.Less()
}

func (cn *PeerConn) peerMinPieces() pieceIndex {
	if cn.wireState == nil {
		return 0
	}
	return cn.wireState.PeerMinPieces()
}

func (cn *PeerConn) peerHasAllPieces() (all, known bool) {
	if cn.wireState == nil {
		return false, false
	}
	// The Torrent isn't known until the handshake names it.
	var numPieces g.Option[pieceIndex]
	if cn.t != nil {
		numPieces = cn.t.numPiecesOption()
	}
	return cn.wireState.PeerHasAllPieces(numPieces)
}

func (cn *PeerConn) onGotInfo(info *metainfo.Info) {
	cn.setNumPieces(info.NumPieces())
	// PEX may have been enabled before we knew the torrent was private (BEP 27).
	if cn.t.isPrivate() && cn.pex.IsEnabled() {
		cn.pex.disable()
	}
}

// Correct the PeerPieces slice length. Return false if the existing slice is invalid, such as by
// receiving badly sized BITFIELD, or invalid HAVE messages.
func (cn *PeerConn) setNumPieces(num pieceIndex) {
	cn.wireState.GotInfo(num)
	cn.peerPiecesChanged()
}

func (cn *PeerConn) peerPieces() *roaring.Bitmap {
	if cn.wireState == nil {
		return &roaring.Bitmap{}
	}
	return &cn.wireState.PeerPieces().Bitmap
}

func (cn *PeerConn) connectionFlags() string {
	var sb strings.Builder
	add := func(s string) {
		if sb.Len() > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(s)
	}
	// From first relevant to last.
	add(string(cn.Discovery))
	if cn.utp() {
		add("U")
	}
	if cn.cryptoMethod == mse.CryptoMethodRC4 {
		add("E")
	} else if cn.headerEncrypted {
		add("e")
	}
	if cn.v2 {
		add("v2")
	} else {
		add("v1")
	}
	return sb.String()
}

func (cn *PeerConn) utp() bool {
	return parseNetworkString(cn.Network).Udp
}

func (cn *PeerConn) close() {
	if !cn.beginClose() {
		return
	}
	if cn.updateRequestsTimer != nil {
		cn.updateRequestsTimer.Stop()
	}
	if cn.t != nil {
		// Before the wireState, which has the peer's pieces, is dropped.
		cn.t.decPeerPieceAvailability(cn)
	}
	if cn.t != nil {
		// Removing the conn from the Torrent straight away means nothing there reaches it after its
		// wireState is gone. deletePeerConn calls onWireClosed.
		cn.t.deletePeerConn(cn)
	} else {
		cn.onWireClosed("PeerConn.onClose")
	}
	if cn.pex.IsEnabled() {
		cn.pex.Close()
	}
	cn.tickleWriter()
	if cn.conn != nil {
		go cn.conn.Close()
	}
	if cb := cn.callbacks.PeerConnClosed; cb != nil {
		cb(cn)
	}
	for _, f := range cn.callbacks.PeerClosed {
		f(cn)
	}
}

// Writes a message into the write buffer. Returns whether it's okay to keep writing. Writing is
// done asynchronously, so it may be that we're not able to honour backpressure from this method.
func (cn *PeerConn) write(msg pp.Message) bool {
	// We don't need to track bytes here because the connection's Writer has that behaviour injected
	// (although there's some delay between us buffering the message, and the connection writer
	// flushing it out.).
	notFull := cn.messageWriter.write(msg)
	// Last I checked only Piece messages affect stats, and we don't write those.
	cn.wroteMsg(&msg)
	cn.tickleWriter()
	return notFull
}

func (cn *PeerConn) requestMetadataPiece(index int) {
	eID := cn.PeerExtensionIDs[pp.ExtensionNameMetadata]
	if eID == pp.ExtensionDeleteNumber {
		return
	}
	if !cn.wireState.SentMetadataRequest(index) {
		return
	}
	cn.protocolLogger.WithDefaultLevel(log.Debug).Printf("requesting metadata piece %d", index)
	cn.write(pp.MetadataExtensionRequestMsg(eID, index))
}

func (cn *PeerConn) requestedMetadataPiece(index int) bool {
	return cn.wireState.MetadataPieceRequested(index)
}

func (cn *PeerConn) onPeerSentCancel(r Request) {
	known, sendReject := cn.wireState.RecvCancel(r)
	if !known {
		torrent.Add("unexpected cancels received", 1)
		return
	}
	cn.dropLocalPeerRequest(r)
	if sendReject {
		cn.write(r.ToMsg(pp.Reject))
	}
}

// Drops our buffers for a peer request that's no longer outstanding in wireState.
func (me *PeerConn) dropLocalPeerRequest(r Request) {
	delete(me.unreadPeerRequests, r)
	me.deleteReadyPeerRequest(r)
}

func (me *PeerConn) havePeerRequest(r Request) bool {
	return me.wireState.HavePeerRequest(r)
}

// The peer request is outstanding and its data hasn't been read from storage.
func (me *PeerConn) unreadPeerRequest(r Request) bool {
	return g.MapContains(me.unreadPeerRequests, r)
}

// Queues a peer request accepted by wireState to be read from storage.
func (me *PeerConn) addPeerRequest(r Request) {
	panicif.False(me.wireState.HavePeerRequest(r))
	g.MakeMapIfNilWithCap(&me.unreadPeerRequests, localClientReqq)
	me.unreadPeerRequests[r] = struct{}{}
}

func (cn *PeerConn) choke(msg messageWriter) (more bool) {
	changed, droppedPeerRequests := cn.wireState.SentChoke()
	if !changed {
		return true
	}
	more = msg(pp.Message{
		Type: pp.Choke,
	})
	if droppedPeerRequests {
		cn.dropAllLocalPeerRequests()
	}
	return
}

// Drops our buffers for the peer's requests, after wireState has forgotten them all.
func (cn *PeerConn) dropAllLocalPeerRequests() {
	panicif.NotZero(cn.wireState.NumPeerRequests())
	cn.releaseLocalPeerRequests()
}

// Drops our read queue and buffered data for peer requests, whatever wireState says.
func (cn *PeerConn) releaseLocalPeerRequests() {
	clear(cn.unreadPeerRequests)
	for _, prd := range cn.readyPeerRequests {
		cn.releasePeerRequestData(prd)
	}
	clear(cn.readyPeerRequests)
}

func (cn *PeerConn) unchoke(msg func(pp.Message) bool) bool {
	if !cn.wireState.SentUnchoke() {
		return true
	}
	return msg(pp.Message{
		Type: pp.Unchoke,
	})
}

func (pc *PeerConn) writeInterested(interested bool) bool {
	return pc.write(pp.Message{
		Type: func() pp.MessageType {
			if interested {
				return pp.Interested
			} else {
				return pp.NotInterested
			}
		}(),
	})
}

// The final piece to actually commit to a request. Typically, this sends or begins handling the
// request.
func (me *PeerConn) _request(r Request) bool {
	return me.write(pp.Message{
		Type:   pp.Request,
		Index:  r.Index,
		Begin:  r.Begin,
		Length: r.Length,
	})
}

// Sends a Cancel for a request that's already been recorded as cancelled in wireState.
func (me *PeerConn) handleCancel(r RequestIndex) {
	me.write(makeCancelMessage(me.t.requestIndexToRequest(r)))
}

func (cn *PeerConn) fillWriteBuffer() {
	if cn.messageWriter.writeBuffer.Len() > writeBufferLowWaterLen {
		// Fully committing to our max requests requires sufficient space (see
		// maxLocalToRemoteRequests). Flush what we have instead. We also prefer always to make
		// requests than to do PEX or upload, so we short-circuit before handling those. Any update
		// request reason will not be cleared, so we'll come right back here when there's space. We
		// can't do this in maybeUpdateActualRequestState because it's a method on Peer and has no
		// knowledge of write buffers.
		return
	}
	cn.requestMissingHashes()
	cn.maybeUpdateActualRequestState()
	if cn.pex.IsEnabled() {
		if flow := cn.pex.Share(cn.wireState, cn.write); !flow {
			return
		}
	}
	cn.upload(cn.write)
}

func (cn *PeerConn) have(piece pieceIndex) {
	if !cn.wireState.SentHave(piece) {
		return
	}
	cn.write(pp.Message{
		Type:  pp.Have,
		Index: pp.Integer(piece),
	})
}

func (cn *PeerConn) postBitfield() {
	if !cn.wireState.NoHavesAnnounced() {
		panic("bitfield must be first have-related message sent")
	}
	if !cn.t.haveAnyPieces() {
		return
	}
	cn.write(pp.Message{
		Type:     pp.Bitfield,
		Bitfield: cn.t.bitfield(),
	})
	panicif.Err(cn.wireState.SentBitfield(&cn.t._completedPieces.Bitmap))
}

// sendAllowedFastSet computes the BEP 6 Allowed Fast Set for the remote peer
// and sends one AllowedFast message per piece in the set. Callers must ensure
// fastEnabled() and torrent metadata are available; the function is a no-op
// when those preconditions don't hold or when the peer's address is not IPv4
// (BEP 6 defines the algorithm only for IPv4).
func (cn *PeerConn) sendAllowedFastSet() {
	numPieces := uint32(cn.t.numPieces())
	if numPieces == 0 {
		return
	}
	ip := cn.remoteIp()
	if ip == nil {
		return
	}
	// BEP 6 derives the fast set from the BitTorrent v1 info hash. Torrents
	// without a v1 hash (rare, v2-only) cannot produce a verifiable set.
	if !cn.t.infoHash.Ok {
		return
	}
	set := fast.GenerateFastSet(fast.DefaultK, numPieces, cn.t.infoHash.Value, ip)
	for _, idx := range set {
		cn.write(pp.Message{
			Type:  pp.AllowedFast,
			Index: pp.Integer(idx),
		})
		torrent.Add("allowed fasts sent", 1)
	}
}

func (cn *PeerConn) handleOnNeedUpdateRequests() {
	// The writer determines the request state as needed when it can write.
	cn.tickleWriter()
}

func (cn *PeerConn) peerSentHave(piece pieceIndex) error {
	added, err := cn.wireState.RecvHave(piece, cn.t.numPiecesOption())
	if err != nil || !added {
		return err
	}
	cn.t.incPieceAvailability(piece)
	if cn.t.wantPieceIndex(piece) {
		cn.onNeedUpdateRequests("have")
	}
	cn.peerPiecesChanged()
	return nil
}

func (cn *PeerConn) peerSentBitfield(bf []bool) error {
	change, err := cn.wireState.RecvBitfield(bf, cn.t.numPiecesOption())
	if err != nil {
		return err
	}
	cn.applyPiecesChange(&change, "bitfield")
	return nil
}

func (cn *PeerConn) onPeerSentHaveAll() error {
	change := cn.wireState.RecvHaveAll()
	cn.applyPiecesChange(&change, "Peer.onPeerHasAllPieces")
	return nil
}

func (cn *PeerConn) peerSentHaveNone() error {
	change := cn.wireState.RecvHaveNone()
	cn.applyPiecesChange(&change, "have none")
	return nil
}

// Applies the effects of a change in the peer's claimed pieces to the Torrent: piece availability,
// the set of conns with all pieces, and requests.
func (cn *PeerConn) applyPiecesChange(change *peerWire.PiecesChange, reason updateRequestReason) {
	t := cn.t
	if change.WasAll && !change.NowAll {
		t.deleteConnWithAllPieces(cn)
	}
	change.Lost.Iterate(func(x uint32) bool {
		t.decPieceAvailability(pieceIndex(x))
		return true
	})
	shouldUpdateRequests := false
	change.Gained.Iterate(func(x uint32) bool {
		pi := pieceIndex(x)
		if !shouldUpdateRequests && t.wantPieceIndex(pi) {
			shouldUpdateRequests = true
		}
		t.incPieceAvailability(pi)
		return true
	})
	if change.NowAll {
		t.addConnWithAllPieces(cn)
		shouldUpdateRequests = !t._pendingPieces.IsEmpty()
	}
	if shouldUpdateRequests {
		cn.onNeedUpdateRequests(reason)
	}
	cn.peerPiecesChanged()
}

func (c *PeerConn) requestPendingMetadata() {
	if c.t.haveInfo() {
		return
	}
	if c.PeerExtensionIDs[pp.ExtensionNameMetadata] == 0 {
		// Peer doesn't support this.
		return
	}
	// Request metadata pieces that we don't have in a random order.
	var pending []int
	for index := 0; index < c.t.metadataPieceCount(); index++ {
		if !c.t.haveMetadataPiece(index) && !c.requestedMetadataPiece(index) {
			pending = append(pending, index)
		}
	}
	rand.Shuffle(len(pending), func(i, j int) { pending[i], pending[j] = pending[j], pending[i] })
	for _, i := range pending {
		c.requestMetadataPiece(i)
	}
}

// The expvar keys counting messages written by type, built once rather than formatted for every
// message written.
var messagesWrittenOfTypeKeys = func() (keys [256]string) {
	for i := range keys {
		keys[i] = fmt.Sprintf("messages written of type %s", pp.MessageType(i))
	}
	return
}()

func (cn *PeerConn) wroteMsg(msg *pp.Message) {
	torrent.Add(messagesWrittenOfTypeKeys[msg.Type], 1)
	if msg.Type == pp.Extended {
		for name, id := range cn.PeerExtensionIDs {
			if id != msg.ExtendedID {
				continue
			}
			torrent.Add(fmt.Sprintf("Extended messages written for protocol %q", name), 1)
		}
	}
	cn.modifyRelevantConnStats(func(cs *ConnStats) { cs.wroteMsg(msg) })
}

func (cn *PeerConn) wroteBytes(n int64) {
	cn.modifyRelevantConnStats(add(n, func(cs *ConnStats) *Count { return &cs.BytesWritten }))
}

func (c *PeerConn) fastEnabled() bool {
	return c.wireState.Fast()
}

func (c *PeerConn) reject(r Request) {
	c.write(r.ToMsg(pp.Reject))
	// It is possible to reject a request before it's outstanding due to being invalid.
	c.wireState.SentReject(r)
	c.dropLocalPeerRequest(r)
}

func (c *PeerConn) maximumPeerRequestChunkLength() (_ g.Option[int]) {
	burst := -1
	if l := limiting(c.t.cl.config.UploadRateLimiter); l != nil {
		burst = l.Burst()
	}
	// The torrent's own upload limiter too: the smaller burst of the two.
	if l := limiting(c.t.rateLimiters.up.Load()); l != nil && (burst < 0 || l.Burst() < burst) {
		burst = l.Burst()
	}
	if burst < 0 {
		return
	}
	return g.Some(burst)
}

func (me *PeerConn) numPeerRequests() int {
	return me.wireState.NumPeerRequests()
}

// The power of two keys for requestedChunkLengthKey, formatted once rather than for every request
// read.
var requestedChunkLengthKeys = func() (keys [32]string) {
	for i := range keys {
		keys[i] = strconv.FormatUint(1<<i, 10)
	}
	return
}()

// The expvar key for a peer-requested chunk length. Lengths are peer-controlled, so only powers of
// two get their own key, keeping the number of keys in the global map bounded.
func requestedChunkLengthKey(l pp.Integer) string {
	if l != 0 && l&(l-1) == 0 {
		return requestedChunkLengthKeys[bits.TrailingZeros32(uint32(l))]
	}
	return "other"
}

// startFetch is for testing purposes currently.
func (c *PeerConn) onReadRequest(r Request, startFetch bool) error {
	requestedChunkLengths.Add(requestedChunkLengthKey(r.Length), 1)
	check, action := c.wireState.RecvRequest(r, localClientReqq)
	switch check {
	case peerWire.PeerRequestOk:
	case peerWire.PeerRequestDuplicate:
		torrent.Add("duplicate requests received", 1)
	case peerWire.PeerRequestWhileChoking:
		torrent.Add("requests received while choking", 1)
	case peerWire.PeerRequestQueueFull:
		torrent.Add("requests received while queue full", 1)
		// BEP 6 says we may close here if we choose.
	default:
		panic(check)
	}
	switch action {
	case peerWire.PeerRequestServe:
	case peerWire.PeerRequestIgnore:
		return nil
	case peerWire.PeerRequestReject:
		if check == peerWire.PeerRequestWhileChoking {
			torrent.Add("requests rejected while choking", 1)
		}
		c.reject(r)
		return nil
	case peerWire.PeerRequestError:
		return peerWire.ErrDuplicateRequest
	default:
		panic(action)
	}
	if opt := c.maximumPeerRequestChunkLength(); opt.Ok && int(r.Length) > opt.Value {
		err := fmt.Errorf("peer requested chunk too long (%v)", r.Length)
		// Brother ewwww...
		c.protocolLogger.Levelf(log.Warning, "%v", err.Error())
		if c.fastEnabled() {
			c.reject(r)
			return nil
		} else {
			return err
		}
	}
	if !c.t.havePiece(pieceIndex(r.Index)) {
		// TODO: Tell the peer we don't have the piece, and reject this request.
		requestsReceivedForMissingPieces.Add(1)
		return fmt.Errorf("peer requested piece we don't have: %v", r.Index.Int())
	}
	// In v2 and hybrid torrents peers see a file's last piece padded with zeros to the piece length
	// (BEP 47), so a request can run up to the piece length.
	pieceLength := pp.Integer(c.t.info.PieceLength)
	if !c.t.info.FilesArePieceAligned() {
		pieceLength = c.t.pieceLength(pieceIndex(r.Index))
	}
	// Check this after we know we have the piece, so that the piece length will be known.
	if chunkOverflowsPiece(r.ChunkSpec, pieceLength) {
		torrent.Add("bad requests received", 1)
		return errors.New("chunk overflows piece")
	}
	c.addPeerRequest(r)
	if startFetch {
		c.startPeerRequestServer()
	}
	return nil
}

func (c *PeerConn) startPeerRequestServer() {
	if !c.peerRequestServerRunning {
		go c.peerRequestServer()
		c.peerRequestServerRunning = true
	}
}

func (c *PeerConn) peerRequestServer() {
	c.locker().Lock()
again:
	if !c.closed.IsSet() {
		for r := range c.unreadPeerRequests {
			c.servePeerRequest(r)
			goto again
		}
	}
	panicif.False(c.peerRequestServerRunning)
	c.peerRequestServerRunning = false
	c.locker().Unlock()
}

func (c *PeerConn) peerRequestDataBuffered() (n int) {
	// TODO: Should we include a limit to the number of individual requests to keep N small, or keep
	// a counter elsewhere?
	for r := range c.readyPeerRequests {
		n += r.Length.Int()
	}
	return
}

func (c *PeerConn) waitForDataAlloc(size int) bool {
	maxAlloc := c.t.cl.config.MaxAllocPeerRequestDataPerConn
	locker := c.locker()
	for {
		if size > maxAlloc {
			c.slogger.Warn("peer request length exceeds MaxAllocPeerRequestDataPerConn",
				"requested", size,
				"max", maxAlloc)
			return false
		}
		if c.peerRequestDataBuffered()+size <= maxAlloc {
			return true
		}
		allocDecreased := c.peerRequestDataAllocDecreased.Signaled()
		locker.Unlock()
		select {
		case <-c.closedCtx.Done():
			locker.Lock()
			return false
		case <-allocDecreased:
		}
		c.locker().Lock()
	}
}

// Removes the ready peer request, handing its data to the caller, who becomes responsible for
// releasing it.
func (me *PeerConn) takeReadyPeerRequest(r Request) (prd peerRequestData, ok bool) {
	prd, ok = me.readyPeerRequests[r]
	if !ok {
		return
	}
	delete(me.readyPeerRequests, r)
	if len(prd.buf) > 0 {
		me.peerRequestDataAllocDecreased.Broadcast()
	}
	return
}

func (me *PeerConn) deleteReadyPeerRequest(r Request) {
	prd, ok := me.takeReadyPeerRequest(r)
	if ok {
		me.releasePeerRequestData(prd)
	}
}

// Handles an outstanding peer request. It's either rejected, or buffered for the writer.
func (c *PeerConn) servePeerRequest(r Request) {
	defer func() {
		// Prevent caller from stalling. It's either rejected or buffered.
		panicif.True(c.unreadPeerRequest(r))
	}()
	if !c.waitForDataAlloc(r.Length.Int()) {
		// Might have been removed while unlocked.
		if c.unreadPeerRequest(r) {
			c.useBestReject(r)
		}
		return
	}
	c.locker().Unlock()
	prd, err := c.readPeerRequestData(r)
	c.locker().Lock()
	if err != nil {
		c.peerRequestDataReadFailed(err, r)
		return
	}
	if !c.unreadPeerRequest(r) {
		c.slogger.Debug("read data for peer request but no longer wanted", "request", r)
		c.releasePeerRequestData(prd)
		return
	}
	g.MustDelete(c.unreadPeerRequests, r)
	g.MakeMapIfNil(&c.readyPeerRequests)
	c.readyPeerRequests[r] = prd
	c.tickleWriter()
}

// If this is maintained correctly, we might be able to support optional synchronous reading for
// chunk sending, the way it used to work.
func (c *PeerConn) peerRequestDataReadFailed(err error, r Request) {
	torrent.Add("peer request data read failures", 1)
	logLevel := log.Warning
	if c.t.hasStorageCap() || c.t.closed.IsSet() {
		// It's expected that pieces might drop. See
		// https://github.com/anacrolix/torrent/issues/702#issuecomment-1000953313. Also the torrent
		// may have been Dropped, and the user expects to own the files, see
		// https://github.com/anacrolix/torrent/issues/980.
		logLevel = log.Debug
	}
	c.logger.Levelf(logLevel, "error reading chunk for peer Request %v: %v", r, err)
	if c.t.closed.IsSet() || c.closed.IsSet() {
		// The conn is closing or closed, so there's nobody to reject to.
		c.dropLocalPeerRequest(r)
		return
	}
	i := pieceIndex(r.Index)
	if c.t.pieceComplete(i) {
		// There used to be more code here that just duplicated the following break. Piece
		// completions are currently cached, so I'm not sure how helpful this update is, except to
		// pull any completion changes pushed to the storage backend in failed reads that got us
		// here.
		c.t.updatePieceCompletion(i)
	}
	// We've probably dropped a piece from storage, but there's no way to communicate this to the
	// peer. If they ask for it again, we kick them allowing us to send them updated piece states if
	// we reconnect. TODO: Instead, we could just try to update them with Bitfield or HaveNone and
	// if they kick us for breaking protocol, on reconnect we will be compliant again (at least
	// initially).
	c.useBestReject(r)
}

// Reject a peer request using the best protocol support we have available.
func (c *PeerConn) useBestReject(r Request) {
	if c.fastEnabled() {
		c.reject(r)
	} else {
		if c.wireState.Choking() {
			// If fast isn't enabled, I think we would have wiped all peer requests when we last
			// choked, and requests while we're choking would be ignored. It could be possible that
			// a peer request data read completed concurrently to it being deleted elsewhere.
			c.protocolLogger.WithDefaultLevel(log.Warning).Printf("already choking peer, requests might not be rejected correctly")
		}
		// Choking a non-fast peer should cause them to flush all their requests.
		c.choke(c.write)
	}
}

// Data read from storage for a peer request. Requests of exactly the Torrent chunk size use the
// chunk pool, so pooled capacity matches the length charged against MaxAllocPeerRequestDataPerConn.
// Such buffers must be passed back to PeerConn.releasePeerRequestData when done.
type peerRequestData struct {
	buf []byte
	// Set if buf belongs to the Torrent chunk pool.
	poolPtr *[]byte
}

func (c *PeerConn) getPeerRequestData(n int) (prd peerRequestData) {
	if n == c.t.chunkSize.Int() {
		prd.poolPtr = c.t.chunkPool.Get()
		prd.buf = (*prd.poolPtr)[:n]
	} else {
		prd.buf = make([]byte, n)
	}
	return
}

func (c *PeerConn) releasePeerRequestData(prd peerRequestData) {
	if prd.poolPtr != nil {
		c.t.chunkPool.Put(prd.poolPtr)
	}
}

func (c *PeerConn) readPeerRequestData(r Request) (prd peerRequestData, err error) {
	prd = c.getPeerRequestData(r.Length.Int())
	p := c.t.info.Piece(int(r.Index))
	// Past the piece's data is the zero padding of v2 and hybrid torrents, see onReadRequest.
	dataEnd := c.t.pieceLength(pieceIndex(r.Index)).Int()
	b := prd.buf[:min(len(prd.buf), max(0, dataEnd-r.Begin.Int()))]
	clear(prd.buf[len(b):])
	n, err := c.t.readAt(b, p.Offset()+int64(r.Begin))
	if n == len(b) {
		if errors.Is(err, io.EOF) {
			err = nil
		}
	} else {
		if err == nil {
			panic("expected error")
		}
	}
	if err != nil {
		c.releasePeerRequestData(prd)
		prd = peerRequestData{}
	}
	return prd, err
}

func (c *PeerConn) logProtocolBehaviour(level log.Level, format string, arg ...interface{}) {
	c.protocolLogger.WithContextText(fmt.Sprintf(
		"peer id %q, ext v %q", c.PeerID, c.PeerClientName.Load(),
	)).SkipCallers(1).Levelf(level, format, arg...)
}

// Processes incoming BitTorrent wire-protocol messages. The client lock is held upon entry and
// exit. Returning will end the connection.
// Pings the peer's DHT node. Only the first Port message on a conn is acted on, so a peer can't
// make us send a ping per message.
func (c *PeerConn) onPeerSentPort(port uint16) {
	if !c.wireState.RecvPort() {
		return
	}
	ipa, ok := tryIpPortFromNetAddr(c.RemoteAddr)
	if !ok {
		return
	}
	pingAddr := net.UDPAddr{
		IP:   ipa.IP,
		Port: ipa.Port,
	}
	if port != 0 {
		pingAddr.Port = int(port)
	}
	c.t.cl.eachDhtServer(func(s DhtServer) {
		go s.Ping(&pingAddr)
	})
}

// Read loops reuse their 128 KiB read buffers: peers that connect and drop soon after the handshake
// would otherwise allocate a new one per connection.
var readLoopReaders sync.Pool

func getReadLoopReader(r io.Reader) *bufio.Reader {
	if br, ok := readLoopReaders.Get().(*bufio.Reader); ok {
		br.Reset(r)
		return br
	}
	return bufio.NewReaderSize(r, 1<<17)
}

func putReadLoopReader(br *bufio.Reader) {
	br.Reset(nil)
	readLoopReaders.Put(br)
}

func (c *PeerConn) mainReadLoop() (err error) {
	defer func() {
		if err != nil {
			torrent.Add("connection.mainReadLoop returned with error", 1)
		} else {
			torrent.Add("connection.mainReadLoop returned with no error", 1)
		}
	}()
	t := c.t
	cl := t.cl
	st := readLoopState{c: c}
	// Called with the Torrent's domain held. Everything here runs without it: state is only
	// touched from st.turn, which runs with the domain held (see Torrent.callDomainTurn), or in
	// exclusive mode.
	t.unlockDomain()
	defer func() {
		// The caller expects the domain back. Don't leave chunks half received.
		st.writeChunks()
		t.lockDomain()
		st.finishChunkWrites()
	}()
	br := getReadLoopReader(c.r)
	defer putReadLoopReader(br)
	decoder := pp.Decoder{
		R:         br,
		MaxLength: 4 * pp.Integer(max(int64(t.chunkSize), defaultChunkSize)),
		Pool:      &t.chunkPool,
	}
	for {
		// Chunks that have been written need their results applied before anything can block.
		writesPending := len(st.chunkWrites) != 0
		if !writesPending {
			// Replies to the peer are buffered by turns. Stop reading until the writer catches up.
			if wait, taken := c.messageWriter.readLoopShouldWait(); wait {
				select {
				case <-taken:
				case <-c.closed.Done():
				}
				if t.closed.IsSet() || c.closed.IsSet() {
					return nil
				}
				continue
			}
		}
		if st.next == len(st.msgs) && (!writesPending || fullMessageBuffered(decoder.R)) {
			st.decode(&decoder)
		}
		t.callDomainTurn(st.turn)
		if st.exclusivePending {
			// The next message may touch Client-wide state.
			st.exclusivePending = false
			cl.lock()
			st.handleNext()
			cl.unlock()
		}
		if st.done {
			return st.err
		}
		st.writeChunks()
	}
}

// What a conn's read loop hands to its turns. The read loop decodes messages and writes chunks to
// storage without holding the domain. Turns handle the messages and apply the results of the writes.
type readLoopState struct {
	c *PeerConn
	// Decoded messages. Those before next have been handled.
	msgs []pp.Message
	next int
	// An error from decoding the message that would follow msgs.
	decodeErr error
	// Chunks from Piece messages that have been handled. The read loop writes them to storage
	// after the turn that added them, and the next turn applies the results. They are batched so
	// that the write costs one turn rather than one per chunk.
	chunkWrites []bufferedChunkWrite
	// The next message must be handled in exclusive mode. See needsExclusive.
	exclusivePending bool
	// The read loop should return err, which may be nil.
	done bool
	err  error
}

// Messages that may touch Client-wide state, such as extension messages that add peers or
// metadata, are handled in exclusive mode rather than in a domain turn.
func needsExclusive(msg *pp.Message) bool {
	if msg.Keepalive {
		return false
	}
	switch msg.Type {
	case pp.Extended, pp.Port, pp.Hashes, pp.HashRequest:
		return true
	}
	return false
}

// Handles the next message. Reports false if the read loop is done.
func (st *readLoopState) handleNext() bool {
	c := st.c
	t := c.t
	msg := &st.msgs[st.next]
	st.next++
	// Do this before checking closed.
	if cb := c.callbacks.ReadMessage; cb != nil {
		cb(c, msg)
	}
	if t.closed.IsSet() || c.closed.IsSet() {
		st.done = true
		return false
	}
	err := c.handleMessage(msg, st)
	if err != nil {
		st.done = true
		st.err = err
		return false
	}
	return true
}

// Decodes a message, then any more that are already buffered and so can't block on the network.
func (st *readLoopState) decode(decoder *pp.Decoder) {
	clear(st.msgs)
	st.msgs = st.msgs[:0]
	st.next = 0
	for {
		st.msgs = append(st.msgs, pp.Message{})
		err := decoder.Decode(&st.msgs[len(st.msgs)-1])
		if err != nil {
			st.msgs = st.msgs[:len(st.msgs)-1]
			st.decodeErr = fmt.Errorf("decoding message: %w", err)
			return
		}
		if len(st.msgs) >= maxReadLoopBatch || !fullMessageBuffered(decoder.R) {
			return
		}
	}
}

// Writes handled chunks to storage. Called without the domain held.
func (st *readLoopState) writeChunks() {
	// The storage may be closed. Skip the writes; the Torrent state no longer matters.
	if st.c.t.closed.IsSet() {
		return
	}
	for i := range st.chunkWrites {
		cw := &st.chunkWrites[i]
		if !cw.written {
			cw.err = cw.w.write()
			cw.written = true
		}
	}
}

// Applies the results of chunk writes. Called with the domain held.
func (st *readLoopState) finishChunkWrites() {
	t := st.c.t
	for _, cw := range st.chunkWrites {
		if cw.written {
			t.finishChunkWrite(cw.w, cw.err)
		} else {
			// The Torrent closed before the chunk could be written.
			cw.w.pw.decrementPendingWrites()
		}
		t.chunkPool.Put(cw.piecePtr)
	}
	clear(st.chunkWrites)
	st.chunkWrites = st.chunkWrites[:0]
}

// Handles decoded messages until they run out, or the read loop has to do something first: write
// chunks to storage, or wait for the writer. Runs with the domain held, through
// Torrent.callDomainTurn.
func (st *readLoopState) turn() {
	c := st.c
	t := c.t
	st.finishChunkWrites()
	for st.next < len(st.msgs) {
		if t.closed.IsSet() || c.closed.IsSet() {
			break
		}
		msg := &st.msgs[st.next]
		// Keep batching chunk writes only while the next message is a Piece. Anything else must
		// see the batch's effects first.
		if len(st.chunkWrites) != 0 &&
			(len(st.chunkWrites) >= maxChunkWriteBatch || msg.Keepalive || msg.Type != pp.Piece) {
			return
		}
		// Replies to the peer are buffered from here. Let the read loop wait for the writer.
		if wait, _ := c.messageWriter.readLoopShouldWait(); wait {
			return
		}
		if needsExclusive(msg) {
			st.exclusivePending = true
			return
		}
		if !st.handleNext() {
			return
		}
	}
	if t.closed.IsSet() || c.closed.IsSet() {
		st.done = true
		return
	}
	if st.decodeErr != nil {
		st.done = true
		st.err = st.decodeErr
	}
}

// Handles a message from the peer. Called with the domain held, or in exclusive mode for messages
// that needsExclusive reports. Chunks to be written to storage are added to st.
func (c *PeerConn) handleMessage(msg *pp.Message, st *readLoopState) (err error) {
	t := c.t
	c.lastMessageReceived = time.Now()
	if msg.Keepalive {
		receivedKeepalives.Add(1)
		return nil
	}
	messageTypesReceived.Add(msg.Type.String(), 1)
	if msg.Type.FastExtension() && !c.fastEnabled() {
		runSafeExtraneous(func() { torrent.Add("fast messages received when extension is disabled", 1) })
		return fmt.Errorf("received fast extension message (type=%v) but extension is disabled", msg.Type)
	}
	switch msg.Type {
	case pp.Choke:
		changed, dropped := c.wireState.RecvChoke()
		if !changed {
			break
		}
		// With the fast extension, wireState keeps our requests outstanding: we wait for the
		// peer to either reject or satisfy them. Additionally, some peers may unchoke us and
		// resume where they left off, we don't want to have piled on to those chunks in the
		// meanwhile. I think a peer's ability to abuse this should be limited: they could let
		// us request a lot of stuff, then choke us and never reject, but they're only a single
		// peer, our chunk balancing should smooth over this abuse.
		c.onDroppedRequests(dropped, "choked by non-fast PeerConn")
		c.updateExpectingChunks()
	case pp.Unchoke:
		if !c.wireState.RecvUnchoke() {
			// Some clients do this for some reason. Transmission doesn't error on this, so we
			// won't for consistency.
			c.logProtocolBehaviour(log.Debug, "received unchoke when already unchoked")
			break
		}
		preservedCount := 0
		c.requestIndexes().Requests.Iterate(func(x RequestIndex) bool {
			if !c.wireState.PeerAllowedFast().Contains(c.t.pieceIndexOfRequestIndex(x)) {
				preservedCount++
			}
			return true
		})
		if preservedCount != 0 {
			// TODO: Yes this is a debug log but I'm not happy with the state of the logging lib
			// right now.
			c.protocolLogger.Levelf(log.Debug,
				"%v requests were preserved while being choked (fast=%v)",
				preservedCount,
				c.fastEnabled())

			torrent.Add("requestsPreservedThroughChoking", int64(preservedCount))
		}
		if !c.t._pendingPieces.IsEmpty() {
			c.onNeedUpdateRequests("unchoked")
		}
		c.updateExpectingChunks()
	case pp.Interested:
		c.wireState.RecvInterested(true)
		c.tickleWriter()
	case pp.NotInterested:
		c.wireState.RecvInterested(false)
		// We don't clear their requests since it isn't clear in the spec.
		// We'll probably choke them for this, which will clear them if
		// appropriate, and is clearly specified.
	case pp.Have:
		err = c.peerSentHave(pieceIndex(msg.Index))
	case pp.Bitfield:
		err = c.peerSentBitfield(msg.Bitfield)
	case pp.Request:
		r := newRequestFromMessage(msg)
		err = c.onReadRequest(r, true)
		if err != nil {
			err = fmt.Errorf("on reading request %v: %w", r, err)
		}
	case pp.Piece:
		c.doChunkReadStats(int64(len(msg.Piece)))
		var w *pendingChunkWrite
		w, err = c.receiveChunkPrologue(msg)
		if w != nil {
			// The batch owns the buffer until the chunk is written.
			st.chunkWrites = append(st.chunkWrites, bufferedChunkWrite{w: w, piecePtr: msg.PiecePtr})
		} else {
			t.chunkPool.Put(msg.PiecePtr)
		}
		msg.Piece = nil
		if err != nil {
			err = fmt.Errorf("receiving chunk: %w", err)
		}
	case pp.Cancel:
		req := newRequestFromMessage(msg)
		c.onPeerSentCancel(req)
	case pp.Port:
		c.onPeerSentPort(msg.Port)
	case pp.Suggest:
		torrent.Add("suggests received", 1)
		log.Fmsg("peer suggested piece %d", msg.Index).AddValues(c, msg.Index).LogLevel(log.Debug, c.t.logger)
		c.onNeedUpdateRequests("suggested")
	case pp.HaveAll:
		err = c.onPeerSentHaveAll()
	case pp.HaveNone:
		err = c.peerSentHaveNone()
	case pp.Reject:
		req := newRequestFromMessage(msg)
		if !c.remoteRejectedRequest(req) {
			err = fmt.Errorf("received invalid reject for request %v", req)
			c.protocolLogger.Levelf(log.Debug, "%v", err)
		}
	case pp.AllowedFast:
		torrent.Add("allowed fasts received", 1)
		log.Fmsg("peer allowed fast: %d", msg.Index).AddValues(c).LogLevel(log.Debug, c.t.logger)
		// Record the allowed-fast piece so requesting.go and shouldRequestWithoutBias
		// can serve requests for it while we are choked.
		if !c.wireState.RecvAllowedFast(pieceIndex(msg.Index), c.t.numPiecesOption()) {
			torrent.Add("allowed fasts ignored", 1)
			break
		}
		c.onNeedUpdateRequests("PeerConn.mainReadLoop allowed fast")
	case pp.Extended:
		err = c.onReadExtendedMsg(msg.ExtendedID, msg.ExtendedPayload)
	case pp.Hashes:
		err = c.onReadHashes(msg)
	case pp.HashRequest:
		err = c.onHashRequest(msg)
	case pp.HashReject:
		err = c.onReadHashReject(msg)
	default:
		err = fmt.Errorf("received unknown message type: %#v", msg.Type)
	}
	return err
}

func (c *PeerConn) onReadExtendedMsg(id pp.ExtensionNumber, payload []byte) (err error) {
	defer func() {
		// TODO: Should we still do this?
		if err != nil {
			// These clients use their own extension IDs for outgoing message
			// types, which is incorrect.
			if peerWire.UsesOwnExtensionIDs(c.PeerID) {
				err = nil
			}
		}
	}()
	t := c.t
	cl := t.cl
	{
		event := PeerConnReadExtensionMessageEvent{
			PeerConn:        c,
			ExtensionNumber: id,
			Payload:         payload,
		}
		for _, cb := range c.callbacks.PeerConnReadExtensionMessage {
			cb(event)
		}
	}
	if id == pp.HandshakeExtendedID {
		var d pp.ExtendedHandshakeMessage
		if err := bencode.Unmarshal(payload, &d); err != nil {
			c.protocolLogger.Printf("error parsing extended handshake message %q: %s", payload, err)
			return fmt.Errorf("unmarshalling extended handshake payload: %w", err)
		}
		// Trigger this callback after it's been processed. If you want to handle it yourself, you
		// should hook PeerConnReadExtensionMessage.
		if cb := c.callbacks.ReadExtendedHandshake; cb != nil {
			cb(c, &d)
		}
		for _, name := range peerWire.RecvExtendedHandshake(
			&c.peerExtendedHandshake, &d, maxPeerExtensionNames,
		) {
			peersSupportingExtension.add(string(name))
		}
		if d.MetadataSize != 0 {
			if err = checkMetadataSize(d.MetadataSize); err != nil {
				return fmt.Errorf("setting metadata size to %d: %w", d.MetadataSize, err)
			}
			c.wireState.RecvMetadataSize(d.MetadataSize)
			t.updateMetadataSize()
		}
		c.requestPendingMetadata()
		if !t.cl.config.DisablePEX {
			// The extended handshake can be repeated, only list the conn once.
			if !c.pex.Listed {
				t.pex.Add(c) // we learnt enough now
			}
			// This checks the extension is supported internally.
			c.pex.Init(c)
		}
		return nil
	}
	extensionName, builtin, err := c.LocalLtepProtocolMap.LookupId(id)
	if err != nil {
		return
	}
	if !builtin {
		// User should have taken care of this in PeerConnReadExtensionMessage callback.
		return nil
	}
	switch extensionName {
	case pp.ExtensionNameMetadata:
		err := cl.gotMetadataExtensionMsg(payload, t, c)
		if err != nil {
			return fmt.Errorf("handling metadata extension message: %w", err)
		}
		return nil
	case pp.ExtensionNamePex:
		if !c.pex.IsEnabled() {
			return nil // or hang-up maybe?
		}
		err = c.pex.Recv(c.wireState, payload)
		if err != nil {
			err = fmt.Errorf("receiving pex message: %w", err)
		}
		return
	case utHolepunch.ExtensionName:
		// BEP 55: "If the initiating peer does not indicate support for the ut_holepunch extension
		// ... the relaying peer MUST ignore any incoming ut_holepunch messages silently." Messages
		// are routed by the ids we advertise, so the peer can send them without advertising it.
		if !c.supportsExtension(utHolepunch.ExtensionName) {
			torrent.Add("holepunch messages ignored from peer not advertising it", 1)
			return nil
		}
		var msg utHolepunch.Msg
		err = msg.UnmarshalBinary(payload)
		if err != nil {
			err = fmt.Errorf("unmarshalling ut_holepunch message: %w", err)
			return
		}
		err = c.t.handleReceivedUtHolepunchMsg(msg, c)
		return
	default:
		panic(fmt.Sprintf("unhandled builtin extension protocol %q", extensionName))
	}
}

// Set both the Reader and Writer for the connection from a single ReadWriter.
func (cn *PeerConn) setRW(rw io.ReadWriter) {
	cn.r = rw
	cn.w = rw
}

// Returns the Reader and Writer as a combined ReadWriter.
func (cn *PeerConn) rw() io.ReadWriter {
	return struct {
		io.Reader
		io.Writer
	}{cn.r, cn.w}
}

func (c *PeerConn) uploadAllowed() bool {
	if c.t.cl.config.NoUpload {
		return false
	}
	if c.t.dataUploadDisallowed {
		return false
	}
	if c.t.seeding() {
		return true
	}
	if !c.peerHasWantedPieces() {
		return false
	}
	// Don't upload more than 100 KiB more than we download.
	if c._stats.BytesWrittenData.Int64() >= c._stats.BytesReadData.Int64()+100<<10 {
		return false
	}
	return true
}

func (c *PeerConn) setRetryUploadTimer(delay time.Duration) {
	if c.uploadTimer == nil {
		c.uploadTimer = time.AfterFunc(delay, c.tickleWriter)
	} else {
		c.uploadTimer.Reset(delay)
	}
}

// Also handles choking and unchoking of the remote peer.
func (c *PeerConn) upload(msg func(pp.Message) bool) bool {
	// Breaking or completing this loop means we don't want to upload to the peer anymore, and we
	// choke them.
another:
	for c.uploadAllowed() {
		// We want to upload to the peer.
		if !c.unchoke(msg) {
			return false
		}
		for r := range c.readyPeerRequests {
			now := time.Now()
			res := c.t.cl.config.UploadRateLimiter.ReserveN(now, int(r.Length))
			if !res.OK() {
				panic(fmt.Sprintf("upload rate limiter burst size < %d", r.Length))
			}
			delay := res.Delay()
			if delay > 0 {
				res.Cancel()
				c.setRetryUploadTimer(delay)
				// Hard to say what to return here.
				return true
			}
			// And the torrent's own upload limiter.
			if tl := limiting(c.t.rateLimiters.up.Load()); tl != nil {
				tres := tl.ReserveN(now, int(r.Length))
				if !tres.OK() {
					panic(fmt.Sprintf("torrent upload rate limiter burst size < %d", r.Length))
				}
				if d := tres.Delay(); d > 0 {
					tres.Cancel()
					res.Cancel()
					c.setRetryUploadTimer(d)
					return true
				}
			}
			more := c.sendChunk(r, msg)
			if !more {
				return false
			}
			goto another
		}
		return true
	}
	return c.choke(msg)
}

func (cn *PeerConn) drop() {
	cn.t.dropConnection(cn)
}

func (cn *PeerConn) providedBadData() {
	ip := cn.remoteIp()
	if ip == nil {
		// Without an IP there's nothing to ban, so at least drop this connection.
		cn.t.slogger().Debug("can't ban peer without ip, dropping it", "peer", cn)
		cn.drop()
		return
	}
	cn.t.deferExclusive(func() { cn.t.cl.banPeerIP(ip) })
}

// This is called when something has changed that should wake the writer, such as putting stuff into
// the writeBuffer, or changing some state that the writer can act on.
func (c *PeerConn) tickleWriter() {
	c.messageWriter.writeCond.Broadcast()
}

func (c *PeerConn) sendChunk(r Request, msg func(pp.Message) bool) (more bool) {
	prd, ok := c.takeReadyPeerRequest(r)
	panicif.False(ok)
	// wireState checks the Piece we're about to send answers exactly an outstanding request.
	panicif.Err(c.wireState.SentPiece(Request{
		Index:     r.Index,
		ChunkSpec: ChunkSpec{Begin: r.Begin, Length: pp.Integer(len(prd.buf))},
	}))
	c.lastChunkSent = time.Now()
	more = msg(pp.Message{
		Type:  pp.Piece,
		Index: r.Index,
		Begin: r.Begin,
		Piece: prd.buf,
	})
	// msg copies the piece data into the write buffer, so the buffer is reusable now.
	c.releasePeerRequestData(prd)
	return
}

func (c *PeerConn) setTorrent(t *Torrent) {
	panicif.NotNil(c.t)
	c.t = t
	c.limitedBy.Store(t)
	if f := t.cl.config.NewRequestPacer; f != nil {
		c.pacing.pacer = f(int(t.chunkSize))
	}
	c.initClosedCtx(c.t.closedCtx)
	c.setPeerLoggers(t.logger, t.slogger())
	c.reconcileHandshakeStats()
}

func (c *PeerConn) pexPeerFlags() pp.PexPeerFlags {
	f := pp.PexPeerFlags(0)
	if c.PeerPrefersEncryption {
		f |= pp.PexPrefersEncryption
	}
	if c.outgoing {
		f |= pp.PexOutgoingConn
	}
	if c.utp() {
		f |= pp.PexSupportsUtp
	}
	return f
}

// This returns the address to use if we want to dial the peer again. It incorporates the peer's
// advertised listen port.
func (c *PeerConn) dialAddr() PeerRemoteAddr {
	if c.outgoing || c.PeerListenPort == 0 {
		return c.RemoteAddr
	}
	addrPort, err := addrPortFromPeerRemoteAddr(c.RemoteAddr)
	if err != nil {
		c.logger.Levelf(
			log.Warning,
			"error parsing %q for alternate dial port: %v",
			c.RemoteAddr,
			err,
		)
		return c.RemoteAddr
	}
	return netip.AddrPortFrom(addrPort.Addr(), uint16(c.PeerListenPort))
}

func (c *PeerConn) pexEvent(t pexEventType) (_ pexEvent, err error) {
	f := c.pexPeerFlags()
	dialAddr := c.dialAddr()
	addr, err := addrPortFromPeerRemoteAddr(dialAddr)
	if err != nil || !addr.IsValid() {
		err = fmt.Errorf("parsing dial addr %q: %w", dialAddr, err)
		return
	}
	return pexEvent{t, addr, f, nil}, nil
}

func (pc *PeerConn) String() string {
	return fmt.Sprintf(
		"%T %p [flags=%v id=%+q, exts=%v, v=%q]",
		pc,
		pc,
		pc.connectionFlags(),
		pc.PeerID,
		pc.PeerExtensionBytes,
		pc.PeerClientName.Load(),
	)
}

// Returns the pieces the peer could have based on their claims. If we don't know how many pieces
// are in the torrent, it could be a very large range if the peer has sent HaveAll.
func (pc *PeerConn) PeerPieces() *roaring.Bitmap {
	pc.locker().RLock()
	defer pc.locker().RUnlock()
	return pc.newPeerPieces()
}

func (pc *PeerConn) remoteDialAddrPort() (netip.AddrPort, error) {
	dialAddr := pc.dialAddr()
	return addrPortFromPeerRemoteAddr(dialAddr)
}

func (pc *PeerConn) bitExtensionEnabled(bit pp.ExtensionBit) bool {
	return pc.t.cl.config.Extensions.GetBit(bit) && pc.PeerExtensionBytes.GetBit(bit)
}

func (cn *PeerConn) peerPiecesChanged() {
	cn.t.superSeedUpdate()
	cn.t.maybeDropMutuallyCompletePeer(cn)
}

// Returns whether the connection could be useful to us. We're seeding and
// they want data, we don't have metainfo and they can provide it, etc.
func (c *PeerConn) useful() bool {
	t := c.t
	if c.closed.IsSet() {
		return false
	}
	if !t.haveInfo() {
		return c.supportsExtension("ut_metadata")
	}
	if t.seeding() && c.wireState.PeerInterested() {
		return true
	}
	if c.peerHasWantedPieces() {
		return true
	}
	return false
}

func makeBuiltinLtepProtocols(pex bool) LocalLtepProtocolMap {
	ps := []pp.ExtensionName{pp.ExtensionNameMetadata, utHolepunch.ExtensionName}
	if pex {
		ps = append(ps, pp.ExtensionNamePex)
	}
	return LocalLtepProtocolMap{
		Index:      ps,
		NumBuiltin: len(ps),
	}
}

func (c *PeerConn) addBuiltinLtepProtocols(pex bool) {
	c.LocalLtepProtocolMap = &c.t.cl.defaultLocalLtepProtocolMap
}

func (pc *PeerConn) WriteExtendedMessage(extName pp.ExtensionName, payload []byte) error {
	pc.locker().Lock()
	defer pc.locker().Unlock()
	id := pc.PeerExtensionIDs[extName]
	if id == 0 {
		return fmt.Errorf("peer does not support or has disabled extension %q", extName)
	}
	pc.write(pp.Message{
		Type:            pp.Extended,
		ExtendedID:      id,
		ExtendedPayload: payload,
	})
	return nil
}

func (pc *PeerConn) shouldRequestHashes() bool {
	return pc.t.haveInfo() && pc.v2 && pc.t.info.HasV2()
}

func (pc *PeerConn) requestMissingHashes() {
	if !pc.shouldRequestHashes() {
		return
	}
	info := pc.t.info
	baseLayer := pc.hashesBaseLayer()
	nextFileBeginPiece := 0
file:
	for _, f := range *pc.t.files {
		file := f.fi
		fileNumPieces := int((file.Length + info.PieceLength - 1) / info.PieceLength)
		// We would be requesting the leaves, the file must be short enough that we can just do with
		// the pieces root as the piece hash.
		curFileBeginPiece := nextFileBeginPiece
		nextFileBeginPiece += fileNumPieces
		if fileNumPieces <= 1 {
			continue
		}
		haveAllHashes := true
		for i := range fileNumPieces {
			torrentPieceIndex := curFileBeginPiece + i
			if !pc.peerHasPiece(torrentPieceIndex) {
				continue file
			}
			if pc.t.pieces[torrentPieceIndex].hashV2 == nil {
				haveAllHashes = false
			}
		}
		if haveAllHashes {
			continue
		}
		piecesRoot := file.PiecesRoot.Unwrap()
		proofLayers := pp.Integer(0)
		for index := 0; index < fileNumPieces; index += 512 {
			// Minimizing to the number of pieces in a file conflicts with the BEP.
			length := merkle.RoundUpToPowerOfTwo(uint(min(512, fileNumPieces-index)))
			if length < 2 {
				// A file with fileNumPieces % 512 == 1 leaves a single trailing hash. The hash
				// layer is padded to a power of two, so request the pad sibling too, per the BEP 52
				// minimum length of 2. The responder pads hashes past the end of the file.
				length = 2
			}
			if length%2 != 0 {
				pc.protocolLogger.Levelf(log.Warning, "requesting odd hashes length %d", length)
			}
			hr := peerWire.HashRequest{
				PiecesRoot:  piecesRoot,
				BaseLayer:   baseLayer,
				Index:       pp.Integer(index),
				Length:      pp.Integer(length),
				ProofLayers: proofLayers,
			}
			if !pc.wireState.SentHashRequest(hr) {
				continue
			}
			pc.write(hr.Message(pp.HashRequest))
		}
	}
}

// The merkle layer of piece hashes, which is what we request and serve (BEP 52).
func (pc *PeerConn) hashesBaseLayer() pp.Integer {
	return pp.Integer(merkle.Log2RoundingUp(merkle.RoundUpToPowerOfTwo(
		uint((pc.t.usualPieceSize() + merkle.BlockSize - 1) / merkle.BlockSize)),
	))
}

func (pc *PeerConn) onReadHashReject(msg *pp.Message) error {
	hr := peerWire.HashRequestFromMessage(msg)
	torrent.Add("v2 hash rejects received", 1)
	pc.protocolLogger.WithNames(v2HashesLogName).Levelf(log.Debug, "hash request rejected: %v", hr)
	return pc.wireState.RecvHashReject(hr)
}

func (pc *PeerConn) onReadHashes(msg *pp.Message) (err error) {
	hr := peerWire.HashRequestFromMessage(msg)
	// A BEP 52 Hashes message is only meaningful as a response to a request we sent. Treat anything
	// else as peer-controlled protocol noise so it can't allocate per-file hash state or touch unknown
	// pieces roots.
	if !pc.wireState.HashRequestSent(hr) {
		return fmt.Errorf("received unsolicited hashes message: %v", hr)
	}
	file := pc.t.getFileByPiecesRoot(msg.PiecesRoot)
	if file == nil {
		return fmt.Errorf("no file for pieces root %x", msg.PiecesRoot)
	}
	numPieces := file.numPieces()
	hashes, err := pc.wireState.RecvHashes(hr, msg.Hashes, numPieces)
	// The root can only be checked once every piece hash for the file has arrived. Checking it
	// sooner costs a full root computation per reply.
	if err != nil || hashes == nil {
		return err
	}
	root := merkle.RootWithPadHash(
		hashes,
		metainfo.HashForPiecePad(int64(pc.t.usualPieceSize())))
	expectedPiecesRoot := file.piecesRoot.Unwrap()
	if root != expectedPiecesRoot {
		// The peer's hashes are provably wrong.
		torrent.Add("v2 piece hashes received with wrong root", 1)
		return fmt.Errorf(
			"piece hashes for file %v have root %x, expected %x",
			file, root, expectedPiecesRoot)
	}
	pc.protocolLogger.WithNames(v2HashesLogName).Levelf(
		log.Info,
		"got piece hashes for file %v (num pieces %v)",
		file, numPieces)
	for filePieceIndex, peerHash := range hashes {
		torrentPieceIndex := file.BeginPieceIndex() + filePieceIndex
		pc.t.piece(torrentPieceIndex).setV2Hash(peerHash)
	}
	return nil
}

func (pc *PeerConn) getHashes(msg *pp.Message) ([][32]byte, error) {
	if err := peerWire.CheckHashRequest(peerWire.HashRequestFromMessage(msg), pc.hashesBaseLayer()); err != nil {
		return nil, err
	}
	file := pc.t.getFileByPiecesRoot(msg.PiecesRoot)
	if file == nil {
		return nil, fmt.Errorf("no file for pieces root %x", msg.PiecesRoot)
	}
	beginPieceIndex := file.BeginPieceIndex()
	endPieceIndex := file.EndPieceIndex()
	length := merkle.RoundUpToPowerOfTwo(uint(endPieceIndex - beginPieceIndex))
	// Widen before adding so the sum can't wrap.
	if uint64(msg.Index)+uint64(msg.Length) > uint64(length) {
		return nil, errors.New("invalid hash range")
	}

	hashes := make([][32]byte, msg.Length)
	padHash := metainfo.HashForPiecePad(int64(pc.t.usualPieceSize()))
	for i := range hashes {
		torrentPieceIndex := beginPieceIndex + int(msg.Index) + i
		if torrentPieceIndex >= endPieceIndex {
			hashes[i] = padHash
			continue
		}
		piece := pc.t.piece(torrentPieceIndex)
		hash, err := piece.obtainHashV2()
		if err != nil {
			return nil, fmt.Errorf("can't get hash for piece %d: %w", torrentPieceIndex, err)
		}
		hashes[i] = hash
	}
	return hashes, nil
}

func (pc *PeerConn) onHashRequest(msg *pp.Message) error {
	// The info is nil until we have it, and peers can send hash requests at any time.
	if !pc.t.haveInfo() || !pc.t.info.HasV2() {
		return errors.New("torrent has no v2 metadata")
	}

	resp := pp.Message{
		PiecesRoot:  msg.PiecesRoot,
		BaseLayer:   msg.BaseLayer,
		Index:       msg.Index,
		Length:      msg.Length,
		ProofLayers: msg.ProofLayers,
	}

	hashes, err := pc.getHashes(msg)
	if err != nil {
		pc.protocolLogger.WithNames(v2HashesLogName).Levelf(log.Debug, "error getting hashes: %v", err)
		resp.Type = pp.HashReject
		pc.write(resp)
		return nil
	}

	resp.Type = pp.Hashes
	resp.Hashes = hashes
	pc.write(resp)
	return nil
}

// The actual value to use as the maximum outbound requests.
func (cn *PeerConn) nominalMaxRequests() maxRequests {
	if cn.pacing.enabled() {
		return max(1, cn.pacing.limit)
	}
	return max(1, min(cn.PeerMaxRequests, cn.peakRequests*2, maxLocalToRemoteRequests))
}

// Set the Peer loggers. This is given Client loggers, and later Torrent loggers when the Torrent is
// set.
func (me *PeerConn) setPeerLoggers(a log.Logger, s *slog.Logger) {
	me.logger = a.WithDefaultLevel(log.Warning).WithContextText(fmt.Sprintf("%T %p", me, me))
	me.slogger = s.With(fmt.Sprintf("%T", me), fmt.Sprintf("%p", me))
	me.protocolLogger = me.logger.WithNames(protocolLoggingName)
}

// Methods moved from peer.go (in their original order):

func (cn *PeerConn) updateExpectingChunks() {
	cn.setExpectingChunks(cn.expectingChunks())
}

// Whether we're expecting to receive chunks because we have outstanding requests. Used for example
// to calculate download rate.
func (cn *PeerConn) expectingChunks() bool {
	if cn.wireState.NumRequests() == 0 {
		return false
	}
	if !cn.wireState.Interested() {
		return false
	}
	if !cn.wireState.PeerChoking() {
		return true
	}
	haveAllowedFastRequests := false
	cn.wireState.PeerAllowedFast().Iterate(func(i pieceIndex) bool {
		haveAllowedFastRequests = roaringBitmapRangeCardinality[RequestIndex](
			&cn.requestIndexes().Requests,
			cn.t.pieceRequestIndexBegin(i),
			cn.t.pieceRequestIndexBegin(i+1),
		) == 0
		return !haveAllowedFastRequests
	})
	return haveAllowedFastRequests
}

func (cn *PeerConn) cumInterest() time.Duration {
	ret := cn.priorInterest
	if cn.wireState.Interested() {
		ret += time.Since(cn.lastBecameInterested)
	}
	return ret
}

func (cn *PeerConn) supportsExtension(ext pp.ExtensionName) bool {
	_, ok := cn.PeerExtensionIDs[ext]
	return ok
}

// Inspired by https://github.com/transmission/transmission/wiki/Peer-Status-Text.
func (cn *PeerConn) statusFlags() (ret string) {
	c := func(b byte) {
		ret += string([]byte{b})
	}
	if cn.wireState.Interested() {
		c('i')
	}
	if cn.wireState.Choking() {
		c('c')
	}
	c(':')
	ret += cn.connectionFlags()
	c(':')
	if cn.wireState.PeerInterested() {
		c('i')
	}
	if cn.wireState.PeerChoking() {
		c('c')
	}
	return
}

func (cn *PeerConn) iterContiguousPieceRequests(f func(piece pieceIndex, count int)) {
	var last g.Option[pieceIndex]
	var count int
	next := func(item g.Option[pieceIndex]) {
		if item == last {
			count++
		} else {
			if count != 0 {
				f(last.Value, count)
			}
			last = item
			count = 1
		}
	}
	cn.requestIndexes().Requests.Iterate(func(requestIndex requestStrategy.RequestIndex) bool {
		next(g.Some(cn.t.pieceIndexOfRequestIndex(requestIndex)))
		return true
	})
	next(g.None[pieceIndex]())
}

func (cn *PeerConn) writeConnStatus(w io.Writer) {
	prio, err := cn.peerPriority()
	prioStr := fmt.Sprintf("%08x", prio)
	if err != nil {
		prioStr += ": " + err.Error()
	}
	fmt.Fprintf(w, "bep40-prio: %v\n", prioStr)
	fmt.Fprintf(w, "last msg: %s, connected: %s, last helpful: %s, itime: %s, etime: %s\n",
		eventAgeString(cn.lastMessageReceived),
		eventAgeString(cn.completedHandshake),
		eventAgeString(cn.lastHelpful()),
		cn.cumInterest(),
		cn.totalExpectingTime(),
	)
	fmt.Fprintf(w,
		"%s completed, chunks uploaded: %v\n",
		cn.completedString(),
		&cn._stats.ChunksWritten,
	)
	fmt.Fprintf(w, "requested pieces:")
	cn.iterContiguousPieceRequests(func(piece pieceIndex, count int) {
		fmt.Fprintf(w, " %v(%v)", piece, count)
	})
}

func (cn *PeerConn) setInterested(interested bool) bool {
	if !cn.wireState.SentInterested(interested) {
		return true
	}
	if interested {
		cn.lastBecameInterested = time.Now()
	} else if !cn.lastBecameInterested.IsZero() {
		cn.priorInterest += time.Since(cn.lastBecameInterested)
	}
	cn.updateExpectingChunks()
	return cn.writeInterested(interested)
}

// This function seems to only used by Peer.request. It's all logic checks, so maybe we can no-op it
// when we want to go fast.
func (cn *PeerConn) shouldRequest(r RequestIndex) error {
	err := cn.t.checkValidReceiveChunk(cn.t.requestIndexToRequest(r))
	if err != nil {
		return err
	}
	pi := cn.t.pieceIndexOfRequestIndex(r)
	if cn.requestIndexes().Cancelled.Contains(r) {
		return errors.New("request is cancelled and waiting acknowledgement")
	}
	if !cn.peerHasPiece(pi) {
		return errors.New("requesting piece peer doesn't have")
	}
	if !cn.t.peerIsActive(cn) {
		panic("requesting but not in active conns")
	}
	if cn.closed.IsSet() {
		panic("requesting when connection is closed")
	}
	if cn.t.hashingPiece(pi) {
		panic("piece is being hashed")
	}
	if cn.t.pieces[pi].check == pieceCheckMarking {
		panic("piece is being marked")
	}
	if cn.t.pieceQueuedForHash(pi) {
		panic("piece is queued for hash")
	}
	if cn.wireState.PeerChoking() && !cn.wireState.PeerAllowedFast().Contains(pi) {
		// This could occur if we made a request with the fast extension, and then got choked and
		// haven't had the request rejected yet.
		if !cn.requestIndexes().Requests.Contains(r) {
			panic("peer choking and piece not allowed fast")
		}
	}
	return nil
}

func (cn *PeerConn) mustRequest(r RequestIndex) bool {
	more, err := cn.request(r)
	if err != nil {
		panic(err)
	}
	return more
}

func (cn *PeerConn) request(r RequestIndex) (more bool, err error) {
	if err := cn.shouldRequest(r); err != nil {
		panic(err)
	}
	if cn.requestIndexes().Requests.Contains(r) {
		return true, nil
	}
	if cn.wireState.NumRequests() >= cn.nominalMaxRequests() {
		return true, errors.New("too many outstanding requests")
	}
	ppReq := cn.t.requestIndexToRequest(r)
	now := time.Now()
	var due time.Time
	if cn.pacing.enabled() {
		due = cn.pacing.pacer.Sent(now, cn.wireState.NumRequests())
	}
	panicif.False(cn.wireState.SentRequest(ppReq))
	cn.requestIndexes().Requests.Add(r)
	cn.t.requestState[r] = requestState{
		peer: weak.Make(cn),
		when: now,
		due:  due,
	}
	cn.updateExpectingChunks()
	for _, f := range cn.callbacks.SentRequest {
		f(PeerRequestEvent{cn, ppReq})
	}
	return cn._request(ppReq), nil
}

func (me *PeerConn) cancel(r RequestIndex) {
	req := me.t.requestIndexToRequest(r)
	if !me.wireState.SentCancel(req) {
		panic("request not existing should have been guarded")
	}
	panicif.False(me.requestIndexes().Requests.CheckedRemove(r))
	if me.wireState.RequestCancelled(req) {
		panicif.False(me.requestIndexes().Cancelled.CheckedAdd(r))
	}
	me.onDeletedRequest(r)
	me.handleCancel(r)
	me.decPeakRequests()
	if me.isLowOnRequests() {
		me.onNeedUpdateRequests(peerUpdateRequestsPeerCancelReason)
	}
}

// Sets a reason to update requests, and if there wasn't already one, handle it.
func (cn *PeerConn) onNeedUpdateRequests(reason updateRequestReason) {
	if cn.needRequestUpdate != "" {
		// A reject or a cancel limits what the update may request. Don't let one that is still
		// waiting to run hide a change that calls for a full update.
		if cn.needRequestUpdate.limitsRequests() && !reason.limitsRequests() {
			cn.needRequestUpdate = reason
		}
		return
	}
	cn.needRequestUpdate = reason
	// Run this before the Client lock is released.
	cn.locker().DeferUniqueUnaryFunc(cn, cn.handleOnNeedUpdateRequests)
}

// Returns true if it was valid to reject the request. The Reject must name exactly a request we
// sent and haven't had answered.
func (c *PeerConn) remoteRejectedRequest(req Request) bool {
	outstanding, ok := c.wireState.RecvReject(req)
	if !ok {
		return false
	}
	r := c.repliedRequest(req, outstanding)
	if outstanding {
		c.pacing.onRejected(r)
		c.onDeletedRequest(r)
		c.decPeakRequests()
	}
	if c.isLowOnRequests() {
		c.onNeedUpdateRequests(peerUpdateRequestsRemoteRejectReason)
	}
	return true
}

// Effects of an outstanding request being removed from wireState, other than by a cancel ack.
func (c *PeerConn) onDeletedRequest(r RequestIndex) {
	for _, f := range c.callbacks.DeletedRequest {
		f(PeerRequestEvent{c, c.t.requestIndexToRequest(r)})
	}
	c.updateExpectingChunks()
	// TODO: Can't this happen if a request is stolen?
	if c.t.requestingPeer(r) != c {
		panic("only one peer should have a given request at a time")
	}
	delete(c.t.requestState, r)
}

// Our request and cancel indexes, for the request strategy.
func (c *PeerConn) requestIndexes() *requestStrategy.PeerRequestState {
	// The zero value is ready to use.
	return &c.requestState
}

// Maps a wire request of ours back to its RequestIndex. wireState matched it exactly against what
// we sent, which came from requestIndexToRequest, so the round trip must be exact.
func (c *PeerConn) requestIndexOfSent(req Request) RequestIndex {
	r := c.t.requestIndexFromRequest(req)
	panicif.NotEq(c.t.requestIndexToRequest(r), req)
	return r
}

// Removes a request or cancel that wireState says the peer replied to, returning its index.
func (c *PeerConn) repliedRequest(req Request, outstanding bool) RequestIndex {
	r := c.requestIndexOfSent(req)
	if outstanding {
		panicif.False(c.requestIndexes().Requests.CheckedRemove(r))
	} else {
		panicif.False(c.requestIndexes().Cancelled.CheckedRemove(r))
	}
	return r
}

// Effects of wireState forgetting our outstanding requests without the peer replying.
func (c *PeerConn) onDroppedRequests(dropped []Request, reason updateRequestReason) {
	if len(dropped) == 0 {
		return
	}
	for _, req := range dropped {
		r := c.requestIndexOfSent(req)
		panicif.False(c.requestIndexes().Requests.CheckedRemove(r))
		c.onDeletedRequest(r)
	}
	c.assertNoRequests()
	c.t.updateRequestsOfConnsLowOnRequests(reason)
}

// The connection is closed. Our requests are undone in the Torrent so other peers can take them,
// we drop our buffers for the peer's requests, and wireState with everything else learned on the
// wire. It's safe to call more than once.
func (c *PeerConn) onWireClosed(reason updateRequestReason) {
	if c.wireState == nil {
		return
	}
	c.releaseLocalPeerRequests()
	reqs := c.requestIndexes()
	droppedAny := !reqs.Requests.IsEmpty()
	for r := range reqs.Requests.IterateBitmapSnapshot {
		panicif.False(reqs.Requests.CheckedRemove(r))
		c.onDeletedRequest(r)
	}
	// Cancelled requests were undone in the Torrent when we cancelled them.
	reqs.Cancelled.Clear()
	c.wireState = nil
	if droppedAny {
		c.t.updateRequestsOfConnsLowOnRequests(reason)
	}
}

func (c *PeerConn) assertNoRequests() {
	panicif.NotZero(c.wireState.NumRequests())
	panicif.NotZero(c.requestIndexes().Requests.GetCardinality())
}

func (c *PeerConn) cancelAllRequests() {
	for x := range c.requestIndexes().Requests.IterateBitmapSnapshot {
		c.cancel(x)
	}
	c.assertNoRequests()
}

func (p *PeerConn) uncancelledRequests() uint64 {
	return uint64(p.wireState.NumRequests())
}

func (p *PeerConn) isLowOnRequests() bool {
	if p.pacing.enabled() {
		// Refill before the queue runs dry, it's no longer than it has to be.
		return p.wireState.NumRequests() <= p.pacing.limit/2
	}
	return p.wireState.LowOnRequests()
}

// Checks a received chunk against what we asked this peer for, and takes it for the Torrent.
// Returns nil if the chunk doesn't need writing. Called with the Client lock held. Every non-nil
// result must be passed to Torrent.finishChunkWrite after its write.
func (c *PeerConn) receiveChunkPrologue(msg *pp.Message) (_ *pendingChunkWrite, err error) {
	ppReq, req, err := c.t.validateReceivedChunk(msg)
	if err != nil {
		return
	}
	intended, err := c.checkReceivedChunk(req, msg, ppReq)
	if err != nil {
		c.recordBlockForSmartBan(req, msg.Piece)
		return
	}
	w := c.t.acceptChunk(c, msg, intended)
	if w == nil {
		c.recordBlockForSmartBan(req, msg.Piece)
		return nil, nil
	}
	data := msg.Piece
	w.recordBlockForSmartBan = sync.OnceFunc(func() {
		c.recordBlockForSmartBan(req, data)
	})
	return w, nil
}

// Handle a received chunk. Called with the PeerConn's locker held, which is released while the chunk
// is written to storage.
func (c *PeerConn) receiveChunk(msg *pp.Message) error {
	w, err := c.receiveChunkPrologue(msg)
	if err != nil || w == nil {
		return err
	}
	c.locker().Unlock()
	writeErr := w.write()
	c.locker().Lock()
	c.t.finishChunkWrite(w, writeErr)
	return nil
}

// Bookkeeping for a chunk being received from the requests we have outstanding.
func (c *PeerConn) checkReceivedChunk(req RequestIndex, msg *pp.Message, ppReq Request) (intended bool, err error) {
	if c.wireState.PeerChoking() {
		ChunksReceived.Add("while choked", 1)
	}
	if !c.wireState.ExpectingChunk(ppReq) {
		ChunksReceived.Add("unexpected", 1)
		err = peerWire.ErrUnexpectedChunk
		return
	}

	if c.wireState.PeerChoking() && c.wireState.PeerAllowedFast().Contains(pieceIndex(ppReq.Index)) {
		ChunksReceived.Add("due to allowed fast", 1)
	}
	// The request needs to be deleted immediately to prevent cancels occurring asynchronously when
	// have actually already received the piece, while we have the Client unlocked to write the data
	// out.
	{
		if c.wireState.RequestOutstanding(ppReq) {
			for _, f := range c.callbacks.ReceivedRequested {
				f(PeerMessageEvent{c, msg})
			}
		}
		// Request has been satisfied.
		var requested bool
		requested, intended, err = c.wireState.RecvChunk(ppReq)
		panicif.Err(err)
		if intended {
			panicif.NotEq(c.repliedRequest(ppReq, requested), req)
		}
		if requested {
			c.onDeletedRequest(req)
		}
		if c.pacing.enabled() {
			c.pacing.pacer.Received(time.Now(), len(msg.Piece))
		}
		if intended {
			if c.isLowOnRequests() {
				c.onNeedUpdateRequests("Peer.receiveChunk deleted request")
			}
		} else {
			ChunksReceived.Add("unintended", 1)
		}
	}

	return
}

// Reconcile bytes transferred before connection was associated with a torrent.
func (c *PeerConn) reconcileHandshakeStats() {
	panicif.True(c.reconciledHandshakeStats)
	if c._stats != (ConnStats{
		// Handshakes should only increment these fields:
		BytesWritten: c._stats.BytesWritten,
		BytesRead:    c._stats.BytesRead,
	}) {
		panic("bad stats")
	}
	// Add the stat data so far to relevant Torrent stats that were skipped before the handshake
	// completed.
	c.relevantConnStats(&c.t.connStats)(func(cs *ConnStats) bool {
		cs.BytesRead.Add(c._stats.BytesRead.Int64())
		cs.BytesWritten.Add(c._stats.BytesWritten.Int64())
		return true
	})
	c.reconciledHandshakeStats = true
}

// Maximum messages a read loop decodes before handing them to a turn.
var maxReadLoopBatch = 64

// Maximum received chunks written to storage between turns.
var maxChunkWriteBatch = 16

type bufferedChunkWrite struct {
	w        *pendingChunkWrite
	piecePtr *[]byte
	// The write was attempted, and err is its result.
	written bool
	err     error
}

// Reports whether a whole length-prefixed message is already in the buffer, so decoding it can't
// block on the network.
func fullMessageBuffered(r *bufio.Reader) bool {
	if r.Buffered() < 4 {
		return false
	}
	b, _ := r.Peek(4)
	// Compare as uint64: on 32-bit platforms int(length) can be negative.
	return uint64(r.Buffered()) >= 4+uint64(binary.BigEndian.Uint32(b))
}

// Whether an update for this reason holds back from making some requests. See applyRequestState.
func (me updateRequestReason) limitsRequests() bool {
	return me == peerUpdateRequestsRemoteRejectReason || me == peerUpdateRequestsPeerCancelReason
}
