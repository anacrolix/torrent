package metainfo

import (
	"bytes"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	qt "github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/merkle"
)

const hybridTestPieceLength = 4 * merkle.BlockSize

func writeRandomFile(t *testing.T, path string, size int) []byte {
	data := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{byte(size), byte(size >> 8)}).Read(data)
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Dir(path), 0o755)))
	qt.Assert(t, qt.IsNil(os.WriteFile(path, data, 0o644)))
	return data
}

func merkleRoot(data []byte) string {
	h := merkle.NewHash()
	h.Write(data)
	return string(h.Sum(nil))
}

func TestBuildHybridFromFilePathSingleFile(t *testing.T) {
	for _, size := range []int{
		1,
		merkle.BlockSize + 1,
		hybridTestPieceLength,
		2*hybridTestPieceLength + 123,
	} {
		path := filepath.Join(t.TempDir(), "file.bin")
		data := writeRandomFile(t, path, size)
		info := Info{PieceLength: hybridTestPieceLength}
		pieceLayers, err := info.BuildHybridFromFilePath(path)
		qt.Assert(t, qt.IsNil(err))

		qt.Check(t, qt.IsTrue(info.HasV1()))
		qt.Check(t, qt.IsTrue(info.HasV2()))
		qt.Check(t, qt.IsFalse(info.IsDir()))
		qt.Check(t, qt.Equals(info.Name, "file.bin"))
		qt.Check(t, qt.Equals(info.Length, int64(size)))
		qt.Check(t, qt.HasLen(info.Files, 0))
		v1Pieces, err := GeneratePieces(bytes.NewReader(data), hybridTestPieceLength, nil)
		qt.Assert(t, qt.IsNil(err))
		qt.Check(t, qt.DeepEquals(info.Pieces, v1Pieces))

		files := info.UpvertedFiles()
		qt.Assert(t, qt.HasLen(files, 1))
		qt.Check(t, qt.HasLen(files[0].BestPath(), 0))
		qt.Check(t, qt.Equals(info.FileTree.Dir["file.bin"].File.PiecesRoot, merkleRoot(data)))
		qt.Check(t, qt.IsNil(ValidatePieceLayers(pieceLayers, &info.FileTree, info.PieceLength)))
		qt.Check(t, qt.Equals(len(pieceLayers), map[bool]int{false: 0, true: 1}[size > hybridTestPieceLength]))
		qt.Check(t, qt.Equals(info.NumPieces(), len(v1Pieces)/20))
	}
}

func TestBuildHybridFromFilePathMultiFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "dir")
	contents := map[string][]byte{}
	for path, size := range map[string]int{
		// "a-b" sorts before "a/x" as a string, but after it by path components, which is the v2
		// file tree order.
		"a-b":   hybridTestPieceLength + 1,
		"a/x":   3,
		"a/y":   0,
		"b":     2 * hybridTestPieceLength,
		"c":     merkle.BlockSize + 5,
		"d/e/f": 0,
	} {
		contents[path] = writeRandomFile(t, filepath.Join(root, filepath.FromSlash(path)), size)
	}
	var info Info
	info.PieceLength = hybridTestPieceLength
	pieceLayers, err := info.BuildHybridFromFilePath(root)
	qt.Assert(t, qt.IsNil(err))

	qt.Check(t, qt.Equals(info.Name, "dir"))
	qt.Check(t, qt.IsTrue(info.HasV1()))
	qt.Check(t, qt.IsTrue(info.HasV2()))
	qt.Check(t, qt.IsTrue(info.IsDir()))
	qt.Check(t, qt.IsNil(ValidatePieceLayers(pieceLayers, &info.FileTree, info.PieceLength)))

	var v1Paths []string
	var v1Data bytes.Buffer
	var v1Files []FileInfo
	for fi := range info.UpvertedV1Files() {
		path := strings.Join(fi.BestPath(), "/")
		v1Paths = append(v1Paths, path)
		if fi.Attr == "p" {
			qt.Check(t, qt.Equals(fi.Path[0], ".pad"))
			v1Data.Write(make([]byte, fi.Length))
			continue
		}
		v1Data.Write(contents[path])
		v1Files = append(v1Files, fi)
	}
	pad := func(n int) string { return ".pad/" + strconv.Itoa(n) }
	qt.Check(t, qt.DeepEquals(v1Paths, []string{
		"a/x", pad(hybridTestPieceLength - 3),
		"a/y",
		"a-b", pad(hybridTestPieceLength - 1),
		"b",
		"c",
		"d/e/f",
	}))
	v1Pieces, err := GeneratePieces(&v1Data, hybridTestPieceLength, nil)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(info.Pieces, v1Pieces))
	qt.Check(t, qt.Equals(info.NumPieces(), len(v1Pieces)/20))

	// The v2 files sit where the v1 files do, so both versions describe the same pieces.
	v2Files := info.UpvertedFiles()
	qt.Assert(t, qt.HasLen(v2Files, len(v1Files)))
	for i, v2 := range v2Files {
		v1 := v1Files[i]
		path := strings.Join(v2.BestPath(), "/")
		qt.Check(t, qt.DeepEquals(v2.BestPath(), v1.BestPath()))
		qt.Check(t, qt.Equals(v2.Length, v1.Length))
		if v2.Length == 0 {
			// v2 puts empty files on the next piece boundary, which no v1 data depends on.
			qt.Check(t, qt.IsFalse(v2.PiecesRoot.Ok))
			continue
		}
		qt.Check(t, qt.Equals(v2.TorrentOffset, v1.TorrentOffset), qt.Commentf("%s", path))
		qt.Check(t, qt.Equals(string(v2.PiecesRoot.Value[:]), merkleRoot(contents[path])))
	}
}

