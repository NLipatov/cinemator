package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cinemator/config"
	"cinemator/media"
	"cinemator/torrent"
)

type Server struct {
	mgr         torrentManager
	cfg         config.Config
	auth        *authenticator
	version     string
	thumbnailMu sync.Mutex
	nativeHLS   nativePlaylists
}

func NewServer(cfg config.Config, version string) (*Server, error) {
	auth, err := newAuthenticator(cfg.PasswordHash, cfg.SessionSecret)
	if err != nil {
		return nil, fmt.Errorf("configure authentication: %w", err)
	}
	mgr, err := torrent.NewManager(cfg)
	if err != nil {
		return nil, err
	}
	return &Server{
		mgr:     mgr,
		cfg:     cfg,
		auth:    auth,
		version: version,
	}, nil
}

func (s *Server) Run() error {
	port := s.cfg.HTTPPort
	if port < 0 || port > 65535 {
		return errors.New("invalid port")
	}

	listenPort := fmt.Sprintf(":%d", port)
	log.Printf("Server listening on %s", listenPort)
	return http.ListenAndServe(listenPort, s.handler())
}

func (s *Server) handler() http.Handler {
	clientDir := "web/client/index"
	staticDir := "web/client/static"

	app := http.NewServeMux()
	app.Handle("/", http.FileServer(http.Dir(clientDir)))
	app.Handle("/favicon.ico", http.FileServer(http.Dir(staticDir)))
	app.Handle("/assets/", http.StripPrefix("/assets/", http.FileServer(http.Dir(filepath.Join(staticDir, "assets")))))
	app.HandleFunc("/api/version", s.handleGetVersion)
	app.HandleFunc("/api/auth/logout", s.handleAuthLogout)
	app.HandleFunc("/api/torrent/files", s.handleGetTorrentFiles)
	app.HandleFunc("/api/media/info", s.handleGetMediaInfo)
	app.HandleFunc("/api/downloads", s.handleListDownloads)
	app.HandleFunc("/api/downloads/events", s.handleDownloadEvents)
	app.HandleFunc("/api/downloads/", s.handleDownloadAction)
	app.HandleFunc("/api/hls/prepare", s.handlePrepareHlsStream)
	app.Handle("/api/hls/", http.StripPrefix("/api/hls/", http.HandlerFunc(s.handleGetHlsChunk)))

	root := http.NewServeMux()
	root.Handle("/favicon.ico", http.FileServer(http.Dir(staticDir)))
	root.Handle("/index.css", http.FileServer(http.Dir(clientDir)))
	root.Handle("/login.js", http.FileServer(http.Dir(clientDir)))
	root.Handle("/theme.js", http.FileServer(http.Dir(clientDir)))
	root.Handle("/i18n.js", http.FileServer(http.Dir(clientDir)))
	root.Handle("/locales/", http.FileServer(http.Dir(clientDir)))
	root.Handle("/sign-in-approval.js", http.FileServer(http.Dir(clientDir)))
	root.HandleFunc("/login", s.handleLoginPage)
	root.HandleFunc("GET /sign-in-approvals/{approvalToken}", s.handleSignInApprovalPage)
	root.HandleFunc("/api/auth/status", s.handleAuthStatus)
	root.HandleFunc("/api/auth/login", s.handleAuthLogin)
	root.HandleFunc("POST /api/auth/sign-in-requests", s.handleStartSignInRequest)
	root.HandleFunc("GET /api/auth/sign-in-requests/{deviceToken}/qr", s.handleSignInRequestQRCode)
	root.HandleFunc("POST /api/auth/sign-in-requests/{deviceToken}/session", s.handleSignInRequestSession)
	root.HandleFunc("GET /api/auth/sign-in-approvals/{approvalToken}", s.handleSignInApproval)
	root.HandleFunc("POST /api/auth/sign-in-approvals/{approvalToken}", s.handleApproveSignInRequest)
	root.Handle("/", s.requireAuthentication(app))
	return root
}

func (s *Server) handleGetVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, struct {
		Version string `json:"version"`
	}{Version: s.version})
}

