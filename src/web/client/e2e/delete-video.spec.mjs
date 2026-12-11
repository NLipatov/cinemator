import { test, expect } from '@playwright/test';
import { openPlayer } from './player-fixture.mjs';

const files = [
  { index: 0, name: '01.mp4', size: 512 },
  { index: 4, name: '02.mp4', size: 512 },
  { index: 19, name: '03.mp4', size: 512 },
];

async function mockDeletion(page, { fail = false } = {}) {
  const downloads = await page.evaluate(() => fetch('/api/downloads').then(r => r.json()));
  const requests = [];
  await page.route(/\/api\/downloads(?:\?|$)/, route => route.fulfill({ json: downloads }));
  await page.route('**/api/hls/prepare?*', route => {
    if (route.request().method() !== 'POST') return route.fallback();
    const index = Number(new URL(route.request().url()).searchParams.get('file'));
    downloads[0].selectedFileIndex = index;
    downloads[0].status = 'ready';
    downloads[0].deletedFileIndices = (downloads[0].deletedFileIndices || []).filter(value => value !== index);
    downloads[0].preparedFileIndices = [...new Set([...(downloads[0].preparedFileIndices || []), index])];
    return route.fulfill({ status: 204 });
  });
  await page.route('**/api/downloads/ready/files/*', route => {
    requests.push(route.request());
    if (fail) return route.fulfill({ status: 500, body: 'disk unavailable' });
    const index = Number(new URL(route.request().url()).pathname.split('/').at(-1));
    downloads[0].preparedFileIndices = downloads[0].preparedFileIndices.filter(value => value !== index);
    downloads[0].deletedFileIndices = [...(downloads[0].deletedFileIndices || []), index];
    if (downloads[0].selectedFileIndex === index) {
      delete downloads[0].selectedFileIndex;
      downloads[0].status = 'awaiting_selection';
    }
    return route.fulfill({ status: 204 });
  });
  return requests;
}

for (const index of [0, 4]) {
  test(`deleting file ${index} ${index === 4 ? 'closes its player' : 'preserves sibling playback'}`, async ({ page }) => {
    const row = await openPlayer(page, { files, preparedFileIndices: [0, 4] });
    const requests = await mockDeletion(page);
    await row.locator('.download-open').click();
    await expect.poll(() => page.locator('#video').evaluate(v => v.duration)).toBe(120);
    await page.locator('#video').evaluate(v => { v.currentTime = 42; });
    await page.locator('#videoMenuButton').click();
    const name = files.find(file => file.index === index).name;
    page.once('dialog', async dialog => {
      expect(dialog.message()).toContain(name);
      await dialog.accept();
    });
    await page.getByRole('menuitem', { name: `Clear data for “${name}”`, exact: true }).click();
    await expect(page.locator('#downloadsMsg')).toContainText('Video data cleared');
    await expect(row.locator('.download-videos')).toHaveText('3 videos');
    expect(requests).toHaveLength(1);
    expect(requests[0].method()).toBe('DELETE');
    expect(new URL(requests[0].url()).pathname).toBe(`/api/downloads/ready/files/${index}`);
    if (index === 4) {
      await expect(page.locator('#playerWorkspace')).toBeHidden();
      expect(await page.evaluate(() => localStorage.getItem('cinemator-playback:ready'))).toBeNull();
    } else {
      await expect(page.locator('#playerWorkspace')).toBeVisible();
      await expect(page.locator('#selectedFile')).toHaveText('02.mp4');
      await expect(page.locator('#videoMenuLabel')).toHaveText('Video: 2/3');
      expect(await page.locator('#video').evaluate(v => v.currentTime)).toBe(42);
    }
    await row.locator('.download-videos').click();
    await expect(page.getByRole('menuitemradio', { name, exact: true })).toBeVisible();
    await expect(page.getByRole('menuitem', { name: `Clear data for “${name}”`, exact: true })).toHaveCount(0);
    await expect(page.getByRole('menuitemradio', { name: '03.mp4', exact: true })).toBeVisible();
  });
}

test('keyboard deletion can be cancelled and server errors keep the video', async ({ page }) => {
  const row = await openPlayer(page, { files });
  const requests = await mockDeletion(page, { fail: true });
  await row.locator('.download-videos').click();
  await page.keyboard.press('ArrowRight');
  const remove = page.getByRole('menuitem', { name: 'Clear data for “02.mp4”', exact: true });
  await expect(remove).toBeFocused();
  page.once('dialog', dialog => dialog.dismiss());
  await page.keyboard.press('Enter');
  expect(requests).toHaveLength(0);
  await expect(remove).toBeFocused();
  page.once('dialog', dialog => dialog.accept());
  await page.keyboard.press('Enter');
  await expect(page.locator('#downloadsMsg')).toContainText('Could not clear video data');
  await expect(row.locator('.download-videos')).toHaveText('3 videos');
  await expect(page.locator('#playerWorkspace')).toBeHidden();
});

