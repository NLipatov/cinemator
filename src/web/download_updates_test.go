package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cinemator/torrent"
)

type downloadUpdateTestManager struct {
	fakeTorrentManager
	mu        sync.Mutex
	downloads []torrent.Download
}

func requestDownloadForTest(t *testing.T, host *httptest.Server, method, path string, cookie *http.Cookie) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, host.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := host.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestDownloadEventsCloseOnLogoutAfterSessionRenewal(t *testing.T) {
	t.Parallel()
	auth, _ := sessionServerForTest(t)
	mgr := &downloadUpdateTestManager{}
	mgr.setDownloads(torrent.Download{ID: "original", Status: torrent.DownloadStatusReady})
	server := &Server{auth: auth, mgr: mgr}
	host := httptest.NewServer(server.handler())
	t.Cleanup(host.Close)

	original := signedSessionCookieForTest("v2", time.Now().Add(time.Hour), "0")
	stream := requestDownloadForTest(t, host, http.MethodGet, "/api/downloads/events?updates=1", original)
	reader := bufio.NewReader(stream.Body)
	if snapshot := readSSEBlock(t, reader); !strings.Contains(snapshot, "original") {
		t.Fatalf("unexpected snapshot: %s", snapshot)
	}
	renewal := stream.Cookies()
	if len(renewal) != 1 {
		t.Fatal("opening the stream did not renew the session")
	}
	if logout := requestDownloadForTest(t, host, http.MethodPost, "/api/auth/logout", renewal[0]); logout.StatusCode != http.StatusNoContent {
		t.Fatalf("logout status = %d, want 204", logout.StatusCode)
	}
	if data, err := reader.ReadString('\n'); data != "" || !errors.Is(err, io.EOF) {
		t.Fatalf("stream did not close on logout: data %q, error %v", data, err)
	}
	for _, revoked := range []*http.Cookie{original, renewal[0]} {
		if resp := requestDownloadForTest(t, host, http.MethodGet, "/api/downloads", revoked); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("catalog status after logout = %d, want 401", resp.StatusCode)
		}
	}
	other, err := auth.createSession(session{expiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if resp := requestDownloadForTest(t, host, http.MethodGet, "/api/downloads", other); resp.StatusCode != http.StatusOK {
		t.Fatalf("unrelated session status = %d, want 200", resp.StatusCode)
	}
}

func TestDownloadEventsRespectSessionExpiry(t *testing.T) {
	for _, tt := range []struct {
		name        string
		renewals    int
		canContinue bool
	}{
		{"expired", maxSessionRenewals, false},
		{"renewed", 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			auth, _ := sessionServerForTest(t)
			notifications := make(chan struct{}, 1)
			mgr := &downloadUpdateTestManager{fakeTorrentManager: fakeTorrentManager{events: notifications}}
			mgr.setDownloads(torrent.Download{ID: "original", Status: torrent.DownloadStatusReady})
			server := &Server{auth: auth, mgr: mgr}
			host := httptest.NewServer(server.handler())
			t.Cleanup(host.Close)

			expires := time.Now().Truncate(time.Second).Add(3 * time.Second)
			cookie, err := auth.createSession(session{expiresAt: expires, renewals: tt.renewals})
			if err != nil {
				t.Fatal(err)
			}
			resp := requestDownloadForTest(t, host, http.MethodGet, "/api/downloads/events?updates=1", cookie)
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("stream response: status %d, cache policy %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
			}
			if tt.canContinue && len(resp.Cookies()) != 1 {
				t.Fatal("opening the stream did not renew the session")
			}
			reader := bufio.NewReader(resp.Body)
			if block := readSSEBlock(t, reader); !strings.Contains(block, "original") {
				t.Fatalf("initial snapshot: %s", block)
			}

			time.Sleep(time.Until(expires) + 50*time.Millisecond)
			mgr.setDownloads(torrent.Download{ID: "added", Status: torrent.DownloadStatusReady})
			notifications <- struct{}{}
			if tt.canContinue {
				if block := readSSEBlock(t, reader); !strings.Contains(block, "added") {
					t.Fatalf("renewed stream did not send the update: %s", block)
				}
			} else {
				data, err := io.ReadAll(reader)
				if len(data) != 0 || err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("expired stream: read %q, err=%v", data, err)
				}
			}
		})
	}
}

