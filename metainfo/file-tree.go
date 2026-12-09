package metainfo

import (
	"fmt"
	"iter"
	"maps"
	"slices"

	g "github.com/anacrolix/generics"

	"github.com/anacrolix/torrent/bencode"
	infohash_v2 "github.com/anacrolix/torrent/types/infohash-v2"
)

const FileTreePropertiesKey = ""

type FileTreeFile struct {
	Length     int64  `bencode:"length"`
	PiecesRoot string `bencode:"pieces root,omitempty"`
}

// The fields here don't need bencode tags as the marshalling is done manually.
type FileTree struct {
	File FileTreeFile
	Dir  map[string]FileTree
}

func (ft *FileTree) UnmarshalBencode(bytes []byte) (err error) {
	var dir map[string]bencode.Bytes
	err = bencode.Unmarshal(bytes, &dir)
	if err != nil {
		return
	}
	if propBytes, ok := dir[""]; ok {
		err = bencode.Unmarshal(propBytes, &ft.File)
		if err != nil {
			return
		}
	}
	delete(dir, "")
	g.MakeMapWithCap(&ft.Dir, len(dir))
	for key, bytes := range dir {
		var sub FileTree
		err = sub.UnmarshalBencode(bytes)
		if err != nil {
			return
		}
		ft.Dir[key] = sub
	}
	return
}

var _ bencode.Unmarshaler = (*FileTree)(nil)

func (ft *FileTree) MarshalBencode() (bytes []byte, err error) {
	if ft.IsDir() {
		dir := make(map[string]bencode.Bytes, len(ft.Dir))
		for _, key := range ft.orderedKeys() {
			if key == FileTreePropertiesKey {
				continue
			}
			sub := g.MapMustGet(ft.Dir, key)
			subBytes, err := sub.MarshalBencode()
			if err != nil {
				return nil, err
			}
			dir[key] = subBytes
		}
		return bencode.Marshal(dir)
	} else {
		fileBytes, err := bencode.Marshal(ft.File)
		if err != nil {
			return nil, err
		}
		res := map[string]bencode.Bytes{
			"": fileBytes,
		}
		return bencode.Marshal(res)
	}
}

var _ bencode.Marshaler = (*FileTree)(nil)

func (ft *FileTree) NumEntries() (num int) {
	num = len(ft.Dir)
	if g.MapContains(ft.Dir, FileTreePropertiesKey) {
		num--
	}
	return
}

func (ft *FileTree) IsDir() bool {
	return ft.NumEntries() != 0
}

func (ft *FileTree) orderedKeys() []string {
	return slices.Sorted(maps.Keys(ft.Dir))
}

func (ft *FileTree) upvertedFiles(pieceLength int64) iter.Seq[FileInfo] {
	var offset int64
	return ft.upvertedFilesInner(pieceLength, nil, &offset)
}

func (ft *FileTree) upvertedFilesInner(
	pieceLength int64,
	path []string,
	offset *int64,
) iter.Seq[FileInfo] {
	return func(yield func(FileInfo) bool) {
		if ft.IsDir() {
			for _, key := range ft.orderedKeys() {
				if key == FileTreePropertiesKey {
					continue
				}
				sub := g.MapMustGet(ft.Dir, key)
				for fi := range sub.upvertedFilesInner(pieceLength, append(path, key), offset) {
					if !yield(fi) {
						return
					}
				}
			}
		} else {
			// Siblings share path's array, so the file needs a copy of its own. One copy does for
			// both fields: it's clipped, so appending to either can't write into the other.
			path := slices.Clip(slices.Clone(path))
			yield(FileInfo{
				Length: ft.File.Length,
				Path:   path,
				// BEP 52 requires paths be UTF-8 if possible.
				PathUtf8:      path,
				PiecesRoot:    ft.PiecesRootAsByteArray(),
				TorrentOffset: *offset,
			})
			// v2 files are piece aligned. This bumps up the offset to the next piece boundary.
			// A malformed info can have a zero piece length.
			if pieceLength > 0 {
				*offset += (ft.File.Length + pieceLength - 1) / pieceLength * pieceLength
			}
		}

	}
}

func (ft *FileTree) Walk(path []string, f func(path []string, ft *FileTree)) {
	f(path, ft)
	for key, sub := range ft.Dir {
		if key == FileTreePropertiesKey {
			continue
		}
		sub.Walk(append(path, key), f)
	}
}

func (ft *FileTree) PiecesRootAsByteArray() (ret g.Option[infohash_v2.T]) {
	if ft.File.PiecesRoot == "" {
		return
	}
	n := copy(ret.Value[:], ft.File.PiecesRoot)
	if n != 32 {
		// Must be 32 bytes for meta version 2 and non-empty files. See BEP 52. A malformed info
		// can have another length, so report it as absent.
		return g.Option[infohash_v2.T]{}
	}
	ret.Ok = true
	return
}

// Validate checks structural invariants required by BEP 52. Non-empty leaf files must have a
// pieces root of exactly 32 bytes; empty files must not have one.
func (ft *FileTree) Validate() error {
	var err error
	ft.Walk(nil, func(path []string, node *FileTree) {
		if err != nil {
			return
		}
		if node.IsDir() {
			// A directory node with file properties would be counted as a file by NumPieces but has
			// no real file, producing phantom pieces.
			if node.File.Length != 0 || len(node.File.PiecesRoot) != 0 {
				err = fmt.Errorf("directory %q has file properties", path)
			}
			return
		}
		n := len(node.File.PiecesRoot)
		// A negative length makes the piece count negative and the merkle padding size invalid,
		// which panics in bep52 when the pieces root is read.
		if node.File.Length < 0 {
			err = fmt.Errorf("file %q: negative length %d", path, node.File.Length)
		} else if node.File.Length > 0 && n != 32 {
			err = fmt.Errorf("file %q: pieces root length %d, expected 32", path, n)
		} else if node.File.Length == 0 && n != 0 {
			err = fmt.Errorf("file %q: empty file has pieces root of length %d", path, n)
		}
	})
	return err
}
