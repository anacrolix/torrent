//go:build !js

package webtorrent

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/tracker"
	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
)

func TestTrackerAnnounceEventEncoding(t *testing.T) {
	for _, test := range []struct {
		name  string
		event tracker.AnnounceEvent
		want  string
	}{
		{"regular", tracker.None, ""},
		{"started", tracker.Started, "started"},
		{"completed", tracker.Completed, "completed"},
		{"stopped", tracker.Stopped, "stopped"},
	} {
		t.Run(test.name, func(t *testing.T) {
			messages := make(chan []byte, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				_, message, err := conn.Read(r.Context())
				if err == nil {
					messages <- message
				}
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()

			tc := &TrackerClient{
				GetAnnounceRequest: func(event tracker.AnnounceEvent, _ [20]byte) (tracker.AnnounceRequest, error) {
					return tracker.AnnounceRequest{Event: event}, nil
				},
				OnAnnounceSuccessful: func(string) {},
				OnAnnounceError:      func(string, error) {},
				wsConn:               conn,
			}
			if err := tc.announce(test.event, [20]byte{}, nil); err != nil {
				t.Fatal(err)
			}

			select {
			case message := <-messages:
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(message, &fields); err != nil {
					t.Fatal(err)
				}
				if got := string(fields["offers"]); got != "[]" {
					t.Fatalf("announce without offers must encode an empty array, got %s", got)
				}
				rawEvent, present := fields["event"]
				if test.event == tracker.None {
					if present {
						t.Fatalf("regular announce must omit event, got %s", rawEvent)
					}
				} else {
					if !present {
						t.Fatalf("missing event %q", test.want)
					}
					var event string
					if err := json.Unmarshal(rawEvent, &event); err != nil {
						t.Fatal(err)
					}
					if event != test.want {
						t.Fatalf("event = %q, want %q", event, test.want)
					}
				}
			case <-ctx.Done():
				t.Fatal("timed out waiting for tracker announce")
			}
		})
	}
}

func TestUnansweredTrackerPingClosesConnection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		// Deliberately do not read frames, so the client never receives a pong.
		<-r.Context().Done()
	}))
	defer server.Close()

	tc := &TrackerClient{
		Url:           "ws" + strings.TrimPrefix(server.URL, "http"),
		OnConnected:   func(error) {},
		OnDisconnected: func(error) {},
	}
	tc.cond.L = &tc.mu
	tc.pingTicker = time.NewTicker(time.Millisecond)
	defer tc.pingTicker.Stop()

	done := make(chan error, 1)
	go func() {
		done <- tc.doWebsocket()
	}()
	defer func() {
		tc.mu.Lock()
		if tc.wsConn != nil {
			tc.wsConn.CloseNow()
		}
		tc.mu.Unlock()
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected read loop to exit after unanswered ping")
		}
	case <-time.After(pingTimeout + 5*time.Second):
		t.Fatal("tracker read loop did not exit after unanswered ping")
	}
}

