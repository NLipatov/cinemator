package web

import (
	"reflect"
	"slices"
	"time"

	"cinemator/torrent"
)

const downloadProgressInterval = 2 * time.Second

type downloadUpdate struct {
	Downloads []torrent.Download                      `json:"downloads,omitempty"`
	Removed   []string                                `json:"removed,omitempty"`
	Order     []string                                `json:"order,omitempty"`
	Progress  map[string]*torrent.PreparationProgress `json:"progress,omitempty"`
}

func diffDownloads(previous, next []torrent.Download, includeDiskSize bool) downloadUpdate {
	byID := make(map[string]torrent.Download, len(previous))
	for _, download := range previous {
		byID[download.ID] = download
	}

	var update downloadUpdate
	for i := range next {
		download := next[i]
		old, exists := byID[download.ID]
		delete(byID, download.ID)
		if !includeDiskSize && exists {
			download.DiskSize = old.DiskSize
			next[i].DiskSize = old.DiskSize
		}
		oldProgress, progress := old.Progress, download.Progress
		old.Progress, download.Progress = nil, nil
		if !exists || !reflect.DeepEqual(old, download) {
			update.Downloads = append(update.Downloads, next[i])
		} else if progress != nil || oldProgress != nil {
			if update.Progress == nil {
				update.Progress = make(map[string]*torrent.PreparationProgress)
			}
			// A new sample also lets the client show a speed of zero when the download stalls.
			update.Progress[download.ID] = progress
		}
	}
	for _, download := range previous {
		if _, removed := byID[download.ID]; removed {
			update.Removed = append(update.Removed, download.ID)
		}
	}
	if !slices.EqualFunc(previous, next, func(a, b torrent.Download) bool { return a.ID == b.ID }) {
		update.Order = make([]string, len(next))
		for i, download := range next {
			update.Order[i] = download.ID
		}
	}
	return update
}

func scheduleDownloadUpdate(timer *time.Timer, downloads []torrent.Download) <-chan time.Time {
	timer.Stop()
	var delay time.Duration
	for _, download := range downloads {
		if download.Status == torrent.DownloadStatusPreparing && (delay == 0 || delay > downloadProgressInterval) {
			delay = downloadProgressInterval
		}
		if download.Status != torrent.DownloadStatusExpired && !download.ExpiresAt.IsZero() {
			untilExpiry := max(time.Until(download.ExpiresAt), time.Millisecond)
			if delay == 0 || untilExpiry < delay {
				delay = untilExpiry
			}
		}
	}
	if delay == 0 {
		return nil
	}
	timer.Reset(delay)
	return timer.C
}