func (m *downloadUpdateTestManager) ListDownloads(_ context.Context, includeDiskSize bool) ([]torrent.Download, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	downloads := slices.Clone(m.downloads)
	if !includeDiskSize {
		for i := range downloads {
			downloads[i].DiskSize = 0
		}
	}
	return downloads, nil
}

func (m *downloadUpdateTestManager) setDownloads(downloads ...torrent.Download) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.downloads = downloads
}

func TestDownloadEventsSendSnapshotAndChanges(t *testing.T) {
	notifications := make(chan struct{}, 1)
	mgr := &downloadUpdateTestManager{fakeTorrentManager: fakeTorrentManager{events: notifications}}
	active := torrent.Download{
		ID: "active", Status: torrent.DownloadStatusPreparing, DiskSize: 20,
		Progress: &torrent.PreparationProgress{DownloadedBytes: 20, TotalBytes: 100},
	}
	ready := torrent.Download{ID: "ready", Status: torrent.DownloadStatusReady, DiskSize: 100}
	mgr.setDownloads(ready, active)
	server := Server{mgr: mgr}
	testServer := httptest.NewServer(http.HandlerFunc(server.handleDownloadEvents))
	t.Cleanup(testServer.Close)

	open := func() (*http.Response, *bufio.Reader) {
		t.Helper()
		resp := requestDownloadForTest(t, testServer, http.MethodGet, "?updates=1", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		return resp, bufio.NewReader(resp.Body)
	}
	read := func(reader *bufio.Reader, event string, data any) {
		t.Helper()
		block := readSSEBlock(t, reader)
		header, body, ok := strings.Cut(block, "\ndata: ")
		if !ok || header != "event: "+event || json.Unmarshal([]byte(body), data) != nil {
			t.Fatalf("expected event %q, got %q", event, block)
		}
	}

	resp, reader := open()
	var snapshot []torrent.Download
	read(reader, "snapshot", &snapshot)
	if len(snapshot) != 2 || snapshot[0].ID != "ready" || snapshot[1].Progress == nil ||
		snapshot[1].Progress.DownloadedBytes != 20 {
		t.Fatalf("initial snapshot = %+v", snapshot)
	}

	// No catalog notification is needed for progress to advance.
	active.Progress = &torrent.PreparationProgress{DownloadedBytes: 40, TotalBytes: 100, SampledAt: time.Now()}
	mgr.setDownloads(ready, active)
	var progress downloadUpdate
	read(reader, "update", &progress)
	if sample := progress.Progress["active"]; len(progress.Downloads) != 0 || len(progress.Order) != 0 ||
		len(progress.Removed) != 0 || len(progress.Progress) != 1 || sample == nil || sample.DownloadedBytes != 40 {
		t.Fatalf("progress update = %+v", progress)
	}

	// A lifecycle event carries whole records only for entries that changed.
	active.Status, active.Progress = torrent.DownloadStatusReady, nil
	added := torrent.Download{ID: "added", Status: torrent.DownloadStatusAwaitingSelection}
	mgr.setDownloads(active, added)
	notifications <- struct{}{}
	var changed downloadUpdate
	read(reader, "update", &changed)
	if len(changed.Downloads) != 2 || changed.Downloads[0].Status != torrent.DownloadStatusReady ||
		changed.Downloads[0].DiskSize != 20 || changed.Downloads[0].Progress != nil ||
		!slices.Equal(changed.Removed, []string{"ready"}) || !slices.Equal(changed.Order, []string{"active", "added"}) {
		t.Fatalf("catalog update = %+v", changed)
	}

	resp.Body.Close()
	_, reader = open()
	read(reader, "snapshot", &snapshot)
	if len(snapshot) != 2 || snapshot[0].ID != "active" || snapshot[1].ID != "added" {
		t.Fatalf("reconnected snapshot = %+v", snapshot)
	}
}
