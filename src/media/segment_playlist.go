package media

import "strings"

func PlaylistDuration(data []byte) (float64, error) {
	segments, _, err := parseMediaPlaylist(data)
	if err != nil {
		return 0, err
	}
	return playlistDuration(segments), nil
}

// PlaylistSegmentAt finds the segment containing a time on the original timeline.
// It returns -1 while the requested position is outside a growing playlist.
func PlaylistSegmentAt(data []byte, position float64) (index int, start float64, err error) {
	segments, ended, err := parseMediaPlaylist(data)
	if err != nil {
		return -1, 0, err
	}
	for i, segment := range segments {
		end := start + segment.Duration
		if position < end || ended && i == len(segments)-1 {
			return i, start, nil
		}
		start = end
	}
	return -1, start, nil
}

func HasSegment(data string) bool {
	expectURI := false
	for _, raw := range strings.Split(data, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXTINF") {
			expectURI = true
			continue
		}
		if expectURI && !strings.HasPrefix(line, "#") {
			return true
		}
	}
	return false
}
