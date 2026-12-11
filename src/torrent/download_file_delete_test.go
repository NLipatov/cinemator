package torrent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"cinemator/config"
	torrentlib "github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func TestDeleteDownloadFilePreservesOtherVideos(t *testing.T) {
	for _, selected := range []int{1, 10} {
		t.Run(strconv.Itoa(selected), func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			store, err := newDownloadStore(filepath.Join(root, "downloads"))
			if err != nil {
				t.Fatal(err)
			}
			id := strings.Repeat("a", 40)
			magnet := "magnet:?xt=urn:btih:" + id
			files := []FileInfo{{Index: 1, Name: "one.mkv", Size: 10}, {Index: 10, Name: "ten.mkv", Size: 20}}
			if _, err := store.upsert(ctx, id, magnet, "Episodes", files); err != nil {
				t.Fatal(err)
			}
			if err := store.finishPreparation(ctx, id, selected, time.Now()); err != nil {
				t.Fatal(err)
			}
			client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: filepath.Join(root, "hls")}, active: make(map[streamKey]*streamInfo), events: newDownloadEventBroadcaster()}
			for _, index := range []int{1, 10} {
				for _, subtitle := range []int{-1, 0} {
					key := streamKey{InfoHash: id, Index: index, Audio: -1, Subtitle: subtitle}
					paths := key.paths(m.cfg.HLSPath)
					if err := resetStreamOutput(paths); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(paths.masterPlaylist, []byte("#EXTM3U\n"), 0644); err != nil {
						t.Fatal(err)
					}
					if err := markStreamOutputReady(paths); err != nil {
						t.Fatal(err)
					}
					m.active[key] = &streamInfo{paths: paths, completed: true}
				}
			}
			events := m.SubscribeDownloadEvents(ctx)
			if err := m.DeleteDownloadFile(ctx, id, 1); err != nil {
				t.Fatal(err)
			}
			select {
			case <-events:
			default:
				t.Fatal("no catalog notification")
			}
			downloads, err := m.ListDownloads(ctx, false)
			if err != nil || len(downloads) != 1 {
				t.Fatalf("downloads = %+v, %v", downloads, err)
			}
			got := downloads[0]
			if !reflect.DeepEqual(got.PreparedFileIndices, []int{10}) {
				t.Fatalf("prepared files after clearing: %v", got.PreparedFileIndices)
			}
			if !reflect.DeepEqual(got.Files, files) || got.Size != 30 {
				t.Fatalf("remaining files: %+v", got)
			}
			if selected == 10 && (got.SelectedFileIndex == nil || *got.SelectedFileIndex != 10 || got.Status != DownloadStatusReady) {
				t.Fatalf("changed sibling selection: %+v", got)
			}
			if selected == 1 && (got.SelectedFileIndex != nil || got.Status != DownloadStatusAwaitingSelection) {
				t.Fatalf("kept deleted selection: %+v", got)
			}
			for _, index := range []int{1, 10} {
				for _, subtitle := range []int{-1, 0} {
					key := streamKey{InfoHash: id, Index: index, Audio: -1, Subtitle: subtitle}
					_, err := os.Stat(key.paths(m.cfg.HLSPath).outDir)
					if index == 1 && (!errors.Is(err, os.ErrNotExist) || m.active[key] != nil) {
						t.Fatalf("deleted stream remains: %v", key)
					}
					if index == 10 && (err != nil || m.active[key] == nil) {
						t.Fatalf("sibling stream removed: %v", key)
					}
				}
			}
			// A restart and metadata refresh keep every file available for selection.
			reloaded, err := newDownloadStore(store.root)
			if err != nil {
				t.Fatal(err)
			}
			refreshed, err := reloaded.upsert(ctx, id, magnet, "Episodes", files)
			if err != nil || !reflect.DeepEqual(refreshed.Files, files) {
				t.Fatalf("refresh changed the torrent file list: %+v, %v", refreshed, err)
			}
			if _, err := m.GetMediaInfo(ctx, magnet, 1); !errors.Is(err, ErrDownloadFileNotFound) {
				t.Fatalf("GetMediaInfo = %v", err)
			}
			if _, err := m.startStream(ctx, magnet, streamKey{InfoHash: id, Index: 1, Audio: -1, Subtitle: -1}); !errors.Is(err, ErrDownloadFileNotFound) {
				t.Fatalf("startStream = %v", err)
			}
			if err := m.DeleteDownloadFile(ctx, id, 1); err != nil {
				t.Fatalf("repeated deletion = %v", err)
			}
		})
	}
}

