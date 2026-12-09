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
			m := &Manager{downloads: store, cfg: config.Config{HLSPath: filepath.Join(root, "hls")}, active: make(map[streamKey]*streamInfo), events: newDownloadEventBroadcaster()}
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
			if !reflect.DeepEqual(got.Files, files[1:]) || got.Size != 20 {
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
			// A new store and a metadata refresh must both remember the deletion.
			reloaded, err := newDownloadStore(store.root)
			if err != nil {
				t.Fatal(err)
			}
			refreshed, err := reloaded.upsert(ctx, id, magnet, "Episodes", files)
			if err != nil || !reflect.DeepEqual(refreshed.Files, files[1:]) {
				t.Fatalf("refresh restored deleted file: %+v, %v", refreshed, err)
			}
			if _, err := m.GetMediaInfo(ctx, magnet, 1); !errors.Is(err, ErrDownloadFileNotFound) {
				t.Fatalf("GetMediaInfo = %v", err)
			}
			if _, err := m.startStream(ctx, magnet, streamKey{InfoHash: id, Index: 1, Audio: -1, Subtitle: -1}); !errors.Is(err, ErrDownloadFileNotFound) {
				t.Fatalf("startStream = %v", err)
			}
			if err := m.DeleteDownloadFile(ctx, id, 1); !errors.Is(err, ErrDownloadFileNotFound) {
				t.Fatalf("repeated deletion = %v", err)
			}
		})
	}
}

func TestDeleteDownloadFileCancelsPreparationAndDeletesLastFile(t *testing.T) {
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
	if err != nil || len(downloads) != 1 || len(downloads[0].Files) != 1 || downloads[0].Files[0].Index != 4 {
		t.Fatalf("downloads = %+v, %v", downloads, err)
	}
	if err := m.DeleteDownloadFile(ctx, id, 4); err != nil {
		t.Fatal(err)
	}
	downloads, err = m.ListDownloads(ctx, false)
	if err != nil || len(downloads) != 0 {
		t.Fatalf("last file left empty download: %+v, %v", downloads, err)
	}
}
