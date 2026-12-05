package web

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	modified := string(nativeMasterPlaylist(master, dir, one))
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
		data := string(windows.mediaPlaylist(check.id, videoPath, []byte(complete)))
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
	if got := string(nativeMasterPlaylist(master, dir, two)); got != string(master) {
		t.Fatalf("new playback of a finished video must keep the entire playlist: %s", got)
	}
}