func TestDeleteDownloadFileCancelsPreparationAndKeepsCatalog(t *testing.T) {
	root := t.TempDir()
	store, err := newDownloadStore(filepath.Join(root, "downloads"))
	if err != nil {
		t.Fatal(err)
	}
	client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	id := strings.Repeat("b", 40)
	magnet := "magnet:?xt=urn:btih:" + id
	files := []FileInfo{{Index: 0, Name: "one.mkv", Size: 10}, {Index: 4, Name: "two.mkv", Size: 20}}
	if _, err := store.upsert(t.Context(), id, magnet, "", files); err != nil {
		t.Fatal(err)
	}
	if _, err := store.beginPreparation(t.Context(), id, 0); err != nil {
		t.Fatal(err)
	}
	m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: filepath.Join(root, "hls")}, active: make(map[streamKey]*streamInfo)}
	payload := filepath.Join(store.downloadDir(id), "one.mkv")
	if err := os.WriteFile(payload, []byte("partial video"), 0644); err != nil {
		t.Fatal(err)
	}
	m.launchPreparation(magnet, id, 0)
	key := streamKey{InfoHash: id, Index: 0, Audio: -1, Subtitle: -1}
	m.mu.Lock()
	job := m.active[key]
	m.mu.Unlock()
	if job == nil {
		t.Fatal("preparation did not start")
	}
	t.Cleanup(func() { _ = m.cleanup(context.Background(), key) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := m.DeleteDownloadFile(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.runDone:
	default:
		t.Fatal("preparation still running")
	}
	downloads, err := m.ListDownloads(ctx, false)
	if err != nil || len(downloads) != 1 || !reflect.DeepEqual(downloads[0].Files, files) {
		t.Fatalf("downloads = %+v, %v", downloads, err)
	}
	if _, err := os.Stat(payload); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted preparation left its payload on disk: %v", err)
	}
	if err := m.DeleteDownloadFile(ctx, id, 4); err != nil {
		t.Fatal(err)
	}
	downloads, err = m.ListDownloads(ctx, false)
	if err != nil || len(downloads) != 1 || !reflect.DeepEqual(downloads[0].Files, files) {
		t.Fatalf("clearing data changed the catalog: %+v, %v", downloads, err)
	}
}

func TestDeleteDownloadFileReportsDiskCleanupErrorsAndCanRetry(t *testing.T) {
	for _, blocked := range []string{"hls", "payload"} {
		t.Run(blocked, func(t *testing.T) {
			ctx := t.Context()
			store, err := newDownloadStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			id := strings.Repeat("d", 40)
			files := []FileInfo{{Index: 0, Name: "one.mkv", Size: 1 << 20}}
			if _, err := store.upsert(ctx, id, "magnet:?xt=urn:btih:"+id, "", files); err != nil {
				t.Fatal(err)
			}
			if err := store.finishPreparation(ctx, id, 0, time.Now()); err != nil {
				t.Fatal(err)
			}
			m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}}
			paths := (streamKey{InfoHash: id, Index: 0, Audio: -1, Subtitle: -1}).paths(m.cfg.HLSPath)
			if err := resetStreamOutput(paths); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(paths.masterPlaylist, []byte("#EXTM3U\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := markStreamOutputReady(paths); err != nil {
				t.Fatal(err)
			}
			payloadDir := filepath.Join(store.downloadDir(id), "source")
			if err := os.Mkdir(payloadDir, 0755); err != nil {
				t.Fatal(err)
			}
			payload := filepath.Join(payloadDir, "one.mkv")
			segment := filepath.Join(paths.outDir, "segment.ts")
			for _, path := range []string{payload, segment} {
				if err := os.WriteFile(path, []byte(strings.Repeat("video", 1<<18)), 0644); err != nil {
					t.Fatal(err)
				}
			}
			before, err := m.ListDownloads(ctx, true)
			if err != nil || len(before) != 1 || before[0].DiskSize == 0 {
				t.Fatalf("initial disk usage = %+v, %v", before, err)
			}
			blockedDir, retainedFile := payloadDir, payload
			if blocked == "hls" {
				blockedDir, retainedFile = paths.outDir, segment
			}
			t.Cleanup(func() { _ = os.Chmod(blockedDir, 0755) })
			if err := os.Chmod(blockedDir, 0500); err != nil {
				t.Fatal(err)
			}
			probe, err := os.Create(filepath.Join(blockedDir, "permission-probe"))
			if err == nil {
				probe.Close()
				t.Skip("filesystem permits writes despite directory permissions")
			}
			if !errors.Is(err, os.ErrPermission) {
				t.Fatal(err)
			}
			if err := m.DeleteDownloadFile(ctx, id, 0); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("DeleteDownloadFile = %v; want disk permission error", err)
			}
			if _, err := os.Stat(retainedFile); err != nil {
				t.Fatalf("failed cleanup did not retain the blocked file: %v", err)
			}
			// Reload the persisted catalog so retry does not depend on browser or
			// process memory, even after the HLS output was already removed.
			m.downloads, err = newDownloadStore(store.root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.downloads.upsert(ctx, id, "magnet:?xt=urn:btih:"+id, "", files); err != nil {
				t.Fatal(err)
			}
			failed, err := m.ListDownloads(ctx, true)
			if err != nil || len(failed) != 1 || !reflect.DeepEqual(failed[0].CleanupFailedFileIndices, []int{0}) || failed[0].DiskSize == 0 {
				t.Fatalf("failed cleanup is not retryable after restart: %+v, %v", failed, err)
			}
			if err := os.Chmod(blockedDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := m.DeleteDownloadFile(ctx, id, 0); err != nil {
				t.Fatalf("retry after fixing permissions: %v", err)
			}
			for _, path := range []string{payloadDir, paths.outDir} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("media remains on disk at %s: %v", path, err)
				}
			}
			after, err := m.ListDownloads(ctx, true)
			if err != nil || len(after) != 1 || after[0].DiskSize != 0 || len(after[0].CleanupFailedFileIndices) != 0 || !reflect.DeepEqual(after[0].Files, files) {
				t.Fatalf("cleared download = %+v, %v; want zero media bytes and retained catalog", after, err)
			}
		})
	}
}

