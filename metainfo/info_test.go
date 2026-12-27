package metainfo

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	g "github.com/anacrolix/generics"
	qt "github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/bencode"
)

func TestMarshalInfo(t *testing.T) {
	var info Info
	g.MakeSliceWithLength(&info.Pieces, 0)
	b, err := bencode.Marshal(info)
	qt.Check(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(b), "d4:name0:12:piece lengthi0e6:pieces0:e"))
}

func TestFileTreeValidate(t *testing.T) {
	valid32 := strings.Repeat("x", 32)

	for _, tc := range []struct {
		name    string
		tree    FileTree
		wantErr bool
	}{
		{
			name: "ValidNonEmptyFile",
			tree: FileTree{
				Dir: map[string]FileTree{
					"a": {File: FileTreeFile{Length: 1024, PiecesRoot: valid32}},
				},
			},
		},
		{
			name: "EmptyFileNoRoot",
			tree: FileTree{
				Dir: map[string]FileTree{
					"a": {File: FileTreeFile{Length: 0, PiecesRoot: ""}},
				},
			},
		},
		{
			name:    "ShortRoot",
			wantErr: true,
			tree: FileTree{
				Dir: map[string]FileTree{
					"a": {File: FileTreeFile{Length: 1, PiecesRoot: "short"}},
				},
			},
		},
		{
			name:    "LongRoot",
			wantErr: true,
			tree: FileTree{
				Dir: map[string]FileTree{
					"a": {File: FileTreeFile{Length: 1, PiecesRoot: strings.Repeat("x", 64)}},
				},
			},
		},
		{
			name:    "MissingRootNonEmptyFile",
			wantErr: true,
			tree: FileTree{
				Dir: map[string]FileTree{
					"a": {File: FileTreeFile{Length: 100, PiecesRoot: ""}},
				},
			},
		},
		{
			name:    "EmptyFileWithRoot",
			wantErr: true,
			tree: FileTree{
				Dir: map[string]FileTree{
					"a": {File: FileTreeFile{Length: 0, PiecesRoot: valid32}},
				},
			},
		},
		{
			name:    "NestedInvalidEntry",
			wantErr: true,
			tree: FileTree{
				Dir: map[string]FileTree{
					"dir": {
						Dir: map[string]FileTree{
							"good": {File: FileTreeFile{Length: 1, PiecesRoot: valid32}},
							"bad":  {File: FileTreeFile{Length: 1, PiecesRoot: "short"}},
						},
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.tree.Validate()
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected validation error")
				}
				t.Logf("got expected error: %v", err)
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

// A symlink to a regular file is recorded with the target's length, which is
// what GeneratePieces hashes; Walk's Lstat size (the link's own) must not
// leak into the torrent.
func TestBuildFromFilePathFollowsFileSymlinks(t *testing.T) {
	realDir, linkDir := t.TempDir(), t.TempDir()
	target := filepath.Join(realDir, "payload.bin")
	if err := os.WriteFile(target, bytes.Repeat([]byte("x"), 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(linkDir, "payload.bin")); err != nil {
		t.Skip(err)
	}
	var overLinks, overReal Info
	if err := overLinks.BuildFromFilePath(linkDir); err != nil {
		t.Fatal(err)
	}
	if err := overReal.BuildFromFilePath(realDir); err != nil {
		t.Fatal(err)
	}
	if got := overLinks.UpvertedFiles()[0].Length; got != 5000 {
		t.Fatalf("length through symlink = %d, want 5000", got)
	}
	if !bytes.Equal(overLinks.Pieces, overReal.Pieces) {
		t.Fatal("pieces differ between the linked and the real tree")
	}
	// A symlink to a directory is refused rather than silently mis-sized.
	if err := os.Symlink(realDir, filepath.Join(linkDir, "dir")); err == nil {
		var info Info
		if err := info.BuildFromFilePath(linkDir); err == nil {
			t.Fatal("symlink to a directory accepted")
		}
	}
}

// A hybrid whose v1 part is single-file lays out its v2 file tree without Info.Name in front, so a
// nested tree keeps the path a slashed v1 name gives.
func TestHybridSingleFileNestedTreeHasNoNamePrefix(t *testing.T) {
	file := FileTree{File: FileTreeFile{Length: 3, PiecesRoot: string(make([]byte, 32))}}
	info := Info{
		Name:        "dir/file",
		Length:      3,
		MetaVersion: 2,
		PieceLength: 16 << 10,
		FileTree:    FileTree{Dir: map[string]FileTree{"dir": {Dir: map[string]FileTree{"file": file}}}},
	}
	qt.Check(t, qt.Equals(info.BestName(), "dir"))
	qt.Check(t, qt.IsTrue(info.IsDir()))
	files := info.UpvertedFiles()
	qt.Assert(t, qt.HasLen(files, 1))
	qt.Check(t, qt.DeepEquals(files[0].BestPath(), []string{"file"}))

	// Without the v1 part it's still a single-file download, laid out the same way.
	v2Only := info
	v2Only.Length = 0
	qt.Check(t, qt.Equals(v2Only.BestName(), "dir"))
	qt.Check(t, qt.DeepEquals(v2Only.UpvertedFiles()[0].BestPath(), []string{"file"}))

	// More than one file is laid out under Info.Name, like libtorrent.
	multi := v2Only
	multi.FileTree = FileTree{Dir: map[string]FileTree{"dir": {Dir: map[string]FileTree{"file": file, "other": file}}}}
	qt.Check(t, qt.Equals(multi.BestName(), "dir/file"))
	qt.Check(t, qt.DeepEquals(multi.UpvertedFiles()[0].BestPath(), []string{"dir", "file"}))
}

func TestV2SingleFileIsNotDir(t *testing.T) {
	file := FileTree{File: FileTreeFile{Length: 3, PiecesRoot: string(make([]byte, 32))}}
	single := Info{
		Name:        "a.bin",
		MetaVersion: 2,
		PieceLength: 16 << 10,
		FileTree:    FileTree{Dir: map[string]FileTree{"a.bin": file}},
	}
	qt.Check(t, qt.IsFalse(single.IsDir()))
	files := single.UpvertedFiles()
	qt.Assert(t, qt.HasLen(files, 1))
	qt.Check(t, qt.HasLen(files[0].BestPath(), 0))
	qt.Check(t, qt.Equals(files[0].Length, 3))
	qt.Check(t, qt.IsTrue(files[0].PiecesRoot.Ok))
	qt.Check(t, qt.Equals(files[0].DisplayPath(&single), "a.bin"))

	// A hybrid single-file torrent's v1 and v2 files agree.
	hybrid := single
	hybrid.Length = 3
	qt.Check(t, qt.IsFalse(hybrid.IsDir()))
	qt.Check(t, qt.DeepEquals(
		hybrid.UpvertedFiles()[0].BestPath(),
		slices.Collect(hybrid.UpvertedV1Files())[0].BestPath()))

	// A single file is named by its file tree key, not Info.Name, like libtorrent does.
	otherName := single
	otherName.Name = "dir"
	qt.Check(t, qt.IsFalse(otherName.IsDir()))
	qt.Check(t, qt.Equals(otherName.BestName(), "a.bin"))
	qt.Check(t, qt.HasLen(otherName.UpvertedFiles()[0].BestPath(), 0))

	// A v1 files list makes it multi-file, under Info.Name, even with one top-level file.
	v1Dir := single
	v1Dir.Files = []FileInfo{{Length: 3, Path: []string{"a.bin"}}}
	qt.Check(t, qt.IsTrue(v1Dir.IsDir()))
	qt.Check(t, qt.Equals(v1Dir.BestName(), "a.bin"))
	qt.Check(t, qt.DeepEquals(v1Dir.UpvertedFiles()[0].BestPath(), []string{"a.bin"}))

	// A lone nested file is laid out at its tree path, without Info.Name in front.
	nested := single
	nested.FileTree = FileTree{Dir: map[string]FileTree{
		"a.bin": {Dir: map[string]FileTree{"b": file}},
	}}
	qt.Check(t, qt.IsTrue(nested.IsDir()))
	qt.Check(t, qt.Equals(nested.BestName(), "a.bin"))
	qt.Check(t, qt.DeepEquals(nested.UpvertedFiles()[0].BestPath(), []string{"b"}))
}

func TestFileInfoPathComponents(t *testing.T) {
	file := FileTree{File: FileTreeFile{Length: 3, PiecesRoot: string(make([]byte, 32))}}
	for _, tc := range []struct {
		desc string
		info Info
		want [][]string
	}{
		{"v1 single", Info{Name: "a.bin", Length: 3}, [][]string{{"a.bin"}}},
		{"v1 single slashed", Info{Name: "idx/a.ef", Length: 3}, [][]string{{"idx", "a.ef"}}},
		{"v1 multi", Info{Name: "d", Files: []FileInfo{{Length: 3, Path: []string{"x", "a"}}}}, [][]string{{"d", "x", "a"}}},
		{"hybrid nested single", Info{
			Name: "idx/a.ef", Length: 3, MetaVersion: 2, PieceLength: 16 << 10,
			FileTree: FileTree{Dir: map[string]FileTree{"idx": {Dir: map[string]FileTree{"a.ef": file}}}},
		}, [][]string{{"idx", "a.ef"}}},
		{"v2 multi", Info{
			Name: "d", MetaVersion: 2, PieceLength: 16 << 10,
			FileTree: FileTree{Dir: map[string]FileTree{"a": file, "b": file}},
		}, [][]string{{"d", "a"}, {"d", "b"}}},
	} {
		var got [][]string
		for _, fi := range tc.info.UpvertedFiles() {
			got = append(got, fi.PathComponents(&tc.info))
		}
		qt.Check(t, qt.DeepEquals(got, tc.want), qt.Commentf(tc.desc))
	}
}
