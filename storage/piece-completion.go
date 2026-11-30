package storage

import (
	"cmp"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	g "github.com/anacrolix/generics"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/types/infohash"
)

type PieceCompletionGetSetter interface {
	// I think the extra error parameter is vestigial. Looks like you should put your error in
	// Completion.Err.
	Get(metainfo.PieceKey) (Completion, error)
	// Sets the completion state for a piece. None means the state is unknown: any stored state is
	// forgotten, and Get will return a Completion with Ok false until it's set again. Use this
	// rather than Some(false) when we can't tell whether the data is still there, so the data we do
	// have gets verified naturally instead of being discarded.
	Set(_ metainfo.PieceKey, complete g.Option[bool]) error
}

// Implementations track the completion of pieces. It must be concurrent-safe.
type PieceCompletion interface {
	PieceCompletionGetSetter
	// Piece completion is maintained between storage instances. We can use this to avoid flushing
	// pieces when they're marked complete if there's some other mechanism to ensure correctness.
	Close() error
}

type PieceCompletionPersistenter interface {
	Persistent() bool
}

type PieceCompletionChange struct {
	Key      metainfo.PieceKey
	Complete bool
}

// Optional interface for piece completion implementations that can persist multiple changes in a
// single transaction.
type PieceCompletionBatchSetter interface {
	SetBatch([]PieceCompletionChange) error
}

// Optional interface for piece completion implementations that buffer runtime updates and expose a
// checkpoint hook to persist them later.
type PieceCompletionCheckpointer interface {
	Checkpoint([]metainfo.PieceKey) error
}

// Optional interface for piece completion implementations that can clear all persisted state for a
// specific torrent infohash.
type PieceCompletionTorrentDeleter interface {
	DeleteTorrent(metainfo.Hash) error
}

func pieceCompletionIsPersistent(pc PieceCompletion) bool {
	if p, ok := pc.(PieceCompletionPersistenter); ok {
		return p.Persistent()
	}
	// Default is true. That's assumes flushing is required every time a piece is completed.
	return true
}

// Optional interface with optimized Get for ranges. Use GetPieceCompletionRange wrapper to abstract
// over it not being implemented.
type PieceCompletionGetRanger interface {
	GetRange(_ infohash.T, begin, end int) iter.Seq[Completion]
}

// Get piece completion as an iterator. Should be faster for long sequences of Gets. Uses optional
// interface PieceCompletionGetRanger if implemented.
func GetPieceCompletionRange(pc PieceCompletion, ih infohash.T, begin, end int) iter.Seq[Completion] {
	if a, ok := pc.(PieceCompletionGetRanger); ok {
		return a.GetRange(ih, begin, end)
	}
	return func(yield func(Completion) bool) {
		for i := begin; i < end; i++ {
			c, err := pc.Get(metainfo.PieceKey{
				InfoHash: ih,
				Index:    i,
			})
			c.Err = cmp.Or(c.Err, err)
			if !yield(c) {
				return
			}
		}
	}
}

// The names of the default piece completion databases, in the directory they're opened for (see
// NewDefaultPieceCompletionForDir). sqlite also keeps -wal, -shm and -journal files next to its
// database.
const (
	sqlitePieceCompletionFileName = ".torrent.db"
	boltPieceCompletionFileName   = ".torrent.bolt.db"
)

// Get the first file path component. We can't use filepath.Split because that breaks off the last
// one.
func firstComponent(filePath string) string {
	return strings.SplitN(filePath, string(filepath.Separator), 2)[0]
}

// Reports whether filePath, a torrent file's path, is where a default piece completion database
// for dir is, or could be, kept. Storage that puts torrent files in the same directory as its
// database must refuse these: the names come from the torrent, and whoever writes the database
// decides which pieces are complete without them being hashed. Everything directly in dir that
// starts with a database name is reserved, case-insensitively. That covers sqlite's companion
// files, part files, and some names that filesystems resolve to the same file. Files already in dir
// are also compared with the databases there, for other aliases a name can't show, such as 8.3 short
// names on FAT and NTFS.
func isPieceCompletionFilePath(dir, filePath string) bool {
	rel, err := filepath.Rel(dir, filePath)
	if err != nil {
		return false
	}
	entry := firstComponent(rel)
	name := strings.ToLower(entry)
	if strings.HasPrefix(name, sqlitePieceCompletionFileName) ||
		strings.HasPrefix(name, boltPieceCompletionFileName) {
		return true
	}
	if entry != rel || entry == ".." {
		// The databases are files directly in dir, so only a file there can be another name for
		// one.
		return false
	}
	entryInfo, err := os.Stat(filePath)
	if err != nil {
		return false
	}
	for _, dbName := range [...]string{
		sqlitePieceCompletionFileName,
		sqlitePieceCompletionFileName + "-wal",
		sqlitePieceCompletionFileName + "-shm",
		sqlitePieceCompletionFileName + "-journal",
		boltPieceCompletionFileName,
	} {
		dbInfo, err := os.Stat(filepath.Join(dir, dbName))
		if err == nil && os.SameFile(entryInfo, dbInfo) {
			return true
		}
	}
	return false
}

func pieceCompletionForDir(dir string) (ret PieceCompletion) {
	// This should be happening before sqlite attempts to open a database in the intended directory.
	os.MkdirAll(dir, 0o700)
	ret, err := NewDefaultPieceCompletionForDir(dir)
	if err != nil {
		// This kinda sux using the global logger. This code is ancient.
		slog.Warn("couldn't open piece completion db", "dir", dir, "err", err)
		ret = NewMapPieceCompletion()
	}
	return
}