func TestDeleteDownloadFileRetainsExpiryOnlyForReadySiblings(t *testing.T) {
	for _, siblingState := range []string{"unprepared", "partial", "ready"} {
		t.Run(siblingState, func(t *testing.T) {
			ctx := t.Context()
			store, err := newDownloadStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			id := strings.Repeat("e", 40)
			files := []FileInfo{{Index: 0, Name: "a.mkv"}, {Index: 1, Name: "b.mkv"}, {Index: 2, Name: "c.mkv"}}
			if _, err := store.upsert(ctx, id, "magnet:?xt=urn:btih:"+id, "", files); err != nil {
				t.Fatal(err)
			}
			// An elapsed deadline lets the real expiry cleanup run without a clock hook.
			completedAt := time.Now().UTC().Add(-downloadDefaultTTL - time.Minute)
			if err := store.finishPreparation(ctx, id, 0, completedAt); err != nil {
				t.Fatal(err)
			}
			m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}, active: make(map[streamKey]*streamInfo)}
			for _, index := range []int{0, 1} {
				if index == 1 && siblingState == "unprepared" {
					continue
				}
				paths := (streamKey{InfoHash: id, Index: index, Audio: -1, Subtitle: -1}).paths(m.cfg.HLSPath)
				if err := resetStreamOutput(paths); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(paths.masterPlaylist, []byte("#EXTM3U\n"), 0644); err != nil {
					t.Fatal(err)
				}
				if index == 0 || siblingState == "ready" {
					if err := markStreamOutputReady(paths); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := m.DeleteDownloadFile(ctx, id, 0); err != nil {
				t.Fatal(err)
			}
			downloads, err := m.ListDownloads(ctx, false)
			if err != nil || len(downloads) != 1 || !reflect.DeepEqual(downloads[0].Files, files) {
				t.Fatalf("remaining downloads = %+v, %v", downloads, err)
			}
			if siblingState == "ready" {
				if !downloads[0].ExpiresAt.Equal(completedAt.Add(downloadDefaultTTL)) {
					t.Fatalf("changed ready sibling expiry: %+v", downloads[0])
				}
			} else if !downloads[0].ExpiresAt.IsZero() || downloads[0].Status != DownloadStatusAwaitingSelection {
				t.Errorf("unprepared siblings inherited deleted video's expiry: %+v", downloads[0])
			}
			m.cleanupExpiredDownloads(ctx)
			downloads, err = m.ListDownloads(ctx, false)
			if err != nil {
				t.Fatal(err)
			}
			if siblingState == "ready" {
				if len(downloads) != 0 {
					t.Fatalf("expired ready sibling was not cleaned up: %+v", downloads)
				}
			} else if len(downloads) != 1 || !reflect.DeepEqual(downloads[0].Files, files) {
				t.Fatalf("expiry cleanup removed unprepared siblings: %+v", downloads)
			}
		})
	}
}