// An offer's ID is kept by every peer conn made from the offer's data channels. Offers whose ID is
// longer than the protocol's 20 bytes must be dropped before a peer connection is made for them.
func TestOfferWithLongOfferIdIgnored(t *testing.T) {
	var offerer TrackerClient
	pc, dc, offer, err := offerer.newOffer(offerer.slogger(), "", [20]byte{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	defer dc.Close()

	for _, test := range []struct {
		name     string
		offerId  string
		answered bool
	}{
		{"protocol", binaryToJsonString([]byte("\x00\x7f\x80\xff0123456789abcdef")), true},
		{"short", binaryToJsonString([]byte(strings.Repeat("\xff", 16))), true},
		{"long", binaryToJsonString([]byte(strings.Repeat("\xff", maxOfferIdLen+1))), false},
		// Still fits within the tracker message size limit.
		{"huge", strings.Repeat("x", maxTrackerMessageSize/2), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			message, err := json.Marshal(AnnounceResponse{
				Action:   "announce",
				InfoHash: binaryToJsonString(make([]byte, 20)),
				PeerID:   binaryToJsonString(make([]byte, 20)),
				Offer:    &offer,
				OfferID:  test.offerId,
			})
			if err != nil {
				t.Fatal(err)
			}
			answers := make(chan AnnounceResponse, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				if conn.Write(r.Context(), websocket.MessageText, message) != nil {
					return
				}
				if test.answered {
					_, reply, err := conn.Read(r.Context())
					if err != nil {
						return
					}
					var ar AnnounceResponse
					if json.Unmarshal(reply, &ar) != nil {
						return
					}
					answers <- ar
				}
				// The client's read loop sees this after it has handled the offer.
				conn.Close(websocket.StatusNormalClosure, "")
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			conn.SetReadLimit(maxTrackerMessageSize)

			tc := &TrackerClient{
				OnConn: func(dc DataChannelConn, _ DataChannelContext) { dc.Close() },
				wsConn: conn,
			}
			tc.cond.L = &tc.mu
			readLoopErr := make(chan error, 1)
			go func() { readLoopErr <- tc.trackerReadLoop(conn) }()
			select {
			case <-readLoopErr:
			case <-ctx.Done():
				t.Fatal("timed out waiting for the read loop")
			}

			tc.mu.Lock()
			peerConns := len(tc.rtcPeerConns)
			for _, pc := range tc.rtcPeerConns {
				defer pc.Close()
			}
			tc.mu.Unlock()
			if !test.answered {
				if peerConns != 0 {
					t.Fatalf("%v peer connections made for the offer", peerConns)
				}
				return
			}
			if peerConns != 1 {
				t.Fatalf("%v peer connections made for the offer, want 1", peerConns)
			}
			select {
			case answer := <-answers:
				if answer.Answer == nil || answer.OfferID != test.offerId {
					t.Fatalf("unexpected reply to the offer: %+v", answer)
				}
			default:
				t.Fatal("offer wasn't answered")
			}
		})
	}
}

// A tracker that floods offers can only make the client hold up to
// maxConcurrentAnsweringPeerConnections answering peer connections at once, and the count returns to
// zero once they close.
func TestAnsweringPeerConnectionsLimited(t *testing.T) {
	var offerer TrackerClient
	pc, dc, offer, err := offerer.newOffer(offerer.slogger(), "", [20]byte{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	defer dc.Close()

	const limit = 3
	const offers = 40
	defer func(old int) { maxConcurrentAnsweringPeerConnections = old }(maxConcurrentAnsweringPeerConnections)
	maxConcurrentAnsweringPeerConnections = limit

	messages := make([][]byte, offers)
	for i := range messages {
		var id [20]byte
		id[0] = byte(i >> 8)
		id[1] = byte(i)
		m, err := json.Marshal(AnnounceResponse{
			Action:   "announce",
			InfoHash: binaryToJsonString(make([]byte, 20)),
			PeerID:   binaryToJsonString(make([]byte, 20)),
			Offer:    &offer,
			OfferID:  binaryToJsonString(id[:]),
		})
		if err != nil {
			t.Fatal(err)
		}
		messages[i] = m
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		// Drain the client's answers so its writes never block.
		go func() {
			for {
				if _, _, err := conn.Read(r.Context()); err != nil {
					return
				}
			}
		}()
		for _, m := range messages {
			if conn.Write(r.Context(), websocket.MessageText, m) != nil {
				return
			}
		}
		// The client's read loop returns once it has handled every offer and sees this.
		conn.Close(websocket.StatusNormalClosure, "")
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxTrackerMessageSize)

	tc := &TrackerClient{
		OnConn: func(dc DataChannelConn, _ DataChannelContext) { dc.Close() },
		wsConn: conn,
	}
	tc.cond.L = &tc.mu
	readLoopErr := make(chan error, 1)
	go func() { readLoopErr <- tc.trackerReadLoop(conn) }()
	select {
	case <-readLoopErr:
	case <-ctx.Done():
		t.Fatal("timed out waiting for the read loop")
	}

	tc.mu.Lock()
	held := len(tc.rtcPeerConns)
	count := tc.answeringConns
	conns := make([]*wrappedPeerConnection, 0, held)
	for _, pc := range tc.rtcPeerConns {
		conns = append(conns, pc)
	}
	tc.mu.Unlock()
	if held != limit {
		t.Fatalf("%v answering peer connections held for %v offers, want the limit %v", held, offers, limit)
	}
	if count != limit {
		t.Fatalf("answering connection count is %v, want %v", count, limit)
	}

	// Closing the connections releases their slots.
	for _, pc := range conns {
		pc.Close()
	}
	deadline := time.After(3 * time.Second)
	for {
		tc.mu.Lock()
		count := tc.answeringConns
		tc.mu.Unlock()
		if count == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("answering connection count stayed at %v after closing", count)
		case <-time.After(time.Millisecond):
		}
	}
}

// An offer the client can't build an answering connection for still releases its slot, so a tracker
// can't wedge the limit by sending offers that fail.
func TestAnsweringPeerConnectionReleasedOnBadOffer(t *testing.T) {
	const limit = 3
	const offers = 5
	defer func(old int) { maxConcurrentAnsweringPeerConnections = old }(maxConcurrentAnsweringPeerConnections)
	maxConcurrentAnsweringPeerConnections = limit

	badOffer := webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: "not a valid sdp"}
	message, err := json.Marshal(AnnounceResponse{
		Action:   "announce",
		InfoHash: binaryToJsonString(make([]byte, 20)),
		PeerID:   binaryToJsonString(make([]byte, 20)),
		Offer:    &badOffer,
		OfferID:  binaryToJsonString(make([]byte, 20)),
	})
	if err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for i := 0; i < offers; i++ {
			if conn.Write(r.Context(), websocket.MessageText, message) != nil {
				return
			}
		}
		conn.Close(websocket.StatusNormalClosure, "")
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxTrackerMessageSize)

	tc := &TrackerClient{
		OnConn: func(dc DataChannelConn, _ DataChannelContext) { dc.Close() },
		wsConn: conn,
	}
	tc.cond.L = &tc.mu
	readLoopErr := make(chan error, 1)
	go func() { readLoopErr <- tc.trackerReadLoop(conn) }()
	select {
	case <-readLoopErr:
	case <-ctx.Done():
		t.Fatal("timed out waiting for the read loop")
	}

	tc.mu.Lock()
	count := tc.answeringConns
	held := len(tc.rtcPeerConns)
	tc.mu.Unlock()
	if count != 0 {
		t.Fatalf("answering connection count is %v after %v failed offers, want 0", count, offers)
	}
	if held != 0 {
		t.Fatalf("%v peer connections held after %v failed offers, want 0", held, offers)
	}
}

// A peer connection's close handler runs at most once, so the answering count can't drift when a
// connection is closed more than once (an early close plus the answer-timeout close).
func TestPeerConnectionCloseHandlerFiresOnce(t *testing.T) {
	var tc TrackerClient
	pc, err := newPeerConnection(tc.slogger(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	pc.OnClose(func() { calls++ })
	pc.Close()
	pc.Close()
	if calls != 1 {
		t.Fatalf("close handler ran %v times, want 1", calls)
	}
}

// A connection closed before it is stored, as when the answer timeout fires right after gathering, still gives
// its slot back and leaves no entry behind.
func TestAnsweringPeerConnectionClosedBeforeStoredIsReleased(t *testing.T) {
	var tc TrackerClient
	pc, err := newPeerConnection(tc.slogger(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tc.answeringConns = 1
	pc.Close()
	tc.storePeerConnection("offer", pc, true)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		tc.mu.Lock()
		held, stored := tc.answeringConns, len(tc.rtcPeerConns)
		tc.mu.Unlock()
		if held == 0 && stored == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("answering connections held %v, stored %v, want 0 and 0", held, stored)
		}
	}
}

// A connection closed while its candidates are still gathered ends the wait, as when the answer timeout fires
// with an ICE server that accepts and never answers.
func TestGatheringEndsWhenPeerConnectionCloses(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	go func() {
		for {
			conn, err := silent.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()
	var tc TrackerClient
	pc, err := newPeerConnection(tc.slogger(), []webrtc.ICEServer{{
		URLs:       []string{"turns:" + silent.Addr().String() + "?transport=tcp"},
		Username:   "user",
		Credential: "pass",
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if _, err := pc.CreateDataChannel("data", nil); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := make(chan error, 1)
	go func() {
		_, err := setAndGatherLocalDescription(pc, offer)
		gathered <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); pc.ICEGatheringState() != webrtc.ICEGatheringStateGathering; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("gathering did not start")
		}
	}
	pc.Close()
	select {
	case err := <-gathered:
		if err == nil || !strings.Contains(err.Error(), "closed while gathering") {
			t.Fatalf("got %v, want the error of a connection closed while gathering", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting for candidates after the connection closed")
	}
}
