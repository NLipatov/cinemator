package web

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	nativeSegmentBatch = 3
	nativePlaylistTTL  = 30 * time.Minute
)

type nativePlaylistKey struct {
	playback string
	path     string
}

type nativePlaylistWindow struct {
	segments int
	lastSeen time.Time
}

type nativePlaylists struct {
	mu        sync.Mutex
	windows   map[nativePlaylistKey]nativePlaylistWindow
	nextSweep time.Time
}

func validNativePlaybackID(id string) bool {
	return len(id) == 16 && strings.IndexFunc(id, func(c rune) bool {
		return !(('0' <= c && c <= '9') || ('a' <= c && c <= 'f'))
	}) == -1
}

func nativeMasterPlaylist(data []byte, dir, playback string) []byte {
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || !strings.HasSuffix(line, ".m3u8") {
			continue
		}
		video, err := os.ReadFile(filepath.Join(dir, line))
		if err == nil && bytes.Contains(video, []byte("#EXT-X-ENDLIST")) {
			return data
		}
		break
	}
	query := "?native=" + playback
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			prefix, rest, found := strings.Cut(line, `URI="`)
			if uri, suffix, ok := strings.Cut(rest, `"`); found && ok {
				lines[i] = prefix + `URI="` + uri + query + `"` + suffix
			}
		} else if !strings.HasPrefix(line, "#") && strings.HasSuffix(line, ".m3u8") {
			lines[i] = line + query
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

func (p *nativePlaylists) mediaPlaylist(playback, path string, data []byte) []byte {
	key := nativePlaylistKey{playback: playback, path: path}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if p.windows == nil {
		p.windows = make(map[nativePlaylistKey]nativePlaylistWindow)
	}
	if !now.Before(p.nextSweep) {
		for key, window := range p.windows {
			if now.Sub(window.lastSeen) > nativePlaylistTTL {
				delete(p.windows, key)
			}
		}
		p.nextSweep = now.Add(time.Minute)
	}
	// Native Chromium starts a live playlist within its last three segments.
	// Append at most three segments per reload, including after a buffer stall.
	window := p.windows[key]
	prefix, segments := limitNativePlaylist(data, window.segments+nativeSegmentBatch)
	p.windows[key] = nativePlaylistWindow{segments: max(window.segments, segments), lastSeen: now}
	return prefix
}

func limitNativePlaylist(data []byte, limit int) ([]byte, int) {
	const marker = "\n#EXTINF:"
	offset := 0
	for segments := 0; ; segments++ {
		next := bytes.Index(data[offset:], []byte(marker))
		if next < 0 {
			return data, segments
		}
		if segments == limit {
			return data[:offset+next+1], segments
		}
		offset += next + len(marker)
	}
}
