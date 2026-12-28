// Export TestOAuthConsentFixture with JAWA_OAUTH_HTML set to an absolute path,
// then run node oauth-consent.mjs with the same environment.
import assert from 'node:assert/strict';
import { launchBrowser } from './browser.mjs';

const url = 'https://jawa.test/oauth/authorize?state=a%2Bb&client_id=test';
const browser = await launchBrowser();
try {
  const page = await browser.newPage({ javaScriptEnabled: false });
  const unexpected = [];
  await page.route('**/*', route => {
    const request = route.request();
    if (request.url() === url) {
      if (request.method() === 'POST') return route.fulfill({ status: 204 });
      return route.fulfill({ path: process.env.JAWA_OAUTH_HTML, contentType: 'text/html' });
    }
    if (request.url() === 'https://jawa.test/assets/style.css') {
      return route.fulfill({ path: '../assets/style.css' });
    }
    unexpected.push(request.url());
    return route.abort();
  });
  await page.goto(url);
  assert.deepEqual(await page.locator('dd').allTextContents(), [
    'Client <script>', `https://example.test/${'a'.repeat(100)}?x=1&y=%2F`,
  ]);
  for (const [width, decision] of [[320, 'deny'], [1440, 'allow']]) {
    await page.setViewportSize({ width, height: 800 });
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), width);
    const username = decision === 'allow' ? 'operator' : '';
    const password = decision === 'allow' ? 'fixture' : '';
    await page.getByLabel('Username').fill(username);
    await page.getByLabel('Password').fill(password);
    const [post] = await Promise.all([
      page.waitForRequest(r => r.method() === 'POST'),
      page.locator(`button[value=${decision}]`).click(),
    ]);
    assert.equal(post.url(), url);
    assert.equal(post.headers().origin, new URL(url).origin);
    assert.equal(post.headers().referer, new URL(url).origin + '/');
    assert.deepEqual(Object.fromEntries(new URLSearchParams(post.postData())), {
      _csrf: 'fixture', username, password, decision,
    });
  }
  assert.deepEqual(unexpected, []);
} finally {
  await browser.close();
}