func TestDeleteDownloadFileRestoresReadySiblingExpiryAfterCancellingPreparation(t *testing.T) {
	for _, deletedIndex := range []int{0, 2} {
		t.Run(strconv.Itoa(deletedIndex), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store, err := newDownloadStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			id := strings.Repeat("d", 40)
			magnet := "magnet:?xt=urn:btih:" + id
			files := []FileInfo{{Index: 0, Name: "preparing.mkv"}, {Index: 1, Name: "ready.mkv"}, {Index: 2, Name: "unprepared.mkv"}}
			if _, err := store.upsert(ctx, id, magnet, "", files); err != nil {
				t.Fatal(err)
			}
			if err := store.finishPreparation(ctx, id, 1, time.Now()); err != nil {
				t.Fatal(err)
			}
			m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}, active: make(map[streamKey]*streamInfo)}
			paths := (streamKey{InfoHash: id, Index: 1, Audio: -1, Subtitle: -1}).paths(m.cfg.HLSPath)
			if err := resetStreamOutput(paths); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(paths.masterPlaylist, []byte("#EXTM3U\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := markStreamOutputReady(paths); err != nil {
				t.Fatal(err)
			}
			if err := m.StartHLSPreparation(ctx, magnet, 0); err != nil {
				t.Fatal(err)
			}
			defer m.cleanup(context.Background(), streamKey{InfoHash: id, Index: 0, Audio: -1, Subtitle: -1})
			beforeDeletion := time.Now().UTC()
			if err := m.DeleteDownloadFile(ctx, id, deletedIndex); err != nil {
				t.Fatal(err)
			}
			afterDeletion := time.Now().UTC()
			downloads, err := m.ListDownloads(ctx, false)
			if err != nil || len(downloads) != 1 {
				t.Fatalf("downloads = %+v, %v", downloads, err)
			}
			if ready, err := streamOutputReady(paths); err != nil || !ready {
				t.Fatalf("ready sibling output = %v, %v", ready, err)
			}
			got := downloads[0]
			if deletedIndex == 0 {
				if got.Status != DownloadStatusAwaitingSelection || got.SelectedFileIndex != nil ||
					got.ExpiresAt.Before(beforeDeletion.Add(downloadDefaultTTL)) || got.ExpiresAt.After(afterDeletion.Add(downloadDefaultTTL)) {
					t.Errorf("cancelled preparation did not restore ready sibling retention: %+v", got)
				}
			} else if got.Status != DownloadStatusPreparing || got.SelectedFileIndex == nil || *got.SelectedFileIndex != 0 || !got.ExpiresAt.IsZero() {
				t.Errorf("deleting another file changed ongoing preparation: %+v", got)
			}
			expired, err := store.expiredIDs(ctx, afterDeletion.Add(2*downloadDefaultTTL))
			if err != nil {
				t.Fatal(err)
			}
			if deletedIndex == 0 && (len(expired) != 1 || expired[0] != id) {
				t.Fatalf("ready sibling is not scheduled for expiry: %v", expired)
			}
			if deletedIndex != 0 && len(expired) != 0 {
				t.Fatalf("ongoing preparation is scheduled for expiry: %v", expired)
			}
		})
	}
}

func TestGetTorrentFilesReturnsMetadataWriteError(t *testing.T) {
	ctx := t.Context()
	store, err := newDownloadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	infoBytes, err := bencode.Marshal(metainfo.Info{Name: "pack", Files: []metainfo.FileInfo{
		{Length: 1, Path: []string{"a.mkv"}}, {Length: 1, Path: []string{"b.mkv"}},
	}, PieceLength: 2, Pieces: make([]byte, 20)})
	if err != nil {
		t.Fatal(err)
	}
	meta := metainfo.MetaInfo{InfoBytes: infoBytes}
	id := meta.HashInfoBytes().HexString()
	magnet := "magnet:?xt=urn:btih:" + id
	if _, _, err := client.AddTorrentSpec(torrentlib.TorrentSpecFromMetaInfo(&meta)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.upsert(ctx, id, magnet, "", []FileInfo{{Index: 0, Name: "a.mkv"}, {Index: 1, Name: "b.mkv"}}); err != nil {
		t.Fatal(err)
	}
	m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}, active: make(map[streamKey]*streamInfo)}
	// Keep the metadata torrent available through deletion and the failing refresh.
	source, _, err := m.retainTorrent(ctx, magnet)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		m.releaseTorrent(id, source)
		if err := waitForDone(ctx, m.cleanupTransientPayload(id, nil)); err != nil {
			t.Error(err)
		}
	}()
	if err := m.DeleteDownloadFile(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	// Fail the atomic write without changing the persisted cleared-data marker.
	if err := os.Mkdir(store.metadataPath(id)+".tmp", 0755); err != nil {
		t.Fatal(err)
	}
	files, err := m.GetTorrentFiles(ctx, magnet)
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Path != store.metadataPath(id)+".tmp" || files != nil {
		t.Fatalf("GetTorrentFiles() = %+v, %v; want metadata write error and no files", files, err)
	}
}