func TestGenerateHybridRejectsBadPieceLength(t *testing.T) {
	for _, pieceLength := range []int64{merkle.BlockSize / 2, 3 * merkle.BlockSize} {
		info := Info{PieceLength: pieceLength, Name: "x", Length: 1}
		_, err := info.GenerateHybrid(func(FileInfo) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader([]byte{0})), nil
		})
		qt.Check(t, qt.IsNotNil(err))
	}
}

func TestGenerateHybridShortFile(t *testing.T) {
	info := Info{PieceLength: hybridTestPieceLength, Name: "x", Length: 10}
	_, err := info.GenerateHybrid(func(FileInfo) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(make([]byte, 9))), nil
	})
	qt.Check(t, qt.ErrorIs(err, io.ErrUnexpectedEOF))
}

// The v2 fields match those of a v2 torrent made independently from the same data.
func TestBuildHybridFromFilePathMatchesV2Reference(t *testing.T) {
	mi, err := LoadFromFile("../testdata/v2-multi-piece.torrent")
	qt.Assert(t, qt.IsNil(err))
	want, err := mi.UnmarshalInfo()
	qt.Assert(t, qt.IsNil(err))
	info := Info{PieceLength: want.PieceLength}
	pieceLayers, err := info.BuildHybridFromFilePath("../testdata/v2-multi-piece")
	qt.Assert(t, qt.IsNil(err))
	got, err := info.FileTree.MarshalBencode()
	qt.Assert(t, qt.IsNil(err))
	wantBytes, err := want.FileTree.MarshalBencode()
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(got), string(wantBytes)))
	qt.Check(t, qt.DeepEquals(pieceLayers, mi.PieceLayers))
}

func TestGenerateHybridRejectsFileAttrs(t *testing.T) {
	info := Info{PieceLength: hybridTestPieceLength, Name: "x", Files: []FileInfo{
		{Length: 1, Path: []string{".pad", "1"}, ExtendedFileAttrs: ExtendedFileAttrs{Attr: "p"}},
	}}
	_, err := info.GenerateHybrid(func(FileInfo) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte{0})), nil
	})
	qt.Check(t, qt.IsNotNil(err))
}

func generateHybridFromZeros(info *Info) (map[string]string, error) {
	return info.GenerateHybrid(func(fi FileInfo) (io.ReadCloser, error) {
		return io.NopCloser(io.LimitReader(zeroReader{}, fi.Length)), nil
	})
}

type zeroReader struct{}

func (zeroReader) Read(b []byte) (int, error) {
	clear(b)
	return len(b), nil
}

func TestGenerateHybridRejectsSingleFileAttrs(t *testing.T) {
	info := Info{PieceLength: hybridTestPieceLength, Name: "x", Length: 1}
	info.Attr = "x"
	_, err := generateHybridFromZeros(&info)
	qt.Check(t, qt.IsNotNil(err))
}

// A torrent with no data has no v2 pieces roots, so it stays v1, which keeps it valid once encoded.
func TestGenerateHybridWithoutDataStaysV1(t *testing.T) {
	for _, info := range []Info{
		{PieceLength: hybridTestPieceLength, Name: "x"},
		{PieceLength: hybridTestPieceLength, Name: "x", Files: []FileInfo{{Path: []string{"a"}}, {Path: []string{"b"}}}},
	} {
		pieceLayers, err := generateHybridFromZeros(&info)
		qt.Assert(t, qt.IsNil(err))
		qt.Check(t, qt.HasLen(pieceLayers, 0))
		b, err := bencode.Marshal(&info)
		qt.Assert(t, qt.IsNil(err))
		var decoded Info
		qt.Assert(t, qt.IsNil(bencode.Unmarshal(b, &decoded)))
		qt.Check(t, qt.IsTrue(decoded.HasV1()))
		qt.Check(t, qt.IsFalse(decoded.HasV2()))
	}
}

