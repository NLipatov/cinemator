package torrent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
)

const streamReadyVersion = "2\n"

type mediaInfoRequest struct {
	infoHash  string
	fileIndex int
	cancel    context.CancelCauseFunc
	done      chan struct{}
}

func (m *Manager) registerMediaInfoRequest(ctx context.Context, hash string, fileIndex int) (context.Context, *mediaInfoRequest, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		m.mu.Lock()
		if deletionDone := m.deletions[hash]; deletionDone != nil {
			m.mu.Unlock()
			if err := waitForDone(ctx, deletionDone); err != nil {
				return nil, nil, err
			}
			continue
		}
		requestCtx, cancel := context.WithCancelCause(ctx)
		request := &mediaInfoRequest{infoHash: hash, fileIndex: fileIndex, cancel: cancel, done: make(chan struct{})}
		if m.mediaRequests == nil {
			m.mediaRequests = make(map[*mediaInfoRequest]struct{})
		}
		m.mediaRequests[request] = struct{}{}
		m.mu.Unlock()
		return requestCtx, request, nil
	}
}

func (m *Manager) finishMediaInfoRequest(request *mediaInfoRequest) {
	request.cancel(nil)
	m.mu.Lock()
	delete(m.mediaRequests, request)
	// getMediaInfo has already released its torrent reference and probe source.
	close(request.done)
	m.mu.Unlock()
}

// Deletion must be reserved before cancelling requests, so new requests cannot
// retain the torrent while existing ones stop. A negative index matches all files.
func (m *Manager) cancelMediaInfoRequests(ctx context.Context, hash string, fileIndex int) error {
	m.mu.Lock()
	var requests []*mediaInfoRequest
	for request := range m.mediaRequests {
		if request.infoHash == hash && (fileIndex < 0 || request.fileIndex == fileIndex) {
			requests = append(requests, request)
		}
	}
	m.mu.Unlock()
	for _, request := range requests {
		request.cancel(ErrDownloadFileNotFound)
	}
	for _, request := range requests {
		if err := waitForDone(ctx, request.done); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) cleanup(ctx context.Context, key streamKey) error {
	return m.cleanupMatching(ctx, key, nil)
}

func (m *Manager) cleanupIfCurrent(key streamKey, expected *streamInfo) {
	if err := m.cleanupMatching(context.Background(), key, expected); err != nil {
		log.Printf("Failed to clean up stream: key=%v, err=%v", key, err)
	}
}

func (m *Manager) cleanupMatching(ctx context.Context, key streamKey, expected *streamInfo) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		m.mu.Lock()
		s, operationDone, started := m.cleanupMatchingLocked(key, expected)
		m.mu.Unlock()
		if started {
			go m.finishStreamCleanup(key, s, operationDone)
			return waitForDone(ctx, operationDone)
		}
		if operationDone != nil {
			if err := waitForDone(ctx, operationDone); err != nil {
				return err
			}
			continue
		}
		return nil
	}
}

func (m *Manager) cleanupMatchingLocked(key streamKey, expected *streamInfo) (*streamInfo, chan struct{}, bool) {
	if operationDone := m.streamOps[key]; operationDone != nil {
		return nil, operationDone, false
	}
	s, ok := m.active[key]
	if !ok {
		if expected == nil {
			log.Printf("cleanup called, but no active stream found: key=%v", key)
		}
		return nil, nil, false
	}
	if expected != nil && s != expected {
		return nil, nil, false
	}
	if s.cancel != nil {
		s.cancel()
	}
	operationDone := m.reserveStreamOperationLocked(key)
	delete(m.active, key)
	return s, operationDone, true
}

func (m *Manager) finishStreamCleanup(key streamKey, s *streamInfo, operationDone chan struct{}) {
	// The run owns its source until it stops, including acquisition during probing.
	if s.runDone != nil {
		<-s.runDone
	}
	if s.source != nil {
		s.source.Close()
	}
	log.Printf("Cleaning up stream: key=%v, dir=%s", key, s.paths.outDir)
	ready, err := streamOutputReady(s.paths)
	if err != nil {
		log.Printf("Failed to inspect stream output: %s, err=%v", s.paths.outDir, err)
	}
	if !s.completed || !ready {
		if removeErr := os.RemoveAll(s.paths.outDir); removeErr != nil {
			log.Printf("Failed to cleanup directory: %s, err=%v", s.paths.outDir, removeErr)
		}
	}

	m.mu.Lock()
	fileInUse := false
	for activeKey := range m.active {
		if activeKey.InfoHash == key.InfoHash && activeKey.Index == key.Index {
			fileInUse = true
			break
		}
	}
	m.mu.Unlock()
	if s.file != nil && !fileInUse {
		s.file.SetPriority(torrent.PiecePriorityNone)

		m.mu.Lock()
		for activeKey := range m.active {
			if activeKey.InfoHash == key.InfoHash && activeKey.Index == key.Index {
				fileInUse = true
				break
			}
		}
		m.mu.Unlock()
		if fileInUse {
			s.file.SetPriority(torrent.PiecePriorityHigh)
		}
	}
	if dropDone := m.releaseTorrent(key.InfoHash, s.torrent); dropDone != nil {
		_ = waitForDone(context.Background(), dropDone)
	}
	m.finishStreamOperation(key, operationDone)

	m.notifyDownloadsChanged()
	log.Printf("Stream cleaned up: key=%v", key)
}

