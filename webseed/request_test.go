package webseed

import (
	"net/url"
	"testing"

	"github.com/anacrolix/torrent/metainfo"

	qt "github.com/go-quicktest/qt"
)

func TestDefaultPathEscaper(t *testing.T) {
	test := func(unescaped string, parts ...string) {
		assertPartsUnescape(t, unescaped, parts...)
	}
	for _, tc := range defaultPathEscapeTestCases {
		test(tc.escaped, tc.parts...)
	}
}

// So we can manually check, and use these to seed fuzzing.
var defaultPathEscapeTestCases = []struct {
	escaped string
	parts   []string
}{
	{"/", []string{"", ""}},
	{"a_b-c/d + e.f", []string{"a_b-c", "d + e.f"}},
	{"a_1-b_c2/d 3. (e, f).g", []string{"a_1-b_c2", "d 3. (e, f).g"}},
	{"a_b-c/d + e.f", []string{"a_b-c", "d + e.f"}},
	{"a_1-b_c2/d 3. (e, f).g", []string{"a_1-b_c2", "d 3. (e, f).g"}},
	{"war/and/peace", []string{"war", "and", "peace"}},
	{"he//o#world/world", []string{"he//o#world", "world"}},
	{`ノ┬─┬ノ ︵ ( \o°o)\`, []string{`ノ┬─┬ノ ︵ ( \o°o)\`}},
	{
		"%aa + %bb/Parsi Tv - سرقت و باز کردن در ماشین در کم\u200cتر از ۳ ثانیه + فیلم.webm",
		[]string{"%aa + %bb", "Parsi Tv - سرقت و باز کردن در ماشین در کم\u200cتر از ۳ ثانیه + فیلم.webm"},
	},
}

func assertPartsUnescape(t *testing.T, unescaped string, parts ...string) {
	escaped := defaultPathEscaper(parts)
	pathUnescaped, err := url.PathUnescape(escaped)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Equals(pathUnescaped, unescaped))
	queryUnescaped, err := url.QueryUnescape(escaped)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Equals(queryUnescaped, unescaped))
}

func FuzzDefaultPathEscaper(f *testing.F) {
	for _, tc := range defaultPathEscapeTestCases {
		if len(tc.parts) == 2 {
			f.Add(tc.parts[0], tc.parts[1])
		}
	}
	// I think a single separator is enough to test special handling around /. Also fuzzing doesn't
	// let us take []string as an input.
	f.Fuzz(func(t *testing.T, first, second string) {
		assertPartsUnescape(t, first+"/"+second, first, second)
	})
}

func TestUrlForFileIndexV2SingleFileUsesFileTreeKey(t *testing.T) {
	info := metainfo.Info{
		Name:        "other",
		MetaVersion: 2,
		PieceLength: 16 << 10,
		FileTree: metainfo.FileTree{Dir: map[string]metainfo.FileTree{
			"a.bin": {File: metainfo.FileTreeFile{Length: 3, PiecesRoot: string(make([]byte, 32))}},
		}},
	}
	qt.Check(t, qt.Equals(urlForFileIndex("http://h/", 0, &info, defaultPathEscaper), "http://h/a.bin"))
}

// A single-file name containing "/" is the file's path, not a directory holding it: v1-only, either
// part of a hybrid laid out as a nested file tree, and v2-only torrents all give one webseed URL
// for it.
func TestUrlForFileIndexSlashedSingleFileName(t *testing.T) {
	const name = "dir/name"
	pieces := string(make([]byte, 20))
	hybrid := metainfo.Info{
		Name:        name,
		Length:      3,
		PieceLength: 16 << 10,
		Pieces:      []byte(pieces),
		MetaVersion: 2,
		FileTree: metainfo.FileTree{Dir: map[string]metainfo.FileTree{
			"dir": {Dir: map[string]metainfo.FileTree{
				"name": {File: metainfo.FileTreeFile{Length: 3, PiecesRoot: string(make([]byte, 32))}},
			}},
		}},
	}

	v1Part := hybrid
	v1Part.MetaVersion = 0
	v1Part.FileTree = metainfo.FileTree{}
	v2Part := hybrid
	v2Part.Length = 0
	v2Part.Pieces = nil
	v2PartNoName := v2Part
	v2PartNoName.Name = ""
	for _, tc := range []struct {
		desc string
		info metainfo.Info
	}{
		{"v1-only", metainfo.Info{Name: name, Length: 3, PieceLength: 16 << 10, Pieces: hybrid.Pieces}},
		{"hybrid", hybrid},
		{"hybrid v1 part", v1Part},
		{"hybrid v2 part", v2Part},
		{"v2-only without a name", v2PartNoName},
	} {
		qt.Check(t, qt.IsTrue(tc.info.HasV1() != (tc.info.Length == 0)), qt.Commentf(tc.desc))
		qt.Check(t, qt.Equals(urlForFileIndex("http://h/", 0, &tc.info, defaultPathEscaper), "http://h/dir/name"), qt.Commentf(tc.desc))
	}
}
