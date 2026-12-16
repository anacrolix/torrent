package torrent

import (
	"cmp"
	"encoding/binary"
	"hash/maphash"
	"net/netip"
	"os"
	"strconv"
	"strings"

	bbtree "github.com/anacrolix/go-bbtree"
	"github.com/anacrolix/go-bbtree/fcbtree"
	"github.com/google/btree"
)

// Peers are stored with their priority at insertion. Their priority may
// change if our apparent IP changes, we don't currently handle that.
type prioritizedPeersItem struct {
	prio     peerPriority
	addrHash int64
	p        PeerInfo
}

func (me prioritizedPeersItem) Less(than btree.Item) bool {
	other := than.(prioritizedPeersItem)
	if me.p.Trusted != other.p.Trusted {
		return !me.p.Trusted && other.p.Trusted
	}
	if me.prio != other.prio {
		return me.prio < other.prio
	}
	return me.addrHash < other.addrHash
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

// Selects the tree that holds each torrent's known peers, for comparing in benchmarks: google/btree
// by default, "bbtree" (go-bbtree with a comparison function) or "fcbtree" (marshalled keys).
var prioritizedPeersTree = os.Getenv("TORRENT_PRIORITIZED_PEERS_TREE")

// The ordered part of a prioritizedPeersItem, as Less orders it.
type prioritizedPeersKey struct {
	trusted  bool
	prio     peerPriority
	addrHash int64
}

func (me *prioritizedPeersItem) key() prioritizedPeersKey {
	return prioritizedPeersKey{me.p.Trusted, me.prio, me.addrHash}
}

func comparePrioritizedPeersKeys(a, b prioritizedPeersKey) int {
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

// The key marshalled so that its bytes sort as Less does: a byte for trusted, the priority
// big-endian, the address hash big-endian with its sign bit flipped.
func (me *prioritizedPeersItem) marshalKey() (k [13]byte) {
	if me.p.Trusted {
		k[0] = 1
	}
	binary.BigEndian.PutUint32(k[1:], me.prio)
	binary.BigEndian.PutUint64(k[5:], uint64(me.addrHash)^(1<<63))
	return
}

type prioritizedPeers struct {
	// Exactly one of these is set.
	om      *btree.BTree
	bb      *bbtree.Map[prioritizedPeersKey, prioritizedPeersItem]
	fc      *fcbtree.Tree[prioritizedPeersItem]
	getPrio func(PeerInfo) peerPriority
}

func newPrioritizedPeers(getPrio func(PeerInfo) peerPriority) prioritizedPeers {
	ret := prioritizedPeers{getPrio: getPrio}
	switch prioritizedPeersTree {
	case "bbtree":
		ret.bb = bbtree.NewFunc[prioritizedPeersKey, prioritizedPeersItem](comparePrioritizedPeersKeys)
	case "fcbtree":
		ret.fc = new(fcbtree.Tree[prioritizedPeersItem])
	default:
		ret.om = btree.New(32)
	}
	return ret
}

func (me *prioritizedPeers) Each(f func(PeerInfo)) {
	switch {
	case me.bb != nil:
		for _, item := range me.bb.All() {
			f(item.p)
		}
	case me.fc != nil:
		for item := range me.fc.Values() {
			f(item.p)
		}
	default:
		me.om.Ascend(func(i btree.Item) bool {
			f(i.(prioritizedPeersItem).p)
			return true
		})
	}
}

func (me *prioritizedPeers) Len() int {
	switch {
	case me == nil:
		return 0
	case me.bb != nil:
		return me.bb.Len()
	case me.fc != nil:
		return me.fc.Len()
	case me.om != nil:
		return me.om.Len()
	}
	return 0
}

// Returns true if a peer is replaced.
func (me *prioritizedPeers) Add(p PeerInfo) bool {
	_, ok := me.AddReturningReplacedPeer(p)
	return ok
}

// Returns true if a peer is replaced.
func (me *prioritizedPeers) AddReturningReplacedPeer(p PeerInfo) (ret PeerInfo, ok bool) {
	item := newPrioritizedPeersItem(me.getPrio(p), p)
	var old prioritizedPeersItem
	switch {
	case me.bb != nil:
		old, ok = me.bb.Set(item.key(), item)
	case me.fc != nil:
		k := item.marshalKey()
		old, ok = me.fc.Set(k[:], item)
	default:
		replaced := me.om.ReplaceOrInsert(item)
		if replaced == nil {
			return
		}
		return replaced.(prioritizedPeersItem).p, true
	}
	return old.p, ok
}

// Removes the first or last item.
func (me *prioritizedPeers) pop(last bool) (ret prioritizedPeersItem, ok bool) {
	switch {
	case me.bb != nil:
		var k prioritizedPeersKey
		if last {
			k, ret, ok = me.bb.Max()
		} else {
			k, ret, ok = me.bb.Min()
		}
		if ok {
			me.bb.Delete(k)
		}
	case me.fc != nil:
		c := me.fc.Cursor()
		if last {
			ok = c.Last()
		} else {
			ok = c.First()
		}
		if ok {
			ret = c.Value()
			k := ret.marshalKey()
			me.fc.Delete(k[:])
		}
	default:
		var i btree.Item
		if last {
			i = me.om.DeleteMax()
		} else {
			i = me.om.DeleteMin()
		}
		if i != nil {
			ret, ok = i.(prioritizedPeersItem), true
		}
	}
	return
}

func (me *prioritizedPeers) DeleteMin() (ret prioritizedPeersItem, ok bool) {
	return me.pop(false)
}

func (me *prioritizedPeers) PopMax() PeerInfo {
	ret, ok := me.pop(true)
	if !ok {
		panic("no peers")
	}
	return ret.p
}
