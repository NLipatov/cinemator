import { t, setText, number, errorKey } from './i18n.js';

    // Main logic
    const $ = id => document.getElementById(id);
    function updateText(element, text) {
      if (element.textContent !== text) element.textContent = text;
    }
    function updateAttribute(element, attribute, value) {
      if (element.getAttribute(attribute) === value) return;
      if (value === null) element.removeAttribute(attribute);
      else element.setAttribute(attribute, value);
    }
    function updateHidden(element, hidden) {
      if (element.hidden !== hidden) element.hidden = hidden;
    }
    function updateProgress(bar, progress) {
      updateHidden(bar, !progress || progressUnavailable || progress.totalBytes <= 0);
      if (!bar.hidden) updateAttribute(bar, 'value', String(Math.min(1, progress.downloadedBytes / progress.totalBytes)));
    }

    function checkSession(response) {
      if (response.status === 401) {
        window.location.replace('/login');
        throw new Error('auth.sessionExpired');
      }
    }

    async function apiFetch(input, init) {
      const response = await window.fetch(input, init);
      checkSession(response);
      return response;
    }

    async function responseError(response, fallback) {
      const error = new Error('errors.' + response.headers.get('X-Error-Code'));
      error.message = errorKey(error, fallback);
      error.detail = (await response.text()).trim();
      return error;
    }

    function showError(id, error, fallback) {
      showMsg(id, errorKey(error, fallback), true);
      renderErrorDetails($(id), error.detail);
      if (['playerMsg', 'fileMsg', 'trackMsg'].includes(id)) {
        removeWarning();
        $('playerError').hidden = false;
        $('video').controls = false;
        setText($('play'), 'player.retry');
        $('play').hidden = false;
      }
    }

    function clearPlaybackError() {
      $('playerError').hidden = true;
      $('play').hidden = true;
      $('video').controls = true;
      for (const id of ['playerMsg', 'fileMsg', 'trackMsg']) showMsg(id, '');
    }

    function renderErrorDetails(container, diagnostic) {
      let details = container.querySelector(':scope > .error-details');
      if (!diagnostic) {
        details?.remove();
        return;
      }
      if (!details) {
        details = document.createElement('details');
        details.className = 'error-details';
        const summary = document.createElement('summary');
        setText(summary, 'common.details');
        details.append(summary, document.createElement('pre'));
        container.appendChild(details);
      }
      updateText(details.querySelector('pre'), diagnostic);
    }

    const versionLabel = $('appVersion');
    if (versionLabel) {
      apiFetch('/api/version', { cache: 'no-store' })
        .then(response => response.ok ? response.json() : null)
        .then(info => {
          if (!info || typeof info.version !== 'string' || !info.version) return;
          versionLabel.textContent = `[${info.version}]`;
          versionLabel.hidden = false;
        })
        .catch(() => {});
    }

    $('appMenu').addEventListener('toggle', event => {
      $('appMenuButton').setAttribute('aria-expanded', String(event.newState === 'open'));
      if (event.newState === 'open') {
        closeDownloadMenus();
        closePlayerMenu();
        closeVideoMenu();
      }
    });

    const logoutBtn = $('logoutBtn');
    if (logoutBtn) {
      window.fetch('/api/auth/status', { cache: 'no-store' })
        .then(response => response.ok ? response.json() : null)
        .then(status => {
          logoutBtn.hidden = !status?.enabled;
        })
        .catch(() => {});
      logoutBtn.addEventListener('click', async () => {
        logoutBtn.disabled = true;
        try {
          const response = await apiFetch('/api/auth/logout', { method: 'POST' });
          if (!response.ok) throw new Error('auth.signOutFailed');
          window.location.replace('/login');
        } catch (error) {
          if (window.location.pathname !== '/login') logoutBtn.disabled = false;
        }
      });
    }

    let hls = null;
    const playbackOffsets = new WeakMap();
    let subtitleDelay = parseFloat(localStorage.getItem('subtitle-delay') || '0');
    let msgTimeout = null;
    let subtitleWaitTimer = null;
    let lastStreamActivityAt = 0;
    let downloadCatalog = [];
    let downloadLoad = null;
    let queuedDownloadLoad = null;
    let downloadLoadController = null;
    let lastDownloadCatalogRefreshAt = 0;
    let downloadEvents = null;
    let downloadStreamReady = false;
    let downloadLegacyEvents = false;
    let downloadSnapshotVersion = 0;
    let downloadCatalogLoaded = false;
    let downloadRefreshTimer = null;
    let downloadReconnectTimer = null;
    let lastDownloadEventAt = 0;
    const downloadUpdateWaiters = new Set();
    const downloadSamples = new Map();
    let progressUnavailable = false;
    let openDownloadMenuID = null;
    const downloadMenuResizeObserver = new ResizeObserver(() => {
      const menu = document.querySelector('.download-menu.open');
      if (menu) positionDownloadMenu(menu);
    });
    let activeDownloadID = null;
    let activeMagnet = '';
    let pendingResume = null;
    let tracksReady = false;
    let wantsPlayback = false;
    let retryTime = 0;
    let savePlaybackPosition = null;
    let requestSeq = 0;
    let flowRequestController = null;
    let filesRequestController = null;
    const downloadFallbackInitialMs = 5000;
    const downloadFallbackPollingMs = 30000;
    const downloadRequestTimeoutMs = 15000;
    const downloadHeartbeatTimeoutMs = 40000;
    const isStale = id => id !== requestSeq;
    function cancelFlowRequest() {
      requestSeq++;
      if (flowRequestController) {
        flowRequestController.abort();
        flowRequestController = null;
      }
    }
    function beginFlowRequest() {
      cancelFlowRequest();
      const request = {
        id: requestSeq,
        controller: new AbortController(),
      };
      request.signal = request.controller.signal;
      flowRequestController = request.controller;
      return request;
    }
    function finishFlowRequest(request) {
      if (flowRequestController === request.controller) {
        flowRequestController = null;
        renderPreparationProgress();
        renderDownloads(downloadCatalog);
      }
    }
    function destroyVideoAndHls({ resetLayout = true } = {}) {
      savePlaybackPosition?.();
      savePlaybackPosition = null;
      const oldVideo = $('video');
      const { volume, muted, playbackRate } = oldVideo;
      if (hls) { hls.destroy(); hls = null; }
      if (resetLayout) document.body.classList.remove('has-player');
      oldVideo.pause();
      oldVideo.removeAttribute('src');
      oldVideo.load();
      const newVideo = oldVideo.cloneNode(false);
      if (!resetLayout) {
        newVideo.volume = volume;
        newVideo.muted = muted;
        // Loading a source resets playbackRate to defaultPlaybackRate.
        newVideo.defaultPlaybackRate = playbackRate;
        newVideo.playbackRate = playbackRate;
      }
      newVideo.style.opacity = '';
      oldVideo.parentNode.replaceChild(newVideo, oldVideo);
      newVideo.id = 'video';
    }
    const optionLabels = new WeakMap();
    const optionSummaries = new WeakMap();
    let videoFiles = [];
    let selectedVideoIndex = null;
    let videoMenuState = null;
    const deletingVideoFiles = new Set();
    const trackPreferences = new Map();
    function preferredTrackIndex(type, downloadID) {
      const key = `cinemator-${type}:${downloadID}`;
      if (trackPreferences.has(key)) return trackPreferences.get(key);
      try {
        const index = JSON.parse(localStorage.getItem(key));
        if (Number.isSafeInteger(index) && index >= (type === 'audio' ? 0 : -1)) return index;
      } catch {}
      return null;
    }
    function setOptions(container, options) {
      container.replaceChildren(...options.map(({ value, label, summary = label }, index) => {
        const option = document.createElement('button');
        option.type = 'button';
        option.className = 'video-file-option';
        option.dataset.value = String(value);
        option.setAttribute('role', 'menuitemradio');
        option.setAttribute('aria-checked', String(index === 0));
        option.tabIndex = index === 0 ? 0 : -1;
        option.disabled = !tracksReady;
        option.innerHTML = '<span class="video-file-check" aria-hidden="true">✓</span><span class="track-label"></span>';
        const text = option.querySelector('.track-label');
        text.textContent = label();
        optionLabels.set(text, label);
        optionSummaries.set(option, summary);
        return option;
      }));
    }
    function selectedTrack(id) {
      return $(id).querySelector('[aria-checked="true"]')?.dataset.value;
    }
    function selectTrack(id, value) {
      for (const option of $(id).children) {
        const selected = option.dataset.value === String(value);
        option.setAttribute('aria-checked', String(selected));
        option.tabIndex = selected ? 0 : -1;
      }
    }
    function updateTrackLabels() {
      for (const [id, label, key] of [
        ['audioTracks', 'audioMenuLabel', 'player.sound'],
        ['subtitleTracks', 'subtitlesMenuLabel', 'player.subtitles'],
      ]) {
        const option = $(id).querySelector('[aria-checked="true"]');
        const value = optionSummaries.get(option)?.();
        setText($(label), tracksReady ? key + 'Value' : key, { value });
      }
    }
    function downloadTitle(download) {
      return download?.title ? (download.files?.length === 1 ? fileStem(download.title) : download.title) :
        t('downloads.torrent', { id: download?.id.slice(0, 8) || '' });
    }
    function fileStem(name) {
      return name.split(/[\\/]/).pop().replace(/\.(mkv|mp4|m4v|mov|avi|webm|ts|m2ts|mpg|mpeg|wmv|flv|ogv)$/i, '');
    }

    function setFileList(files) {
      videoFiles = files;
      selectedVideoIndex = files[0]?.index ?? null;
    }
    function showMsg(id, key, isErr=false, loader=false, params={}) {
      clearTimeout(msgTimeout);
      const el = $(id);
      el.textContent = '';
      if (loader) {
        const spinner = document.createElement('span');
        spinner.className = 'loader';
        el.appendChild(spinner);
      }
      if (key) {
        const text = document.createElement('span');
        setText(text, key, params);
        el.appendChild(text);
      }
      el.className = 'msg' + (isErr ? ' error' : '');
      const shouldAutoClear = key && !isErr && !loader;
      if (shouldAutoClear) {
        msgTimeout = setTimeout(() => { el.textContent = ''; }, 2200);
      }
    }
    function showWarning() {
      clearPlaybackError();
      clearSubtitleWait();
      $('warnMsg').hidden = false;
      renderPreparationProgress();
      renderDownloads(downloadCatalog);
    }
    function setWarningExtra(msg) {
      const extra = document.getElementById('warn-extra');
      if (!extra) return;
      setText(extra, msg);
      extra.hidden = !msg;
    }
    function clearSubtitleWait() {
      if (subtitleWaitTimer) {
        clearTimeout(subtitleWaitTimer);
        subtitleWaitTimer = null;
      }
      setWarningExtra('');
    }
    function removeWarning() {
      clearSubtitleWait();
      $('warnMsg').hidden = true;
      renderDownloads(downloadCatalog);
    }

    function formatBytes(bytes) {
      if (!Number.isFinite(bytes) || bytes <= 0) return `${number(0)}\u00a0${t('units.B')}`;
      const units = ['B', 'KB', 'MB', 'GB', 'TB'];
      let value = bytes;
      let idx = 0;
      while (value >= 1024 && idx < units.length - 1) {
        value /= 1024;
        idx++;
      }
      const digits = value >= 10 || idx === 0 ? 0 : 1;
      return `${number(value, { minimumFractionDigits: digits, maximumFractionDigits: digits })}\u00a0${t('units.' + units[idx])}`;
    }

    function formatExpiry(value) {
      const expires = new Date(value);
      if (!Number.isFinite(expires.getTime()) || expires.getUTCFullYear() <= 1) return t('downloads.noExpiry');
      const diffMs = expires.getTime() - Date.now();
      const absMs = Math.abs(diffMs);
      const units = [
        // Long countdowns use approximate years and months.
        { label: 'year', ms: 365 * 24 * 60 * 60 * 1000 },
        { label: 'month', ms: 30 * 24 * 60 * 60 * 1000 },
        { label: 'day', ms: 24 * 60 * 60 * 1000 },
        { label: 'hour', ms: 60 * 60 * 1000 },
        { label: 'minute', ms: 60 * 1000 },
      ];
      const unit = units.find(u => absMs >= u.ms) || units[units.length - 1];
      const valueRounded = Math.max(1, Math.round(absMs / unit.ms));
      const part = (label, count) => t('downloads.duration.' + label, { count }).replaceAll(' ', '\u00a0');
      let duration = part(unit.label, valueRounded);
      if (unit.label === 'day' && valueRounded >= 7) {
        duration = part(diffMs < 0 ? 'weekPast' : 'week', Math.floor(valueRounded / 7));
        const days = valueRounded % 7;
        if (days) {
          duration = t('downloads.duration.weeksAndDays', { weeks: duration, days: part('day', days) });
        }
      }
      return t(diffMs < 0 ? 'downloads.expiredAgo' : 'downloads.remaining', { duration });
    }

    function formatDownloadSize(download) {
      const diskSize = Number.isFinite(download.diskSize) ? download.diskSize : 0;
      return `${formatBytes(diskSize)} / ${formatBytes(download.size)}`;
    }

    function compactExpiry(value) {
      const expires = new Date(value);
      if (!Number.isFinite(expires.getTime()) || expires.getUTCFullYear() <= 1) return '∞';
      const remaining = expires.getTime() - Date.now();
      if (remaining <= 0) return t('downloads.shortExpired');
      const minutes = Math.max(1, Math.round(remaining / 60000));
      const units = [['year', 525600], ['month', 43200], ['week', 10080], ['day', 1440], ['hour', 60], ['minute', 1]];
      const [unit, size] = units.find(([, size]) => minutes >= size);
      return t('downloads.short.' + unit, {count: Math.floor(minutes / size)}).replaceAll(' ', '\u00a0');
    }

    function formatDownloadState(download, expiryText) {
      if (download.status === 'ready') return expiryText;
      if (download.status === 'preparing') return t('downloads.preparing');
      if (download.status === 'failed') return t('progress.failed');
      if (download.status === 'expired') return t('downloads.expired');
      return t('downloads.selectVideo');
    }

    function preparationStage(progress) {
      if (progress.stage === 'playable') return t('progress.playable');
      if (progress.stage === 'preparing') return t('progress.preparing');
      return t('progress.analyzing');
    }

    function preparationDetails(progress) {
      const parts = [t('progress.downloaded', { downloaded: formatBytes(progress.downloadedBytes), total: formatBytes(progress.totalBytes) })];
      if (progress.totalBytes > 0) {
        const percent = Math.min(100, Math.floor(100 * progress.downloadedBytes / progress.totalBytes));
        parts[0] += ` (${number(percent / 100, { style: 'percent' })})`;
      }
      if (progress.totalBytes > 0 && progress.downloadedBytes < progress.totalBytes) {
        parts.push(Number.isFinite(progress.downloadSpeed) ? t('progress.speed', { speed: formatBytes(progress.downloadSpeed) }) : t('progress.measuring'));
        parts.push(t('progress.peers', { count: progress.peers }));
      }
      return parts.join(' · ');
    }

    function formatPlaybackTime(time) {
      const seconds = Math.floor(time);
      const hours = Math.floor(seconds / 3600);
      const minutes = Math.floor(seconds / 60) % 60;
      return `${hours ? `${hours}:${String(minutes).padStart(2, '0')}` : minutes}:${String(seconds % 60).padStart(2, '0')}`;
    }

    function preparedVideo(progress) {
      if (Math.floor(progress.preparedSeconds) <= 0) return t('progress.waitingSegment');
      return t('progress.prepared', { time: formatPlaybackTime(progress.preparedSeconds) });
    }

    function readPlaybackPosition(download) {
      try {
        const position = JSON.parse(localStorage.getItem(`cinemator-playback:${download.id}`));
        if (position && Number.isFinite(position.time) && position.time >= 1 &&
            Number.isInteger(position.fileIndex) && download.files?.some(file => file.index === position.fileIndex)) {
          return position;
        }
      } catch {}
      return null;
    }

    function playbackTime(video) {
      return (playbackOffsets.get(video) ?? 0) + video.currentTime;
    }

    function rememberPlayback(video, magnet, fileIndex, initialPosition = 0) {
      let lastSavedAt = -Infinity;
      function savePosition() {
        if (video !== $('video')) return;
        const download = downloadCatalog.find(download => download.magnet === magnet);
        if (!download) return;
        const time = playbackTime(video);
        if (!video.ended && (!Number.isFinite(time) || video.currentTime < 1 || time < initialPosition)) return;
        initialPosition = 0;
        lastSavedAt = performance.now();
        try {
          const key = `cinemator-playback:${download.id}`;
          if (video.ended) localStorage.removeItem(key);
          else {
            const position = { fileIndex, time };
            // An unfinished EVENT playlist reports only its prepared duration.
            if (download.status === 'ready' && download.selectedFileIndex === fileIndex &&
                Number.isFinite(video.duration) && video.duration > 0) {
              position.duration = (playbackOffsets.get(video) ?? 0) + video.duration;
            }
            localStorage.setItem(key, JSON.stringify(position));
          }
        } catch {
          return;
        }
        renderDownloads(downloadCatalog);
      }
      savePlaybackPosition = savePosition;
      video.addEventListener('timeupdate', () => {
        if (!video.paused && performance.now() - lastSavedAt >= 5000) savePosition();
      });
      for (const event of ['pause', 'seeked', 'ended']) video.addEventListener(event, savePosition);
      video.addEventListener('ended', () => {
        if (video === $('video') && autoplayNext.checked) navigateVideo(1);
      });
    }

    function updateDownloadSamples(downloads) {
      const active = new Set();
      downloads.forEach(download => {
        const progress = download.progress;
        if (!progress) return;
        active.add(download.id);
        const previous = downloadSamples.get(download.id);
        const elapsed = previous ? (Date.parse(progress.sampledAt) - Date.parse(previous.sampledAt)) / 1000 : 0;
        if (previous && previous.fileIndex === progress.fileIndex && progress.receivedBytes >= previous.receivedBytes) {
          if (elapsed >= 0.5 && elapsed <= 10) {
            progress.downloadSpeed = (progress.receivedBytes - previous.receivedBytes) / elapsed;
          } else if (elapsed > 0 && elapsed < 0.5) {
            progress.downloadSpeed = previous.downloadSpeed;
            return;
          }
        }
        downloadSamples.set(download.id, progress);
      });
      for (const id of downloadSamples.keys()) {
        if (!active.has(id)) downloadSamples.delete(id);
      }
    }

    function renderPreparationProgress() {
      const download = downloadCatalog.find(item => item.id === activeDownloadID);
      const progress = download?.progress;
      const matches = progress && progress.fileIndex === selectedVideoIndex;
      const selected = download?.selectedFileIndex === selectedVideoIndex;
      let stage = t('progress.selectedVideo');
      let details = '';
      if (matches) {
        stage = preparationStage(progress);
        details = preparationDetails(progress);
      } else if (selected && download.status === 'failed') {
        stage = t('progress.failed');
        details = t('errors.preparation');
      } else if (selected && download.status === 'ready') {
        stage = t('progress.ready');
      }
      if (flowRequestController && (matches && progress.stage === 'playable' || selected && download.status === 'ready')) {
        stage = t('progress.selectedStream');
      }
      if (progressUnavailable) {
        stage = t('progress.reconnectingServer');
        details = t('progress.unavailable');
      }
      updateText($('preparationStage'), stage);
      updateProgress($('preparationProgress'), matches ? progress : null);
      updateText($('preparationDetails'), details);
      renderErrorDetails($('preparationDetails').parentElement,
        selected && download.status === 'failed' ? download.preparationError : '');
      updateText($('preparationVideo'), matches && !progressUnavailable ? preparedVideo(progress) : '');
    }

    function downloadMenuToggle(menu) {
      return menu.querySelector(menu.dataset.kind === 'storage' ? '.download-storage-button' : '.download-more');
    }

    function closeDownloadMenus(restoreFocus = false) {
      const menu = document.querySelector('.download-menu.open');
      if (!menu) return;
      downloadMenuResizeObserver.disconnect();
      menu.classList.remove('open');
      menu.querySelector('.download-options').hidden = true;
      const toggle = downloadMenuToggle(menu);
      toggle.setAttribute('aria-expanded', 'false');
      openDownloadMenuID = null;
      if (restoreFocus) toggle.focus({ preventScroll: true });
    }

    function positionDownloadMenu(menu) {
      const popup = menu.querySelector('.download-options');
      const anchor = downloadMenuToggle(menu).getBoundingClientRect();
      const box = popup.getBoundingClientRect();
      const rem = parseFloat(getComputedStyle(document.documentElement).fontSize);
      const gap = 0.5 * rem;
      const left = menu.dataset.kind === 'storage' ? anchor.left : anchor.right - box.width;
      popup.style.setProperty('--menu-left', `${Math.max(gap, Math.min(left, innerWidth - box.width - gap)) / rem}rem`);
      popup.style.setProperty('--menu-top', `${(anchor.bottom + box.height + gap <= innerHeight ? anchor.bottom + gap / 2 : anchor.top - box.height - gap / 2) / rem}rem`);
      popup.style.setProperty('--menu-height', `${box.height / rem}rem`);
    }

    function openDownloadMenu(menu) {
      menu.querySelector('.download-options').hidden = false;
      menu.classList.add('open');
      const toggle = downloadMenuToggle(menu);
      toggle.setAttribute('aria-expanded', 'true');
      menu.querySelector('.download-options').setAttribute('aria-label', t(menu.dataset.kind === 'storage' ? 'downloads.storage' : 'downloads.actions'));
      openDownloadMenuID = toggle.dataset.id;
      positionDownloadMenu(menu);
      downloadMenuResizeObserver.observe(menu.querySelector('.download-options'));
    }

    function toggleDownloadMenu(toggle) {
      closeVideoMenu();
      closePlayerMenu();
      const menu = toggle.closest('.download-menu');
      const kind = toggle.dataset.action === 'toggle-storage' ? 'storage' : 'actions';
      const willOpen = !menu.classList.contains('open') || menu.dataset.kind !== kind;
      closeDownloadMenus();
      if (willOpen) {
        menu.dataset.kind = kind;
        openDownloadMenu(menu);
        [...menu.querySelectorAll('[role="menuitem"]')].find(item => item.getClientRects().length)?.focus({ preventScroll: true });
      }
    }

    function renderThumbnail(image, download, file) {
      const url = file && download.magnet && download.status === 'ready' ? `/api/hls/${encodeURIComponent(download.id)}_${file.index}_a-1_s-1/thumbnail-v3.jpg` : '';
      if (!url) {
        if (!image.hasAttribute('src')) return;
        image.removeAttribute('src');
        delete image.dataset.url;
        image.classList.remove('loaded');
        return;
      }
      const changed = image.dataset.url !== url;
      if (!changed && (!image.dataset.retryAt || Date.now() < Number(image.dataset.retryAt))) return;
      image.dataset.url = url;
      delete image.dataset.retryAt;
      image.classList.remove('loaded');
      image.onload = () => image.classList.add('loaded');
      image.onerror = () => {
        image.classList.remove('loaded');
        image.dataset.retryAt = String(Date.now() + 30000);
      };
      image.src = url + (changed ? '' : `?retry=${Math.floor(Date.now() / 30000)}`);
    }

    function createDownloadRow(template, id) {
      const row = template.content.firstElementChild.cloneNode(true);
      row.dataset.id = id;
      row.querySelector('.download-expiry').id = `download-expiry-${id}`;
      row.querySelector('.download-options').id = `download-options-${id}`;
      for (const button of row.querySelectorAll('button[data-action]')) button.dataset.id = id;
      for (const trigger of row.querySelectorAll('.download-menu > button')) trigger.setAttribute('aria-controls', `download-options-${id}`);
      for (const item of row.querySelectorAll('[role="menuitem"]')) item.tabIndex = -1;
      row.querySelector('.download-more').removeAttribute('data-i18n-aria-label');
      return row;
    }

    function renderDownloadActivity(row, active) {
      row.classList.toggle('active', active);
      updateHidden(row.querySelector('.download-current'), !active);
      updateAttribute(row.querySelector('.download-open'), 'aria-current', active ? 'true' : null);
    }

    function focusDownloadAt(index) {
      const rows = $('downloadsList').children;
      const row = rows[Math.min(index, rows.length - 1)];
      (row?.querySelector('.download-open') || $('addDownloadBtn')).focus({ preventScroll: true });
    }

    function renderDownloads(downloads, changedIDs = null) {
      const list = $('downloadsList');
      updateText($('downloadsCount'), number(downloads.length));
      const focused = list.contains(document.activeElement) ? document.activeElement : null;
      const focusedIndex = focused ? Array.prototype.indexOf.call(list.children, focused.closest('.download-row')) : -1;
      if (!downloads.length) {
        closeDownloadMenus();
        let empty = list.querySelector('.downloads-empty');
        if (!empty) {
          empty = document.createElement('div');
          empty.className = 'downloads-empty';
          list.replaceChildren(empty);
        }
        updateText(empty, t('downloads.empty'));
        if (focused && !focused.isConnected) focusDownloadAt(focusedIndex);
        if (videoMenuState) renderVideoMenu();
        return;
      }

      const template = $('downloadRowTemplate');
      const rows = new Map(Array.from(list.querySelectorAll('.download-row'), row => [row.dataset.id, row]));
      list.querySelector('.downloads-empty')?.remove();
      let expiryDateFormat;
      downloads.forEach((download, index) => {
        const row = rows.get(download.id) || createDownloadRow(template, download.id);
        rows.delete(download.id);
        if (changedIDs && !changedIDs.has(download.id) && row.isConnected) {
          if (list.children[index] !== row) list.insertBefore(row, list.children[index] || null);
          return;
        }
        updateAttribute(row, 'data-status', download.status);
        const active = download.id === activeDownloadID;
        const open = row.querySelector('.download-open');
        renderDownloadActivity(row, active);
        const files = download.files || [];
        const position = readPlaybackPosition(download);
        const selectedIndex = active && !$('playerWorkspace').hidden ?
          selectedVideoIndex : position?.fileIndex ?? download.selectedFileIndex;
        const file = files.find(file => file.index === selectedIndex) || files[0];
        updateAttribute(row, 'data-file-index', String(file?.index ?? ''));
        const title = downloadTitle(download);
        updateText(row.querySelector('.download-title'), title);
        const expiry = row.querySelector('.download-expiry');
        const expiresAt = new Date(download.expiresAt);
        const hasExpiry = Number.isFinite(expiresAt.getTime()) && expiresAt.getUTCFullYear() > 1;
        const storage = row.querySelector('.download-storage-button');
        updateHidden(storage, download.status !== 'ready' && !hasExpiry);
        const expiryText = formatExpiry(download.expiresAt);
        const state = formatDownloadState(download, expiryText);
        updateAttribute(storage, 'aria-label', `${t('downloads.storage')}: ${expiryText} · ${title}`);
        updateText(storage.querySelector('.download-storage-label'), compactExpiry(download.expiresAt));
        updateText(expiry, expiryText);
        const expiryDate = row.querySelector('.download-expiry-date');
        updateHidden(expiryDate, !hasExpiry);
        if (hasExpiry) {
          expiryDateFormat ??= new Intl.DateTimeFormat(document.documentElement.lang, { dateStyle: 'long', timeStyle: 'short' });
          updateText(expiryDate, expiryDateFormat.format(expiresAt));
          updateAttribute(expiryDate, 'datetime', expiresAt.toISOString());
        } else {
          updateText(expiryDate, '');
          updateAttribute(expiryDate, 'datetime', null);
        }
        updateAttribute(open, 'aria-describedby', storage.hidden ? null : expiry.id);
        const videosButton = row.querySelector('.download-videos');
        updateHidden(videosButton, files.length <= 1);
        setText(videosButton, 'downloads.videos', { count: files.length });
        const saved = position?.fileIndex === file?.index ? position : null;
        updateAttribute(open, 'aria-label', [
          saved ? t('downloads.resume', { time: formatPlaybackTime(saved.time) }) : t('player.play'), title, files.length > 1 ? file?.name : '',
        ].filter(Boolean).join(' · '));
        updateHidden(row.querySelector('[data-action="restart"]'), !download.magnet || !file);
        const duration = saved?.duration;
        const durationLabel = row.querySelector('.download-duration');
        updateHidden(durationLabel, !Number.isFinite(duration) || duration <= 0);
        if (!durationLabel.hidden) updateText(durationLabel, formatPlaybackTime(duration));
        const watched = row.querySelector('.download-watched');
        updateHidden(watched, durationLabel.hidden);
        if (!watched.hidden) {
          const percent = `${Math.min(100, 100 * saved.time / duration)}%`;
          if (watched.style.getPropertyValue('--watched-percent') !== percent) watched.style.setProperty('--watched-percent', percent);
        }
        renderThumbnail(row.querySelector('.download-preview'), download, file);
        renderErrorDetails(row, download.preparationError);
        const progress = download.progress;
        const progressAtPlayer = active && !$('warnMsg').hidden && progress?.fileIndex === selectedVideoIndex;
        const progressAtCard = !progressAtPlayer && progress;
        const meta = row.querySelector('.download-meta-text');
        meta.classList.toggle('has-progress', Boolean(progressAtCard));
        updateText(row.querySelector('.download-size'), progressAtCard ? '' : formatDownloadSize(download));
        if (progressAtPlayer) {
          updateText(meta, progressUnavailable ? t('progress.reconnecting') :
            progress.stage === 'playable' && !flowRequestController ? t('downloads.ready') : t('downloads.preparing'));
        } else if (progressAtCard) {
          updateText(meta, progressUnavailable ? t('progress.reconnectingDetails') :
            `${preparationStage(progress)} · ${preparationDetails(progress)} · ${preparedVideo(progress)}`);
        } else {
          updateText(meta, state);
        }
        updateProgress(row.querySelector('.download-progress'), progressAtCard);

        const status = row.querySelector('.download-card-status');
        updateHidden(status, download.status === 'ready' || download.status === 'awaiting_selection' && files.length > 0);
        updateText(status, progressAtPlayer ? t('downloads.preparing') : progress ?
          `${preparationStage(progress)} · ${preparedVideo(progress)}` : state);
        updateHidden(row.querySelector('.download-extend-group'), download.status !== 'ready');
        updateAttribute(row.querySelector('.download-more'), 'aria-label', `${t('downloads.actions')} · ${title}`);
        if (download.id === openDownloadMenuID) {
          const menu = row.querySelector('.download-menu');
          if (menu.dataset.kind === 'storage' && storage.hidden) closeDownloadMenus();
          else updateAttribute(menu.querySelector('.download-options'), 'aria-label', t(menu.dataset.kind === 'storage' ? 'downloads.storage' : 'downloads.actions'));
        }
        if (list.children[index] !== row) list.insertBefore(row, list.children[index] || null);
      });
      if (rows.has(openDownloadMenuID)) closeDownloadMenus();
      for (const row of rows.values()) row.remove();
      const openMenu = list.querySelector('.download-menu.open');
      if (openMenu) positionDownloadMenu(openMenu);
      if (focused && !focused.isConnected) {
        focusDownloadAt(focusedIndex);
      } else if (focused && document.activeElement !== focused) {
        const target = focused.getClientRects().length ? focused : focused.closest('.download-row')?.querySelector('.download-storage-button:not([hidden]), .download-more');
        target?.focus({ preventScroll: true });
      }
      if (videoMenuState) renderVideoMenu();
    }

    function setDownloadCatalog(downloads, changedIDs = null) {
      const initial = !downloadCatalogLoaded;
      const previousActiveID = activeDownloadID;
      const previousIndex = previousActiveID === null ? -1 : downloadCatalog.findIndex(download => download.id === previousActiveID);
      const previous = downloadCatalog[previousIndex];
      downloadCatalogLoaded = true;
      downloadCatalog = downloads;
      updateDownloadSamples(downloadCatalog);
      progressUnavailable = false;
      const current = findDownload(previousActiveID);
      const removedFile = previous && current && (
        previous.files?.some(file => file.index === selectedVideoIndex) && !current.files?.some(file => file.index === selectedVideoIndex) ||
        !previous.deletedFileIndices?.includes(selectedVideoIndex) && current.deletedFileIndices?.includes(selectedVideoIndex));
      const removed = previous && (!current || previous.createdAt !== current.createdAt || removedFile);
      const restorePlayerFocus = removed && $('playerWorkspace').contains(document.activeElement);
      if (removed) {
        closePlayer({ restoreFocus: false });
      } else if (!current) {
        activeDownloadID = downloadCatalog.find(download => download.magnet === activeMagnet)?.id || null;
      }
      if (current && !removed && activeDownloadID === current.id) {
        videoFiles = current.files || [];
        updateSelectedFile();
      }
      if (removedFile) {
        try { localStorage.removeItem(`cinemator-playback:${previousActiveID}`); } catch {}
      }
      if (previousActiveID !== activeDownloadID) changedIDs?.add(activeDownloadID);
      renderDownloads(downloadCatalog, changedIDs);
      renderPreparationProgress();
      if (initial) showMsg('downloadsMsg', '');
      // Only the DELETE response confirms that source cleanup also succeeded.
      if (removed && !removedFile) showMsg('downloadsMsg', 'downloads.deleted');
      if (restorePlayerFocus) focusDownloadAt(previousIndex);
      for (const waiter of downloadUpdateWaiters) waiter();
    }

    function isDownloadProgress(progress) {
      if (progress == null) return true;
      const { fileIndex, stage, downloadedBytes, totalBytes, receivedBytes, peers, preparedSeconds, sampledAt } = progress;
      return Number.isInteger(fileIndex) && fileIndex >= 0 &&
        ['analyzing', 'preparing', 'playable'].includes(stage) &&
        [downloadedBytes, totalBytes, receivedBytes, peers, preparedSeconds].every(value => Number.isFinite(value) && value >= 0) &&
        typeof sampledAt === 'string' && Number.isFinite(Date.parse(sampledAt));
    }

    function isDownloadCatalog(downloads) {
      return Array.isArray(downloads) && downloads.every(download =>
        download && typeof download.id === 'string' && typeof download.status === 'string' &&
        (download.title == null || typeof download.title === 'string') &&
        (download.files == null || Array.isArray(download.files) && download.files.every(file =>
          file && Number.isInteger(file.index) && typeof file.name === 'string')) &&
        isDownloadProgress(download.progress));
    }

    function isDownloadUpdate(update) {
      const isIDs = ids => Array.isArray(ids) && ids.every(id => typeof id === 'string');
      return update && typeof update === 'object' && !Array.isArray(update) &&
        (update.downloads === undefined || isDownloadCatalog(update.downloads)) &&
        (update.removed === undefined || isIDs(update.removed)) &&
        (update.order === undefined || isIDs(update.order)) &&
        (update.progress === undefined || update.progress && typeof update.progress === 'object' &&
          !Array.isArray(update.progress) && Object.values(update.progress).every(isDownloadProgress));
    }

    function applyDownloadUpdate({ downloads = [], removed = [], order, progress = {} }) {
      const catalog = new Map(downloadCatalog.map(download => [download.id, download]));
      const changedIDs = new Set();
      for (const id of removed) catalog.delete(id);
      for (const download of downloads) {
        catalog.set(download.id, download);
        changedIDs.add(download.id);
      }
      for (const [id, sample] of Object.entries(progress)) {
        const download = catalog.get(id);
        if (!download) throw new Error('errors.downloads');
        catalog.set(id, { ...download, progress: sample });
        changedIDs.add(id);
      }
      if (order && (new Set(order).size !== catalog.size || order.length !== catalog.size ||
          order.some(id => !catalog.has(id)))) {
        throw new Error('errors.downloads');
      }
      const next = order ? order.map(id => catalog.get(id)) : [...catalog.values()];
      setDownloadCatalog(next, changedIDs);
    }

    function loadDownloads(options) {
      if (downloadStreamReady) return Promise.resolve();
      if (downloadLoad) {
        queuedDownloadLoad ??= downloadLoad.then(() => {
          queuedDownloadLoad = null;
          return loadDownloads({ quiet: true, suppressError: true });
        });
        return queuedDownloadLoad;
      }
      downloadLoad = fetchDownloadCatalog(options).finally(() => {
        downloadLoad = null;
        scheduleDownloadRefresh();
      });
      return downloadLoad;
    }

    async function fetchDownloadCatalog({ quiet = false, suppressError = false, progressOnly = false } = {}) {
      const snapshotVersion = downloadSnapshotVersion;
      const controller = new AbortController();
      downloadLoadController = controller;
      const timeout = setTimeout(() => controller.abort(), downloadRequestTimeoutMs);
      if (!quiet) showMsg('downloadsMsg', 'downloads.loading', false, true);
      try {
        const res = await window.fetch('/api/downloads' + (progressOnly ? '?progress=1' : ''), { signal: controller.signal });
        if (snapshotVersion !== downloadSnapshotVersion) return;
        checkSession(res);
        if (!res.ok) throw await responseError(res, 'errors.downloads');
        const downloads = await res.json();
        if (snapshotVersion !== downloadSnapshotVersion) return;
        if (!isDownloadCatalog(downloads)) throw new Error('errors.downloads');
        if (progressOnly) {
          const diskSizes = new Map(downloadCatalog.map(download => [download.id, download.diskSize]));
          downloads.forEach(download => { download.diskSize = diskSizes.get(download.id); });
        } else {
          lastDownloadCatalogRefreshAt = Date.now();
        }
        setDownloadCatalog(downloads);
        if (!quiet) showMsg('downloadsMsg', '');
      } catch (e) {
        if (snapshotVersion !== downloadSnapshotVersion) return;
        progressUnavailable = true;
        renderDownloads(downloadCatalog);
        renderPreparationProgress();
        if (!suppressError || !downloadCatalogLoaded && !$('downloadsMsg').classList.contains('error')) {
          showError('downloadsMsg', e, 'errors.downloads');
        }
      } finally {
        clearTimeout(timeout);
        downloadLoadController = null;
      }
    }

    async function waitForDownloadUpdate(condition) {
      if (downloadStreamReady && !condition()) {
        await new Promise(resolve => {
          const finish = () => {
            clearTimeout(timer);
            downloadUpdateWaiters.delete(check);
            resolve();
          };
          const check = () => {
            if (!downloadStreamReady || condition()) finish();
          };
          const timer = setTimeout(finish, downloadFallbackInitialMs);
          downloadUpdateWaiters.add(check);
        });
      }
      if (!condition()) {
        if (downloadStreamReady) await recoverDownloadEvents(downloadFallbackInitialMs);
        else await loadDownloads({ quiet: true });
      }
      return condition();
    }

    function findDownload(id) {
      return downloadCatalog.find(download => download.id === id);
    }

    function setActiveDownload(id) {
      activeDownloadID = id;
      document.querySelectorAll('.download-row[data-id]').forEach(row => {
        renderDownloadActivity(row, row.dataset.id === id);
      });
    }

    function openDownload(download, fileIndex, restart = false) {
      if (!download || !download.magnet || !download.files || download.files.length === 0) {
        showMsg('downloadsMsg', 'downloads.incomplete', true);
        return;
      }
      cancelFlowRequest();
      destroyVideoAndHls();
      const position = restart ? null : readPlaybackPosition(download);
      pendingResume = position?.fileIndex === fileIndex ? { ...position, magnet: download.magnet } : null;
      if (!pendingResume) {
        try { localStorage.removeItem(`cinemator-playback:${download.id}`); } catch {}
      }
      setActiveDownload(download.id);
      activeMagnet = download.magnet;
      setSourceOpen(false);
      setFileList(download.files);
      if (videoFiles.some(file => file.index === fileIndex)) selectedVideoIndex = fileIndex;
      $('step-files').style.display = '';
      resetTracks();
      $('player-block').style.display = 'none';
      showMsg('magnetMsg', '');
      showMsg('fileMsg', '');
      showMsg('trackMsg', '');
      showMsg('downloadsMsg', '');
      removeWarning();
      updateSelectedFile();
      launchPlayback();
      window.scrollTo({ top: 0 });
      $('closePlayer').focus({ preventScroll: true });
    }

    function closePlayer({ restoreFocus = true } = {}) {
      const id = activeDownloadID;
      cancelFlowRequest();
      destroyVideoAndHls();
      pendingResume = null;
      activeMagnet = '';
      setActiveDownload(null);
      resetTracks();
      updateMediaSession();
      removeWarning();
      $('playerWorkspace').hidden = true;
      $('player-block').style.display = 'none';
      $('step-files').style.display = 'none';
      showMsg('playerMsg', '');
      showMsg('fileMsg', '');
      showMsg('trackMsg', '');
      if (restoreFocus) {
        const row = Array.from($('downloadsList').children).find(row => row.dataset.id === id);
        (row?.querySelector('.download-open') || $('addDownloadBtn')).focus();
      }
    }
    $('closePlayer').onclick = () => closePlayer();

    async function extendDownload(id, days) {
      showMsg('downloadsMsg', 'downloads.extending', false, true);
      try {
        const res = await apiFetch(`/api/downloads/${encodeURIComponent(id)}/extend`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ days }),
        });
        if (!res.ok) throw await responseError(res, 'errors.extend');
        if (downloadStreamReady) {
          const extended = await res.json();
          const confirmed = await waitForDownloadUpdate(() => {
            const current = findDownload(id);
            return !current || current.createdAt !== extended.createdAt ||
              Date.parse(current.expiresAt) >= Date.parse(extended.expiresAt);
          });
          if (!confirmed) throw new Error('errors.downloads');
        } else {
          await loadDownloads({ quiet: true });
        }
        showMsg('downloadsMsg', 'downloads.extended', false, false, { count: days });
      } catch (e) {
        showError('downloadsMsg', e, 'errors.extend');
      }
    }

    async function deleteDownload(id) {
      const download = findDownload(id);
      if (!download || !window.confirm(t('downloads.confirmDelete', { title: download.title || id }))) return;
      const deletingCurrentDownload = activeDownloadID === id;
      const index = downloadCatalog.findIndex(item => item.id === id);
      const neighbor = downloadCatalog[index + 1] || downloadCatalog[index - 1];
      showMsg('downloadsMsg', 'downloads.deleting', false, true);
      try {
        const res = await apiFetch(`/api/downloads/${encodeURIComponent(id)}`, { method: 'DELETE' });
        if (!res.ok) throw await responseError(res, 'errors.delete');
        if (deletingCurrentDownload && activeMagnet === download.magnet) {
          closePlayer({ restoreFocus: false });
        }
        const confirmed = await waitForDownloadUpdate(() => {
          const current = findDownload(id);
          return !current || current.createdAt !== download.createdAt;
        });
        if (!confirmed) throw new Error('errors.downloads');
        if (deletingCurrentDownload || !document.activeElement || document.activeElement === document.body) {
          const row = [...$('downloadsList').children].find(row => row.dataset.id === neighbor?.id);
          (row?.querySelector('.download-open') || $('addDownloadBtn')).focus({ preventScroll: true });
        }
        showMsg('downloadsMsg', 'downloads.deleted');
      } catch (e) {
        showError('downloadsMsg', e, 'errors.delete');
      }
    }

    function canClearVideo(download, fileIndex) {
      if (!download) return false;
      if (download.cleanupFailedFileIndices?.includes(fileIndex)) return true;
      return !download.deletedFileIndices?.includes(fileIndex) && (
        download.preparedFileIndices?.includes(fileIndex) ||
        download.status === 'preparing' && download.selectedFileIndex === fileIndex);
    }

    async function deleteVideoFile(id, fileIndex) {
      const download = findDownload(id);
      const file = download?.files?.find(file => file.index === fileIndex);
      const key = `${id}:${fileIndex}`;
      if (!file || !canClearVideo(download, fileIndex) || deletingVideoFiles.has(key) || !window.confirm(t('downloads.confirmDeleteFile', { title: file.name }))) return;
      deletingVideoFiles.add(key);
      closeVideoMenu(true);
      showMsg('downloadsMsg', 'downloads.deletingFile', false, true);
      try {
        const res = await apiFetch(`/api/downloads/${encodeURIComponent(id)}/files/${fileIndex}`, { method: 'DELETE' });
        if (!res.ok) throw await responseError(res, 'errors.deleteFile');
        const confirmed = await waitForDownloadUpdate(() => {
          const current = findDownload(id);
          return !current || current.deletedFileIndices?.includes(fileIndex) && !current.cleanupFailedFileIndices?.includes(fileIndex);
        });
        if (!confirmed) throw new Error('errors.downloads');
        showMsg('downloadsMsg', 'downloads.fileDeleted');
      } catch (error) {
        showError('downloadsMsg', error, 'errors.deleteFile');
      } finally {
        deletingVideoFiles.delete(key);
        if (videoMenuState) renderVideoMenu();
      }
    }

    function scheduleDownloadRefresh(delay) {
      clearTimeout(downloadRefreshTimer);
      downloadRefreshTimer = null;
      if (downloadStreamReady) {
        const remaining = downloadHeartbeatTimeoutMs - (Date.now() - lastDownloadEventAt);
        if (remaining > 0) downloadRefreshTimer = setTimeout(scheduleDownloadRefresh, remaining);
        else recoverDownloadEvents(downloadFallbackInitialMs);
        return;
      }
      if (document.visibilityState === 'hidden') return;
      const preparing = downloadCatalog.some(download => download.status === 'preparing');
      if (delay === undefined) {
        if (preparing || progressUnavailable) delay = 2000;
        else if (!downloadLegacyEvents || downloadEvents?.readyState !== EventSource.OPEN) delay = downloadFallbackPollingMs;
        else return;
      }
      downloadRefreshTimer = setTimeout(() => {
        downloadRefreshTimer = null;
        loadDownloads({ quiet: true, suppressError: true,
          progressOnly: Date.now() - lastDownloadCatalogRefreshAt < downloadFallbackPollingMs });
      }, delay);
    }

    function startDownloadEvents() {
      if (!window.EventSource) {
        loadDownloads();
        return;
      }

      if (!downloadCatalogLoaded) showMsg('downloadsMsg', 'downloads.loading', false, true);
      scheduleDownloadRefresh(downloadFallbackInitialMs);
      const events = new EventSource('/api/downloads/events?updates=1');
      downloadEvents = events;
      downloadLegacyEvents = false;
      events.addEventListener('snapshot', event => {
        if (downloadEvents !== events) return;
        try {
          const downloads = JSON.parse(event.data);
          if (!isDownloadCatalog(downloads)) throw new Error('errors.downloads');
          downloadStreamReady = true;
          downloadSnapshotVersion++;
          lastDownloadCatalogRefreshAt = Date.now();
          lastDownloadEventAt = lastDownloadCatalogRefreshAt;
          setDownloadCatalog(downloads);
          scheduleDownloadRefresh();
        } catch {
          recoverDownloadEvents();
        }
      });
      events.addEventListener('update', event => {
        if (downloadEvents !== events || !downloadStreamReady) return;
        try {
          const update = JSON.parse(event.data);
          if (!isDownloadUpdate(update)) throw new Error('errors.downloads');
          applyDownloadUpdate(update);
          lastDownloadEventAt = Date.now();
        } catch {
          recoverDownloadEvents();
        }
      });
      events.addEventListener('heartbeat', () => {
        if (downloadEvents === events && downloadStreamReady) lastDownloadEventAt = Date.now();
      });
      events.addEventListener('changed', () => {
        if (downloadEvents !== events || downloadStreamReady) return;
        downloadLegacyEvents = true;
        loadDownloads({ quiet: downloadCatalogLoaded, suppressError: downloadCatalogLoaded });
      });
      events.addEventListener('error', () => {
        if (downloadEvents !== events) return;
        const wasReady = downloadStreamReady;
        downloadStreamReady = false;
        for (const waiter of downloadUpdateWaiters) waiter();
        if (!downloadCatalogLoaded) loadDownloads();
        else if (wasReady || !downloadRefreshTimer) scheduleDownloadRefresh(downloadFallbackInitialMs);
      });
    }

    function stopDownloadEvents() {
      downloadEvents?.close();
      downloadEvents = null;
      downloadStreamReady = false;
      downloadLegacyEvents = false;
      downloadSnapshotVersion++;
      downloadLoadController?.abort();
      clearTimeout(downloadRefreshTimer);
      downloadRefreshTimer = null;
      clearTimeout(downloadReconnectTimer);
      downloadReconnectTimer = null;
    }

    function recoverDownloadEvents(reconnectDelay = downloadFallbackPollingMs) {
      stopDownloadEvents();
      downloadReconnectTimer = setTimeout(startDownloadEvents, reconnectDelay);
      return loadDownloads({ quiet: downloadCatalogLoaded });
    }

    function refreshVisibleDownloads() {
      if (downloadStreamReady) renderDownloads(downloadCatalog);
      else loadDownloads({ quiet: true, suppressError: true });
    }

    $('downloadsList').addEventListener('click', event => {
      const button = event.target.closest('button[data-action][data-id]');
      if (!button) return;
      const { action, id } = button.dataset;
      if (action === 'choose-video') return toggleVideoMenu(button, id);
      if (action === 'toggle-menu' || action === 'toggle-storage') return toggleDownloadMenu(button);
      const download = findDownload(id);
      if (action === 'open' || action === 'restart') {
        const fileIndex = Number(button.closest('.download-row').dataset.fileIndex);
        closeDownloadMenus();
        closeVideoMenu();
        openDownload(download, fileIndex, action === 'restart');
      }
      if (action === 'extend') {
        closeDownloadMenus(true);
        extendDownload(id, Number(button.dataset.days));
      }
      if (action === 'delete') {
        closeDownloadMenus(true);
        deleteDownload(id);
      }
    });
    document.addEventListener('click', event => {
      if (!event.target.closest('.download-menu')) closeDownloadMenus();
    });
    document.addEventListener('focusin', event => {
      if (!event.target.closest('.download-menu')) closeDownloadMenus();
    });
    document.addEventListener('keydown', event => {
      const menu = document.querySelector('.download-menu.open');
      if (!menu) return;
      if (event.key === 'Escape') {
        event.preventDefault();
        closeDownloadMenus(true);
      } else if (['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key)) {
        event.preventDefault();
        const items = [...menu.querySelectorAll('[role="menuitem"]')].filter(item => item.getClientRects().length);
        const current = items.indexOf(document.activeElement);
        const next = event.key === 'Home' ? 0 : event.key === 'End' ? items.length - 1 :
          (current + (event.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length;
        items[next]?.focus();
      }
    });
    for (const event of ['resize', 'scroll']) window.addEventListener(event, () => {
      const menu = document.querySelector('.download-menu.open');
      if (menu) positionDownloadMenu(menu);
    });
    window.addEventListener('focus', refreshVisibleDownloads);
    document.addEventListener('visibilitychange', () => {
      scheduleDownloadRefresh();
      if (document.visibilityState === 'visible') {
        refreshVisibleDownloads();
      } else {
        savePlaybackPosition?.();
      }
    });
    window.addEventListener('pagehide', () => {
      savePlaybackPosition?.();
      stopDownloadEvents();
    });
    window.addEventListener('pageshow', event => {
      if (event.persisted) startDownloadEvents();
    });
    setInterval(() => {
      if (downloadStreamReady && document.visibilityState === 'visible') renderDownloads(downloadCatalog);
    }, downloadFallbackPollingMs);
    startDownloadEvents();

    function setSourceOpen(open) {
      const panel = $('sourcePanel');
      const restoreFocus = panel.contains(document.activeElement);
      panel.hidden = !open;
      $('addDownloadBtn').setAttribute('aria-expanded', String(open));
      setText($('addDownloadLabel'), open ? 'common.close' : 'downloads.add');
      if (open) $('magnet').focus();
      else if (restoreFocus) $('addDownloadBtn').focus();
    }
    $('addDownloadBtn').onclick = () => setSourceOpen($('sourcePanel').hidden);
    $('sourcePanel').addEventListener('keydown', event => {
      if (event.key === 'Escape') {
        event.stopPropagation();
        setSourceOpen(false);
      }
    });

    $('form').onsubmit = async e => {
      e.preventDefault();
      const magnet = $('magnet').value.trim();
      if (!magnet) {
        showMsg('magnetMsg', 'player.magnetRequired', true);
        return;
      }
      filesRequestController?.abort();
      const controller = new AbortController();
      filesRequestController = controller;
      showMsg('magnetMsg', 'player.loadingFiles', false, true);
      try {
        const res = await apiFetch('/api/torrent/files?magnet=' + encodeURIComponent(magnet), { signal: controller.signal });
        if (!res.ok) throw await responseError(res, 'errors.files');
        const files = await res.json();
        if (filesRequestController !== controller) return;
        if (!files.length) throw new Error('errors.noFiles');
        await waitForDownloadUpdate(() => downloadCatalog.some(download => download.magnet === magnet));
        if (filesRequestController !== controller) return;
        showMsg('magnetMsg', '');
        if ($('magnet').value.trim() === magnet) {
          setSourceOpen(false);
          $('magnet').value = '';
          const download = downloadCatalog.find(item => item.magnet === magnet);
          const row = Array.from($('downloadsList').children).find(row => row.dataset.id === download?.id);
          (row?.querySelector('.download-open') || $('addDownloadBtn')).focus();
        }
      } catch (e) {
        if (e.name === 'AbortError') return;
        if (filesRequestController !== controller) return;
        if ($('sourcePanel').hidden) setSourceOpen(true);
        showError('magnetMsg', e, 'errors.files');
        return;
      } finally {
        if (filesRequestController === controller) filesRequestController = null;
      }
    };

    const videoMenuResizeObserver = new ResizeObserver(positionVideoMenu);
    function closeVideoMenu(restoreFocus = false) {
      if (!videoMenuState) return;
      const trigger = videoMenuState.trigger;
      const focusInside = $('videoMenu').contains(document.activeElement);
      videoMenuState = null;
      videoMenuResizeObserver.disconnect();
      $('videoMenu').hidden = true;
      trigger.setAttribute('aria-expanded', 'false');
      if (restoreFocus || focusInside) {
        (trigger.isConnected && !trigger.hidden ? trigger : $('addDownloadBtn')).focus({ preventScroll: true });
      }
    }
    function positionVideoMenu() {
      if (!videoMenuState) return;
      positionSettingsMenu($('videoMenu'), videoMenuState.trigger);
    }
    function positionSettingsMenu(popup, trigger) {
      const anchor = trigger.getBoundingClientRect();
      const box = popup.getBoundingClientRect();
      const rem = parseFloat(getComputedStyle(document.documentElement).fontSize);
      const gap = 0.5 * rem;
      const bottom = $('playerWorkspace').contains(trigger) ?
        Math.min(anchor.top - gap, $('video').getBoundingClientRect().bottom) : anchor.top - gap;
      const above = bottom - box.height;
      const top = above >= gap ? above : anchor.bottom + gap;
      popup.style.left = `${Math.max(gap, Math.min(anchor.right - box.width, innerWidth - box.width - gap)) / rem}rem`;
      popup.style.top = `${Math.max(gap, Math.min(top, innerHeight - box.height - gap)) / rem}rem`;
    }
    function renderVideoMenu() {
      if (!videoMenuState) return;
      const { trigger, downloadID } = videoMenuState;
      const download = downloadID === null ? null : findDownload(downloadID);
      const files = downloadID === null ? videoFiles : download?.files || [];
      if (!trigger.isConnected || trigger.hidden || files.length <= 1) {
        closeVideoMenu();
        return;
      }
      let current = downloadID === null || downloadID === activeDownloadID && !$('playerWorkspace').hidden ?
        selectedVideoIndex : readPlaybackPosition(download)?.fileIndex ?? download.selectedFileIndex;
      if (!files.some(file => file.index === current)) current = files[0].index;
      const popup = $('videoOptions');
      const items = new Map([...popup.children].map(item => [Number(item.dataset.fileIndex), item]));
      const focusedIndex = popup.contains(document.activeElement) ? Number(document.activeElement.closest('[data-file-index]').dataset.fileIndex) : null;
      files.forEach((file, index) => {
        let row = items.get(file.index);
        items.delete(file.index);
        if (!row) {
          row = document.createElement('div');
          row.className = 'video-file-row';
          row.setAttribute('role', 'none');
          row.dataset.fileIndex = String(file.index);
          row.innerHTML = '<button type="button" class="video-file-option" role="menuitemradio"><span class="video-file-check" aria-hidden="true">✓</span><span class="video-file-name"></span></button><button type="button" class="video-file-delete" role="menuitem" tabindex="-1"><svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="M3 6h18M9 6V3h6v3M5 6l1 15h12l1-15M10 10v7m4-7v7"/></svg></button>';
        }
        const item = row.querySelector('.video-file-option');
        const remove = row.querySelector('.video-file-delete');
        updateText(item.querySelector('.video-file-name'), file.name);
        updateAttribute(item, 'aria-checked', String(file.index === current));
        const id = downloadID ?? activeDownloadID;
        const currentDownload = findDownload(id);
        const label = currentDownload?.cleanupFailedFileIndices?.includes(file.index) ? 'downloads.retryDeleteFile' : 'downloads.deleteFile';
        updateAttribute(remove, 'aria-label', t(label, { title: file.name }));
        updateAttribute(remove, 'title', t(label, { title: file.name }));
        const canClear = canClearVideo(currentDownload, file.index);
        const restoreFileFocus = !canClear && document.activeElement === remove;
        remove.hidden = !canClear;
        if (restoreFileFocus) item.focus({ preventScroll: true });
        remove.disabled = deletingVideoFiles.has(`${id}:${file.index}`);
        const tabIndex = file.index === current ? 0 : -1;
        if (item.tabIndex !== tabIndex) item.tabIndex = tabIndex;
        if (popup.children[index] !== row) popup.insertBefore(row, popup.children[index] || null);
      });
      for (const item of items.values()) item.remove();
      if (focusedIndex !== null && !popup.contains(document.activeElement)) {
        ([...popup.children].find(item => Number(item.dataset.fileIndex) === focusedIndex)?.querySelector('.video-file-option') ||
          popup.querySelector('[aria-checked="true"]')).focus({ preventScroll: true });
      }
      positionVideoMenu();
    }
    function toggleVideoMenu(trigger, downloadID = null) {
      const opening = videoMenuState?.trigger !== trigger;
      closeVideoMenu();
      closePlayerMenu();
      closeDownloadMenus();
      if (!opening) return;
      videoMenuState = { trigger, downloadID };
      $('videoMenu').hidden = false;
      trigger.setAttribute('aria-expanded', 'true');
      renderVideoMenu();
      if (!videoMenuState) return;
      videoMenuResizeObserver.observe($('videoMenu'));
      const selected = $('videoMenu').querySelector('[aria-checked="true"]');
      selected.focus({ preventScroll: true });
      selected.scrollIntoView({ block: 'nearest', inline: 'nearest' });
    }
    $('videoMenuButton').onclick = () => toggleVideoMenu($('videoMenuButton'));
    $('videoMenu').onclick = event => {
      const item = event.target.closest('[data-file-index]');
      if (!item || !videoMenuState) return;
      const { downloadID } = videoMenuState;
      const fileIndex = Number(item.dataset.fileIndex);
      if (event.target.closest('.video-file-delete')) {
        deleteVideoFile(downloadID ?? activeDownloadID, fileIndex);
        return;
      }
      closeVideoMenu(true);
      if (downloadID === null || downloadID === activeDownloadID && !$('playerWorkspace').hidden) {
        selectVideoFile(fileIndex);
      } else {
        openDownload(findDownload(downloadID), fileIndex);
      }
    };
    for (const type of ['click', 'focusin']) document.addEventListener(type, event => {
      if (videoMenuState && !videoMenuState.trigger.contains(event.target) && !$('videoMenu').contains(event.target)) {
        closeVideoMenu(type === 'click' && document.activeElement === document.body);
      }
    });
    document.addEventListener('keydown', event => {
      if (!videoMenuState) return;
      if (event.key === 'Escape' || event.key === 'Tab') {
        if (event.key === 'Escape') event.preventDefault();
        closeVideoMenu(true);
      } else if (['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key)) {
        event.preventDefault();
        const items = [...$('videoOptions').querySelectorAll('.video-file-option')];
        const current = items.indexOf(document.activeElement.closest('.video-file-row')?.querySelector('.video-file-option'));
        const next = event.key === 'Home' ? 0 : event.key === 'End' ? items.length - 1 :
          (current + (event.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length;
        items[next]?.focus();
      } else if (event.key === 'ArrowRight' || event.key === 'ArrowLeft') {
        const row = document.activeElement.closest('.video-file-row');
        const target = row?.querySelector(event.key === 'ArrowRight' ? '.video-file-delete:not(:disabled):not([hidden])' : '.video-file-option');
        if (target) { event.preventDefault(); target.focus(); }
      }
    });
    for (const event of ['resize', 'scroll']) window.addEventListener(event, positionVideoMenu, true);

    let openPlayerMenu = null;
    const playerMenuResizeObserver = new ResizeObserver(positionPlayerMenu);
    function positionPlayerMenu() {
      if (openPlayerMenu) positionSettingsMenu($(openPlayerMenu + 'Menu'), $(openPlayerMenu + 'MenuButton'));
    }
    for (const event of ['resize', 'scroll']) window.addEventListener(event, positionPlayerMenu, true);
    function closePlayerMenu(restoreFocus = false) {
      if (!openPlayerMenu) return;
      const button = $(openPlayerMenu + 'MenuButton');
      const popup = $(openPlayerMenu + 'Menu');
      const focusInside = popup.contains(document.activeElement);
      popup.hidden = true;
      button.setAttribute('aria-expanded', 'false');
      openPlayerMenu = null;
      playerMenuResizeObserver.disconnect();
      if (restoreFocus || focusInside) button.focus();
    }
    for (const name of ['audio', 'subtitles']) {
      $(name + 'MenuButton').onclick = () => {
        const opening = openPlayerMenu !== name;
        closeVideoMenu();
        closeDownloadMenus();
        closePlayerMenu();
        if (!opening) return;
        openPlayerMenu = name;
        $(name + 'Menu').hidden = false;
        $(name + 'MenuButton').setAttribute('aria-expanded', 'true');
        const popup = $(name + 'Menu');
        positionPlayerMenu();
        playerMenuResizeObserver.observe(popup);
        const selected = popup.querySelector('[aria-checked="true"]:not(:disabled)') || popup.querySelector('[data-close-menu]');
        selected.focus({ preventScroll: true });
        selected.scrollIntoView({ block: 'nearest' });
      };
    }
    document.addEventListener('click', event => {
      if (openPlayerMenu && !$(openPlayerMenu + 'Menu').contains(event.target) && !$(openPlayerMenu + 'MenuButton').contains(event.target)) closePlayerMenu(document.activeElement === document.body);
    });
    document.addEventListener('keydown', event => {
      if (!openPlayerMenu) return;
      if (event.key === 'Escape') {
        event.preventDefault();
        closePlayerMenu(true);
      } else if (['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key) && event.target.closest('.track-options')) {
        event.preventDefault();
        const items = [...$(openPlayerMenu + 'Menu').querySelectorAll('[role="menuitemradio"]:not(:disabled)')];
        const current = items.indexOf(document.activeElement);
        const next = event.key === 'Home' ? 0 : event.key === 'End' ? items.length - 1 :
          (current + (event.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length;
        items[next]?.focus();
      }
    });
    document.addEventListener('focusin', event => {
      if (openPlayerMenu && !$(openPlayerMenu + 'Menu').contains(event.target) && !$(openPlayerMenu + 'MenuButton').contains(event.target)) closePlayerMenu();
    });
    document.querySelectorAll('[data-close-menu]').forEach(button => {
      button.onclick = () => button.closest('#videoMenu') ? closeVideoMenu(true) : closePlayerMenu(true);
    });
    function updateSelectedFile() {
      const index = videoFiles.findIndex(file => file.index === selectedVideoIndex);
      const file = videoFiles[index];
      const navigation = $('videoNavigation');
      const navigationFocused = navigation.contains(document.activeElement);
      $('playerTitle').textContent = downloadTitle(findDownload(activeDownloadID));
      $('selectedFile').textContent = file?.name || '';
      $('selectedFile').title = file?.name || '';
      $('videoMenuButton').hidden = videoFiles.length <= 1;
      navigation.hidden = videoFiles.length <= 1;
      $('previousVideo').disabled = index <= 0;
      $('nextVideo').disabled = index < 0 || index >= videoFiles.length - 1;
      $('autoplayNextRow').hidden = $('nextVideo').disabled;
      setText($('videoMenuLabel'), 'player.videoPosition', { index: index + 1, count: videoFiles.length });
      if (navigation.hidden && navigationFocused) $('closePlayer').focus({ preventScroll: true });
      updateMediaSession();
    }
    function navigateVideo(direction) {
      if (!wantsPlayback) return;
      const index = videoFiles.findIndex(file => file.index === selectedVideoIndex);
      const file = index >= 0 ? videoFiles[index + direction] : null;
      if (file) {
        const focused = document.activeElement;
        selectVideoFile(file.index);
        if ((focused === $('previousVideo') || focused === $('nextVideo')) && focused.disabled) $('videoMenuButton').focus();
      }
    }
    $('previousVideo').onclick = () => navigateVideo(-1);
    $('nextVideo').onclick = () => navigateVideo(1);
    const autoplayNext = $('autoplayNext');
    try { autoplayNext.checked = localStorage.getItem('cinemator-autoplay-next') !== 'false'; } catch {}
    autoplayNext.onchange = () => {
      try { localStorage.setItem('cinemator-autoplay-next', String(autoplayNext.checked)); } catch {}
    };

    function updateMediaSession() {
      const session = navigator.mediaSession;
      if (!session) return;
      const index = videoFiles.findIndex(file => file.index === selectedVideoIndex);
      const active = wantsPlayback && index >= 0;
      for (const [action, direction] of [['previoustrack', -1], ['nexttrack', 1]]) {
        const available = active && videoFiles[index + direction];
        try { session.setActionHandler(action, available ? () => navigateVideo(direction) : null); } catch {}
      }
      if (typeof MediaMetadata === 'function') {
        session.metadata = active ? new MediaMetadata({
          title: videoFiles[index].name,
          album: findDownload(activeDownloadID)?.title || '',
        }) : null;
      }
    }
    function updateSubtitleDelay() {
      $('subtitleDelayRow').style.display = Number(selectedTrack('subtitleTracks')) >= 0 ? '' : 'none';
    }
    function resetTracks() {
      closePlayerMenu();
      closeVideoMenu();
      tracksReady = false;
      wantsPlayback = false;
      retryTime = 0;
      clearPlaybackError();
      setOptions($('audioTracks'), [{ value: 0, label: () => t('player.default') }]);
      setOptions($('subtitleTracks'), [{ value: -1, label: () => t('player.none'), summary: () => t('player.off') }]);
      updateTrackLabels();
      updateSubtitleDelay();
    }
    function trackLanguage(track) {
      // Media containers commonly use ISO 639-2 bibliographic codes.
      const aliases = { eng: 'en', rus: 'ru', zho: 'zh', chi: 'zh', jpn: 'ja', kor: 'ko', fra: 'fr', fre: 'fr', deu: 'de', ger: 'de', spa: 'es', ita: 'it', por: 'pt', ukr: 'uk' };
      let language = track.language;
      if (language && language !== 'und') {
        try { language = new Intl.DisplayNames([document.documentElement.lang], { type: 'language' }).of(aliases[language.toLowerCase()] || language); } catch {}
      } else language = '';
      return language;
    }
    function formatTrackLabel(track, type) {
      const language = trackLanguage(track);
      let label = language ? `${number(track.index + 1)} · ${language}` : t(type === 'audio' ? 'player.track' : 'player.subtitle', { index: track.index + 1 });
      if (track.title) label += ` — ${track.title}`;
      if (track.codec) label += ` (${track.codec})`;
      return label;
    }

    async function loadTracks() {
      const magnet = activeMagnet;
      const idx = selectedVideoIndex;
      if (!magnet || idx === null) return;
      const request = beginFlowRequest();
      showMsg('fileMsg', '');
      showWarning();
      try {
        const prepare = await apiFetch(`/api/hls/prepare?magnet=${encodeURIComponent(magnet)}&file=${idx}`, { method: 'POST', signal: request.signal });
        if (isStale(request.id)) return;
        if (!prepare.ok) throw await responseError(prepare, 'errors.startPreparation');
        loadDownloads({ quiet: true });
        const res = await apiFetch(`/api/media/info?magnet=${encodeURIComponent(magnet)}&file=${idx}`, { signal: request.signal });
        if (!res.ok) throw await responseError(res, 'errors.mediaInfo');
        const info = await res.json();
        if (isStale(request.id)) return;
        tracksReady = true;
        setOptions($('audioTracks'), info.audioTracks?.length ? info.audioTracks.map(track => ({ value: track.index, label: () => formatTrackLabel(track, 'audio'), summary: () => trackLanguage(track) || track.title || number(track.index + 1) })) : [{ value: 0, label: () => t('player.default') }]);
        const preferredAudio = preferredTrackIndex('audio', activeDownloadID);
        if (info.audioTracks?.some(track => track.index === preferredAudio)) selectTrack('audioTracks', preferredAudio);
        setOptions($('subtitleTracks'), [{ value: -1, label: () => t('player.none'), summary: () => t('player.off') }, ...(info.subtitles || []).map(track => ({ value: track.index, label: () => formatTrackLabel(track, 'subtitle'), summary: () => trackLanguage(track) || track.title || number(track.index + 1) }))]);
        const preferredSubtitle = preferredTrackIndex('subtitle', activeDownloadID);
        if (info.subtitles?.some(track => track.index === preferredSubtitle)) selectTrack('subtitleTracks', preferredSubtitle);
        updateTrackLabels();
        updateSubtitleDelay();
        showMsg('fileMsg', '');
        removeWarning();
        if (wantsPlayback) startPlayback();
      } catch (error) {
        if (error.name === 'AbortError' || isStale(request.id)) return;
        removeWarning();
        showError('fileMsg', error, 'errors.tracks');
        setText($('play'), 'player.retry');
        $('play').hidden = false;
      } finally { finishFlowRequest(request); }
    }

    function launchPlayback() {
      wantsPlayback = true;
      updateMediaSession();
      $('playerWorkspace').hidden = false;
      $('step-files').style.display = '';
      closePlayerMenu(true);
      $('player-block').style.display = '';
      document.body.classList.add('has-player');
      $('play').hidden = true;
      if (tracksReady) startPlayback();
      else if (!flowRequestController) loadTracks();
    }
    function selectVideoFile(fileIndex) {
      if (fileIndex === selectedVideoIndex) return;
      selectedVideoIndex = fileIndex;
      const restart = wantsPlayback;
      cancelFlowRequest();
      pendingResume = null;
      destroyVideoAndHls({ resetLayout: !restart });
      try { localStorage.removeItem(`cinemator-playback:${activeDownloadID}`); } catch {}
      resetTracks();
      updateSelectedFile();
      showMsg('fileMsg', '');
      showMsg('trackMsg', '');
      showMsg('playerMsg', '');
      removeWarning();
      if (restart) launchPlayback();
    }

    async function startPlayback(resumeTime) {
      const magnet = activeMagnet;
      const idx = selectedVideoIndex;
      const audio = selectedTrack('audioTracks') || '0';
      const subtitle = selectedTrack('subtitleTracks') || '-1';
      const subtitleSelected = parseInt(subtitle, 10) >= 0;
      if (!magnet || idx === null) {
        showMsg('trackMsg', 'player.selectFile', true);
        return;
      }
      resumeTime ??= pendingResume?.magnet === magnet && pendingResume.fileIndex === Number(idx) ? pendingResume.time : retryTime;
      retryTime = resumeTime;
      const request = beginFlowRequest();
      const requestId = request.id;
      const wasPlaying = $('player-block').style.display !== 'none' || document.body.classList.contains('has-player');
      destroyVideoAndHls({ resetLayout: !wasPlaying });
      $('player-block').style.display = '';
      document.body.classList.add('has-player');
      $('play').hidden = true;
      removeWarning();
      showWarning();
      showMsg('trackMsg', '');
      showMsg('playerMsg', '');
      lastStreamActivityAt = Date.now();

      if (subtitleSelected) {
        clearSubtitleWait();
        subtitleWaitTimer = setTimeout(() => {
          setWarningExtra('player.waitingSubtitles');
        }, 8000);
      }
      try {
        const video = $('video');
        const params = new URLSearchParams({ magnet, file: idx, audio, subtitle });
        if (!supportsHlsJS() && video.canPlayType('application/vnd.apple.mpegurl')) {
          const playback = crypto.getRandomValues(new Uint32Array(2));
          params.set('native', [...playback].map(value => value.toString(16).padStart(8, '0')).join(''));
          if (resumeTime > 0) params.set('resume', resumeTime);
        }
        const resp = await apiFetch(`/api/hls/prepare?${params}`, {
          redirect: 'follow',
          signal: request.signal,
        });
        if (!resp.ok) throw await responseError(resp, 'errors.stream');
        if (isStale(requestId)) return;
        const m3u8 = new URL(resp.url);
        m3u8.searchParams.set('t', Date.now());
        const offset = Number(m3u8.searchParams.get('from')) || 0;
        $('player-block').style.display = '';
        document.body.classList.add('has-player');
        playbackOffsets.set(video, offset);
        rememberPlayback(video, magnet, Number(idx), m3u8.searchParams.has('from') ? resumeTime : 0);
        playHls(m3u8.href, subtitleSelected, resumeTime - offset);
        pendingResume = null;
        loadDownloads({ quiet: true });
      } catch (e) {
        if (e.name === 'AbortError') return;
        if (isStale(requestId)) return;
        removeWarning();
        showError('trackMsg', e, 'errors.stream');
        setText($('play'), 'player.retry');
        $('play').hidden = false;
        return;
      } finally {
        finishFlowRequest(request);
      }
    }

    $('play').onclick = launchPlayback;
    ['audio', 'subtitle'].forEach(type => {
      const id = type + 'Tracks';
      $(id).addEventListener('click', event => {
        const option = event.target.closest('[data-value]');
        if (!option || option.disabled || !tracksReady) return;
        const changed = option.dataset.value !== selectedTrack(id);
        selectTrack(id, option.dataset.value);
        updateTrackLabels();
        closePlayerMenu(true);
        if (activeDownloadID) {
          const index = Number(selectedTrack(id));
          if (Number.isSafeInteger(index) && index >= (type === 'audio' ? 0 : -1)) {
            const key = `cinemator-${type}:${activeDownloadID}`;
            trackPreferences.set(key, index);
            try { localStorage.setItem(key, String(index)); } catch {}
          }
        }
        updateSubtitleDelay();
        if (changed && wantsPlayback) startPlayback($('video').readyState > 0 ? playbackTime($('video')) : retryTime);
      });
    });

    function applySubtitleDelay(video, delaySec) {
      if (!video || !video.textTracks) return;
      const track = Array.from(video.textTracks).find(t => t.kind === 'subtitles' || t.kind === 'captions');
      if (!track || !track.cues) return;
      for (let i = 0; i < track.cues.length; i++) {
        const cue = track.cues[i];
        if (cue.__origStart === undefined) {
          cue.__origStart = cue.startTime;
          cue.__origEnd = cue.endTime;
        }
        cue.startTime = Math.max(0, cue.__origStart + delaySec);
        cue.endTime = Math.max(cue.startTime, cue.__origEnd + delaySec);
      }
    }

    function showSubtitleTextTracks(video) {
      if (!video || !video.textTracks) return;
      let enabled = false;
      Array.from(video.textTracks).forEach(track => {
        if (track.kind !== 'subtitles' && track.kind !== 'captions') return;
        track.mode = enabled ? 'disabled' : 'showing';
        enabled = true;
      });
    }

    function watchSubtitleUpdates(video, onUpdate) {
      if (!video || !video.textTracks) return;
      const tracks = video.textTracks;
      const attachTrack = track => {
        if (!track || !track.addEventListener) return;
        track.addEventListener('cuechange', onUpdate);
      };
      Array.from(tracks).forEach(attachTrack);
      if (tracks.addEventListener) {
        tracks.addEventListener('addtrack', e => {
          attachTrack(e.track);
          showSubtitleTextTracks(video);
          setTimeout(onUpdate, 0);
        });
      }
    }

    function showPlaybackError(details) {
      retryTime = $('video').readyState > 0 ? playbackTime($('video')) : retryTime;
      setText($('play'), 'player.retry');
      $('play').hidden = false;
      removeWarning();
      showError('playerMsg', { detail: details }, 'player.playbackError');
    }

    function supportsHlsJS() {
      return typeof Hls !== 'undefined' && Hls.isSupported();
    }

    function playHls(src, enableSubtitles, resumeTime = 0) {
      const video = $('video');
      video.style.opacity = 0;
      setTimeout(() => { video.style.opacity = 1; }, 120);
      lastStreamActivityAt = Date.now();
      const current = () => video === $('video');
      video.addEventListener('error', () => { if (current()) showPlaybackError('Native media error'); });

      const reapplySubtitleDelay = () => applySubtitleDelay(video, subtitleDelay);
      if (enableSubtitles) {
        watchSubtitleUpdates(video, reapplySubtitleDelay);
      }

      let fragLoaded = false;
      function hideWarningOnce() {
        if (!fragLoaded) {
          fragLoaded = true;
          removeWarning();
        }
      }
      function markStreamActive() {
        if (!current()) return;
        $('play').hidden = true;
        lastStreamActivityAt = Date.now();
        clearPlaybackError();
        hideWarningOnce();
      }
      if (supportsHlsJS()) {
        hls = new Hls({ startPosition: resumeTime });
        hls.loadSource(src);
        hls.attachMedia(video);

        hls.on(Hls.Events.MANIFEST_PARSED, () => {
          if (!current()) return;
          lastStreamActivityAt = Date.now();
          if (resumeTime > 0) {
            video.currentTime = resumeTime;
          }
          if (enableSubtitles && hls.subtitleTracks && hls.subtitleTracks.length > 0) {
            hls.subtitleTrack = 0;
            hls.subtitleDisplay = true;
            showSubtitleTextTracks(video);
            reapplySubtitleDelay();
          }
        });
        if (enableSubtitles) {
          hls.on(Hls.Events.SUBTITLE_TRACK_LOADED, () => {
            if (!current()) return;
            showSubtitleTextTracks(video);
            reapplySubtitleDelay();
          });
          hls.on(Hls.Events.SUBTITLE_TRACK_SWITCH, () => {
            if (!current()) return;
            showSubtitleTextTracks(video);
            reapplySubtitleDelay();
          });
        }
        hls.on(Hls.Events.FRAG_LOADED, markStreamActive);
        hls.on(Hls.Events.ERROR, (evt, data) => {
          if (!current()) return;
          const levelEmpty = data.details === 'levelEmptyError' ||
            (Hls.ErrorDetails && data.details === Hls.ErrorDetails.LEVEL_EMPTY_ERROR);
          if (levelEmpty && (fragLoaded || Date.now() - lastStreamActivityAt < 8000)) {
            return;
          }
          if (data.fatal) {
            showPlaybackError(data.details);
          }
        });
      } else if (video.canPlayType('application/vnd.apple.mpegurl')) {
        video.addEventListener('loadedmetadata', () => {
          if (!current()) return;
          video.currentTime = resumeTime;
        }, { once: true });
        video.addEventListener('canplay', markStreamActive, { once: true });
        video.addEventListener('playing', markStreamActive);
        video.addEventListener('loadeddata', () => {
          markStreamActive();
          if (enableSubtitles) showSubtitleTextTracks(video);
          reapplySubtitleDelay();
        }, { once: true });
        video.src = src;
      } else {
        removeWarning();
        showError('playerMsg', new Error('player.hlsUnsupported'), 'player.hlsUnsupported');
      }
    }

    function updateDelayDisplay() {
      const el = $('subDelayValue');
      if (el) setText(el, 'player.seconds', { value: number(subtitleDelay, { minimumFractionDigits: 1, maximumFractionDigits: 1 }) });
      setText($('subDelayMinus'), 'player.seconds', { value: number(-0.5) });
      setText($('subDelayPlus'), 'player.seconds', { value: number(0.5, { signDisplay: 'always' }) });
    }
    function changeDelay(delta) {
      subtitleDelay = Math.max(-10, Math.min(10, subtitleDelay + delta));
      localStorage.setItem('subtitle-delay', subtitleDelay.toString());
      updateDelayDisplay();
      applySubtitleDelay($('video'), subtitleDelay);
      if (hls && hls.subtitleTracks && hls.subtitleTracks.length > 0) {
        hls.subtitleDisplay = true;
      }
    }
    updateDelayDisplay();
    const minusBtn = $('subDelayMinus');
    const plusBtn = $('subDelayPlus');
    if (minusBtn) minusBtn.onclick = () => changeDelay(-0.5);
    if (plusBtn) plusBtn.onclick = () => changeDelay(0.5);

    document.addEventListener('cinemator:languagechange', () => {
      renderDownloads(downloadCatalog);
      renderPreparationProgress();
      updateDelayDisplay();
      for (const option of document.querySelectorAll('.track-label')) {
        const label = optionLabels.get(option);
        if (label) option.textContent = label();
      }
      updateSelectedFile();
      updateTrackLabels();
    });
