package torrent

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	qt "github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/metainfo"
)

func TestUDPTrackerResolveAddress(t *testing.T) {
	srv, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	qt.Assert(t, qt.IsNil(err))
	defer srv.Close()

	addr := srv.LocalAddr().(*net.UDPAddr)
	host := net.JoinHostPort("tracker.invalid", fmt.Sprint(addr.Port))
	cfg := TestingConfig(t)
	cfg.DisableTrackers = false
	cfg.TrackerResolveUDPAddr = func(context.Context, string, string) (*net.UDPAddr, error) {
		return addr, nil
	}
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	_, _, err = cl.AddTorrentSpec(&TorrentSpec{
		AddTorrentOpts: AddTorrentOpts{InfoHash: metainfo.HashBytes([]byte("custom UDP tracker resolver"))},
		Trackers:       [][]string{{"udp4://" + host + "/announce"}},
	})
	qt.Assert(t, qt.IsNil(err))

	qt.Assert(t, qt.IsNil(srv.SetReadDeadline(time.Now().Add(5*time.Second))))
	var packet [64]byte
	_, _, err = srv.ReadFromUDP(packet[:])
	qt.Assert(t, qt.IsNil(err))
}

// UDP trackers share a socket, so the number of file descriptors doesn't grow with the number of
// tracker URLs.
func TestUdpTrackersShareSocket(t *testing.T) {
	srv, err := net.ListenPacket("udp4", "127.0.0.1:0")
	qt.Assert(t, qt.IsNil(err))
	defer srv.Close()

	var mu sync.Mutex
	var listens int
	cfg := TestingConfig(t)
	cfg.DisableTrackers = false
	cfg.TrackerListenPacket = func(network, addr string) (net.PacketConn, error) {
		mu.Lock()
		listens++
		mu.Unlock()
		return net.ListenPacket(network, addr)
	}
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()

	const numTrackers = 50
	var trackers []string
	for i := range numTrackers {
		trackers = append(trackers, fmt.Sprintf("udp://%s/announce/%d", srv.LocalAddr(), i))
	}
	_, _, err = cl.AddTorrentSpec(&TorrentSpec{
		AddTorrentOpts: AddTorrentOpts{
			InfoHash: metainfo.HashBytes([]byte("udp tracker socket sharing")),
		},
		Trackers: [][]string{trackers},
	})
	qt.Assert(t, qt.IsNil(err))

	// Each tracker sends its own connect request. Wait for all of them.
	srv.SetReadDeadline(time.Now().Add(20 * time.Second))
	b := make([]byte, 0x800)
	for range numTrackers {
		_, _, err := srv.ReadFrom(b)
		qt.Assert(t, qt.IsNil(err))
	}
	mu.Lock()
	defer mu.Unlock()
	// One for udp4. The udp6 trackers can't resolve an IPv4 address, so never open their socket.
	qt.Assert(t, qt.Equals(listens, 1))
}
