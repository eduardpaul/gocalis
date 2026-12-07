package go2rtc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFFmpegAudio(t *testing.T) {
	for _, c := range []struct{ preset, want string }{
		{"", "ffmpeg:talkback_in#audio=eld"},
		{"pcma", "ffmpeg:talkback_in#audio=pcma"},
		{"pcmu/16000", "ffmpeg:talkback_in#audio=pcmu/16000"},
	} {
		if got := FFmpegAudio("talkback_in", c.preset); got != c.want {
			t.Errorf("preset %q: %q, want %q", c.preset, got, c.want)
		}
	}
}

// The listings below are /api/streams?src=<stream> of running go2rtc servers,
// cut down to what Feeds reads. A go2rtc upgrade that changes them breaks
// talkback: add the new shape here first.
func TestStreamFeeds(t *testing.T) {
	const eld = "ffmpeg:talkback_in#audio=eld"
	const pcma = "ffmpeg:cam_in#audio=pcma"
	pcmaBridge := `{"id":5,"url":"rtsp://127.0.0.1:8554/cam_in?audio&source=ffmpeg:cam_in%23audio%3Dpcma","receivers":[{"id":6}]}`
	for _, c := range []struct {
		name, source, listing string
		want                  bool
	}{
		// A device session that is also streaming (a HomeKit doorbell): its
		// backchannel is a sender of its own producer.
		{"bridge set with SetSource, attached to the device's producer", eld,
			`{"producers":[{"url":"homekit://x","receivers":[{"id":2232},{"id":2233}],"senders":[{"id":6945,"parent":6944}]},{"url":"rtsp://127.0.0.1:8554/talkback_in?audio&source=ffmpeg:talkback_in%23audio%3Deld","receivers":[{"id":6944}]}]}`, true},
		{"bridge declared in go2rtc.yaml", eld,
			`{"producers":[{"url":"homekit://x","senders":[{"id":6945,"parent":6944}]},{"url":"ffmpeg:talkback_in#audio=eld","receivers":[{"id":6944}]}]}`, true},
		{"bridge left behind by a reconnect of the device", eld,
			`{"producers":[{"url":"homekit://x","receivers":[{"id":2232}]},{"url":"rtsp://127.0.0.1:8554/talkback_in?audio&source=ffmpeg:talkback_in%23audio%3Deld","receivers":[{"id":6944}]}]}`, false},
		{"backchannel fed by something else", eld,
			`{"producers":[{"url":"homekit://x","senders":[{"id":7001,"parent":7000}]},{"url":"rtsp://127.0.0.1:8554/talkback_in?audio&source=ffmpeg:talkback_in%23audio%3Deld","receivers":[{"id":6944}]}]}`, false},
		{"another stream's bridge", eld,
			`{"producers":[{"url":"homekit://x","senders":[{"id":6945,"parent":6944}]},{"url":"rtsp://127.0.0.1:8554/other_in?audio&source=ffmpeg:other_in%23audio%3Deld","receivers":[{"id":6944}]}]}`, false},
		{"no producers", eld, `{"producers":null}`, false},
		// A backchannel go2rtc dialed only for the route (a tapo:// source
		// nobody else reads): it is a consumer of the stream.
		{"backchannel attached as a consumer", pcma,
			`{"producers":[{"url":"tapo://***@192.0.2.14"},` + pcmaBridge + `],"consumers":[{"format_name":"tapo","senders":[{"id":7,"parent":6}]}]}`, true},
		{"bridge listed, consumer gone", pcma,
			`{"producers":[{"url":"tapo://***@192.0.2.14"},` + pcmaBridge + `],"consumers":[]}`, false},
		{"a bridge with another preset is not this route", eld,
			`{"producers":[` + pcmaBridge + `],"consumers":[{"senders":[{"id":7,"parent":6}]}]}`, false},
	} {
		var stream Stream
		if err := json.Unmarshal([]byte(c.listing), &stream); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := stream.Feeds(c.source); got != c.want {
			t.Errorf("%s: Feeds = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAPIRequests(t *testing.T) {
	var got []string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.RequestURI())
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"producers":[{"url":"x"}]}`))
	}))
	defer srv.Close()
	api := API{BaseURL: srv.URL + "/"}
	ctx := context.Background()

	if err := api.SetSource(ctx, "door", FFmpegAudio("in", "")); err != nil {
		t.Fatal(err)
	}
	if err := api.SetSource(ctx, "door", ""); err != nil {
		t.Fatal(err)
	}
	stream, err := api.Stream(ctx, "door")
	if err != nil || len(stream.Producers) != 1 {
		t.Fatalf("stream %+v, %v", stream, err)
	}
	whip, err := api.WHIPURL("in")
	if err != nil || whip != srv.URL+"/api/webrtc?dst=in" {
		t.Fatalf("WHIP URL %q, %v", whip, err)
	}
	want := []string{
		"POST /api/streams?dst=door&src=ffmpeg%3Ain%23audio%3Deld",
		"POST /api/streams?dst=door&src=",
		"GET /api/streams?src=door",
	}
	if len(got) != len(want) {
		t.Fatalf("requests %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("request %d: %q, want %q", i, got[i], want[i])
		}
	}

	status = http.StatusInternalServerError
	if err := api.SetSource(ctx, "door", "x"); err == nil {
		t.Error("a refused route was reported as set")
	}
	if _, err := api.Stream(ctx, "door"); err == nil {
		t.Error("a failed listing was reported as read")
	}
}
