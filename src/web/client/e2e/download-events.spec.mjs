import { expect, test } from '@playwright/test';
import { openPage } from './fixtures.mjs';

async function openWithDownloadEvents(page, respond) {
  await page.clock.install({ time: new Date('2026-01-01T00:00:00Z') });
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      constructor(url) {
        super();
        this.url = url;
        window.downloadStream = this;
      }
      close() {}
    };
  });
  await openPage(page, '/', 'en');
  await page.route(/\/api\/downloads(?:\?|$)/, respond);
  await page.reload();
  await expect.poll(() => page.evaluate(() => window.downloadStream?.url)).toBe('/api/downloads/events?updates=1');
}

function deliver(page, event, data) {
  return deliverRaw(page, event, JSON.stringify(data));
}

function deliverRaw(page, event, data) {
  return page.evaluate(({ event, data }) => {
    window.downloadStream.dispatchEvent(new MessageEvent(event, { data }));
  }, { event, data });
}

function download(id, status = 'ready') {
  return {
    id, title: id, status, magnet: `magnet:${id}`, selectedFileIndex: 0,
    files: [{ index: 0, name: `${id}.mp4`, size: 100 }],
  };
}

function sample(downloadedBytes) {
  return {
    fileIndex: 0, stage: 'playable', totalBytes: 100, downloadedBytes,
    receivedBytes: downloadedBytes, preparedSeconds: 30, peers: 1,
    sampledAt: new Date(Date.UTC(2026, 0, 1, 0, 0, downloadedBytes / 10)).toISOString(),
  };
}

test('download events update progress, add, remove and reorder cards without fetching the catalog', async ({ page }) => {
  let catalogRequests = 0;
  await openWithDownloadEvents(page, route => {
    catalogRequests++;
    return route.fulfill({ json: [] });
  });
  const ready = download('ready');
  const active = { ...download('active', 'preparing'), progress: sample(20) };
  await deliver(page, 'snapshot', [ready, active]);
  const bar = page.locator('.download-row[data-id="active"] progress');
  const titles = page.locator('.download-title');
  await expect(bar).toHaveJSProperty('value', 0.2);
  await expect(titles).toHaveText(['ready', 'active']);

  await page.locator('.download-row[data-id="ready"] .download-more').click();
  const restart = page.locator('.download-row[data-id="ready"] [data-action="restart"]');
  await expect(restart).toBeFocused();
  await deliver(page, 'update', { progress: { active: sample(40) } });
  await expect(bar).toHaveJSProperty('value', 0.4);
  await expect(restart).toBeFocused();
  await page.clock.fastForward(8000);
  await page.evaluate(() => window.dispatchEvent(new Event('focus')));

  const added = download('added', 'awaiting_selection');
  await deliver(page, 'update', {
    downloads: [{ ...download('active') }, added],
    removed: ['ready'],
    order: ['active', 'added'],
  });
  await expect(titles).toHaveText(['active', 'added']);
  await expect(bar).toBeHidden();

  await page.route('**/api/downloads/added', route => route.fulfill({ status: 204 }));
  page.once('dialog', dialog => dialog.accept());
  const addedRow = page.locator('.download-row[data-id="added"]');
  await addedRow.locator('.download-more').click();
  const deleted = page.waitForResponse(response => response.request().method() === 'DELETE');
  await addedRow.locator('[data-action="delete"]').click();
  await deleted;
  await deliver(page, 'update', { removed: ['added'], order: ['active'] });
  await expect(titles).toHaveText(['active']);
  await expect(page.locator('.download-row[data-id="active"] .download-open')).toBeFocused();
  expect(catalogRequests).toBe(0);
});

for (const status of [200, 401]) {
  test(`a fresh snapshot takes precedence over a delayed fallback with status ${status}`, async ({ page }) => {
    let releaseFallback;
    const fallback = new Promise(resolve => { releaseFallback = resolve; });
    let catalogRequests = 0;
    const loginRequests = [];
    page.on('request', request => {
      if (new URL(request.url()).pathname === '/login') loginRequests.push(request.url());
    });
    await openWithDownloadEvents(page, async route => {
      catalogRequests++;
      await fallback;
      await route.fulfill({ status, json: [download('old')] });
    });
    const titles = page.locator('.download-title');
    await deliver(page, 'snapshot', [download('first')]);
    await expect(titles).toHaveText(['first']);

    try {
      await deliver(page, 'error');
      await page.clock.fastForward(5000);
      await expect.poll(() => catalogRequests).toBe(1);
      await deliver(page, 'snapshot', [download('current')]);
      await expect(titles).toHaveText(['current']);
      const finished = page.waitForEvent('requestfinished', {
        predicate: request => new URL(request.url()).pathname === '/api/downloads',
      });
      releaseFallback();
      await finished;
      await page.clock.fastForward(35000);
      await expect(titles).toHaveText(['current']);
      expect(catalogRequests).toBe(1);
      expect(loginRequests).toEqual([]);

      await page.evaluate(() => {
        const oldStream = window.downloadStream;
        window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }));
        window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }));
        oldStream.dispatchEvent(new MessageEvent('snapshot', { data: '[]' }));
      });
      await expect(titles).toHaveText(['current']);
      await deliver(page, 'snapshot', [download('restored')]);
      await expect(titles).toHaveText(['restored']);
      expect(catalogRequests).toBe(1);
    } finally {
      releaseFallback();
    }
  });
}

