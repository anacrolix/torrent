package torrent

import (
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	g "github.com/anacrolix/generics"
	"github.com/davecgh/go-spew/spew"
	qt "github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	infohash_v2 "github.com/anacrolix/torrent/types/infohash-v2"
)

func TestTorrentOffsetRequest(t *testing.T) {
	check := func(tl, ps, off int64, expected Request, ok bool) {
		req, _ok := torrentOffsetRequest(tl, ps, defaultChunkSize, off)
		qt.Check(t, qt.Equals(ok, _ok))
		qt.Check(t, qt.Equals(expected, req))
	}
	check(13, 5, 0, newRequest(0, 0, 5), true)
	check(13, 5, 3, newRequest(0, 0, 5), true)
	check(13, 5, 11, newRequest(2, 0, 3), true)
	check(13, 5, 13, Request{}, false)
}

func TestSpewConnStats(t *testing.T) {
	s := spew.Sdump(ConnStats{})
	t.Logf("\n%s", s)
	lines := strings.Count(s, "\n")
	qt.Check(t, qt.Equals(lines, 2+reflect.ValueOf(ConnStats{}).NumField()))
}

func TestValidateInfoShortV2Root(t *testing.T) {
	info := metainfo.Info{
		MetaVersion: 2,
		PieceLength: 16384,
		Name:        "x",
		FileTree: metainfo.FileTree{
			Dir: map[string]metainfo.FileTree{
				"a": {File: metainfo.FileTreeFile{Length: 1, PiecesRoot: "short"}},
			},
		},
	}
	err := validateInfo(&info)
	if err == nil {
		t.Fatal("expected validateInfo to reject short pieces root")
	}
	if !strings.Contains(err.Error(), "pieces root length 5") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateInfoMissingV2Root(t *testing.T) {
	info := metainfo.Info{
		MetaVersion: 2,
		PieceLength: 16384,
		Name:        "x",
		FileTree: metainfo.FileTree{
			Dir: map[string]metainfo.FileTree{
				"a": {File: metainfo.FileTreeFile{Length: 100, PiecesRoot: ""}},
			},
		},
	}
	err := validateInfo(&info)
	if err == nil {
		t.Fatal("expected validateInfo to reject missing pieces root on non-empty file")
	}
	if !strings.Contains(err.Error(), "pieces root length 0") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateInfoValidV2(t *testing.T) {
	valid32 := strings.Repeat("x", 32)
	info := metainfo.Info{
		MetaVersion: 2,
		PieceLength: 16384,
		Name:        "x",
		FileTree: metainfo.FileTree{
			Dir: map[string]metainfo.FileTree{
				"a": {File: metainfo.FileTreeFile{Length: 1024, PiecesRoot: valid32}},
			},
		},
	}
	err := validateInfo(&info)
	if err != nil {
		t.Fatalf("expected valid v2 info to pass, got: %v", err)
	}
}

// Malformed info dicts that would otherwise divide by zero, index out of range or allocate without
// bound in setInfo must be rejected by validateInfo first.
func TestValidateInfoRejectsMalformed(t *testing.T) {
	valid32 := strings.Repeat("x", 32)
	for _, c := range []struct {
		name string
		info metainfo.Info
		want string
	}{
		{
			"v1 negative piece length",
			metainfo.Info{Name: "x", PieceLength: -1, Length: 1, Pieces: make([]byte, 20)},
			"negative piece length",
		},
		{
			"piece length too large",
			metainfo.Info{Name: "x", PieceLength: 1 << 32, Length: 1, Pieces: make([]byte, 20)},
			"piece length",
		},
		{
			"v1 negative file length",
			metainfo.Info{Name: "x", PieceLength: 16384, Pieces: make([]byte, 20), Files: []metainfo.FileInfo{
				{Path: []string{"a"}, Length: -1},
				{Path: []string{"b"}, Length: 17},
			}},
			"negative file length",
		},
		{
			"v1 negative single file length",
			metainfo.Info{Name: "x", PieceLength: 16384, Length: -1},
			"negative file length",
		},
		{
			"v1 file lengths overflow",
			metainfo.Info{Name: "x", PieceLength: 16384, Pieces: make([]byte, 20), Files: []metainfo.FileInfo{
				{Path: []string{"a"}, Length: math.MaxInt64},
				{Path: []string{"b"}, Length: math.MaxInt64},
				{Path: []string{"c"}, Length: 3},
			}},
			"overflows",
		},
		{
			"v2 zero piece length",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 0, FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"a": {File: metainfo.FileTreeFile{Length: 0}}},
			}},
			"not a power of two",
		},
		{
			"v2 non-power-of-two piece length",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 3 * 16384, FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"a": {File: metainfo.FileTreeFile{Length: 16384, PiecesRoot: valid32}}},
			}},
			"not a power of two",
		},
		{
			"v2 negative file length",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"a": {File: metainfo.FileTreeFile{Length: -1, PiecesRoot: valid32}}},
			}},
			"negative length",
		},
		{
			"v2 directory node with file properties",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"d": {
					File: metainfo.FileTreeFile{Length: 16384},
					Dir:  map[string]metainfo.FileTree{"a": {File: metainfo.FileTreeFile{Length: 16384, PiecesRoot: valid32}}},
				}},
			}},
			"file properties",
		},
		{
			"v2 file tree implies too many pieces",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"a": {File: metainfo.FileTreeFile{Length: 1 << 50, PiecesRoot: valid32}}},
			}},
			"more than",
		},
		{
			"hybrid with too few v1 piece hashes",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Length: 5 * 16384, Pieces: make([]byte, 20), FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"x": {File: metainfo.FileTreeFile{Length: 5 * 16384, PiecesRoot: valid32}}},
			}},
			"v1 piece hashes",
		},
		{
			// v1 files cover fewer pieces than the v2 tree. The last piece's v1 length comes out
			// negative and panics the piece hasher if this isn't rejected.
			"hybrid v1 file lengths shorter than v2 file tree",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Length: 16384, Pieces: make([]byte, 40), FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"x": {File: metainfo.FileTreeFile{Length: 2 * 16384, PiecesRoot: valid32}}},
			}},
			"v1 file lengths",
		},
		{
			// No v1 length at all with the v2 tree spanning two pieces: the last piece's v1 length is
			// negative.
			"hybrid v1 length missing",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Pieces: make([]byte, 40), FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"x": {File: metainfo.FileTreeFile{Length: 2 * 16384, PiecesRoot: valid32}}},
			}},
			"v1 file lengths",
		},
		{
			// v1 files cover more pieces than the v2 tree. The last piece's v1 length then exceeds the
			// piece length, which also panics.
			"hybrid v1 file lengths longer than v2 file tree",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Length: 3 * 16384, Pieces: make([]byte, 40), FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"x": {File: metainfo.FileTreeFile{Length: 2 * 16384, PiecesRoot: valid32}}},
			}},
			"v1 file lengths",
		},
		{
			// v1 files span the same piece count as the v2 tree, but the last piece's v1 length is
			// shorter than its v2 length (1 < 16384), which produces a negative padding length in
			// Torrent.hashPiece and panics zeroPrefixHashCache.clonePrefix.
			"hybrid v1 last piece shorter than v2 single file",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Length: 16385, Pieces: make([]byte, 40), FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"x": {File: metainfo.FileTreeFile{Length: 2 * 16384, PiecesRoot: valid32}}},
			}},
			"v1 file lengths",
		},
		{
			// Multi-file hybrid whose v1 total equals the raw v2 file sum (16385), but without the
			// piece-aligning v1 pad file the last piece's v1 length is 1 while v2 expects 16384.
			"hybrid v1 last piece shorter than v2 unpadded multi-file",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Pieces: make([]byte, 40), Files: []metainfo.FileInfo{
				{Path: []string{"a"}, Length: 1},
				{Path: []string{"b"}, Length: 16384},
			}, FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{
					"a": {File: metainfo.FileTreeFile{Length: 1, PiecesRoot: valid32}},
					"b": {File: metainfo.FileTreeFile{Length: 16384, PiecesRoot: valid32}},
				},
			}},
			"v1 file lengths",
		},
		{
			// Trailing empty v2 file must not mask the last non-empty piece's length.
			"hybrid v1 last piece shorter than v2 with trailing empty file",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Length: 100, Pieces: make([]byte, 20), FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{
					"a": {File: metainfo.FileTreeFile{Length: 500, PiecesRoot: valid32}},
					"z": {File: metainfo.FileTreeFile{Length: 0}},
				},
			}},
			"v1 file lengths",
		},
		{
			// A zero piece length with piece hashes is contradictory: the piece count comes from the
			// hashes, but the last piece's v1 length is zero and panics the piece hasher.
			"v1 zero piece length with piece hashes",
			metainfo.Info{Name: "x", PieceLength: 0, Pieces: make([]byte, 40)},
			"zero piece length",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := validateInfo(&c.info)
			if err == nil {
				t.Fatal("expected validateInfo to reject malformed info")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not contain %q", err, c.want)
			}
		})
	}
}

