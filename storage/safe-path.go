package storage

import (
	"fmt"
	"path/filepath"
)

// Combines file info path components, ensuring the result won't escape into parent directories.
func ToSafeFilePath(fileInfoComponents ...string) (string, error) {
	safeComps := make([]string, 0, len(fileInfoComponents))
	for _, comp := range fileInfoComponents {
		safeComps = append(safeComps, filepath.Clean(comp))
	}
	safeFilePath := filepath.Join(safeComps...)
	// Checking for a leading ".." isn't enough: an absolute path replaces an empty base directory,
	// and on Windows a volume name hides the ".." that follow it ("C:..\..") until the path is
	// joined to a base directory. filepath.IsLocal rejects all of those.
	if !filepath.IsLocal(safeFilePath) {
		return "", fmt.Errorf("path %q escapes root dir", safeFilePath)
	}
	return safeFilePath, nil
}
