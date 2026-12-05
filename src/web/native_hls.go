package web

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cinemator/media"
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
	skipped  int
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

func nativeVideoPlaylist(data []byte, dir string) string {
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#") && strings.HasSuffix(line, ".m3u8") {
			return filepath.Join(dir, line)
		}
	}
	return ""
}

func nativeResumeOffset(ctx context.Context, masterPath string, position float64) (offset string, err error) {
	master, err := os.ReadFile(masterPath)
	if err != nil {
		return "", err
	}
	video := nativeVideoPlaylist(master, filepath.Dir(masterPath))
	if video == "" {
		return "", errors.New("master playlist has no video")
	}
	_, err = readMediaPlaylistWithWait(ctx, video, hlsFileWait, func(data []byte) []byte {
		if bytes.Contains(data, []byte("#EXT-X-ENDLIST")) {
			return data
		}
		index, start, err := media.PlaylistSegmentAt(data, position)
		if err != nil || index < 0 {
			return nil
		}
		offset = strconv.FormatFloat(start, 'f', -1, 64)
		return data
	})
	return offset, err
}

func nativePlaybackTime(value string) (float64, bool) {
	position, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(position) || math.IsInf(position, 0) || position < 0 {
		return 0, false
	}
	return position, true
}

func nativeMasterPlaylist(data []byte, dir, playback, from string) []byte {
	query := "?native=" + playback
	if from == "" {
		video, err := os.ReadFile(nativeVideoPlaylist(data, dir))
		if err == nil && bytes.Contains(video, []byte("#EXT-X-ENDLIST")) {
			return data
		}
	} else {
		// The prepare response has already selected this start for the player.
		query += "&from=" + from
	}
	lines := strings.Split(string(data), "\n")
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

func (p *nativePlaylists) mediaPlaylist(playback, path string, from float64, data []byte) []byte {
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
	window, exists := p.windows[key]
	if !exists && from > 0 {
		// AAC segment boundaries can differ by a packet from the video.
		if strings.HasPrefix(filepath.Base(path), "audio_") {
			from += 0.025
		}
		skipped, _, err := media.PlaylistSegmentAt(data, from)
		if err != nil || skipped < 0 {
			return nil
		}
		window.skipped = skipped
	}
	data = skipNativeSegments(data, window.skipped)
	if data == nil {
		return nil
	}
	prefix, segments := limitNativePlaylist(data, window.segments+nativeSegmentBatch)
	window.segments = max(window.segments, segments)
	window.lastSeen = now
	p.windows[key] = window
	return prefix
}

func skipNativeSegments(data []byte, skip int) []byte {
	if skip == 0 {
		return data
	}
	prefix, _ := limitNativePlaylist(data, skip)
	if len(prefix) == len(data) {
		return nil
	}
	header, _ := limitNativePlaylist(data, 0)
	const tag = "#EXT-X-MEDIA-SEQUENCE:"
	before, after, sequence := string(header), "", skip
	if initial, rest, found := strings.Cut(before, tag); found {
		value, remaining, _ := strings.Cut(rest, "\n")
		first, _ := strconv.Atoi(value)
		before, after, sequence = initial, remaining, first+skip
	}
	return append([]byte(before+tag+strconv.Itoa(sequence)+"\n"+after), data[len(prefix):]...)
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