func (s *Server) handleGetTorrentFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	magnet := r.URL.Query().Get("magnet")
	if magnet == "" {
		http.Error(w, "magnet required", 400)
		return
	}
	files, err := s.mgr.GetTorrentFiles(r.Context(), magnet)
	if err != nil {
		writeAPIError(w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(files)
}

func (s *Server) handleGetMediaInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	magnet, fileIndex, err := parseMagnetAndFile(r)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	info, err := s.mgr.GetMediaInfo(r.Context(), magnet, fileIndex)
	if err != nil {
		writeAPIError(w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}

func (s *Server) handleListDownloads(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	downloads, err := s.mgr.ListDownloads(r.Context(), r.URL.Query().Get("progress") != "1")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, downloads)
}

func (s *Server) handleDownloadEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	ctx := r.Context()
	if deadline, ok := ctx.Deadline(); ok {
		_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	}
	if ctx.Err() != nil {
		return
	}
	events := s.mgr.SubscribeDownloadEvents(ctx)
	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	if header.Get("Cache-Control") == "" {
		header.Set("Cache-Control", "no-cache")
	}
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")

	updates := r.URL.Query().Get("updates") == "1"
	send := func(event string, value any) bool {
		if ctx.Err() != nil || writeSSEEvent(w, event, value) != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	var downloads []torrent.Download
	heartbeat := ""
	if updates {
		var err error
		downloads, err = s.mgr.ListDownloads(ctx, true)
		if err != nil {
			if ctx.Err() == nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		if downloads == nil {
			downloads = []torrent.Download{}
		}
		if !send("snapshot", downloads) {
			return
		}
		// EventSource does not expose comment frames to the client watchdog.
		heartbeat = "heartbeat"
	} else if !send("changed", struct{}{}) {
		return
	}
	lastDiskSizeRead := time.Now()

	keepAlive := time.NewTicker(25 * time.Second)
	defer keepAlive.Stop()
	var refreshTimer *time.Timer
	var refreshTick <-chan time.Time
	if updates {
		refreshTimer = time.NewTimer(downloadProgressInterval)
		defer refreshTimer.Stop()
		refreshTick = scheduleDownloadUpdate(refreshTimer, downloads)
	}

	for {
		includeDiskSize := true
		select {
		case <-r.Context().Done():
			return
		case _, ok := <-events:
			if !ok || ctx.Err() != nil {
				return
			}
			if !updates {
				if !send("changed", struct{}{}) {
					return
				}
				continue
			}
		case <-refreshTick:
			includeDiskSize = time.Since(lastDiskSizeRead) >= 30*time.Second
		case <-keepAlive.C:
			if !send(heartbeat, struct{}{}) {
				return
			}
			continue
		}

		next, err := s.mgr.ListDownloads(ctx, includeDiskSize)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("download updates: %v", err)
			}
			return
		}
		if includeDiskSize {
			lastDiskSizeRead = time.Now()
		}
		update := diffDownloads(downloads, next, includeDiskSize)
		downloads = next
		refreshTick = scheduleDownloadUpdate(refreshTimer, downloads)
		if len(update.Downloads)+len(update.Removed)+len(update.Order)+len(update.Progress) > 0 && !send("update", update) {
			return
		}
	}
}

