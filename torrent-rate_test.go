package torrent

import (
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// rateTestSize is each test torrent's size: big enough that a limit of
// rateTestLimit takes seconds, small enough that no limit takes a moment.
const (
	rateTestSize  = 512 << 10
	rateTestLimit = 128 << 10
)

// rateTestTorrent writes a file of random bytes into dir and returns its
// torrent.
func rateTestTorrent(t *testing.T, dir, name string) *metainfo.MetaInfo {
	t.Helper()
	return rateSizedTestTorrent(t, dir, name, rateTestSize)
}

// rateTestDownload has a leecher download two torrents from a seeder at
// once, the first limited by limit (applied by the seeder's torrent when
// up, else the leecher's), the second not, and returns how long each took.
func rateTestDownload(t *testing.T, up bool, limit *rate.Limiter) (limited, free time.Duration) {
	t.Helper()
	seedDir := t.TempDir()
	mis := []*metainfo.MetaInfo{rateTestTorrent(t, seedDir, "limited"), rateTestTorrent(t, seedDir, "free")}

	cfg := TestingConfig(t)
	cfg.Seed = true
	cfg.DataDir = seedDir
	// TestingConfig allows 5-byte requests, for tests with tiny chunks;
	// these use the usual 16 KiB ones.
	cfg.MaxAllocPeerRequestDataPerConn = NewDefaultClientConfig().MaxAllocPeerRequestDataPerConn
	seeder, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer seeder.Close()
	cfg = TestingConfig(t)
	cfg.DataDir = t.TempDir()
	leecher, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer leecher.Close()

	var leeching []*Torrent
	for i, mi := range mis {
		st, err := seeder.AddTorrent(mi)
		if err != nil {
			t.Fatal(err)
		}
		<-st.Complete().On()
		lt, err := leecher.AddTorrent(mi)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if up {
				st.SetRateLimiters(nil, limit)
			} else {
				lt.SetRateLimiters(limit, nil)
			}
		}
		leeching = append(leeching, lt)
	}
	start := time.Now()
	took := make([]time.Duration, len(leeching))
	done := make(chan int, len(leeching))
	for i, lt := range leeching {
		lt.AddClientPeer(seeder)
		lt.DownloadAll()
		go func() {
			<-lt.Complete().On()
			took[i] = time.Since(start)
			done <- i
		}()
	}
	timeout := time.After(time.Minute)
	for range leeching {
		select {
		case <-done:
		case <-timeout:
			t.Fatal("the downloads didn't finish in a minute")
		}
	}
	return took[0], took[1]
}

// A torrent's download limiter holds it to its limit; another torrent of
// the same client, with none, isn't slowed.
func TestTorrentDownloadRateLimiter(t *testing.T) {
	limited, free := rateTestDownload(t, false, rate.NewLimiter(rateTestLimit, 64<<10))
	checkRateTest(t, limited, free)
}

// A torrent's upload limiter holds what it sends to its limit; the
// client's other torrent, with none, isn't slowed.
func TestTorrentUploadRateLimiter(t *testing.T) {
	limited, free := rateTestDownload(t, true, rate.NewLimiter(rateTestLimit, 16<<10))
	checkRateTest(t, limited, free)
}

func checkRateTest(t *testing.T, limited, free time.Duration) {
	t.Helper()
	// Everything after the first burst comes at the limit: at least
	// (512 KiB - 64 KiB) / 128 KiB/s = 3.5 s, with a margin for timing.
	if limited < 3*time.Second {
		t.Errorf("the limited torrent took %v, want 3 s or more at %d KiB/s", limited, rateTestLimit>>10)
	}
	if free > 2*time.Second {
		t.Errorf("the torrent without a limit took %v, want well under the limited one's %v", free, limited)
	}
	t.Logf("limited %v, without a limit %v", limited, free)
}

func rateSizedTestTorrent(t *testing.T, dir, name string, size int) *metainfo.MetaInfo {
	t.Helper()
	data := make([]byte, size)
	_, _ = rand.Read(data)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	info := metainfo.Info{PieceLength: 32 << 10}
	if err := info.BuildFromFilePath(path); err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{}
	var err error
	if mi.InfoBytes, err = bencode.Marshal(info); err != nil {
		t.Fatal(err)
	}
	return mi
}

func waitLimiterDrained(t *testing.T, rl *rate.Limiter, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if rl.Tokens() <= 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("rate limiter never drained (tokens=%v)", rl.Tokens())
}