// The stricter validation must still accept well-formed v1 and hybrid infos (valid v2 is covered by
// TestValidateInfoValidV2).
func TestValidateInfoAcceptsWellFormed(t *testing.T) {
	valid32 := strings.Repeat("x", 32)
	for _, c := range []struct {
		name string
		info metainfo.Info
	}{
		{
			"v1",
			metainfo.Info{Name: "x", PieceLength: 16384, Length: 16385, Pieces: make([]byte, 40)},
		},
		{
			// An empty torrent has no content and no pieces, so a zero piece length is fine here.
			"v1 empty torrent with zero piece length",
			metainfo.Info{Name: "x", PieceLength: 0},
		},
		{
			"hybrid single piece",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Length: 16384, Pieces: make([]byte, 20), FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"x": {File: metainfo.FileTreeFile{Length: 16384, PiecesRoot: valid32}}},
			}},
		},
		{
			"hybrid multiple pieces",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Length: 3 * 16384, Pieces: make([]byte, 60), FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{"x": {File: metainfo.FileTreeFile{Length: 3 * 16384, PiecesRoot: valid32}}},
			}},
		},
		{
			// A padded hybrid: file "a" plus a pad file fills the first piece, then file "b" fills
			// the second. Two v2 pieces, and the v1 lengths (including the pad) span two pieces too.
			"hybrid multiple files with padding",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Pieces: make([]byte, 40), Files: []metainfo.FileInfo{
				{Path: []string{"a"}, Length: 100},
				{Path: []string{".pad", "16284"}, Length: 16284},
				{Path: []string{"b"}, Length: 16384},
			}, FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{
					"a": {File: metainfo.FileTreeFile{Length: 100, PiecesRoot: valid32}},
					"b": {File: metainfo.FileTreeFile{Length: 16384, PiecesRoot: valid32}},
				},
			}},
		},
		{
			// Hybrid with a trailing v1 pad file so the last piece's v1 length exceeds its v2
			// length (positive paddingLen).
			"hybrid with trailing v1 pad file",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Pieces: make([]byte, 20), Files: []metainfo.FileInfo{
				{Path: []string{"a"}, Length: 100},
				{Path: []string{".pad", "16284"}, Length: 16284},
			}, FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{
					"a": {File: metainfo.FileTreeFile{Length: 100, PiecesRoot: valid32}},
				},
			}},
		},
		{
			// Hybrid with a trailing empty v2 file whose last non-empty piece matches v1 length.
			"hybrid with trailing empty v2 file",
			metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, Length: 500, Pieces: make([]byte, 20), FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{
					"a": {File: metainfo.FileTreeFile{Length: 500, PiecesRoot: valid32}},
					"z": {File: metainfo.FileTreeFile{Length: 0}},
				},
			}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := validateInfo(&c.info); err != nil {
				t.Fatalf("expected well-formed info to pass, got: %v", err)
			}
		})
	}
}