func TestDeleteDownloadFileDefersPayloadCleanupWhileInUse(t *testing.T) {
	for _, holder := range []string{"probe", "queued sibling", "preparing sibling"} {
		t.Run(holder, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store, err := newDownloadStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			id := strings.Repeat("c", 40)
			magnet := "magnet:?xt=urn:btih:" + id
			if _, err := store.upsert(ctx, id, magnet, "", []FileInfo{{Index: 0, Name: "one.mkv"}, {Index: 1, Name: "two.mkv"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.beginPreparation(ctx, id, 0); err != nil {
				t.Fatal(err)
			}
			payload := filepath.Join(store.downloadDir(id), "one.mkv")
			if err := os.WriteFile(payload, []byte("partial video"), 0644); err != nil {
				t.Fatal(err)
			}
			m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}, active: make(map[streamKey]*streamInfo)}
			source, _, err := m.retainTorrent(ctx, magnet)
			if err != nil {
				t.Fatal(err)
			}
			key := streamKey{InfoHash: id, Index: 0, Audio: -1, Subtitle: -1}
			m.active[key] = &streamInfo{torrent: source, paths: key.paths(m.cfg.HLSPath)}
			siblingKey := streamKey{InfoHash: id, Index: 1, Audio: -1, Subtitle: -1}
			if holder == "queued sibling" {
				m.active[siblingKey] = &streamInfo{paths: siblingKey.paths(m.cfg.HLSPath)}
			} else {
				if _, _, err := m.retainTorrent(ctx, magnet); err != nil {
					t.Fatal(err)
				}
				if holder == "preparing sibling" {
					if _, err := store.beginPreparation(ctx, id, 1); err != nil {
						t.Fatal(err)
					}
					m.active[siblingKey] = &streamInfo{torrent: source, paths: siblingKey.paths(m.cfg.HLSPath)}
				}
			}
			if err := m.DeleteDownloadFile(ctx, id, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(payload); err != nil {
				t.Fatalf("removed in-use payload: %v", err)
			}
			if _, exists := client.Torrent(metainfo.NewHashFromHex(id)); !exists {
				t.Fatal("dropped in-use torrent")
			}
			downloads, err := m.ListDownloads(ctx, false)
			if err != nil || len(downloads) != 1 || len(downloads[0].Files) != 2 {
				t.Fatalf("downloads=%v, %v", downloads, err)
			}
			if holder == "preparing sibling" {
				if downloads[0].Status != DownloadStatusPreparing || downloads[0].SelectedFileIndex == nil || *downloads[0].SelectedFileIndex != 1 {
					t.Fatalf("sibling preparation changed: %+v", downloads[0])
				}
				if err := store.failPreparation(ctx, id, 1, errors.New("stopped")); err != nil {
					t.Fatal(err)
				}
				if err := m.cleanup(ctx, siblingKey); err != nil {
					t.Fatal(err)
				}
			} else {
				if holder == "queued sibling" {
					if _, _, err := m.retainTorrent(ctx, magnet); err != nil {
						t.Fatal(err)
					}
					m.mu.Lock()
					delete(m.active, siblingKey)
					m.mu.Unlock()
				}
				if err := waitForDone(ctx, m.releaseTorrent(id, source)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(payload); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("payload remains after final release: %v", err)
			}
			if _, err := os.Stat(store.metadataPath(id)); err != nil {
				t.Fatalf("download metadata removed: %v", err)
			}
		})
	}
}

func TestGetMediaInfoRejectsFileDeletedWhileWaiting(t *testing.T) {
	for _, waitingFor := range []string{"torrent operation", "metadata"} {
		t.Run(waitingFor, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store, err := newDownloadStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			infoBytes, err := bencode.Marshal(metainfo.Info{Name: "one.mkv", Length: 1, PieceLength: 1, Pieces: make([]byte, 20)})
			if err != nil {
				t.Fatal(err)
			}
			meta := metainfo.MetaInfo{InfoBytes: infoBytes}
			id := meta.HashInfoBytes().HexString()
			magnet := "magnet:?xt=urn:btih:" + id
			if _, err := store.upsert(ctx, id, magnet, "", []FileInfo{{Index: 0, Name: "one.mkv"}, {Index: 1, Name: "two.mkv"}}); err != nil {
				t.Fatal(err)
			}
			sources, err := newRangeServer()
			if err != nil {
				t.Fatal(err)
			}
			defer sources.srv.Close()
			m := &Manager{sources: sources, client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}, active: make(map[streamKey]*streamInfo), events: newDownloadEventBroadcaster()}
			var operation chan struct{}
			if waitingFor == "torrent operation" {
				operation, err = m.reserveTorrentOperation(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				defer m.finishTorrentOperation(id, operation)
			}
			observed := &doneObservedContext{Context: ctx, requested: make(chan struct{})}
			result := make(chan error, 1)
			go func() { _, err := m.GetMediaInfo(observed, magnet, 0); result <- err }()
			select {
			case <-observed.requested:
			case <-ctx.Done():
				t.Fatal("media request did not wait")
			}
			events := m.SubscribeDownloadEvents(ctx)
			deleted := make(chan error, 1)
			go func() { deleted <- m.DeleteDownloadFile(ctx, id, 0) }()
			// The catalog notification occurs after persisting the cleared-data marker. Cleanup
			// may still be waiting for the same torrent operation as the media request.
			select {
			case <-events:
			case <-ctx.Done():
				t.Fatal("deletion did not update metadata")
			}
			if waitingFor == "torrent operation" {
				m.finishTorrentOperation(id, operation)
			}
			select {
			case err := <-deleted:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("deletion did not finish")
			}
			if waitingFor == "metadata" {
				if _, _, err := client.AddTorrentSpec(torrentlib.TorrentSpecFromMetaInfo(&meta)); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-result:
				if !errors.Is(err, ErrDownloadFileNotFound) {
					t.Fatalf("GetMediaInfo()=%v, want deleted file error", err)
				}
			case <-ctx.Done():
				t.Fatal("GetMediaInfo continued waiting after deletion")
			}
			m.mu.Lock()
			refs := m.torrents[id]
			m.mu.Unlock()
			if refs != 0 {
				t.Fatalf("deleted file retained torrent: %d", refs)
			}
			if err := waitForDone(ctx, m.cleanupTransientPayload(id, nil)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDeletionCancelsMetadataRequestsOnlyForRemovedFiles(t *testing.T) {
	for _, scenario := range []string{"remaining file", "sibling request", "whole download"} {
		t.Run(scenario, func(t *testing.T) {
			store, err := newDownloadStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			id := strings.Repeat("f", 40)
			magnet := "magnet:?xt=urn:btih:" + id
			files := []FileInfo{{Index: 0, Name: "one.mkv"}, {Index: 1, Name: "two.mkv"}}
			if _, err := store.upsert(ctx, id, magnet, "", files); err != nil {
				t.Fatal(err)
			}
			m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}, active: make(map[streamKey]*streamInfo)}
			indices := []int{0, 0}
			if scenario != "remaining file" {
				indices = append(indices, 1)
			}
			results := make([]chan error, len(indices))
			for i, index := range indices {
				results[i] = make(chan error, 1)
				go func() {
					_, err := m.GetMediaInfo(ctx, magnet, index)
					results[i] <- err
					close(results[i])
				}()
			}
			defer func() {
				cancel()
				for _, result := range results {
					<-result
				}
				_ = waitForDone(context.Background(), m.cleanupTransientPayload(id, nil))
			}()
			// No peers supply metadata. Wait until every request owns a torrent
			// reference, so deletion must interrupt a real metadata wait.
			for {
				m.mu.Lock()
				refs := m.torrents[id]
				m.mu.Unlock()
				if refs == len(indices) {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("media requests did not retain their torrent")
				case <-time.After(time.Millisecond):
				}
			}
			if err := m.DeleteDownloadFile(ctx, id, 0); err != nil {
				t.Fatal(err)
			}
			m.mu.Lock()
			refs := m.torrents[id]
			m.mu.Unlock()
			if refs != len(indices)-2 {
				t.Fatalf("deletion left %d references, want only %d sibling references", refs, len(indices)-2)
			}
			for _, result := range results[:2] {
				select {
				case err := <-result:
					if !errors.Is(err, ErrDownloadFileNotFound) {
						t.Fatalf("removed file's metadata request = %v", err)
					}
				case <-ctx.Done():
					t.Fatal("removed file's metadata request kept waiting")
				}
			}
			if len(results) == 3 {
				select {
				case err := <-results[2]:
					t.Fatalf("sibling's metadata wait was interrupted: %v", err)
				default:
				}
			}
			if scenario == "whole download" {
				err = m.DeleteDownload(ctx, id)
			} else {
				err = m.DeleteDownloadFile(ctx, id, 1)
			}
			if err != nil {
				t.Fatalf("deleting remaining download = %v", err)
			}
			if len(results) == 3 {
				select {
				case err := <-results[2]:
					if !errors.Is(err, ErrDownloadFileNotFound) {
						t.Fatalf("last file's metadata request = %v", err)
					}
				case <-ctx.Done():
					t.Fatal("last file's metadata request kept waiting")
				}
			}
			downloads, err := m.ListDownloads(ctx, false)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "whole download" {
				if len(downloads) != 0 {
					t.Fatalf("downloads remain after deletion: %+v", downloads)
				}
			} else if len(downloads) != 1 || !reflect.DeepEqual(downloads[0].Files, files) {
				t.Fatalf("clearing data changed the catalog: %+v", downloads)
			}
			if ctx.Err() != nil {
				t.Fatalf("deletion needed request cancellation: %v", ctx.Err())
			}
		})
	}
}

func TestClearedSingleVideoStaysSelectableAndOnlyRestartsExplicitly(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, err := newDownloadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	infoBytes, err := bencode.Marshal(metainfo.Info{Name: "one.mkv", Length: 1, PieceLength: 1, Pieces: make([]byte, 20)})
	if err != nil {
		t.Fatal(err)
	}
	meta := metainfo.MetaInfo{InfoBytes: infoBytes}
	id := meta.HashInfoBytes().HexString()
	magnet := "magnet:?xt=urn:btih:" + id
	files := []FileInfo{{Index: 0, Name: "one.mkv", Size: 1}}
	if _, err := store.upsert(ctx, id, magnet, "", files); err != nil {
		t.Fatal(err)
	}
	if err := store.finishPreparation(ctx, id, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}, active: make(map[streamKey]*streamInfo)}
	key := streamKey{InfoHash: id, Index: 0, Audio: -1, Subtitle: -1}
	paths := key.paths(m.cfg.HLSPath)
	if err := resetStreamOutput(paths); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.masterPlaylist, []byte("#EXTM3U\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := markStreamOutputReady(paths); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteDownloadFile(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.outDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("HLS remains: %v", err)
	}
	// Reopen persisted state just as a new server instance does.
	m.downloads, err = newDownloadStore(store.root)
	if err != nil {
		t.Fatal(err)
	}
	m.resumePreparations()
	if _, _, err := client.AddTorrentSpec(torrentlib.TorrentSpecFromMetaInfo(&meta)); err != nil {
		t.Fatal(err)
	}
	refreshed, err := m.GetTorrentFiles(ctx, magnet)
	if err != nil || !reflect.DeepEqual(refreshed, files) {
		t.Fatalf("refreshed catalog = %+v, %v", refreshed, err)
	}
	if err := waitForDone(ctx, m.cleanupTransientPayload(id, nil)); err != nil {
		t.Fatal(err)
	}
	downloads, err := m.ListDownloads(ctx, false)
	if err != nil || len(downloads) != 1 || !reflect.DeepEqual(downloads[0].Files, files) || downloads[0].Status != DownloadStatusAwaitingSelection || len(downloads[0].PreparedFileIndices) != 0 || !downloads[0].ExpiresAt.IsZero() {
		t.Fatalf("cleared single-video download = %+v, %v", downloads, err)
	}
	m.mu.Lock()
	active := m.active[key]
	m.mu.Unlock()
	if active != nil {
		t.Fatal("restart or metadata refresh started a cleared video")
	}
	defer m.cleanup(context.Background(), key)
	if err := m.StartHLSPreparation(ctx, magnet, 0); err != nil {
		t.Fatalf("explicit selection failed: %v", err)
	}
	if err := m.downloads.checkFileDeleted(ctx, id, 0); err != nil {
		t.Fatalf("explicit selection still blocked: %v", err)
	}
	downloads, err = m.ListDownloads(ctx, false)
	if err != nil || len(downloads) != 1 || downloads[0].Status != DownloadStatusPreparing || downloads[0].SelectedFileIndex == nil || *downloads[0].SelectedFileIndex != 0 {
		t.Fatalf("explicit selection did not start preparation: %+v, %v", downloads, err)
	}
}

func TestRestartRestoresFilesHiddenByOlderVersions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, err := newDownloadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	infoBytes, err := bencode.Marshal(metainfo.Info{Name: "pack", Files: []metainfo.FileInfo{{Length: 1, Path: []string{"one.mkv"}}, {Length: 1, Path: []string{"two.mkv"}}}, PieceLength: 2, Pieces: make([]byte, 20)})
	if err != nil {
		t.Fatal(err)
	}
	meta := metainfo.MetaInfo{InfoBytes: infoBytes}
	id := meta.HashInfoBytes().HexString()
	magnet := "magnet:?xt=urn:btih:" + id
	files := []FileInfo{{Index: 0, Name: "one.mkv", Size: 1}, {Index: 1, Name: "two.mkv", Size: 1}}
	legacy, err := store.upsert(ctx, id, magnet, "pack", files)
	if err != nil {
		t.Fatal(err)
	}
	legacy.Files = files[1:]
	legacy.Size = 1
	legacy.DeletedFileIndices = []int{0}
	if err := store.writeLockedForTest(legacy); err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.AddTorrentSpec(torrentlib.TorrentSpecFromMetaInfo(&meta)); err != nil {
		t.Fatal(err)
	}
	m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}, active: make(map[streamKey]*streamInfo), events: newDownloadEventBroadcaster()}
	events := m.SubscribeDownloadEvents(ctx)
	m.resumePreparations()
	select {
	case <-events:
	case <-ctx.Done():
		t.Fatal("old file list was not refreshed")
	}
	downloads, err := m.ListDownloads(ctx, false)
	if err != nil || len(downloads) != 1 || !reflect.DeepEqual(downloads[0].Files, files) || !reflect.DeepEqual(downloads[0].DeletedFileIndices, []int{0}) || len(downloads[0].CleanupFailedFileIndices) != 0 {
		t.Fatalf("restored catalog = %+v, %v", downloads, err)
	}
	for {
		m.mu.Lock()
		refs, active := m.torrents[id], len(m.active)
		m.mu.Unlock()
		if active != 0 {
			t.Fatal("restoring the file list started a download")
		}
		if refs == 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("metadata refresh did not release its source")
		case <-time.After(time.Millisecond):
		}
	}
	if err := waitForDone(ctx, m.cleanupTransientPayload(id, nil)); err != nil {
		t.Fatal(err)
	}
}

