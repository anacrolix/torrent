package torrent

import (
	"testing"
)

// ClientConfig.MaxActivePieceHashers caps the pieces hashed at once by the
// whole Client; 0 keeps the default (the environment variable, else the
// number of CPUs).
func TestMaxActivePieceHashersFromConfig(t *testing.T) {
	for _, want := range []int{1, 3, maxActivePieceHashers + 5} {
		cfg := TestingConfig(t)
		cfg.MaxActivePieceHashers = want
		cl, err := NewClient(cfg)
		if err != nil {
			t.Fatal(err)
		}
		got := 0
		for cl.tryAcquirePieceHasher() {
			got++
			if got > want {
				break
			}
		}
		if got != want {
			t.Errorf("MaxActivePieceHashers %d: %d hashers taken", want, got)
		}
		for range got {
			cl.releasePieceHasher()
		}
		if !cl.belowMaxActivePieceHashers() {
			t.Errorf("MaxActivePieceHashers %d: no slot after the releases", want)
		}
		cl.Close()
	}
	cfg := TestingConfig(t)
	cl, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	if got := cl.maxActivePieceHashers(); got != maxActivePieceHashers {
		t.Errorf("MaxActivePieceHashers 0: %d, want the default %d", got, maxActivePieceHashers)
	}
}
