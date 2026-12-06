package metainfo

import (
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"slices"
	"strconv"
	"strings"

	"github.com/anacrolix/torrent/merkle"
)

// GenerateHybrid sets Pieces and the BEP 52 fields of a single-file or multi-file v1 info, making
// it a hybrid torrent. Each file is read once, through open, for both the v1 and the v2 hashes.
//
// Files are put in v2 file tree order, and BEP 47 padding files are added to the v1 file list so
// that every file starts on a piece boundary, as v2 requires. Files with BEP 47 attrs, files under
// ".pad", path components containing "/" (including a single-file Name), and a directory holding
// only a file of its own name (which has the v2 file tree of a single-file torrent) aren't
// supported. PieceLength must be a power of two of at least 16 KiB.
//
// A torrent with no data is left v1 only, as it has no pieces roots and its encoded v1 fields would
// be empty.
//
// The returned piece layers belong in MetaInfo.PieceLayers.
func (info *Info) GenerateHybrid(open func(fi FileInfo) (io.ReadCloser, error)) (pieceLayers map[string]string, err error) {
	pieceLength := info.PieceLength
	if pieceLength < merkle.BlockSize || bits.OnesCount64(uint64(pieceLength)) != 1 {
		return nil, fmt.Errorf("v2 piece length must be a power of two of at least %d, got %d", merkle.BlockSize, pieceLength)
	}
	single := len(info.Files) == 0
	files := []FileInfo{{Length: info.Length, ExtendedFileAttrs: info.ExtendedFileAttrs}}
	if !single {
		files = slices.Clone(info.Files)
		slices.SortStableFunc(files, func(a, b FileInfo) int {
			return slices.Compare(a.BestPath(), b.BestPath())
		})
		if len(files) == 1 && slices.Equal(files[0].BestPath(), []string{info.Name}) {
			return nil, fmt.Errorf("a directory holding only a file of the same name, %q, has the v2 layout of a single-file torrent", info.Name)
		}
	}
	if single && containsSlash(info.Name) {
		// The name is the file's only v2 path component.
		return nil, fmt.Errorf("single-file name %q contains a slash", info.Name)
	}
	lastWithData := -1
	for i, fi := range files {
		if fi.Attr != "" {
			// v2 file trees have no field to carry attrs over, and padding files are added here.
			return nil, fmt.Errorf("file %q has attr %q, which hybrid generation doesn't support", fi.BestPath(), fi.Attr)
		}
		path := fi.BestPath()
		if len(path) != 0 && path[0] == ".pad" {
			return nil, fmt.Errorf("file %q is where padding files go", path)
		}
		if slices.ContainsFunc(path, containsSlash) {
			return nil, fmt.Errorf("file %q has a path component containing a slash", path)
		}
		if fi.Length != 0 {
			lastWithData = i
		}
	}
	if lastWithData == -1 {
		// No file has a pieces root, and a hybrid info with no v1 data encodes as v2 only.
		info.Pieces = nil
		info.setFileTree(0, FileTree{})
		return nil, nil
	}

	h := hybridHasher{
		pieceLength: pieceLength,
		buf:         make([]byte, min(pieceLength, 1<<16)),
		merkle:      merkle.NewHash(),
		pieceLayers: make(map[string]string),
	}
	info.Pieces = nil
	var v1Files []FileInfo
	var fileTree FileTree
	for i, fi := range files {
		var piecesRoot string
		piecesRoot, err = h.hashFile(fi, open, i < lastWithData, &info.Pieces)
		if err != nil {
			return nil, fmt.Errorf("hashing %q: %w", fi.BestPath(), err)
		}
		leaf := FileTree{File: FileTreeFile{Length: fi.Length, PiecesRoot: piecesRoot}}
		if single {
			fileTree.Dir = map[string]FileTree{info.Name: leaf}
			break
		}
		fileTree.insert(fi.BestPath(), leaf)
		v1Files = append(v1Files, fi)
		if padLength := -fi.Length & (pieceLength - 1); padLength != 0 && i < lastWithData {
			v1Files = append(v1Files, FileInfo{
				Length:            padLength,
				Path:              []string{".pad", strconv.FormatInt(padLength, 10)},
				ExtendedFileAttrs: ExtendedFileAttrs{Attr: "p"},
			})
		}
	}
	if !single {
		info.Files = v1Files
	}
	info.setFileTree(2, fileTree)
	return h.pieceLayers, nil
}

func (info *Info) setFileTree(metaVersion int64, fileTree FileTree) {
	info.MetaVersion = metaVersion
	info.FileTree = fileTree
	info.v2Spans = nil
}

type hybridHasher struct {
	pieceLength int64
	buf         []byte
	merkle      *merkle.Hash
	pieceLayers map[string]string
}

// Appends the file's v1 piece hashes to v1Pieces and returns its v2 pieces root, which is empty for
// an empty file. A v1 piece that the file doesn't fill is hashed with zeros after it when padded,
// which is what a padding file holds.
func (h *hybridHasher) hashFile(
	fi FileInfo,
	open func(fi FileInfo) (io.ReadCloser, error),
	padded bool,
	v1Pieces *[]byte,
) (piecesRoot string, err error) {
	if fi.Length == 0 {
		return "", nil
	}
	r, err := open(fi)
	if err != nil {
		return "", err
	}
	defer r.Close()
	var layer [][32]byte
	v1 := sha1.New()
	for remaining := fi.Length; remaining > 0; {
		pieceData := min(remaining, h.pieceLength)
		remaining -= pieceData
		v1.Reset()
		h.merkle.Reset()
		for left := pieceData; left > 0; {
			chunk := h.buf[:min(left, int64(len(h.buf)))]
			if _, err = io.ReadFull(r, chunk); err != nil {
				if errors.Is(err, io.EOF) {
					err = io.ErrUnexpectedEOF
				}
				return "", err
			}
			left -= int64(len(chunk))
			v1.Write(chunk)
			h.merkle.Write(chunk)
		}
		layer = append(layer, [32]byte(h.merkle.SumMinLength(nil, int(h.pieceLength))))
		if padded {
			clear(h.buf)
			for pad := h.pieceLength - pieceData; pad > 0; {
				n := min(pad, int64(len(h.buf)))
				v1.Write(h.buf[:n])
				pad -= n
			}
		}
		*v1Pieces = v1.Sum(*v1Pieces)
	}
	if len(layer) == 1 {
		// BEP 52: a file of at most one piece has no piece layer, and its root covers only its own
		// blocks.
		return string(h.merkle.Sum(nil)), nil
	}
	root := merkle.RootWithPadHash(layer, HashForPiecePad(h.pieceLength))
	compact := make([]byte, 0, len(layer)*32)
	for _, l := range layer {
		compact = append(compact, l[:]...)
	}
	h.pieceLayers[string(root[:])] = string(compact)
	return string(root[:]), nil
}

func (ft *FileTree) insert(path []string, leaf FileTree) {
	if len(path) == 0 {
		*ft = leaf
		return
	}
	if ft.Dir == nil {
		ft.Dir = make(map[string]FileTree)
	}
	sub := ft.Dir[path[0]]
	sub.insert(path[1:], leaf)
	ft.Dir[path[0]] = sub
}

func containsSlash(s string) bool {
	return strings.Contains(s, "/")
}