func TestMetadataRefreshDoesNotRestartAFileClearedWhileItWaited(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, err := newDownloadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	infoBytes, err := bencode.Marshal(metainfo.Info{Name: "one.mkv", Length: 1, PieceLength: 1, Pieces: make([]byte, 20)})
	if err != nil {
		t.Fatal(err)
	}
	meta := metainfo.MetaInfo{InfoBytes: infoBytes}
	id := meta.HashInfoBytes().HexString()
	magnet := "magnet:?xt=urn:btih:" + id
	if _, _, err := client.AddTorrentSpec(torrentlib.TorrentSpecFromMetaInfo(&meta)); err != nil {
		t.Fatal(err)
	}
	m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}, active: make(map[streamKey]*streamInfo), events: newDownloadEventBroadcaster()}
	operationDone, err := m.reservePreparationOperation(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer m.finishPreparationOperation(id, operationDone)
	defer m.cleanup(context.Background(), streamKey{InfoHash: id, Index: 0, Audio: -1, Subtitle: -1})
	events := m.SubscribeDownloadEvents(ctx)
	refreshed := make(chan error, 1)
	go func() {
		_, err := m.GetTorrentFiles(ctx, magnet)
		refreshed <- err
	}()
	select {
	case <-events:
	case <-ctx.Done():
		t.Fatal("metadata refresh did not reach automatic preparation")
	}
	// Commit a clear while the refresh still holds the older catalog snapshot.
	if err := store.deleteFile(ctx, id, 0, m.cfg.HLSPath); err != nil {
		t.Fatal(err)
	}
	m.finishPreparationOperation(id, operationDone)
	select {
	case err := <-refreshed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("metadata refresh did not finish")
	}
	downloads, err := m.ListDownloads(ctx, false)
	if err != nil || len(downloads) != 1 || downloads[0].Status != DownloadStatusAwaitingSelection || downloads[0].SelectedFileIndex != nil || !reflect.DeepEqual(downloads[0].DeletedFileIndices, []int{0}) {
		t.Fatalf("stale automatic start undid clearing: %+v, %v", downloads, err)
	}
	if err := waitForDone(ctx, m.cleanupTransientPayload(id, nil)); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyCatalogRefreshDoesNotBlockDownloadDeletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, err := newDownloadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client, err := torrentlib.NewClient(torrentlib.TestingConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	id := strings.Repeat("e", 40)
	legacy, err := store.upsert(ctx, id, "magnet:?xt=urn:btih:"+id, "", []FileInfo{{Index: 1, Name: "two.mkv"}})
	if err != nil {
		t.Fatal(err)
	}
	legacy.DeletedFileIndices = []int{0}
	if err := store.writeLockedForTest(legacy); err != nil {
		t.Fatal(err)
	}
	m := &Manager{client: client, downloads: store, cfg: config.Config{HLSPath: t.TempDir()}, active: make(map[streamKey]*streamInfo)}
	m.resumePreparations()
	for {
		m.mu.Lock()
		refs := m.torrents[id]
		m.mu.Unlock()
		if refs == 1 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("catalog refresh did not retain the torrent")
		case <-time.After(time.Millisecond):
		}
	}
	if err := m.DeleteDownload(ctx, id); err != nil {
		t.Fatalf("metadata refresh blocked deletion: %v", err)
	}
	downloads, err := m.ListDownloads(ctx, false)
	if err != nil || len(downloads) != 0 {
		t.Fatalf("deleted download was restored: %+v, %v", downloads, err)
	}
	m.mu.Lock()
	refs, requests := m.torrents[id], len(m.mediaRequests)
	m.mu.Unlock()
	if refs != 0 || requests != 0 {
		t.Fatalf("metadata refresh left references=%d requests=%d", refs, requests)
	}
}
