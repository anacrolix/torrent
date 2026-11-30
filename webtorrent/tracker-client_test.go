//go:build !js

package webtorrent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/tracker"
	"github.com/coder/websocket"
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