for (const event of ['snapshot', 'update']) {
  test(`an invalid SSE ${event} recovers from the catalog and reconnects`, async ({ page }) => {
    let catalogRequests = 0;
    await openWithDownloadEvents(page, route => {
      catalogRequests++;
      return route.fulfill({ json: [download('fallback')] });
    });
    if (event === 'update') await deliver(page, 'snapshot', [download('original')]);
    // The update is valid JSON but references a card absent from the snapshot.
    await deliverRaw(page, event, event === 'snapshot' ? '{invalid' : '{"order":["missing"]}');
    const titles = page.locator('.download-title');
    await expect(titles).toHaveText(['fallback']);
    expect(catalogRequests).toBe(1);
    await deliver(page, 'snapshot', [download('superseded')]);
    await expect(titles).toHaveText(['fallback']);
    await page.clock.fastForward(31000);
    await deliver(page, 'snapshot', [download('reconnected')]);
    await expect(titles).toHaveText(['reconnected']);
  });
}

test('deletion reconciles through a fallback when a live stream withholds its update', async ({ page }) => {
  let catalogRequests = 0;
  const remaining = download('remaining');
  await openWithDownloadEvents(page, route => {
    catalogRequests++;
    return route.fulfill({ json: [remaining] });
  });
  await deliver(page, 'snapshot', [download('remove'), remaining]);
  await page.route('**/api/downloads/remove', route => route.fulfill({ status: 204 }));
  page.once('dialog', dialog => dialog.accept());
  const row = page.locator('.download-row[data-id="remove"]');
  await row.locator('.download-more').click();
  const deleted = page.waitForResponse('**/api/downloads/remove');
  await row.locator('[data-action="delete"]').click();
  await expect(page.locator('#downloadsMsg')).toContainText('Deleting');
  await (await deleted).finished();
  expect(catalogRequests).toBe(0);

  await page.clock.fastForward(5100);
  await expect(row).toHaveCount(0);
  await expect(page.locator('#downloadsMsg')).toHaveText('Download deleted');
  await expect(page.locator('.download-row[data-id="remaining"] .download-open')).toBeFocused();
  expect(catalogRequests).toBe(1);
});

test('a stalled reconciliation reports a catalog error after deletion', async ({ page }) => {
  let releaseFallback;
  const fallback = new Promise(resolve => { releaseFallback = resolve; });
  let catalogRequests = 0;
  await openWithDownloadEvents(page, async route => {
    catalogRequests++;
    await fallback;
    await route.fulfill({ json: [] }).catch(() => {});
  });
  await deliver(page, 'snapshot', [download('remove')]);
  await page.route('**/api/downloads/remove', route => route.fulfill({ status: 204 }));
  page.once('dialog', dialog => dialog.accept());
  const row = page.locator('.download-row[data-id="remove"]');
  try {
    await row.locator('.download-more').click();
    const deleted = page.waitForResponse('**/api/downloads/remove');
    await row.locator('[data-action="delete"]').click();
    await expect(page.locator('#downloadsMsg')).toContainText('Deleting');
    // The reconciliation timer starts after DELETE completes, not when the
    // loading message appears. Do not advance the clock before that response.
    await (await deleted).finished();
    await page.clock.fastForward(5100);
    await expect.poll(() => catalogRequests).toBe(1);
    await page.clock.fastForward(15100);
    await expect(page.locator('#downloadsMsg')).toHaveText('Could not load downloads');
  } finally {
    releaseFallback();
  }
});

test('a 401 from the current fallback still navigates to login', async ({ page }) => {
  await openWithDownloadEvents(page, route => route.fulfill({ status: 401 }));
  const login = page.waitForRequest(request => new URL(request.url()).pathname === '/login');
  await deliver(page, 'error');
  await login;
  await expect(page).toHaveURL(/\/login$/);
});

