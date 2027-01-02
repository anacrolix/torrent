package torrent

import (
	"net"
	"net/netip"
	"testing"

	qt "github.com/go-quicktest/qt"
)

type nonIpAddr struct{}

func (nonIpAddr) Network() string { return "test" }
func (nonIpAddr) String() string  { return "not an ip" }

// Peers with IPv6 zoned addresses can be banned by IP.
func TestBanPeerWithZonedIp(t *testing.T) {
	cl := newTestingClient(t)
	tor := cl.newTorrentForTesting()
	pc := cl.newConnection(nil, newConnectionOpts{
		network:    "tcp",
		remoteAddr: &net.TCPAddr{IP: net.ParseIP("fe80::1"), Port: 1234, Zone: "eth0"},
	})
	pc.setTorrent(tor)
	cl.lock()
	defer cl.unlock()
	pc.providedBadData()
	_, ok := cl.badPeerIPs[netip.MustParseAddr("fe80::1")]
	qt.Assert(t, qt.IsTrue(ok))
}

// Peers whose address has no IP are dropped instead of banned.
func TestBanPeerWithoutIp(t *testing.T) {
	cl := newTestingClient(t)
	tor := cl.newTorrentForTesting()
	pc := cl.newConnection(nil, newConnectionOpts{
		network:    "test",
		remoteAddr: nonIpAddr{},
	})
	pc.setTorrent(tor)
	cl.lock()
	defer cl.unlock()
	pc.providedBadData()
	qt.Assert(t, qt.HasLen(cl.badPeerIPs, 0))
	qt.Assert(t, qt.IsTrue(pc.closed.IsSet()))
	cl.banPeerIP(nil)
}

// A ban applies to both the 4 and 16 byte forms of an IPv4 address, whichever was banned. Outgoing
// dials and new peers are checked with the latter.
func TestBanPeerIPv4(t *testing.T) {
	ip4 := net.IPv4(192, 0, 2, 1).To4()
	for _, banned := range []net.IP{ip4, ip4.To16()} {
		cl := newTestingClient(t)
		tor := cl.newTorrentForTesting()
		cl.lock()
		cl.banPeerIP(banned)
		for _, addr := range []PeerRemoteAddr{
			netip.MustParseAddrPort("192.0.2.1:6881"),
			netip.MustParseAddrPort("[::ffff:192.0.2.1]:6881"),
			&net.TCPAddr{IP: ip4, Port: 6881},
			&net.TCPAddr{IP: ip4.To16(), Port: 6881},
		} {
			qt.Check(t, qt.IsTrue(cl.badPeerAddr(addr)))
			qt.Check(t, qt.IsFalse(tor.addPeer(PeerInfo{Addr: addr})))
		}
		qt.Check(t, qt.IsTrue(cl.badPeerIPPort(ip4, 6881)))
		qt.Check(t, qt.IsTrue(cl.badPeerIPPort(ip4.To16(), 6881)))
		qt.Check(t, qt.IsFalse(cl.badPeerIPPort(net.IPv4(192, 0, 2, 2), 6881)))
		qt.Check(t, qt.DeepEquals(cl.badPeerIPsLocked(), []string{"192.0.2.1"}))
		cl.unlock()
	}
}
