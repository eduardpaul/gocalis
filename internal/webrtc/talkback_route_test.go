package webrtc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTalkbackRouteActive(t *testing.T) {
	body := ""
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/streams" || r.URL.Query().Get("src") != "doorbell_raw_homekit" {
			t.Errorf("unexpected request %s", r.URL)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	tb := &talkbackSender{apiBaseURL: srv.URL, inStream: "talkback_in", dstStream: "doorbell_raw_homekit"}
	cases := []struct {
		name   string
		body   string
		status int
		want   bool
		err    bool
	}{
		{"route added via dst (real go2rtc shape)", `{"producers":[{"url":"homekit://x","receivers":[{"id":2232},{"id":2233}],"senders":[{"id":6945,"parent":6944}]},{"url":"rtsp://127.0.0.1:8554/talkback_in?audio&source=ffmpeg:talkback_in%23audio%3Deld","receivers":[{"id":6944}]}]}`, 200, true, false},
		{"route declared in yaml", `{"producers":[{"url":"homekit://x","receivers":[{"id":2232},{"id":2233}],"senders":[{"id":6945,"parent":6944}]},{"url":"ffmpeg:talkback_in#audio=eld","receivers":[{"id":6944}]}]}`, 200, true, false},
		// The HomeKit session reconnected: the old bridge is still listed but
		// the doorbell's backchannel is no longer attached to it.
		{"route left behind by a HomeKit reconnect", `{"producers":[{"url":"homekit://x","receivers":[{"id":2232},{"id":2233}]},{"url":"rtsp://127.0.0.1:8554/talkback_in?audio&source=ffmpeg:talkback_in%23audio%3Deld","receivers":[{"id":6944}]}]}`, 200, false, false},
		{"backchannel fed by something else", `{"producers":[{"url":"homekit://x","senders":[{"id":7001,"parent":7000}]},{"url":"rtsp://127.0.0.1:8554/talkback_in?audio&source=ffmpeg:talkback_in%23audio%3Deld","receivers":[{"id":6944}]}]}`, 200, false, false},
		{"other ffmpeg bridge", `{"producers":[{"url":"homekit://x","senders":[{"id":6945,"parent":6944}]},{"url":"rtsp://127.0.0.1:8554/other_in?audio&source=ffmpeg:other_in%23audio%3Deld","receivers":[{"id":6944}]}]}`, 200, false, false},
		{"only the camera", `{"producers":[{"url":"homekit://x"}]}`, 200, false, false},
		{"no producers", `{"producers":null}`, 200, false, false},
		{"api error", ``, 500, false, true},
	}
	for _, c := range cases {
		body, status = c.body, c.status
		got, err := tb.routeActive(context.Background())
		if got != c.want || (err != nil) != c.err {
			t.Errorf("%s: got %v, %v; want %v, err=%v", c.name, got, err, c.want, c.err)
		}
	}
}

// TestTalkbackEnsureRoute checks that a live bridge is left alone: go2rtc's
// Stream.Play stops and restarts the bridge on every POST, so the route is only
// re-posted when go2rtc does not list it attached to the doorbell's backchannel
// (or the listing fails).
func TestTalkbackEnsureRoute(t *testing.T) {
	listing := ""
	listStatus := http.StatusOK
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.WriteHeader(listStatus)
			_, _ = w.Write([]byte(listing))
		case http.MethodPost:
			posts++
			if r.URL.Query().Get("dst") != "doorbell_raw_homekit" || r.URL.Query().Get("src") != "ffmpeg:talkback_in#audio=eld" {
				t.Errorf("unexpected route POST %s", r.URL)
			}
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	tb := &talkbackSender{apiBaseURL: srv.URL, inStream: "talkback_in", dstStream: "doorbell_raw_homekit"}
	cases := []struct {
		name      string
		listing   string
		status    int
		wantPosts int
	}{
		{"bridge live", `{"producers":[{"url":"homekit://x","receivers":[{"id":2232},{"id":2233}],"senders":[{"id":6945,"parent":6944}]},{"url":"rtsp://127.0.0.1:8554/talkback_in?audio&source=ffmpeg:talkback_in%23audio%3Deld","receivers":[{"id":6944}]}]}`, 200, 0},
		{"bridge left behind by a HomeKit reconnect", `{"producers":[{"url":"homekit://x","receivers":[{"id":2232},{"id":2233}]},{"url":"rtsp://127.0.0.1:8554/talkback_in?audio&source=ffmpeg:talkback_in%23audio%3Deld","receivers":[{"id":6944}]}]}`, 200, 1},
		{"bridge missing", `{"producers":[{"url":"homekit://x"}]}`, 200, 1},
		{"listing failed", ``, 500, 1},
	}
	for _, c := range cases {
		listing, listStatus, posts = c.listing, c.status, 0
		tb.routePosted = time.Time{} // each case starts with a route posted long ago
		if err := tb.ensureRoute(context.Background()); err != nil {
			t.Fatalf("%s: ensureRoute: %v", c.name, err)
		}
		if posts != c.wantPosts {
			t.Errorf("%s: %d route POSTs, want %d", c.name, posts, c.wantPosts)
		}
	}
}