func waitForDone(ctx context.Context, done <-chan struct{}) error {
	if done == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-done:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) reserveStreamOperationLocked(key streamKey) chan struct{} {
	if m.streamOps == nil {
		m.streamOps = make(map[streamKey]chan struct{})
	}
	done := make(chan struct{})
	m.streamOps[key] = done
	return done
}

func (m *Manager) finishStreamOperation(key streamKey, done chan struct{}) {
	m.mu.Lock()
	if m.streamOps[key] == done {
		delete(m.streamOps, key)
		close(done)
	}
	m.mu.Unlock()
}

func (m *Manager) retainTorrent(ctx context.Context, magnet string) (*torrent.Torrent, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	spec, hash, err := parseMagnet(magnet)
	if err != nil {
		return nil, "", err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}

		operationDone, err := m.reserveTorrentOperation(ctx, hash)
		if err != nil {
			return nil, "", err
		}

		m.mu.Lock()
		deletionDone := m.deletions[hash]
		m.mu.Unlock()
		if deletionDone != nil {
			m.finishTorrentOperation(hash, operationDone)
			if err := waitForDone(ctx, deletionDone); err != nil {
				return nil, "", err
			}
			continue
		}

		t, _, err := m.client.AddTorrentSpec(spec)
		if err != nil {
			m.finishTorrentOperation(hash, operationDone)
			return nil, "", err
		}
		if t == nil {
			m.finishTorrentOperation(hash, operationDone)
			return nil, "", fmt.Errorf("torrent not created")
		}

		// A deletion reserved while AddTorrentSpec was running wins this race.
		m.mu.Lock()
		deletionDone = m.deletions[hash]
		if deletionDone == nil {
			if m.torrents == nil {
				m.torrents = make(map[string]int)
			}
			m.torrents[hash]++
		}
		m.mu.Unlock()
		m.finishTorrentOperation(hash, operationDone)
		if deletionDone == nil {
			return t, hash, nil
		}
		if err := waitForDone(ctx, deletionDone); err != nil {
			return nil, "", err
		}
	}
}

func (m *Manager) reserveTorrentOperation(ctx context.Context, hash string) (chan struct{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m.mu.Lock()
		if m.torrentOps == nil {
			m.torrentOps = make(map[string]chan struct{})
		}
		if done := m.torrentOps[hash]; done != nil {
			m.mu.Unlock()
			if err := waitForDone(ctx, done); err != nil {
				return nil, err
			}
			continue
		}
		done := make(chan struct{})
		m.torrentOps[hash] = done
		m.mu.Unlock()
		return done, nil
	}
}

func (m *Manager) finishTorrentOperation(hash string, done chan struct{}) {
	m.mu.Lock()
	if m.torrentOps[hash] == done {
		delete(m.torrentOps, hash)
		close(done)
	}
	m.mu.Unlock()
}

func (m *Manager) reserveDownloadDeletion(ctx context.Context, hash string) (chan struct{}, error) {
	for {
		m.mu.Lock()
		if m.deletions == nil {
			m.deletions = make(map[string]chan struct{})
		}
		if done := m.deletions[hash]; done != nil {
			m.mu.Unlock()
			if err := waitForDone(ctx, done); err != nil {
				return nil, err
			}
			continue
		}
		if done := m.preparationOps[hash]; done != nil {
			m.mu.Unlock()
			if err := waitForDone(ctx, done); err != nil {
				return nil, err
			}
			continue
		}
		done := make(chan struct{})
		m.deletions[hash] = done
		m.mu.Unlock()
		return done, nil
	}
}

func (m *Manager) finishDownloadDeletion(hash string, done chan struct{}) {
	m.mu.Lock()
	if m.deletions[hash] == done {
		delete(m.deletions, hash)
		close(done)
	}
	m.mu.Unlock()
}

