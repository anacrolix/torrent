package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/anacrolix/torrent/metainfo"
)

// Determines the filepath to be used for each file in a torrent.
type FilePathMaker func(opts FilePathMakerOpts) string

// Determines the directory for a given torrent within a storage client.
type TorrentDirFilePathMaker func(baseDir string, info *metainfo.Info, infoHash metainfo.Hash) string

// Info passed to a FilePathMaker.
type FilePathMakerOpts struct {
	Info *metainfo.Info
	File *metainfo.FileInfo
}

// defaultPathMaker just returns the storage client's base directory.
func defaultPathMaker(baseDir string, info *metainfo.Info, infoHash metainfo.Hash) string {
	return baseDir
}

func infoHashPathMaker(baseDir string, info *metainfo.Info, infoHash metainfo.Hash) string {
	return filepath.Join(baseDir, infoHash.HexString())
}

// Whether sub is base or a path under it, as spelled.
func isSubFilepath(base, sub string) bool {
	rel, err := filepath.Rel(base, sub)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	// Rel doesn't compare names the way the filesystem does. On Windows it uses
	// strings.EqualFold, which takes "Kodi" (Kelvin sign) for "Kodi", and "kodi" too, which a
	// case-sensitive directory keeps apart. So sub can leave base through ".." and come back down
	// a different directory that Rel mistakes for base. Only accept rel if it leads from base to
	// sub as spelled.
	return filepath.Join(base, rel) == filepath.Clean(sub)
}

// Checks that the OS paths for a torrent's files are distinct files under dir. Files can't share a
// path, be at the torrent directory itself, be at another file's part file path (when part files
// are used), or be at a path another file needs as a directory. Any of those would have files
// truncate or overwrite each other's data. Padding files (BEP 47) of the same length may share a
// path, since they all hold the same zeroes: some torrent creators name them by their length.
func checkTorrentFilePaths(dir string, filePaths []string, fileInfos []metainfo.FileInfo, partFiles bool) error {
	type claim struct {
		fileIndex int
		isDir     bool
	}
	claims := make(map[string]claim)
	add := func(rel string, fileIndex int, isDir bool) error {
		prev, ok := claims[rel]
		if !ok {
			claims[rel] = claim{fileIndex, isDir}
			return nil
		}
		if isDir && prev.isDir {
			return nil
		}
		if !isDir && !prev.isDir && samePaddingFile(&fileInfos[fileIndex], &fileInfos[prev.fileIndex]) {
			return nil
		}
		return fmt.Errorf("file %v: path %q conflicts with file %v", fileIndex, rel, prev.fileIndex)
	}
	for i, filePath := range filePaths {
		rel, err := filepath.Rel(dir, filePath)
		if err != nil {
			return fmt.Errorf("file %v: %w", i, err)
		}
		if rel == "." {
			return fmt.Errorf("file %v: path %q is the torrent directory", i, filePath)
		}
		if err := add(rel, i, false); err != nil {
			return err
		}
		if partFiles {
			if err := add(rel+partFileSuffix, i, false); err != nil {
				return err
			}
		}
		for d := filepath.Dir(rel); d != "."; d = filepath.Dir(d) {
			if err := add(d, i, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// Checks that no two of a torrent's files that are already on disk are the same file.
// checkTorrentFilePaths compares paths as strings, but distinct paths can name one file: on a
// case-insensitive or normalizing file system ("a" and "A"), or through hard links or symlinks. A
// torrent could then list a file that's already there under many names, and the initial hash check
// would test the file's bytes against a guess for each of them. Padding files aren't stored, so they
// don't count.
func checkTorrentFilesDistinct(filePaths []string, fileInfos []metainfo.FileInfo, partFiles bool) error {
	type key struct {
		size    int64
		modTime time.Time
	}
	type existing struct {
		fileIndex int
		fi        os.FileInfo
	}
	// Only files that agree on these can be the same file, which keeps the comparisons down.
	byKey := make(map[key][]existing)
	for i, filePath := range filePaths {
		if isPaddingFile(&fileInfos[i]) {
			continue
		}
		names := []string{filePath}
		if partFiles {
			names = append(names, filePath+partFileSuffix)
		}
		for _, name := range names {
			fi, err := os.Stat(name)
			if err != nil || !fi.Mode().IsRegular() {
				// Nothing that can be read as the file's data.
				continue
			}
			k := key{fi.Size(), fi.ModTime()}
			for _, prev := range byKey[k] {
				if prev.fileIndex != i && os.SameFile(prev.fi, fi) {
					return fmt.Errorf("file %v: %q is the same file as file %v", i, name, prev.fileIndex)
				}
			}
			byKey[k] = append(byKey[k], existing{i, fi})
		}
	}
	return nil
}

// Whether the file is a padding file (BEP 47).
func isPaddingFile(fi *metainfo.FileInfo) bool {
	return strings.ContainsRune(fi.Attr, 'p')
}

// Whether two files are padding files with the same contents, so they can share a path.
func samePaddingFile(a, b *metainfo.FileInfo) bool {
	return isPaddingFile(a) && isPaddingFile(b) && a.Length == b.Length
}