test('heartbeats keep the catalog connected and silence triggers recovery', async ({ page }) => {
  let requests = 0;
  await openWithDownloadEvents(page, route => {
    requests++;
    return route.fulfill({ json: [download('recovered')] });
  });
  await deliver(page, 'snapshot', [download('original')]);
  const original = await page.evaluateHandle(() => window.downloadStream);
  for (let i = 0; i < 3; i++) {
    await page.clock.fastForward(25000);
    await deliver(page, 'heartbeat', {});
  }
  await expect(page.locator('.download-title')).toHaveText('original');
  expect(requests).toBe(0);
  await page.clock.fastForward(40100);
  await expect(page.locator('.download-title')).toHaveText('recovered');
  expect(requests).toBe(1);
  await page.clock.fastForward(5100);
  expect(await original.evaluate(stream => stream === window.downloadStream)).toBe(false);
  await deliver(page, 'snapshot', [download('reconnected')]);
  await expect(page.locator('.download-title')).toHaveText('reconnected');
});

test('a silent initial stream reports a failed catalog request and recovers', async ({ page }) => {
  let failures = 0;
  await openWithDownloadEvents(page, route => {
    failures++;
    return route.fulfill({ status: 503 });
  });
  await expect(page.locator('#downloadsMsg')).toContainText('Loading downloads');
  await page.clock.fastForward(5100);
  await expect(page.locator('#downloadsMsg')).toHaveText('Could not load downloads');
  await expect(page.locator('#downloadsMsg .loader')).toHaveCount(0);
  const message = await page.locator('#downloadsMsg span').elementHandle();
  const retry = page.waitForEvent('requestfinished', {
    predicate: request => new URL(request.url()).pathname === '/api/downloads',
  });
  await page.clock.fastForward(2100);
  await retry;
  expect(failures).toBe(2);
  expect(await message.evaluate(element => element.isConnected)).toBe(true);
  await deliver(page, 'snapshot', [download('available')]);
  await expect(page.locator('.download-title')).toHaveText('available');
  await expect(page.locator('#downloadsMsg')).toBeEmpty();
});

test('an incomplete progress frame keeps valid progress until recovery', async ({ page }) => {
  const active = { ...download('active', 'preparing'), progress: sample(20) };
  await openWithDownloadEvents(page, route => route.fulfill({ json: [active] }));
  await deliver(page, 'snapshot', [active]);
  const bar = page.locator('.download-progress');
  await expect(bar).toHaveJSProperty('value', 0.2);
  const fallback = page.waitForResponse(res => new URL(res.url()).pathname === '/api/downloads');
  await deliver(page, 'update', { progress: { active: {} } });
  await fallback;
  await expect(bar).toHaveAttribute('value', '0.2');
});

test('a remote removal moves keyboard focus to the next card or Add', async ({ page }) => {
  await openWithDownloadEvents(page, route => route.fulfill({ json: [] }));
  await deliver(page, 'snapshot', [download('first'), download('next')]);
  await page.locator('.download-row[data-id="first"] .download-more').press('Enter');
  await expect(page.locator('.download-row[data-id="first"] [data-action="restart"]')).toBeFocused();
  await deliver(page, 'update', { removed: ['first'] });
  await expect(page.locator('.download-row[data-id="next"] .download-open')).toBeFocused();
  await deliver(page, 'update', { removed: ['next'] });
  await expect(page.locator('#addDownloadBtn')).toBeFocused();
});

test('a remote removal closes the active player and cancels its pending launch', async ({ page }) => {
  let releasePreparation;
  const preparation = new Promise(resolve => { releasePreparation = resolve; });
  await openWithDownloadEvents(page, route => route.fulfill({ json: [] }));
  await page.route('**/api/hls/prepare?*', async route => {
    await preparation;
    await route.fulfill({ status: 200 }).catch(() => {});
  });
  try {
    await deliver(page, 'snapshot', [download('first'), download('next')]);
    const request = page.waitForRequest('**/api/hls/prepare?*');
    await page.locator('.download-row[data-id="first"] .download-open').click();
    await request;
    await expect(page.locator('#playerWorkspace')).toBeVisible();
    await deliver(page, 'update', { removed: ['first'] });
    await expect(page.locator('#playerWorkspace')).toBeHidden();
    await expect(page.locator('#downloadsMsg')).toHaveText('Download deleted');
    await expect(page.locator('.download-row[data-id="next"] .download-open')).toBeFocused();
  } finally {
    releasePreparation();
  }
});
