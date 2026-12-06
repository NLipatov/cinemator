import { test, expect } from '@playwright/test';
import { openPage } from './fixtures.mjs';

function preparingDownload(id, downloadedBytes, totalBytes = 100) {
  return {
    id,
    title: id,
    magnet: `magnet:${id}`,
    status: 'preparing',
    selectedFileIndex: 0,
    files: [{ index: 0, name: 'Video.mp4', size: totalBytes }],
    progress: {
      fileIndex: 0, stage: 'preparing', totalBytes, downloadedBytes,
      receivedBytes: downloadedBytes, preparedSeconds: 30, peers: 1,
      sampledAt: '2026-01-01T00:00:00Z',
    },
  };
}

async function openDownloads(page, respond) {
  await openPage(page, '/', 'en');
  await page.route(/\/api\/downloads(?:\?|$)/, respond);
  await page.reload();
}

test('download bars fill the inset area of every card at each grid density', async ({ page }) => {
  const values = [0, 0.01, 50, 99, 99.99, 100, 110];
  const downloads = values.map((value, i) => preparingDownload(String(i), value * 100, 10000));
  downloads[1].title = 'LongFilenameWithoutSpaces'.repeat(8);
  await openDownloads(page, route => route.fulfill({ json: downloads }));
  const bars = page.locator('#downloadsList > .download-row > progress:visible');
  await expect(bars).toHaveCount(downloads.length);

  for (const fontSize of [16, 32]) {
    await page.evaluate(size => { document.documentElement.style.fontSize = size + 'px'; }, fontSize);
    for (const width of [320, 390, 768, 1280]) {
      await page.setViewportSize({ width, height: 900 });
      const boxes = await bars.evaluateAll(elements => elements.map(bar => {
        const card = bar.parentElement.getBoundingClientRect();
        const rect = bar.getBoundingClientRect();
        const inset = parseFloat(getComputedStyle(bar.parentElement.querySelector('.download-caption')).paddingInlineStart);
        return { left: rect.left - card.left, right: card.right - rect.right, width: rect.width, inset, value: bar.value };
      }));
      for (const [i, box] of boxes.entries()) {
        expect(box.value).toBeCloseTo(Math.min(1, values[i] / 100), 8);
        expect(box.width).toBeGreaterThan(0);
        expect(Math.abs(box.left - box.inset)).toBeLessThan(0.1);
        expect(Math.abs(box.right - box.inset)).toBeLessThan(0.1);
      }
    }
  }
});

test('card progress recovers after missing totals, a failed refresh, and removal', async ({ page }) => {
  const item = preparingDownload('active', 99);
  let downloads = [item];
  let status = 200;
  await openDownloads(page, route => route.fulfill({ status, json: downloads }));
  const bar = page.locator('.download-row[data-id="active"] progress');
  const refresh = () => page.evaluate(() => window.dispatchEvent(new Event('focus')));
  await expect(bar).toHaveJSProperty('value', 0.99);
  await expect(bar).toBeVisible();

  for (const total of [0, -1]) {
    item.progress.totalBytes = total;
    await refresh();
    await expect(bar).toBeHidden();
    item.progress.totalBytes = 100;
    await refresh();
    await expect(bar).toBeVisible();
  }
  status = 503;
  await refresh();
  await expect(bar).toBeHidden();
  status = 200;
  item.progress.downloadedBytes = 100;
  await refresh();
  await expect(bar).toBeVisible();
  await expect(bar).toHaveJSProperty('value', 1);

  item.status = 'ready';
  delete item.progress;
  await refresh();
  await expect(bar).toBeHidden();
  downloads = [];
  await refresh();
  await expect(page.locator('.downloads-empty')).toBeVisible();
  await expect(bar).toHaveCount(0);
  downloads = [preparingDownload('active', 0)];
  await refresh();
  await expect(bar).toBeVisible();
  await expect(bar).toHaveJSProperty('value', 0);
});

test('a progress refresh leaves unchanged cards and their open menus untouched', async ({ page }) => {
  const now = new Date('2026-01-01T00:00:00Z');
  await page.clock.setFixedTime(now);
  const active = preparingDownload('active', 20);
  const ready = {
    ...preparingDownload('ready', 100),
    status: 'ready',
    expiresAt: '2026-01-01T00:10:00Z',
    progress: undefined,
  };
  await openDownloads(page, route => route.fulfill({ json: [ready, active] }));
  const readyRow = page.locator('.download-row[data-id="ready"]');
  const readyMenu = readyRow.locator('.download-options');
  await readyRow.locator('.download-more').click();
  await expect(readyMenu).toBeVisible();
  await expect(readyMenu.locator('[data-action="restart"]')).toBeFocused();
  await expect(readyRow.locator('.download-expiry')).toHaveText('Deletes in 10m');

  await page.locator('#downloadsList').evaluate(list => {
    window.downloadMutations = [];
    new MutationObserver(records => {
      for (const record of records) {
        window.downloadMutations.push({
          row: record.target.closest('.download-row')?.dataset.id,
          attribute: record.attributeName,
        });
      }
    }).observe(list, { childList: true, attributes: true, subtree: true });
  });
  active.progress.downloadedBytes = 40;
  await page.evaluate(() => window.dispatchEvent(new Event('focus')));
  await expect(page.locator('.download-row[data-id="active"] progress')).toHaveJSProperty('value', 0.4);
  const mutations = await page.evaluate(() => window.downloadMutations);
  expect(mutations).toEqual(expect.arrayContaining([{ row: 'active', attribute: 'value' }]));
  expect(mutations.every(mutation => mutation.row === 'active')).toBe(true);
  await expect(readyMenu.locator('[data-action="restart"]')).toBeFocused();

  await page.clock.setFixedTime(new Date(now.getTime() + 60000));
  await page.evaluate(() => window.dispatchEvent(new Event('focus')));
  await expect(readyRow.locator('.download-expiry')).toHaveText('Deletes in 9m');
  await expect(readyMenu.locator('[data-action="restart"]')).toBeFocused();
});

test('opening and closing a preparing video moves only its own progress bar', async ({ page }) => {
  const downloads = [preparingDownload('selected', 99), preparingDownload('other', 20)];
  await openDownloads(page, route => route.fulfill({ json: downloads }));
  // Keep the prepare request pending while the user opens and closes the player.
  await page.route('**/api/hls/prepare?*', () => {});
  const selected = page.locator('.download-row[data-id="selected"]');
  const bar = selected.locator('progress');
  const other = page.locator('.download-row[data-id="other"] progress');
  const player = page.locator('#preparationProgress');
  await expect(bar).toBeVisible();
  await selected.locator('.download-open').click();
  await expect(player).toBeVisible();
  await expect(player).toHaveJSProperty('value', 0.99);
  await expect(bar).toBeHidden();
  await expect(other).toBeVisible();
  await page.locator('#closePlayer').click();
  await expect(player).toBeHidden();
  await expect(bar).toBeVisible();
  await expect(other).toHaveJSProperty('value', 0.2);
});
