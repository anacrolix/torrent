package metainfo

import (
	"strings"
	"testing"
)

// The metainfo helpers must not panic or over-allocate on a malformed v2 info that did not go
// through the client's validateInfo.

func v2InfoWithFile(pieceLength int64, piecesRoot string) *Info {
	return &Info{
		PieceLength: pieceLength,
		Name:        "x",
		MetaVersion: 2,
		FileTree: FileTree{
			Dir: map[string]FileTree{
				"f": {File: FileTreeFile{Length: 1 << 20, PiecesRoot: piecesRoot}},
			},
		},
	}
}

func validRoot() string { return strings.Repeat("\xab", 32) }

func TestUpvertedFilesDoesNotPanicOnBadPiecesRoot(t *testing.T) {
	// 5-byte pieces root (not 32) previously panicked in PiecesRootAsByteArray.
	info := v2InfoWithFile(1<<14, strings.Repeat("\xab", 5))
	files := info.UpvertedFiles()
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1", len(files))
	}
	if files[0].PiecesRoot.Ok {
		t.Fatal("a non-32-byte pieces root must be reported as absent, not Ok")
	}
}

func TestUpvertedFilesAndNumPiecesDoNotPanicOnZeroPieceLength(t *testing.T) {
	// piece length 0 previously divided by zero in upvertedFilesInner and NumPieces.
	info := v2InfoWithFile(0, validRoot())
	if got := info.UpvertedFiles(); len(got) != 1 {
		t.Fatalf("UpvertedFiles got %d files, want 1", len(got))
	}
	if got := info.NumPieces(); got != 0 {
		t.Fatalf("NumPieces with zero piece length got %d, want 0", got)
	}
}

func TestValidatePieceLayersRejectsBadPieceLength(t *testing.T) {
	root := validRoot()
	layers := map[string]string{root: strings.Repeat("\xcd", 32)}
	for _, pl := range []int64{
		3 * (1 << 14), // not a power of two -> merkle.Root panic
		1 << 39,       // huge power of two -> ~GiB allocation
		0,             // zero
	} {
		info := v2InfoWithFile(pl, root)
		err := ValidatePieceLayers(layers, &info.FileTree, info.PieceLength)
		if err == nil {
			t.Fatalf("piece length %d: want an error, got nil", pl)
		}
	}
}

func TestValidatePieceLayersAcceptsValidPieceLength(t *testing.T) {
	// A valid power-of-two piece length must still run the normal path (here the hashes don't
	// match, so we expect the usual mismatch error, not the rejection above).
	root := validRoot()
	layers := map[string]string{root: strings.Repeat("\xcd", 32)}
	info := v2InfoWithFile(1<<14, root)
	err := ValidatePieceLayers(layers, &info.FileTree, info.PieceLength)
	if err == nil || strings.Contains(err.Error(), "invalid v2 piece length") {
		t.Fatalf("valid piece length must reach the normal check, got err=%v", err)
	}
}
