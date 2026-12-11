package torrent

import (
	"cmp"
	"hash/maphash"
	"net/netip"
	"strconv"
	"strings"

	bbtree "github.com/anacrolix/go-bbtree"
)

// Peers are stored with their priority at insertion. Their priority may
// change if our apparent IP changes, we don't currently handle that.
type prioritizedPeersItem struct {
	prio     peerPriority
	addrHash int64
	p        PeerInfo
}

// The ordered part of a prioritizedPeersItem: untrusted before trusted, then by priority, then by
// address hash.
type prioritizedPeersKey struct {
	trusted  bool
	prio     peerPriority
	addrHash int64
}

func (me prioritizedPeersItem) key() prioritizedPeersKey {
	return prioritizedPeersKey{
		trusted:  me.p.Trusted,
		prio:     me.prio,
		addrHash: me.addrHash,
	}
}

func comparePrioritizedPeersKeys(a, b *prioritizedPeersKey) int {
	if a.trusted != b.trusted {
		if b.trusted {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(a.prio, b.prio); c != 0 {
		return c
	}
	return cmp.Compare(a.addrHash, b.addrHash)
}

var hashSeed = maphash.MakeSeed()

// newPrioritizedPeersItem materializes the tree key once so repeated B-tree comparisons can reuse
// the priority fields and stable address hash without recomputing them.
func newPrioritizedPeersItem(prio peerPriority, p PeerInfo) prioritizedPeersItem {
	var h maphash.Hash
	h.SetSeed(hashSeed)
	writePeerRemoteAddrHash(&h, p.Addr)
	return prioritizedPeersItem{
		prio:     prio,
		addrHash: int64(h.Sum64()),
		p:        p,
	}
}

// writePeerRemoteAddrHash writes the same byte representation as addr.String() into the hash, using
// concrete address types to avoid building an intermediate string when possible.
func writePeerRemoteAddrHash(h *maphash.Hash, addr PeerRemoteAddr) {
	switch v := addr.(type) {
	case StringAddr:
		h.WriteString(string(v))
	case ipPortAddr:
		writeIPPortAddrStringHash(h, v)
	case netip.AddrPort:
		var buf [64]byte
		h.Write(v.AppendTo(buf[:0]))
	default:
		h.WriteString(addr.String())
	}
}

// writeIPPortAddrStringHash encodes ipPortAddr in net.JoinHostPort-compatible form so the cached
// hash preserves the original tree ordering for IPv4 and IPv6 addresses.
func writeIPPortAddrStringHash(h *maphash.Hash, addr ipPortAddr) {
	host := addr.IP.String()
	if strings.IndexByte(host, ':') >= 0 {
		h.WriteString("[")
		h.WriteString(host)
		h.WriteString("]")
	} else {
		h.WriteString(host)
	}
	h.WriteString(":")
	var portBuf [20]byte
	h.Write(strconv.AppendInt(portBuf[:0], int64(addr.Port), 10))
}

type prioritizedPeers struct {
	om      *bbtree.Map[prioritizedPeersKey, PeerInfo]
	getPrio func(PeerInfo) peerPriority
}

func newPrioritizedPeers(getPrio func(PeerInfo) peerPriority) prioritizedPeers {
	return prioritizedPeers{
		om:      bbtree.NewFunc[prioritizedPeersKey, PeerInfo](comparePrioritizedPeersKeys),
		getPrio: getPrio,
	}
}

func (me *prioritizedPeers) Each(f func(PeerInfo)) {
	for _, p := range me.om.All() {
		f(p)
	}
}

func (me *prioritizedPeers) Len() int {
	if me == nil || me.om == nil {
		return 0
	}
	return me.om.Len()
}

// Returns true if a peer is replaced.
func (me *prioritizedPeers) Add(p PeerInfo) bool {
	_, ok := me.AddReturningReplacedPeer(p)
	return ok
}

// Returns true if a peer is replaced.
func (me *prioritizedPeers) AddReturningReplacedPeer(p PeerInfo) (ret PeerInfo, ok bool) {
	item := newPrioritizedPeersItem(me.getPrio(p), p)
	return me.om.Set(item.key(), p)
}

// Deletes the entry the iterator is at and returns it.
func (me *prioritizedPeers) deleteAt(it *bbtree.Iter[prioritizedPeersKey, PeerInfo]) prioritizedPeersItem {
	key := it.Key()
	ret := prioritizedPeersItem{
		prio:     key.prio,
		addrHash: key.addrHash,
		p:        it.Value(),
	}
	me.om.Delete(key)
	return ret
}

func (me *prioritizedPeers) DeleteMin() (ret prioritizedPeersItem, ok bool) {
	it := me.om.Iter()
	if !it.First() {
		return
	}
	return me.deleteAt(&it), true
}

func (me *prioritizedPeers) PopMax() PeerInfo {
	it := me.om.Iter()
	if !it.Last() {
		panic("no peers")
	}
	return me.deleteAt(&it).p
}
