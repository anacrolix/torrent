package utHolepunch

import (
	"bytes"
	"encoding/hex"
	"net/netip"
	"testing"

	qt "github.com/go-quicktest/qt"
)

var exampleMsgs = []Msg{
	{
		MsgType:  Rendezvous,
		AddrPort: netip.MustParseAddrPort("[1234::1]:42069"),
		ErrCode:  16777216,
	},
	{
		MsgType:  Connect,
		AddrPort: netip.MustParseAddrPort("1.2.3.4:42069"),
		ErrCode:  16777216,
	},
}

func TestUnmarshalMsg(t *testing.T) {
	for _, m := range exampleMsgs {
		b, err := m.MarshalBinary()
		qt.Assert(t, qt.IsNil(err))
		expectedLen := 24
		if m.AddrPort.Addr().Is4() {
			expectedLen = 12
		}
		qt.Check(t, qt.HasLen(b, expectedLen))
		var um Msg
		err = um.UnmarshalBinary(b)
		qt.Assert(t, qt.IsNil(err))
		qt.Check(t, qt.Equals(um, m))
	}
}

// libtorrent and µTorrent only send err_code in error messages.
func TestUnmarshalMsgWithoutErrCode(t *testing.T) {
	for _, tc := range []struct {
		hex  string
		want Msg
	}{
		{"0000c00002011ae1", Msg{MsgType: Rendezvous, AddrPort: netip.MustParseAddrPort("192.0.2.1:6881")}},
		{"0100c00002011ae1", Msg{MsgType: Connect, AddrPort: netip.MustParseAddrPort("192.0.2.1:6881")}},
		{"010120010db80000000000000000000000011ae1", Msg{MsgType: Connect, AddrPort: netip.MustParseAddrPort("[2001:db8::1]:6881")}},
		{"0200c00002011ae100000002", Msg{MsgType: Error, AddrPort: netip.MustParseAddrPort("192.0.2.1:6881"), ErrCode: NotConnected}},
	} {
		t.Run(tc.hex, func(t *testing.T) {
			b, err := hex.DecodeString(tc.hex)
			qt.Assert(t, qt.IsNil(err))
			var m Msg
			qt.Assert(t, qt.IsNil(m.UnmarshalBinary(b)))
			qt.Check(t, qt.Equals(m, tc.want))
		})
	}
}

func FuzzMsg(f *testing.F) {
	for _, m := range exampleMsgs {
		emb, err := m.MarshalBinary()
		if err != nil {
			f.Fatal(err)
		}
		f.Add(emb)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var m Msg
		err := m.UnmarshalBinary(b)
		if err != nil {
			t.Skip(err)
		}
		mb, err := m.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		if len(b) == len(mb)-4 {
			// err_code can be missing when decoding, but it's always encoded.
			mb = mb[:len(b)]
		}
		if !bytes.Equal(b, mb) {
			t.Fatalf("remarshalled %x as %x", b, mb)
		}
	})
}