// Regression test for #1241: peers added while ClientConfig.DownloadRateLimiter
// has no tokens must be dialled once the limiter refills.
func TestPeerAddedWhileDownloadRateLimiterDrainedIsDialled(t *testing.T) {
	seedDir := t.TempDir()
	late := rateSizedTestTorrent(t, seedDir, "late", 128<<10)

	seederCfg := TestingConfig(t)
	seederCfg.Seed = true
	seederCfg.DataDir = seedDir
	seederCfg.MaxAllocPeerRequestDataPerConn = NewDefaultClientConfig().MaxAllocPeerRequestDataPerConn
	seeder, err := NewClient(seederCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer seeder.Close()

	st, err := seeder.AddTorrent(late)
	if err != nil {
		t.Fatal(err)
	}
	<-st.Complete().On()

	leecherCfg := TestingConfig(t)
	leecherCfg.DataDir = t.TempDir()
	leecherCfg.DownloadRateLimiter = rate.NewLimiter(1<<20, 64<<10)
	leecher, err := NewClient(leecherCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer leecher.Close()

	seederAddr := PeerInfo{Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: seeder.LocalPort()}}

	lt, err := leecher.AddTorrent(late)
	if err != nil {
		t.Fatal(err)
	}
	lt.DownloadAll()

	// Drain the limiter for ~200 ms without sleeping past AddPeers.
	for leecherCfg.DownloadRateLimiter.Tokens() > -128<<10 {
		res := leecherCfg.DownloadRateLimiter.ReserveN(time.Now(), 64<<10)
		if !res.OK() {
			t.Fatal("failed to reserve burst from download rate limiter")
		}
	}
	lt.AddPeers([]PeerInfo{seederAddr})

	select {
	case <-lt.Complete().On():
	case <-time.After(3 * time.Second):
		st := lt.Stats()
		t.Fatalf("torrent stalled after limiter refilled: active=%d halfOpen=%d pending=%d completed=%d tokens=%v",
			st.ActivePeers, st.HalfOpenPeers, st.PendingPeers, lt.BytesCompleted(), leecherCfg.DownloadRateLimiter.Tokens())
	}
}

// Regression test for #1241: a client whose DownloadRateLimiter is drained
// while downloading must still accept incoming connections for seeding torrents.
func TestSeedingTorrentAcceptsIncomingWhileDownloadRateLimiterDrained(t *testing.T) {
	upstreamDir := t.TempDir()
	busy := rateSizedTestTorrent(t, upstreamDir, "busy", 768<<10)

	upstreamCfg := TestingConfig(t)
	upstreamCfg.Seed = true
	upstreamCfg.DataDir = upstreamDir
	upstreamCfg.MaxAllocPeerRequestDataPerConn = NewDefaultClientConfig().MaxAllocPeerRequestDataPerConn
	upstream, err := NewClient(upstreamCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	us, err := upstream.AddTorrent(busy)
	if err != nil {
		t.Fatal(err)
	}
	<-us.Complete().On()

	clientADir := t.TempDir()
	seedOnly := rateSizedTestTorrent(t, clientADir, "seedonly", 128<<10)
	clientACfg := TestingConfig(t)
	clientACfg.Seed = true
	clientACfg.DataDir = clientADir
	clientACfg.MaxAllocPeerRequestDataPerConn = NewDefaultClientConfig().MaxAllocPeerRequestDataPerConn
	clientACfg.DownloadRateLimiter = rate.NewLimiter(128<<10, 64<<10)
	clientA, err := NewClient(clientACfg)
	if err != nil {
		t.Fatal(err)
	}
	defer clientA.Close()

	sa, err := clientA.AddTorrent(seedOnly)
	if err != nil {
		t.Fatal(err)
	}
	<-sa.Complete().On()

	bt, err := clientA.AddTorrent(busy)
	if err != nil {
		t.Fatal(err)
	}
	bt.DownloadAll()
	bt.AddClientPeer(upstream)

	waitLimiterDrained(t, clientACfg.DownloadRateLimiter, 10*time.Second)

	leecherCfg := TestingConfig(t)
	leecherCfg.DataDir = t.TempDir()
	leecher, err := NewClient(leecherCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer leecher.Close()

	lt, err := leecher.AddTorrent(seedOnly)
	if err != nil {
		t.Fatal(err)
	}
	lt.DownloadAll()
	lt.AddPeers([]PeerInfo{{Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: clientA.LocalPort()}}})

	select {
	case <-lt.Complete().On():
	case <-time.After(10 * time.Second):
		t.Fatalf("leecher failed to download seed-only torrent while seeder's download limiter was drained (tokens=%v)",
			clientACfg.DownloadRateLimiter.Tokens())
	}
}
