package metainfo

import (
	"fmt"
	"net"
	"strconv"

	"github.com/anacrolix/torrent/bencode"
)

type Node string

var _ bencode.Unmarshaler = (*Node)(nil)

// A node is a "host:port" string, or a [host, port] list as in BEP 5. It's decoded into those
// concrete types rather than interface{}: a generic decode builds whatever the input holds (such as
// trailing list items that are otherwise ignored) as Go values, at many times its encoded size.
func (n *Node) UnmarshalBencode(b []byte) (err error) {
	if len(b) == 0 || b[0] != 'l' {
		var s string
		err = bencode.Unmarshal(b, &s)
		if err != nil {
			err = fmt.Errorf("decoding node string: %w", err)
			return
		}
		*n = Node(s)
		return
	}
	// Items are kept raw, so any after the host and port cost no more than their encoding.
	var items []bencode.Bytes
	err = bencode.Unmarshal(b, &items)
	if err != nil {
		err = fmt.Errorf("decoding node list: %w", err)
		return
	}
	if len(items) < 2 {
		err = fmt.Errorf("node list has %v items, expected host and port", len(items))
		return
	}
	var host string
	err = bencode.Unmarshal(items[0], &host)
	if err != nil {
		err = fmt.Errorf("decoding node host: %w", err)
		return
	}
	var port int64
	err = bencode.Unmarshal(items[1], &port)
	if err != nil {
		err = fmt.Errorf("decoding node port: %w", err)
		return
	}
	*n = Node(net.JoinHostPort(host, strconv.FormatInt(port, 10)))
	return
}
