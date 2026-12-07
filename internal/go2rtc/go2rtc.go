// Package go2rtc is the part of go2rtc's HTTP API that gocalis depends on, in
// one place: the WHIP endpoint a producer is pushed to, the route that sends
// one stream into another's backchannel, and the stream listing that tells
// whether such a route is feeding the device. None of it is a documented
// contract of go2rtc: the listing in particular is its internal state as JSON,
// and has changed shape between sources (see Stream.Feeds). The shapes this
// package reads are in its tests, taken from running go2rtc servers; a go2rtc
// upgrade that breaks talkback is checked against those first.
package go2rtc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// DefaultAudioPreset is the ffmpeg audio preset a route is transcoded to when
// the node names none: AAC-ELD, what a HomeKit doorbell's backchannel takes.
const DefaultAudioPreset = "eld"

// API is a go2rtc server's HTTP API.
type API struct {
	// BaseURL is the server's address, e.g. "http://127.0.0.1:1984".
	BaseURL string
}

// FFmpegAudio is the go2rtc source that transcodes a stream's audio with one
// of go2rtc's ffmpeg presets ("eld", "pcma", "pcmu", "opus", ...;
// DefaultAudioPreset when empty).
func FFmpegAudio(stream, preset string) string {
	if preset == "" {
		preset = DefaultAudioPreset
	}
	return "ffmpeg:" + stream + "#audio=" + preset
}

// WHIPURL is the endpoint a WebRTC producer is posted to (WHIP) so that go2rtc
// adds it as a producer of the stream dst.
func (a API) WHIPURL(dst string) (string, error) {
	return a.endpoint("/api/webrtc", url.Values{"dst": {dst}})
}

// SetSource makes src the source played into the stream dst (its
// backchannel): go2rtc stops whatever it was playing into dst and starts src.
// It is not idempotent: every call restarts the bridge. An empty src only
// stops it, which releases the device's backchannel.
func (a API) SetSource(ctx context.Context, dst, src string) error {
	endpoint, err := a.endpoint("/api/streams", url.Values{"dst": {dst}, "src": {src}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("go2rtc returned %s: %s", res.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

// Stream is go2rtc's listing of one stream, as far as gocalis reads it.
type Stream struct {
	Producers []Producer `json:"producers"`
	Consumers []Consumer `json:"consumers"`
}

// Producer is one source of a stream: the device's session, or a bridge
// playing another stream into it.
type Producer struct {
	URL       string  `json:"url"`
	Receivers []Track `json:"receivers"`
	Senders   []Track `json:"senders"`
}

// Consumer is one reader of a stream.
type Consumer struct {
	Senders []Track `json:"senders"`
}

// Track is one media track of a producer or consumer. A sender's Parent is
// the id of the receiver it takes its media from.
type Track struct {
	ID     uint32 `json:"id"`
	Parent uint32 `json:"parent"`
}

// Stream lists the stream name.
func (a API) Stream(ctx context.Context, name string) (Stream, error) {
	var stream Stream
	endpoint, err := a.endpoint("/api/streams", url.Values{"src": {name}})
	if err != nil {
		return stream, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return stream, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return stream, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return stream, fmt.Errorf("go2rtc returned %s", res.Status)
	}
	err = json.NewDecoder(res.Body).Decode(&stream)
	return stream, err
}

// Feeds reports whether the bridge playing source into the stream (SetSource)
// is listed AND the device's backchannel is attached to it: something has a
// sender whose parent is one of the bridge's receivers. go2rtc accepts a
// SetSource even when the bridge dies right after (the device's session still
// coming up after a restart), so the call's result alone proves nothing; and
// when the device's session reconnects, the old bridge stays listed but feeds
// nobody until the source is set again.
//
// The shapes read:
//   - a bridge set with SetSource is a producer whose url is its input, an
//     rtsp:// address of go2rtc's own with the source in its "source" query
//     parameter; one declared in go2rtc.yaml has the source itself as its url;
//   - the device's backchannel is a sender of the device's producer (a session
//     that is also streaming, such as a HomeKit doorbell's) or of a consumer
//     (a backchannel go2rtc dialed only for the route, such as a tapo://
//     source that is not otherwise read).
func (s Stream) Feeds(source string) bool {
	bridge := map[uint32]bool{}
	for _, p := range s.Producers {
		isBridge := p.URL == source
		if u, err := url.Parse(p.URL); err == nil && u.Query().Get("source") == source {
			isBridge = true
		}
		if isBridge {
			for _, r := range p.Receivers {
				bridge[r.ID] = true
			}
		}
	}
	for _, p := range s.Producers {
		for _, t := range p.Senders {
			if bridge[t.Parent] {
				return true
			}
		}
	}
	for _, c := range s.Consumers {
		for _, t := range c.Senders {
			if bridge[t.Parent] {
				return true
			}
		}
	}
	return false
}

func (a API) endpoint(path string, query url.Values) (string, error) {
	u, err := url.Parse(a.BaseURL)
	if err != nil {
		return "", fmt.Errorf("parse go2rtc URL: %w", err)
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = query.Encode()
	return u.String(), nil
}