test('a disk cleanup error stays retryable after catalog refresh and page reload', async ({ page }) => {
  const row = await openPlayer(page, { files });
  await mockDeletion(page, { fail: true });
  await row.locator('.download-open').click();
  await expect(page.locator('#playerWorkspace')).toBeVisible();
  await page.locator('#videoMenuButton').click();
  page.once('dialog', dialog => dialog.accept());
  await page.getByRole('menuitem', { name: 'Clear data for “02.mp4”', exact: true }).click();
  await expect(page.locator('#downloadsMsg')).toContainText('Could not clear video data');

  // HLS was removed, but source cleanup failed. The catalog update can arrive
  // after the DELETE error, so it must not announce successful reclamation.
  const downloads = await page.evaluate(() => fetch('/api/downloads').then(r => r.json()));
  downloads[0].preparedFileIndices = [];
  downloads[0].deletedFileIndices = [4];
  downloads[0].cleanupFailedFileIndices = [4];
  downloads[0].status = 'awaiting_selection';
  delete downloads[0].selectedFileIndex;
  await page.route(/\/api\/downloads(?:\?|$)/, route => route.fulfill({ json: downloads }));
  await page.evaluate(() => window.dispatchEvent(new Event('focus')));
  await expect(page.locator('#playerWorkspace')).toBeHidden();
  await expect(page.locator('#downloadsMsg')).toContainText('Could not clear video data');
  await expect(row.locator('.download-videos')).toHaveText('3 videos');
  await row.locator('.download-videos').click();
  const retry = page.getByRole('menuitem', { name: 'Retry clearing data for “02.mp4”', exact: true });
  await expect(retry).toBeVisible();

  await page.reload();
  await row.locator('.download-videos').click();
  await expect(retry).toBeVisible();
  const preparations = [];
  page.on('request', request => {
    if (request.method() === 'POST' && request.url().includes('/api/hls/prepare')) preparations.push(request);
  });
  let retries = 0;
  await page.route('**/api/downloads/ready/files/4', route => {
    retries++;
    downloads[0].cleanupFailedFileIndices = [];
    return route.fulfill({ status: 204 });
  });
  page.once('dialog', dialog => dialog.accept());
  await retry.click();
  await expect(page.locator('#downloadsMsg')).toContainText('Video data cleared');
  expect(retries).toBe(1);
  expect(preparations).toHaveLength(0);
  await row.locator('.download-videos').click();
  await expect(retry).toHaveCount(0);
  await expect(page.getByRole('menuitemradio', { name: '02.mp4', exact: true })).toBeVisible();
  await expect(row.locator('.download-videos')).toHaveText('3 videos');
});

test('unprepared and cleared files remain selectable without a delete button', async ({ page }) => {
  const row = await openPlayer(page, { files, preparedFileIndices: [0, 4], language: 'ru' });
  await mockDeletion(page);
  await row.locator('.download-videos').click();
  await expect(page.getByRole('menuitemradio', { name: '03.mp4', exact: true })).toBeVisible();
  await expect(page.getByRole('menuitem', { name: 'Удалить данные «03.mp4»', exact: true })).toHaveCount(0);
  page.once('dialog', dialog => dialog.accept());
  await page.getByRole('menuitem', { name: 'Удалить данные «01.mp4»', exact: true }).click();
  await expect(page.locator('#downloadsMsg')).toContainText('Данные видео удалены');
  await row.locator('.download-videos').click();
  await expect(page.getByRole('menuitem', { name: 'Удалить данные «01.mp4»', exact: true })).toHaveCount(0);
  const preparation = page.waitForRequest(request => request.method() === 'POST' && request.url().includes('/api/hls/prepare') && new URL(request.url()).searchParams.get('file') === '0');
  await page.getByRole('menuitemradio', { name: '01.mp4', exact: true }).click();
  await preparation;
  await expect(page.locator('#selectedFile')).toHaveText('01.mp4');
  await expect.poll(() => page.locator('#video').evaluate(video => video.duration)).toBe(120);
  await page.locator('#videoMenuButton').click();
  await expect(page.getByRole('menuitem', { name: 'Удалить данные «01.mp4»', exact: true })).toBeVisible();
});

for (const count of [2, 3]) {
  test(`keyboard clearing keeps playback, focus and all ${count} videos`, async ({ page }) => {
    const row = await openPlayer(page, { files: files.slice(0, count), preparedFileIndices: [0, 4] });
    await mockDeletion(page);
    await row.locator('.download-open').click();
    const video = page.locator('#video');
    await expect.poll(() => video.evaluate(v => v.duration)).toBe(120);
    await video.evaluate(async v => { v.currentTime = 42; await v.play(); });
    await page.locator('#videoMenuButton').click();
    await page.keyboard.press('Home');
    await page.keyboard.press('ArrowRight');
    await expect(page.getByRole('menuitem', { name: 'Clear data for “01.mp4”', exact: true })).toBeFocused();
    page.once('dialog', dialog => dialog.accept());
    await page.keyboard.press('Enter');
    await expect(page.locator('#downloadsMsg')).toContainText('Video data cleared');
    await expect(page.locator('#playerWorkspace')).toBeVisible();
    await expect(page.locator('#selectedFile')).toHaveText('02.mp4');
    await expect(page.locator('#videoNavigation')).toBeVisible();
    await expect(page.locator('#videoMenuButton')).toBeFocused();
    await expect(page.locator('#videoMenuLabel')).toHaveText(`Video: 2/${count}`);
    expect(await video.evaluate(v => v.paused)).toBe(false);
    const position = await video.evaluate(v => v.currentTime);
    expect(position).toBeGreaterThanOrEqual(42);
    await expect.poll(() => video.evaluate(v => v.currentTime)).toBeGreaterThan(position + 0.2);
  });
}