// The v1 files list keeps a directory holding one file of its own name multi-file in v2 too.
func TestGenerateHybridDirectoryHoldingFileOfSameName(t *testing.T) {
	info := Info{PieceLength: hybridTestPieceLength, Name: "data", Files: []FileInfo{{Length: 1, Path: []string{"data"}}}}
	_, err := generateHybridFromZeros(&info)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsTrue(info.HasV2()))
	qt.Check(t, qt.IsTrue(info.IsDir()))
	qt.Check(t, qt.DeepEquals(info.UpvertedFiles()[0].BestPath(), []string{"data"}))
}

func TestGenerateHybridRejectsPaddingDirectory(t *testing.T) {
	for _, path := range [][]string{{".pad"}, {".pad", "1"}} {
		info := Info{PieceLength: hybridTestPieceLength, Name: "x", Files: []FileInfo{
			{Length: 1, Path: path},
			{Length: 1, Path: []string{"z"}},
		}}
		_, err := generateHybridFromZeros(&info)
		qt.Check(t, qt.IsNotNil(err), qt.Commentf("%q", path))
	}
}

// Memory use is bounded by a buffer, not by the piece length.
func TestGenerateHybridLargePieceLengthBoundedMemory(t *testing.T) {
	info := Info{PieceLength: 1 << 30, Name: "x", Length: 1}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := generateHybridFromZeros(&info)
	runtime.ReadMemStats(&after)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsTrue(after.TotalAlloc-before.TotalAlloc < 64<<20), qt.Commentf("allocated %d", after.TotalAlloc-before.TotalAlloc))
}

// Generating again over an info replaces its v2 fields and cached piece lengths.
func TestGenerateHybridAgain(t *testing.T) {
	info := Info{PieceLength: hybridTestPieceLength, Name: "x", Length: 1}
	_, err := generateHybridFromZeros(&info)
	qt.Assert(t, qt.IsNil(err))
	info.CachePieceLengths()
	info.Length = 2
	_, err = generateHybridFromZeros(&info)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(info.Piece(0).Length(), int64(2)))

	info.Length = 0
	_, err = generateHybridFromZeros(&info)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsFalse(info.HasV2()))
	qt.Check(t, qt.IsTrue(info.HasV1()))
	qt.Check(t, qt.Equals(info.NumPieces(), 0))
}

// BEP 52 file tree path components can't contain "/".
func TestGenerateHybridRejectsSlashInPathComponent(t *testing.T) {
	info := Info{PieceLength: hybridTestPieceLength, Name: "x", Files: []FileInfo{{Length: 1, Path: []string{"a/b"}}}}
	_, err := generateHybridFromZeros(&info)
	qt.Check(t, qt.IsNotNil(err))
}

// A single-file name with slashes becomes a nested v2 file tree, laid out at the same path.
func TestGenerateHybridNestsSlashedSingleFileName(t *testing.T) {
	info := Info{PieceLength: hybridTestPieceLength, Name: "idx/a/x.ef", Length: 1}
	_, err := generateHybridFromZeros(&info)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsTrue(info.HasV2()))
	qt.Check(t, qt.Equals(info.Name, "idx/a/x.ef"))
	_, ok := info.FileTree.Dir["idx"].Dir["a"].Dir["x.ef"]
	qt.Check(t, qt.IsTrue(ok))
	qt.Check(t, qt.Equals(info.BestName(), "idx"))
	files := info.UpvertedFiles()
	qt.Assert(t, qt.HasLen(files, 1))
	qt.Check(t, qt.DeepEquals(files[0].BestPath(), []string{"a", "x.ef"}))
}

func TestGenerateHybridRejectsEmptyNameComponent(t *testing.T) {
	for _, name := range []string{"/x", "x/", "a//x", "a/./x", "a/../x"} {
		info := Info{PieceLength: hybridTestPieceLength, Name: name, Length: 1}
		_, err := generateHybridFromZeros(&info)
		qt.Check(t, qt.IsNotNil(err), qt.Commentf("%q", name))
	}
}

func TestBuildHybridFromFilePathReusedForDirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	writeRandomFile(t, file, 5)
	dir := filepath.Join(t.TempDir(), "dir")
	writeRandomFile(t, filepath.Join(dir, "a"), 3)
	info := Info{PieceLength: hybridTestPieceLength}
	_, err := info.BuildHybridFromFilePath(file)
	qt.Assert(t, qt.IsNil(err))
	_, err = info.BuildHybridFromFilePath(dir)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(info.Length, int64(0)))
	qt.Check(t, qt.Equals(info.TotalLength(), int64(3)))
}