// TestTalkbackRouteTapo covers a Tapo camera (rtc_stream.talkback_codec: pcma):
// the route is posted as #audio=pcma, and the tapo:// backchannel go2rtc dials for
// it is listed as a consumer of the stream (shape taken from go2rtc 2026-12-05).
func TestTalkbackRouteTapo(t *testing.T) {
	listing := ""
	posted := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/streams" {
			t.Errorf("unexpected request %s", r.URL)
		}
		switch r.Method {
		case http.MethodGet:
			if r.URL.Query().Get("src") != "camara-patio-trasero-talk" {
				t.Errorf("unexpected listing %s", r.URL)
			}
			_, _ = w.Write([]byte(listing))
		case http.MethodPost:
			if r.URL.Query().Get("dst") != "camara-patio-trasero-talk" {
				t.Errorf("unexpected route POST %s", r.URL)
			}
			posted = r.URL.Query().Get("src")
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	tb := &talkbackSender{apiBaseURL: srv.URL, inStream: "camara-patio-trasero-talkback-in", dstStream: "camara-patio-trasero-talk", codec: "pcma"}
	if got := tb.routeSource(); got != "ffmpeg:camara-patio-trasero-talkback-in#audio=pcma" {
		t.Fatalf("routeSource = %q", got)
	}
	if err := tb.assertRoute(context.Background()); err != nil {
		t.Fatal(err)
	}
	if posted != "ffmpeg:camara-patio-trasero-talkback-in#audio=pcma" {
		t.Errorf("posted src = %q", posted)
	}

	bridge := `{"id":5,"url":"rtsp://127.0.0.1:8554/camara-patio-trasero-talkback-in?audio&source=ffmpeg:camara-patio-trasero-talkback-in%23audio%3Dpcma","receivers":[{"id":6}]}`
	cases := []struct {
		name    string
		listing string
		want    bool
	}{
		{"tapo backchannel attached as a consumer", `{"producers":[{"url":"tapo://***@192.168.50.14"},` + bridge + `],"consumers":[{"format_name":"tapo","senders":[{"id":7,"parent":6}]}]}`, true},
		{"bridge listed, tapo gone", `{"producers":[{"url":"tapo://***@192.168.50.14"},` + bridge + `],"consumers":[]}`, false},
		{"consumer fed by something else", `{"producers":[{"url":"tapo://***@192.168.50.14"},` + bridge + `],"consumers":[{"format_name":"tapo","senders":[{"id":9,"parent":8}]}]}`, false},
		{"an eld bridge is not this route", `{"producers":[{"url":"rtsp://127.0.0.1:8554/camara-patio-trasero-talkback-in?audio&source=ffmpeg:camara-patio-trasero-talkback-in%23audio%3Deld","receivers":[{"id":6}]}],"consumers":[{"senders":[{"id":7,"parent":6}]}]}`, false},
	}
	for _, c := range cases {
		listing = c.listing
		got, err := tb.routeActive(context.Background())
		if err != nil || got != c.want {
			t.Errorf("%s: got %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}
