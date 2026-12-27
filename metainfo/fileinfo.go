package metainfo

import (
	"strings"

	g "github.com/anacrolix/generics"

	infohash_v2 "github.com/anacrolix/torrent/types/infohash-v2"
)

// Information specific to a single file inside the MetaInfo structure.
type FileInfo struct {
	// BEP3. With BEP 47 this can be optional, but we have no way to describe that without breaking
	// the API.
	Length int64    `bencode:"length"`
	Path   []string `bencode:"path"` // BEP3
	// Unofficial extension by BiglyBT? https://github.com/BiglySoftware/BiglyBT/issues/1274. Might
	// be a safer bet when available: https://github.com/anacrolix/torrent/pull/915.
	PathUtf8 []string `bencode:"path.utf-8,omitempty" json:"path.utf-8,omitempty"`

	ExtendedFileAttrs `json:",omitempty"`

	// BEP 52. This isn't encoded in a v1 FileInfo, but is exposed here for APIs that expect to deal
	// v1 files.
	PiecesRoot    g.Option[infohash_v2.T] `bencode:"-" json:"-"`
	TorrentOffset int64                   `bencode:"-" json:"-"`
}

// PathComponents returns the file's path relative to where the torrent's data is kept: the
// torrent's name followed by the file's path, as storage and webseeds lay it out. A file without a
// path of its own is named by the whole name, and slashes in it separate components.
func (fi *FileInfo) PathComponents(info *Info) []string {
	path := fi.BestPath()
	if len(path) == 0 {
		return strings.Split(info.BestName(), "/")
	}
	return append([]string{info.BestName()}, path...)
}

func (fi *FileInfo) DisplayPath(info *Info) string {
	if info.IsDir() {
		return strings.Join(fi.BestPath(), "/")
	} else {
		return info.BestName()
	}
}

func (fi *FileInfo) BestPath() []string {
	if len(fi.PathUtf8) != 0 {
		return fi.PathUtf8
	}
	return fi.Path
}

func (fi *FileInfo) BeginPieceIndex(pieceLength int64) int {
	if pieceLength == 0 {
		return 0
	}
	return int(fi.TorrentOffset / pieceLength)
}

func (fi *FileInfo) EndPieceIndex(pieceLength int64) int {
	if pieceLength == 0 {
		return 0
	}
	return int((fi.TorrentOffset + fi.Length + pieceLength - 1) / pieceLength)
}
