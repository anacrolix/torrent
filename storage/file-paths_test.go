package storage

import (
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"
)

// A path that goes up out of the base directory and back down through another spelling of its
// name isn't inside it. filepath.Rel says it is on Windows, where it compares names with
// strings.EqualFold, which folds the Kelvin sign (U+212A) to k. NTFS keeps them apart.
func TestIsSubFilepath(t *testing.T) {
	base := filepath.FromSlash("a/Kodi")
	for _, _case := range []struct {
		sub      string
		expected bool
	}{
		{"a/Kodi", true},
		{"a/Kodi/b", true},
		{"a/Kodi/b/../c", true},
		{"a/Kodi/../Kodi/b", true},
		{"a/Kodi/..", false},
		{"a/Kodi/../Other/b", false},
		// A case-sensitive directory has room for both.
		{"a/Kodi/../kodi/b", false},
		{"a/Kodi/../Kodi/b", false},
		{"a/Kodi/../Kodi", false},
		{"a/../A/Kodi/b", false},
	} {
		sub := filepath.FromSlash(_case.sub)
		qt.Check(t, qt.Equals(isSubFilepath(base, sub), _case.expected), qt.Commentf("%q", sub))
	}
	// Spellings of the base directory that don't show up as such in the joined path.
	for _, base := range []string{"", ".", "a/", "./a", "/a", "/a/../b/"} {
		base = filepath.FromSlash(base)
		qt.Check(t, qt.IsTrue(isSubFilepath(base, filepath.Join(base, "b", "c"))), qt.Commentf("%q", base))
		qt.Check(t, qt.IsTrue(isSubFilepath(base, filepath.Join(base))), qt.Commentf("%q", base))
		qt.Check(t, qt.IsFalse(isSubFilepath(base, filepath.Join(base, "..", "c"))), qt.Commentf("%q", base))
	}
}