func (s *Server) handleDownloadAction(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/downloads/")
	if strings.Trim(rest, "/") == "" {
		s.handleListDownloads(w, r)
		return
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "download id required", http.StatusBadRequest)
		return
	}
	id := parts[0]

	if len(parts) == 1 {
		if r.Method != http.MethodDelete {
			w.Header().Set("Allow", http.MethodDelete)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := s.mgr.DeleteDownload(r.Context(), id); err != nil {
			writeAPIError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if len(parts) == 3 && parts[1] == "files" {
		if r.Method != http.MethodDelete {
			w.Header().Set("Allow", http.MethodDelete)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		index, err := strconv.Atoi(parts[2])
		if err != nil || index < 0 {
			http.Error(w, "bad file index", http.StatusBadRequest)
			return
		}
		if err := s.mgr.DeleteDownloadFile(r.Context(), id, index); err != nil {
			writeAPIError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if len(parts) == 2 && parts[1] == "extend" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		days, err := parseExtendDays(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		download, err := s.mgr.ExtendDownload(r.Context(), id, time.Duration(days)*24*time.Hour)
		if err != nil {
			writeAPIError(w, err)
			return
		}
		writeJSON(w, download)
		return
	}

	http.Error(w, "not found", http.StatusNotFound)
}

const hlsFileWait = 30 * time.Second

func (s *Server) handlePrepareHlsStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	magnet, fileIndex, err := parseMagnetAndFile(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodPost {
		if err := s.ensureHLSPreparation(r.Context(), magnet, fileIndex); err != nil {
			writeAPIError(w, err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}

	audioTrack, err := parseTrackIndex(r, "audio", 0, -1)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	subtitleTrack, err := parseTrackIndex(r, "subtitle", -1, -1)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.ensureHLSPreparation(r.Context(), magnet, fileIndex); err != nil {
		writeAPIError(w, err)
		return
	}

	playlist, err := s.mgr.PrepareHlsStream(r.Context(), magnet, fileIndex, audioTrack, subtitleTrack)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	location := "/api/hls/" + filepath.Base(filepath.Dir(playlist)) + "/" + filepath.Base(playlist)
	query := r.URL.Query()
	if playback := query.Get("native"); validNativePlaybackID(playback) {
		params := url.Values{"native": {playback}}
		if position, ok := nativePlaybackTime(query.Get("resume")); ok && position > 0 {
			offset, err := nativeResumeOffset(r.Context(), playlist, position)
			if err != nil {
				if r.Context().Err() == nil {
					http.Error(w, "saved playback position is not ready", http.StatusConflict)
				}
				return
			}
			if offset != "" {
				params.Set("from", offset)
			}
		}
		location += "?" + params.Encode()
	}
	http.Redirect(w, r, location, http.StatusFound)
}

func (s *Server) ensureHLSPreparation(ctx context.Context, magnet string, fileIndex int) error {
	err := s.mgr.StartHLSPreparation(ctx, magnet, fileIndex)
	if !errors.Is(err, torrent.ErrDownloadNotFound) {
		return err
	}
	if _, err := s.mgr.GetTorrentFiles(ctx, magnet); err != nil {
		return err
	}
	return s.mgr.StartHLSPreparation(ctx, magnet, fileIndex)
}

func parseExtendDays(r *http.Request) (int, error) {
	const (
		defaultDays = 7
		maxDays     = 365
	)
	if raw := r.URL.Query().Get("days"); raw != "" {
		days, err := strconv.Atoi(raw)
		if err != nil || days <= 0 || days > maxDays {
			return 0, errors.New("days must be between 1 and 365")
		}
		return days, nil
	}

	var body struct {
		Days int `json:"days"`
	}
	if r.Body == nil {
		return defaultDays, nil
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if errors.Is(err, io.EOF) {
			return defaultDays, nil
		}
		return 0, errors.New("bad extend request")
	}
	if body.Days == 0 {
		return defaultDays, nil
	}
	if body.Days < 0 || body.Days > maxDays {
		return 0, errors.New("days must be between 1 and 365")
	}
	return body.Days, nil
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func writeSSEEvent(w io.Writer, event string, value any) error {
	if event == "" {
		_, err := fmt.Fprint(w, ": keepalive\n\n")
		return err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	return err
}

func writeAPIError(w http.ResponseWriter, err error) {
	status, code := http.StatusInternalServerError, ""
	switch {
	case errors.Is(err, torrent.ErrUnsupportedMagnetVersion):
		status, code = http.StatusBadRequest, "unsupported_magnet"
	case errors.Is(err, torrent.ErrBadDownloadID):
		status, code = http.StatusBadRequest, "bad_download_id"
	case errors.Is(err, torrent.ErrDownloadNotFound):
		status, code = http.StatusNotFound, "download_not_found"
	case errors.Is(err, torrent.ErrDownloadFileNotFound):
		status, code = http.StatusNotFound, "download_file_not_found"
	case errors.Is(err, torrent.ErrDownloadNotReady):
		status, code = http.StatusConflict, "download_not_ready"
	case errors.Is(err, media.ErrSubtitleTrackEmpty):
		code = "empty_subtitle_track"
	}
	if code != "" {
		w.Header().Set("X-Error-Code", code)
	}
	http.Error(w, err.Error(), status)
}

func (s *Server) handleGetHlsChunk(w http.ResponseWriter, r *http.Request) {
	clean := path.Clean("/" + r.URL.Path)
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" || clean == "." {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	fullPath := filepath.Join(s.cfg.HLSPath, clean)
	hlsRoot := filepath.Clean(s.cfg.HLSPath) + string(os.PathSeparator)
	if !strings.HasPrefix(fullPath, hlsRoot) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if name := path.Base(clean); name == "thumbnail.jpg" || name == media.ThumbnailFilename {
		s.handleThumbnail(w, r, filepath.Join(filepath.Dir(fullPath), media.ThumbnailFilename))
		return
	}

	// Track activity for cleanup/keepalive
	if dir := strings.SplitN(clean, "/", 2)[0]; dir != "" {
		s.mgr.TouchStream(r.Context(), dir)
	}

	if strings.HasSuffix(clean, ".m3u8") {
		query := r.URL.Query()
		playback := query.Get("native")
		native := validNativePlaybackID(playback)
		from, hasOffset := nativePlaybackTime(query.Get("from"))
		if native {
			w.Header().Set("Cache-Control", "no-store")
		}
		var data []byte
		var err error
		playlistName := path.Base(clean)
		isMaster := playlistName == "master.m3u8" || strings.HasPrefix(playlistName, "master_")
		if isMaster {
			data, err = readWithWait(r.Context(), fullPath, hlsFileWait)
			if err == nil && native {
				offset := ""
				if hasOffset {
					offset = strconv.FormatFloat(from, 'f', -1, 64)
				}
				data = nativeMasterPlaylist(data, filepath.Dir(fullPath), playback, offset)
			}
		} else {
			var transform func([]byte) []byte
			if native && r.Method == http.MethodGet {
				transform = func(data []byte) []byte { return s.nativeHLS.mediaPlaylist(playback, fullPath, from, data) }
			}
			data, err = readMediaPlaylistWithWait(r.Context(), fullPath, hlsFileWait, transform)
		}
		if err != nil {
			http.Error(w, "playlist not found", 404)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, writeErr := w.Write(data)
		if writeErr != nil {
			log.Printf("hls handling error: %v", writeErr)
		}
		return
	}
	if err := waitForPath(r.Context(), fullPath, hlsFileWait); err != nil {
		http.Error(w, "chunk not found", 404)
		return
	}
	http.ServeFile(w, r, fullPath)
}

func (s *Server) handleThumbnail(w http.ResponseWriter, r *http.Request, filename string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, err := os.Stat(filename); err != nil {
		// Serialize extraction, including concurrent requests for the same frame.
		// Previews do not touch stream activity or extend download retention.
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		s.thumbnailMu.Lock()
		err = ctx.Err()
		if err == nil {
			err = media.EnsureThumbnail(ctx, filepath.Dir(filename))
		}
		s.thumbnailMu.Unlock()
		if err != nil {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "preview not available", http.StatusNotFound)
			return
		}
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeFile(w, r, filename)
}

func waitForPath(ctx context.Context, path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("timeout")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
	}
}

func readWithWait(ctx context.Context, path string, timeout time.Duration) ([]byte, error) {
	if err := waitForPath(ctx, path, timeout); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func readMediaPlaylistWithWait(ctx context.Context, path string, timeout time.Duration, transform func([]byte) []byte) ([]byte, error) {
	deadline := time.Now().Add(timeout)
	for {
		data, err := os.ReadFile(path)
		if err == nil && media.HasSegment(string(data)) {
			if transform != nil {
				data = transform(data)
			}
			if data != nil {
				return data, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, errors.New("playlist segment not ready")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
	}
}

func parseMagnetAndFile(r *http.Request) (string, int, error) {
	magnet := r.URL.Query().Get("magnet")
	idx := r.URL.Query().Get("file")
	if magnet == "" || idx == "" {
		return "", 0, errors.New("magnet and file required")
	}
	fileIndex, err := strconv.Atoi(idx)
	if err != nil || fileIndex < 0 {
		return "", 0, errors.New("bad file index")
	}
	return magnet, fileIndex, nil
}

func parseTrackIndex(r *http.Request, name string, defaultValue, minimum int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return defaultValue, nil
	}
	index, err := strconv.Atoi(raw)
	if err != nil || index < minimum {
		return 0, fmt.Errorf("bad %s track index", name)
	}
	return index, nil
}