// A v2 file tree names a directory once, but every file below it gets a path that names it again.
// The total of those paths must be bounded by the size of the tree, in names as well as in
// components, without refusing deep trees or many files on their own.
func TestValidateInfoV2FileTreePathCost(t *testing.T) {
	// numDeep empty files below the chain of dirs, and numShallow more at the top level.
	v2Info := func(dirs []string, numDeep, numShallow int) *metainfo.Info {
		files := func(n int) metainfo.FileTree {
			dir := make(map[string]metainfo.FileTree, n+1)
			for i := range n {
				dir["f"+strconv.Itoa(i)] = metainfo.FileTree{}
			}
			return metainfo.FileTree{Dir: dir}
		}
		deep := files(numDeep)
		for _, name := range slices.Backward(dirs) {
			deep = metainfo.FileTree{Dir: map[string]metainfo.FileTree{name: deep}}
		}
		root := files(numShallow)
		maps.Copy(root.Dir, deep.Dir)
		return &metainfo.Info{MetaVersion: 2, Name: "x", PieceLength: 16384, FileTree: root}
	}
	dirChain := func(depth, nameLen int) []string {
		return slices.Repeat([]string{strings.Repeat("d", nameLen)}, depth)
	}
	// About as deep as the bencode depth limit allows a .torrent to nest.
	deep := dirChain(59, 1)
	qt.Check(t, qt.ErrorMatches(validateInfo(v2Info(deep, 100_000, 0)), ".*file tree paths cost.*"))
	// Few directories with long names cost as much as many with short ones.
	longNames := dirChain(13, 250)
	qt.Check(t, qt.ErrorMatches(validateInfo(v2Info(longNames, 100_000, 0)), ".*file tree paths cost.*"))
	// Small trees pass at any depth.
	qt.Check(t, qt.IsNil(validateInfo(v2Info(deep, 1000, 0))))
	qt.Check(t, qt.IsNil(validateInfo(v2Info(longNames, 1000, 0))))
	// So do many files, if most of them aren't deep.
	qt.Check(t, qt.IsNil(validateInfo(v2Info(deep, 1, 100_000))))
	// And many files a few ordinary directories down.
	qt.Check(t, qt.IsNil(validateInfo(v2Info(dirChain(4, 20), 100_000, 0))))
}

