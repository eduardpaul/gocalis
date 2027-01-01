package webserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gocalis/internal/audio"
	"gocalis/internal/config"
	"gocalis/internal/httpsec"
	"gocalis/internal/playback"
	"gocalis/internal/protocol"
)

type nowhere struct{}

func (nowhere) Publish(protocol.Response) {}

// A client that may only use some nodes stops no playback in another one, though
// its command names no node.
func TestPlaybacksOfOtherRooms(t *testing.T) {
	b := brainWithNodes(t, "door", "hall")
	e := protocol.NewExecutor(t.Context(), b, nil, nil, nowhere{}, config.SpeakerIDConfig{}, config.IntercomConfig{})
	t.Cleanup(e.Playbacks.Close)
	s := NewServer("", b, e, nil, "secret", nil)
	t.Cleanup(s.hub.Close)
	s.SetAuth(httpsec.NewAuth("secret", []httpsec.Client{
		{Name: "panel", Token: "panel-token-0123456789", Nodes: []string{"door"}},
	}))
	clip := audio.EncodeWAVPCM16(make([]int16, 1600), 16000)
	for _, node := range []string{"door", "hall"} {
		if _, err := e.Playbacks.Start(playback.Request{RequestID: node, NodeIDs: []string{node}, Role: playback.Alert, Items: []playback.Item{{Audio: clip}}, Loop: &playback.Loop{}, Volume: 100}); err != nil {
			t.Fatal(err)
		}
	}
	for node, want := range map[string]int{"door": http.StatusAccepted, "hall": http.StatusForbidden} {
		req := httptest.NewRequest(http.MethodPost, "/api/execute", strings.NewReader(`{"action":"play_stop","request_id":"`+node+`"}`))
		req.Header.Set("Authorization", "Bearer panel-token-0123456789")
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		s.handleExecute(res, req)
		if res.Code != want {
			t.Errorf("stopping the alarm at %s: %d %s", node, res.Code, res.Body)
		}
	}
}
