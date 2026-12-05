package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cinemator/config"
)

func TestNativeHLSStartsWithSmallPrefixAndGrowsToEnd(t *testing.T) {
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "index.m3u8")
	const header = "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MEDIA-SEQUENCE:0\n"
	var partial strings.Builder
	partial.WriteString(header)
	for i := range 8 {
		fmt.Fprintf(&partial, "#EXTINF:2.0,\nvideo_%d.ts\n", i)
	}
	if err := os.WriteFile(videoPath, []byte(partial.String()), 0600); err != nil {
		t.Fatal(err)
	}
	master := []byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,URI=\"audio_0.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=2000000\nindex.m3u8\n")
	const one = "0123456789abcdef"
	const two = "fedcba9876543210"
	modified := string(nativeMasterPlaylist(master, dir, one, ""))
	for _, rendition := range []string{"audio_0.m3u8", "index.m3u8"} {
		if !strings.Contains(modified, rendition+"?native="+one) {
			t.Fatalf("master did not forward playback ID to %s: %s", rendition, modified)
		}
	}

	var windows nativePlaylists
	complete := partial.String() + "#EXT-X-ENDLIST\n"
	for _, check := range []struct {
		id       string
		segments int
	}{
		{one, 3}, {two, 3}, {one, 6}, {one, 8}, {two, 6},
	} {
		data := string(windows.mediaPlaylist(check.id, videoPath, 0, []byte(complete)))
		if !strings.HasPrefix(data, header+"#EXTINF:2.0,\nvideo_0.ts\n") ||
			strings.Count(data, "#EXTINF:") != check.segments {
			t.Fatalf("playback %s: wanted first %d segments, got %s", check.id, check.segments, data)
		}
		if strings.Contains(data, "#EXT-X-ENDLIST") != (check.segments == 8) {
			t.Fatalf("playback %s: misplaced end marker: %s", check.id, data)
		}
	}

	if err := os.WriteFile(videoPath, []byte(complete), 0600); err != nil {
		t.Fatal(err)
	}
	if got := string(nativeMasterPlaylist(master, dir, two, "")); got != string(master) {
		t.Fatalf("new playback of a finished video must keep the entire playlist: %s", got)
	}
}

func TestNativeHLSResumeWaitsForTheSavedSegment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CINEMATOR_HLS_PATH", dir)
	stream := filepath.Join(dir, "stream")
	if err := os.Mkdir(stream, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(stream, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const header = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-PLAYLIST-TYPE:EVENT\n"
	const beginning = header + "#EXTINF:2.0,\nvideo_0.ts\n#EXTINF:1.8,\nvideo_1.ts\n"
	const growing = beginning + "#EXTINF:2.0,\nvideo_2.ts\n#EXTINF:2.0,\nvideo_3.ts\n#EXTINF:2.0,\nvideo_4.ts\n#EXTINF:2.0,\nvideo_5.ts\n"
	master := "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,URI=\"audio_0.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=2000000\nindex.m3u8\n"
	write("master.m3u8", master)
	write("index.m3u8", beginning)
	write("audio_0.m3u8", header+"#EXTINF:1.9,\naudio_0.ts\n#EXTINF:1.91,\naudio_1.ts\n#EXTINF:2.0,\naudio_2.ts\n")

	server := Server{mgr: fakeTorrentManager{prepare: filepath.Join(stream, "master.m3u8")}, cfg: config.Load()}
	handler := server.handler()
	request := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	const native = "0123456789abcdef"
	const prepare = "/api/hls/prepare?magnet=magnet&file=0&native=" + native + "&resume=4.1"
	const masterPath = "/api/hls/stream/master.m3u8"
	started := make(chan *httptest.ResponseRecorder, 1)
	go func() { started <- request(prepare) }()
	select {
	case result := <-started:
		t.Fatalf("returned %d before the saved segment was available", result.Code)
	case <-time.After(40 * time.Millisecond):
	}
	write("index.m3u8", growing)
	var prepared *httptest.ResponseRecorder
	select {
	case prepared = <-started:
	case <-time.After(time.Second):
		t.Fatal("prepare did not resume once the saved segment appeared")
	}
	location := prepared.Header().Get("Location")
	if prepared.Code != http.StatusFound || location != masterPath+"?from=3.8&native="+native {
		t.Fatalf("prepare status = %d, redirect = %q", prepared.Code, location)
	}

	// Completion between preparation and the first media request keeps the same origin.
	write("index.m3u8", growing+"#EXT-X-ENDLIST\n")
	const query = "?native=" + native + "&from=3.8"
	rewritten := request(location).Body.String()
	for _, name := range []string{"index.m3u8", "audio_0.m3u8"} {
		if !strings.Contains(rewritten, name+query) {
			t.Fatalf("master did not propagate the resume offset to %s: %s", name, rewritten)
		}
	}
	for _, tt := range []struct{ name, first, skipped string }{
		{"index.m3u8", "video_2.ts", "video_1.ts"},
		{"audio_0.m3u8", "audio_2.ts", "audio_1.ts"},
	} {
		rec := request("/api/hls/stream/" + tt.name + query)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, "#EXT-X-MEDIA-SEQUENCE:9\n") ||
			!strings.Contains(body, tt.first) || strings.Contains(body, tt.skipped) {
			t.Fatalf("unexpected %s playlist: %d %s", tt.name, rec.Code, body)
		}
	}

	finished := request(prepare)
	if got := finished.Header().Get("Location"); finished.Code != http.StatusFound || got != masterPath+"?native="+native {
		t.Fatalf("finished download should seek in the original playlist: %d %q", finished.Code, got)
	}
}