func (m *Manager) releaseTorrent(hash string, t *torrent.Torrent) <-chan struct{} {
	if t == nil {
		return nil
	}
	m.mu.Lock()
	shouldDrop := m.releaseTorrentLocked(hash)
	if !shouldDrop {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	return m.cleanupTransientPayload(hash, t)
}

func (m *Manager) cleanupTransientPayload(hash string, released *torrent.Torrent) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		operationDone, _ := m.reserveTorrentOperation(context.Background(), hash)
		m.mu.Lock()
		inUse := m.torrents[hash] > 0
		// A registered run may still be waiting to acquire its torrent reference.
		for key, stream := range m.active {
			if key.InfoHash == hash && !stream.completed {
				inUse = true
				break
			}
		}
		m.mu.Unlock()
		current, exists := m.client.Torrent(metainfo.NewHashFromHex(hash))
		payloadCanBeDeleted := !exists
		if !inUse && exists && (released == nil || current == released) {
			log.Printf("Dropping torrent: %s", hash)
			current.Drop()
			payloadCanBeDeleted = true
		}
		payloadDisposable := false
		if !inUse && payloadCanBeDeleted && m.downloads != nil {
			var stateErr error
			payloadDisposable, stateErr = m.downloads.payloadDisposable(context.Background(), hash)
			if stateErr != nil && !errors.Is(stateErr, ErrDownloadNotFound) {
				log.Printf("Failed to inspect HLS preparation state: %s, err=%v", hash, stateErr)
			}
		}
		if payloadDisposable {
			if err := m.downloads.deletePayload(context.Background(), hash); err != nil {
				log.Printf("Failed to delete transient torrent payload: %s, err=%v", hash, err)
			} else {
				m.notifyDownloadsChanged()
			}
		}
		m.finishTorrentOperation(hash, operationDone)
		close(done)
	}()
	return done
}

func (m *Manager) dropTorrent(ctx context.Context, hash string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	operationDone, err := m.reserveTorrentOperation(ctx, hash)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		m.finishTorrentOperation(hash, operationDone)
		return err
	}
	m.mu.Lock()
	if refs := m.torrents[hash]; refs != 0 {
		m.mu.Unlock()
		m.finishTorrentOperation(hash, operationDone)
		return fmt.Errorf("torrent %s is still in use", hash)
	}
	m.mu.Unlock()

	t, ok := m.client.Torrent(metainfo.NewHashFromHex(hash))
	if !ok {
		m.finishTorrentOperation(hash, operationDone)
		return nil
	}

	go func() {
		log.Printf("Dropping torrent: %s", hash)
		t.Drop()
		m.finishTorrentOperation(hash, operationDone)
	}()
	return waitForDone(ctx, operationDone)
}

func (m *Manager) releaseTorrentLocked(hash string) bool {
	cnt, ok := m.torrents[hash]
	if !ok {
		return false
	}
	if cnt > 1 {
		m.torrents[hash] = cnt - 1
		return false
	}
	delete(m.torrents, hash)
	return true
}

func resetStreamOutput(paths streamPaths) error {
	if err := os.RemoveAll(paths.outDir); err != nil {
		return err
	}
	return os.MkdirAll(paths.outDir, 0755)
}

func markStreamOutputReady(paths streamPaths) error {
	tmp := paths.readyMarker + ".tmp"
	if err := os.WriteFile(tmp, []byte(streamReadyVersion), 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, paths.readyMarker); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func streamOutputReady(paths streamPaths) (bool, error) {
	marker, err := os.ReadFile(paths.readyMarker)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if string(marker) != streamReadyVersion {
		return false, nil
	}
	info, err := os.Stat(paths.masterPlaylist)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return !info.IsDir(), nil
}

func (m *Manager) TouchStream(_ context.Context, dirName string) {
	key, err := parseStreamDir(dirName)
	if err != nil {
		return
	}
	m.mu.Lock()
	if s, ok := m.active[key]; ok {
		s.mtx.Lock()
		s.lastView = time.Now()
		s.mtx.Unlock()
	}
	m.mu.Unlock()
}

func (m *Manager) cleanupInactiveCompletedStreams(now time.Time) {
	type inactiveStream struct {
		key    streamKey
		stream *streamInfo
	}

	m.mu.Lock()
	var inactive []inactiveStream
	for key, s := range m.active {
		s.mtx.Lock()
		shouldCleanup := s.completed && now.Sub(s.lastView) > m.cfg.ViewerTimeout
		s.mtx.Unlock()
		if shouldCleanup {
			inactive = append(inactive, inactiveStream{key: key, stream: s})
		}
	}
	m.mu.Unlock()

	for _, item := range inactive {
		log.Printf("Viewer timeout detected, deactivating completed stream: key=%v", item.key)
		if err := m.cleanupMatching(context.Background(), item.key, item.stream); err != nil {
			log.Printf("Failed to clean up completed stream: key=%v, err=%v", item.key, err)
		}
	}
}

func (m *Manager) viewerWatcher() {
	ticker := time.NewTicker(time.Minute / 3)
	defer ticker.Stop()
	for range ticker.C {
		m.cleanupInactiveCompletedStreams(time.Now())
		m.cleanupExpiredDownloads(context.Background())
	}
}