// End-to-end: AddTorrentSpec with a crafted v2 info dict containing a short pieces root
// must return an error instead of panicking through PiecesRootAsByteArray.
func TestAddTorrentSpecBadV2Root(t *testing.T) {
	infoBytes := append(
		[]byte("d9:file treed1:ad0:d6:lengthi1e11:pieces root5:shorteee6:lengthi1e12:meta versioni2e4:name1:x12:piece lengthi16384e6:pieces20:"),
		make([]byte, metainfo.HashSize)...)
	infoBytes = append(infoBytes, 'e')

	cl, err := NewClient(TestingConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	_, _, err = cl.AddTorrentSpec(&TorrentSpec{
		AddTorrentOpts: AddTorrentOpts{
			InfoHash:   metainfo.HashBytes(infoBytes),
			InfoHashV2: g.Some(infohash_v2.HashBytes(infoBytes)),
			InfoBytes:  infoBytes,
		},
	})
	if err == nil {
		t.Fatal("expected AddTorrentSpec to reject malformed v2 pieces root")
	}
	if !strings.Contains(err.Error(), "bad v2 file tree") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// End-to-end: AddTorrentSpec with a v1 info whose file lengths are negative must return an error.
func TestAddTorrentSpecNegativeFileLength(t *testing.T) {
	info := metainfo.Info{
		Name:        "x",
		PieceLength: 16384,
		Pieces:      make([]byte, 20),
		Files: []metainfo.FileInfo{
			{Path: []string{"a"}, Length: -1},
			{Path: []string{"b"}, Length: 17},
		},
	}
	infoBytes, err := bencode.Marshal(info)
	qt.Assert(t, qt.IsNil(err))
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	_, _, err = cl.AddTorrentSpec(&TorrentSpec{
		AddTorrentOpts: AddTorrentOpts{
			InfoHash:  metainfo.HashBytes(infoBytes),
			InfoBytes: infoBytes,
		},
	})
	qt.Assert(t, qt.ErrorMatches(err, ".*negative file length.*"))
}

// End-to-end: a hybrid info whose v1 file lengths cover fewer pieces than its v2 file tree must be
// rejected by AddTorrentSpec. Otherwise it is accepted, and the initial piece check hashes the last
// piece, where metainfo.Piece.V1Length computes a negative length and panics the hasher goroutine,
// taking down the whole process. Reachable from a remote peer over ut_metadata after a magnet add.
func TestAddTorrentSpecHybridV1LengthTooShort(t *testing.T) {
	// The v2 file tree says file "x" is two pieces, but the v1 "length" is only one piece.
	infoBytes, err := bencode.Marshal(map[string]any{
		"name":         "x",
		"piece length": int64(16384),
		"meta version": int64(2),
		"length":       int64(16384),               // v1: one piece
		"pieces":       strings.Repeat("\x00", 40), // but two v1 piece hashes
		"file tree": map[string]any{
			"x": map[string]any{"": map[string]any{
				"length":      int64(2 * 16384), // v2: two pieces
				"pieces root": strings.Repeat("\x00", 32),
			}},
		},
	})
	qt.Assert(t, qt.IsNil(err))
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	_, _, err = cl.AddTorrentSpec(&TorrentSpec{
		AddTorrentOpts: AddTorrentOpts{
			InfoHash:  metainfo.HashBytes(infoBytes),
			InfoBytes: infoBytes,
		},
	})
	qt.Assert(t, qt.ErrorMatches(err, ".*v1 file lengths.*"))
}

// End-to-end: a v1 info with a zero piece length but non-empty piece hashes must be rejected when
// its info bytes are set. Otherwise it is accepted, and the initial piece check hashes the last
// piece, where metainfo.Piece.V1Length computes a zero length and panics the hasher goroutine,
// taking down the whole process. Reachable from a remote peer over ut_metadata after a magnet add,
// which is what SetInfoBytes models here.
func TestSetInfoBytesZeroPieceLength(t *testing.T) {
	infoBytes, err := bencode.Marshal(map[string]any{
		"name":         "x",
		"piece length": int64(0),
		"pieces":       strings.Repeat("\x00", 40), // two piece hashes, so two pieces
	})
	qt.Assert(t, qt.IsNil(err))
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	tt, _ := cl.AddTorrentOpt(AddTorrentOpts{InfoHash: metainfo.HashBytes(infoBytes)})
	err = tt.SetInfoBytes(infoBytes)
	qt.Assert(t, qt.ErrorMatches(err, ".*zero piece length.*"))
}

func TestSetInfoBytesUnexportedInfoFieldKey(t *testing.T) {
	infoBytes, err := bencode.Marshal(map[string]any{
		"length":       int64(1),
		"name":         "x",
		"piece length": int64(1 << 14),
		"pieces":       strings.Repeat("\x00", 20),
		"v2Spans":      []any{},
	})
	qt.Assert(t, qt.IsNil(err))
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	tt, _ := cl.AddTorrentOpt(AddTorrentOpts{InfoHash: metainfo.HashBytes([]byte("requested"))})
	qt.Assert(t, qt.Not(qt.PanicMatches(func() { err = tt.SetInfoBytes(infoBytes) }, ".*")))
	qt.Assert(t, qt.ErrorMatches(err, "info bytes don't match.*"))
}

// End-to-end: a hybrid info whose v1 lengths span the same piece count as the v2 file tree but
// leave the last piece's v1 length shorter than its v2 length must be rejected before hashing.
// Otherwise Torrent.hashPiece computes a negative zero-padding length, driving
// hashWriter.leadingZeroes negative and panicking zeroPrefixHashCache.clonePrefix in the
// unrecovered pieceHasher goroutine.
func TestSetInfoBytesHybridV1LastPieceTooShort(t *testing.T) {
	for _, tc := range []struct {
		name string
		info map[string]any
	}{
		{
			name: "single file",
			info: map[string]any{
				"name":         "x",
				"piece length": int64(16384),
				"meta version": int64(2),
				"length":       int64(16385),               // v1: 2 pieces, last V1Length=1
				"pieces":       strings.Repeat("\x00", 40), // 2 v1 piece hashes
				"file tree": map[string]any{
					"x": map[string]any{"": map[string]any{
						"length":      int64(2 * 16384), // v2: 2 pieces, last Length=16384
						"pieces root": strings.Repeat("\x01", 32),
					}},
				},
			},
		},
		{
			name: "multi file equal raw total",
			info: map[string]any{
				"name":         "x",
				"piece length": int64(16384),
				"meta version": int64(2),
				"files": []map[string]any{
					{"length": int64(1), "path": []string{"a"}},
					{"length": int64(16384), "path": []string{"b"}},
				},
				"pieces": strings.Repeat("\x00", 40),
				"file tree": map[string]any{
					"a": map[string]any{"": map[string]any{
						"length":      int64(1),
						"pieces root": strings.Repeat("\x01", 32),
					}},
					"b": map[string]any{"": map[string]any{
						"length":      int64(16384),
						"pieces root": strings.Repeat("\x02", 32),
					}},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			infoBytes, err := bencode.Marshal(tc.info)
			qt.Assert(t, qt.IsNil(err))
			cl, err := NewClient(TestingConfig(t))
			qt.Assert(t, qt.IsNil(err))
			defer cl.Close()
			tt, _ := cl.AddTorrentOpt(AddTorrentOpts{InfoHash: metainfo.HashBytes(infoBytes)})
			err = tt.SetInfoBytes(infoBytes)
			qt.Assert(t, qt.ErrorMatches(err, ".*v1 file lengths.*"))
		})
	}
}
