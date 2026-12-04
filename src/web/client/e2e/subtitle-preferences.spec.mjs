import {test, expect} from '@playwright/test';
import {openPlayer} from './player-fixture.mjs';

const files = [0, 4, 19, 25].map((index, ordinal) => ({index, name: `0${ordinal + 1}.mp4`, size: 512}));
const subtitles = [{index: 0, language: 'rus'}, {index: 1, language: 'eng'}];

function streams(page) {
  const requests = [];
  page.on('request', request => {
    const url = new URL(request.url());
    if (request.method() === 'GET' && request.resourceType() === 'fetch' && url.pathname === '/api/hls/prepare') {
      requests.push({file: Number(url.searchParams.get('file')), subtitle: Number(url.searchParams.get('subtitle'))});
    }
  });
  return requests;
}

async function ready(page, ordinal, subtitle) {
  await expect(page.locator('#selectedFile')).toHaveText(files[ordinal].name);
  await expect(page.locator('#subtitleTracks [aria-checked="true"]')).toHaveAttribute('data-value', String(subtitle));
  await expect.poll(() => page.locator('#video').evaluate(video => video.duration)).toBe(120);
}

async function chooseSubtitle(page, index) {
  await page.locator('#subtitlesMenuButton').click();
  await page.locator(`#subtitleTracks [data-value="${index}"]`).click();
  await expect.poll(() => page.locator('#video').evaluate(video => video.duration)).toBe(120);
}

for (const source of ['HLS', 'native']) {
  test(`${source}: subtitles follow navigation, reopening and reload, including turning them off`, async ({page}) => {
    const row = await openPlayer(page, {source, files, subtitles});
    const requests = streams(page);
    await row.locator('.download-open').click();
    await ready(page, 1, -1);
    await chooseSubtitle(page, 0);
    await page.locator('#nextVideo').click();
    await ready(page, 2, 0);
    await page.locator('#previousVideo').click();
    await ready(page, 1, 0);
    await page.locator('#videoMenuButton').click();
    await page.getByRole('menuitemradio', {name: '01.mp4', exact: true}).click();
    await ready(page, 0, 0);
    await page.locator('#closePlayer').click();
    await row.locator('.download-open').click();
    await ready(page, 0, 0);
    await page.reload();
    await row.locator('.download-open').click();
    await ready(page, 0, 0);
    await chooseSubtitle(page, -1);
    await page.locator('#nextVideo').click();
    await ready(page, 1, -1);
    await page.reload();
    await row.locator('.download-open').click();
    await ready(page, 1, -1);
    expect(requests).toEqual([
      {file: 4, subtitle: -1}, {file: 4, subtitle: 0}, {file: 19, subtitle: 0},
      {file: 4, subtitle: 0}, {file: 0, subtitle: 0}, {file: 0, subtitle: 0},
      {file: 0, subtitle: 0}, {file: 0, subtitle: -1}, {file: 4, subtitle: -1}, {file: 4, subtitle: -1},
    ]);
  });
}

for (const explicitOff of [false, true]) {
  test(`missing subtitles preserve the preference unless explicitly turned off (${explicitOff}), including retry`, async ({page}) => {
    const row = await openPlayer(page, {files, subtitles});
    await page.route('**/api/media/info?*', route => {
      const file = Number(new URL(route.request().url()).searchParams.get('file'));
      return route.fulfill({json: {audioTracks: [{index: 0}], subtitles: file === 19 ? [] : subtitles}});
    });
    const requests = streams(page);
    await row.locator('.download-open').click();
    await ready(page, 1, -1);
    await chooseSubtitle(page, 1);
    await page.locator('#nextVideo').click();
    await ready(page, 2, -1);
    // Reload also must not replace the saved preference with the automatic fallback.
    await page.reload();
    await row.locator('.download-open').click();
    await ready(page, 2, -1);
    if (explicitOff) {
      await page.locator('#video').evaluate(video => { video.currentTime = 42; });
      await chooseSubtitle(page, -1);
      expect(await page.locator('#video').evaluate(video => video.currentTime)).toBe(42);
    }
    const fail = route => route.request().method() === 'GET' ? route.fulfill({status: 503}) : route.fallback();
    await page.route('**/api/hls/prepare?*', fail);
    await page.locator('#nextVideo').click();
    await expect(page.locator('#play')).toHaveText('Retry');
    await expect(page.locator('#play')).toBeVisible();
    await page.unroute('**/api/hls/prepare?*', fail);
    await page.locator('#play').click();
    const expected = explicitOff ? -1 : 1;
    await ready(page, 3, expected);
    expect(requests).toEqual([
      {file: 4, subtitle: -1}, {file: 4, subtitle: 1}, {file: 19, subtitle: -1},
      {file: 19, subtitle: -1}, {file: 25, subtitle: expected}, {file: 25, subtitle: expected},
    ]);
  });
}

test('subtitle preferences are separate for each download and independent of audio', async ({page}) => {
  const row = await openPlayer(page, {files, subtitles, tracks: 2});
  const other = page.locator('.download-row[data-id="other"] .download-open');
  await row.locator('.download-open').click();
  await ready(page, 1, -1);
  await page.locator('#audioMenuButton').click();
  await page.locator('#audioTracks [data-value="1"]').click();
  await chooseSubtitle(page, 0);
  await other.click();
  await ready(page, 1, -1);
  await chooseSubtitle(page, 1);
  await page.reload();
  await row.locator('.download-open').click();
  await ready(page, 1, 0);
  await expect(page.locator('#audioTracks [aria-checked="true"]')).toHaveAttribute('data-value', '1');
  await chooseSubtitle(page, -1);
  await other.click();
  await ready(page, 1, 1);
  await expect(page.locator('#audioTracks [aria-checked="true"]')).toHaveAttribute('data-value', '0');
});

test('invalid or unavailable saved subtitle indices leave subtitles off and allow playback', async ({page}) => {
  const row = await openPlayer(page, {files, subtitles});
  for (const value of ['broken json', '-2', '1.5', '99', 'null', '"1"']) {
    await page.evaluate(value => localStorage.setItem('cinemator-subtitle:ready', value), value);
    await page.reload();
    await row.locator('.download-open').click();
    await ready(page, 1, -1);
  }
});

test('unavailable storage still preserves subtitles while navigating in the current page', async ({page}) => {
  await page.addInitScript(() => {
    for (const method of ['getItem', 'setItem']) {
      const original = Storage.prototype[method];
      Storage.prototype[method] = function (key, ...args) {
        if (key.startsWith('cinemator-subtitle:')) throw new Error('Storage unavailable');
        return original.call(this, key, ...args);
      };
    }
  });
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  const row = await openPlayer(page, {files, subtitles});
  await row.locator('.download-open').click();
  await ready(page, 1, -1);
  await chooseSubtitle(page, 1);
  await page.locator('#nextVideo').click();
  await ready(page, 2, 1);
  await chooseSubtitle(page, -1);
  await page.locator('#previousVideo').click();
  await ready(page, 1, -1);
  expect(errors).toEqual([]);
});
