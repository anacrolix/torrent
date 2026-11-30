package metainfo

import (
	"bytes"
	"runtime"
	"strings"
	"testing"

	qt "github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/bencode"
)

func testFileNodesMatch(t *testing.T, file string, nodes []Node) {
	mi, err := LoadFromFile(file)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(mi.Nodes, nodes))
}

func TestNodesListStrings(t *testing.T) {
	testFileNodesMatch(t, "testdata/trackerless.torrent", []Node{
		"udp://tracker.openbittorrent.com:80",
		"udp://tracker.openbittorrent.com:80",
	})
}

func TestNodesListPairsBEP5(t *testing.T) {
	testFileNodesMatch(t, "testdata/issue_65a.torrent", []Node{
		"185.34.3.132:5680",
		"185.34.3.103:12340",
		"94.209.253.165:47232",
		"78.46.103.11:34319",
		"195.154.162.70:55011",
		"185.34.3.137:3732",
	})
	testFileNodesMatch(t, "testdata/issue_65b.torrent", []Node{
		"95.211.203.130:6881",
		"84.72.116.169:6889",
		"204.83.98.77:7000",
		"101.187.175.163:19665",
		"37.187.118.32:6881",
		"83.128.223.71:23865",
	})
}

func testMarshalMetainfo(t *testing.T, expected string, mi *MetaInfo) {
	b, err := bencode.Marshal(*mi)
	qt.Check(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(b), expected))
}

func TestMarshalMetainfoNodes(t *testing.T) {
	testMarshalMetainfo(t, "d4:infodee", &MetaInfo{InfoBytes: []byte("de")})
	testMarshalMetainfo(t, "d4:infod2:hi5:theree5:nodesl12:1.2.3.4:555514:not a hostportee", &MetaInfo{
		Nodes:     []Node{"1.2.3.4:5555", "not a hostport"},
		InfoBytes: []byte("d2:hi5:theree"),
	})
}

func TestUnmarshalBadMetainfoNodes(t *testing.T) {
	var mi MetaInfo
	// Should barf on the integer in the nodes list.
	err := bencode.Unmarshal([]byte("d5:nodesl1:ai42eee"), &mi)
	qt.Assert(t, qt.IsNotNil(err))
}

func TestUnmarshalNode(t *testing.T) {
	ok := func(input, expected string) {
		t.Helper()
		var n Node
		qt.Assert(t, qt.IsNil(bencode.Unmarshal([]byte(input), &n)), qt.Commentf("%q", input))
		qt.Check(t, qt.Equals(n, Node(expected)))
	}
	ok("12:1.2.3.4:5555", "1.2.3.4:5555")
	ok("l7:1.2.3.4i5555ee", "1.2.3.4:5555")
	ok("l3:::1i5555ee", "[::1]:5555")
	// Items after the host and port are ignored.
	ok("l7:1.2.3.4i5555ei1ed1:a1:bee", "1.2.3.4:5555")
	for _, input := range []string{
		"i42e",
		"de",
		"le",
		"l7:1.2.3.4e",
		"li1ei5555ee",
		"l7:1.2.3.44:5555e",
		"l7:1.2.3.4i5555",
	} {
		var n Node
		qt.Check(t, qt.IsNotNil(bencode.Unmarshal([]byte(input), &n)), qt.Commentf("%q", input))
	}
}

// Items after the host and port were decoded generically, and nested one-key dicts there were built
// as a Go map per 4 bytes, over 200 bytes allocated per byte of input, although they're thrown away.
func TestUnmarshalNodeIgnoredItemsAreNotBuilt(t *testing.T) {
	nested := strings.Repeat("d0:", 50) + "de" + strings.Repeat("e", 50)
	input := []byte("d5:nodesll9:127.0.0.1i9el" + strings.Repeat(nested, 500) + "eeee")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var mi MetaInfo
	err := bencode.Unmarshal(input, &mi)
	runtime.ReadMemStats(&after)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.DeepEquals(mi.Nodes, []Node{"127.0.0.1:9"}))
	perByte := float64(after.TotalAlloc-before.TotalAlloc) / float64(len(input))
	// What's left is garbage from reading raw values, around 20 bytes per byte of input.
	qt.Check(t, qt.IsTrue(perByte < 64), qt.Commentf("%.0f bytes allocated per byte of input", perByte))
}

func TestMetainfoEmptyInfoBytes(t *testing.T) {
	var buf bytes.Buffer
	qt.Assert(t, qt.IsNil((&MetaInfo{
		// Include a non-empty field that comes after "info".
		UrlList: []string{"hello"},
	}).Write(&buf)))
	var mi MetaInfo
	qt.Assert(t, qt.IsNil(bencode.Unmarshal(buf.Bytes(), &mi)))
}
