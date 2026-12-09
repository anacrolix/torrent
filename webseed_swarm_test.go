package torrent

import (
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/internal/testutil"
)

// Several clients that only know about a webseed, and about each other, should all finish the
// download, and should share what they fetch rather than each pulling a full copy from the
// webseed. See issue #955. A slow webseed gives the peers time to trade pieces. The long-running
// manual version of this lives in tests/peers-bootstrapping.
func TestPeersBootstrappingFromWebseed(t *testing.T) {
	const (
		pieceLen   = 4 * defaultChunkSize
		numPieces  = 64
		numLeecher = 4
	)
	var clients []*Client
	data := make([]byte, numPieces*pieceLen)
	rand.Read(data)
	tu := testutil.Torrent{
		Name:  "testdata",
		Files: []testutil.File{{Name: "a.bin", Data: string(data)}},
	}
	mi, _ := tu.Generate(int64(pieceLen))

	dir := t.TempDir()
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Join(dir, "testdata"), 0o755)))
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(dir, "testdata", "a.bin"), data, 0o644)))

	var webseedBytes atomic.Int64
	fileServer := http.FileServer(http.Dir(dir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the webseed is a source at the start, so make it slow enough that the other
		// clients' pieces become available to trade.
		fileServer.ServeHTTP(&countingResponseWriter{ResponseWriter: w, n: &webseedBytes}, r)
	}))
	defer srv.Close()

	var torrents []*Torrent
	for i := range numLeecher {
		cfg := TestingConfig(t)
		// Only the first client knows the webseed. The rest can only get data from the swarm.
		cfg.DisableWebseeds = i != 0
		cfg.Seed = true
		cfg.NoDHT = true
		// TestingConfig's default is too small to let peers upload anything.
		cfg.MaxAllocPeerRequestDataPerConn = 1 << 20
		cl, err := NewClient(cfg)
		qt.Assert(t, qt.IsNil(err))
		defer cl.Close()
		spec := &TorrentSpec{
			AddTorrentOpts: AddTorrentOpts{
				InfoHash:  mi.HashInfoBytes(),
				InfoBytes: mi.InfoBytes,
			},
		}
		if i == 0 {
			spec.Webseeds = []string{srv.URL + "/"}
		}
		tt, _, err := cl.AddTorrentSpec(spec)
		qt.Assert(t, qt.IsNil(err))
		clients = append(clients, cl)
		torrents = append(torrents, tt)
	}
	for i, tt := range torrents {
		for j, cl := range clients {
			if i != j {
				tt.AddClientPeer(cl)
			}
		}
		tt.DownloadAll()
	}
	for i, cl := range clients {
		done := make(chan bool, 1)
		go func() { done <- cl.WaitAll() }()
		select {
		case ok := <-done:
			qt.Assert(t, qt.IsTrue(ok))
		case <-time.After(30 * time.Second):
			t.Fatalf("client %v did not complete", i)
		}
	}
	for i, tt := range torrents {
		r := tt.NewReader()
		got, err := io.ReadAll(r)
		r.Close()
		qt.Assert(t, qt.IsNil(err))
		qt.Assert(t, qt.IsTrue(string(got) == string(data)), qt.Commentf("client %v data mismatch", i))
	}
	served := webseedBytes.Load()
	t.Logf("webseed served %v bytes for a %v byte torrent and %v clients", served, len(data), numLeecher)
	qt.Check(t, qt.IsTrue(served >= int64(len(data))))
	// The webseed should only have to provide about one copy, however many peers bootstrap from it.
	qt.Check(t, qt.IsTrue(served < 2*int64(len(data))), qt.Commentf("webseed served more than one copy"))
	for i, cl := range clients {
		stats := cl.Stats()
		t.Logf("client %v wrote %v read %v", i, stats.BytesWritten.Int64(), stats.BytesRead.Int64())
	}
}

const (
	throttleChunk = 64 << 10
	throttleDelay = 10 * time.Millisecond
)

type countingResponseWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (w *countingResponseWriter) Write(b []byte) (int, error) {
	var total int
	for len(b) > 0 {
		chunk := b
		if len(chunk) > throttleChunk {
			chunk = chunk[:throttleChunk]
		}
		n, err := w.ResponseWriter.Write(chunk)
		total += n
		w.n.Add(int64(n))
		if err != nil {
			return total, err
		}
		b = b[len(chunk):]
		time.Sleep(throttleDelay)
	}
	return total, nil
}
