import { test, expect, type Page } from '@playwright/test';

const waitForAnswer = (page: Page, status: number) => page.waitForResponse(
  (response) =>
    response.url().endsWith('/.cerberus/answer') &&
    response.request().method() === 'POST' &&
    response.status() === status,
  { timeout: 60000 },
);

// The wasm2js fallback worker is a separate chunk, fetched only when WebAssembly cannot be used.
const trackFallbackWorker = (page: Page) => {
  const requests: string[] = [];
  page.on('request', (request) => {
    if (request.url().includes('pow.js.worker')) {
      requests.push(request.url());
    }
  });
  return requests;
};

// WebAssembly solves too quickly to observe the challenge page; hold the answer until submitAnswer.
const deferAnswer = (page: Page) => page.addInitScript(() => {
  const submit = HTMLFormElement.prototype.submit;
  HTMLFormElement.prototype.submit = function () {
    (window as any).submitAnswer = () => submit.call(this);
  };
});

const submitAnswer = async (page: Page) => {
  await page.waitForFunction(() => 'submitAnswer' in window);
  await page.evaluate(() => (window as any).submitAnswer());
};

const challengeDifficulty = async (page: Page) =>
  JSON.parse((await page.locator('#challenge-script').getAttribute('x-challenge'))!).difficulty;

// Fails if the image is missing or cannot be decoded.
const expectMascot = async (page: Page, name: string) => {
  const mascot = page.locator('#mascot').first(); // the hidden no-JavaScript message has one too
  await expect(mascot).toHaveAttribute('src', new RegExp(`${name}-[^/]+\\.webp$`));
  await expect.poll(() => mascot.evaluate((img: HTMLImageElement) => img.naturalWidth)).toBeGreaterThan(0);
};

test.beforeEach(async ({ page }) => {
  page.on('pageerror', (error) => {
    console.error(error);
  });
});

test.describe('javascript disabled', () => {
  test('must show a javascript disabled message', async ({ page }) => {
    await page.goto('/nojs/foo.iso');

    await expect(page.getByText('You must enable JavaScript to proceed.')).toBeVisible();
  });
});

test.describe('webassembly disabled', () => {
  test.setTimeout(60000);
  test('must show a webassembly fallback warning', async ({ page }) => {
    const fallbackRequests = trackFallbackWorker(page);
    const answerResponse = waitForAnswer(page, 303);

    await page.goto('/nowasm/foo.iso', { waitUntil: 'commit' });

    await expect(page.getByText('Your browser does not support WebAssembly. Computation may be slower.')).toBeVisible();
    await expect(page.getByText('Performing browser checks...')).toBeVisible();
    await expect(page.getByText('Difficulty:')).toHaveText(/Difficulty: \d+, Speed: \d+(\.\d+)?kH\/s/);

    await answerResponse;
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();
    expect(fallbackRequests).not.toHaveLength(0);
  });

  test('must fall back to javascript when WebAssembly is missing', async ({ page }) => {
    await page.addInitScript(() => {
      // @ts-expect-error simulating a browser without WebAssembly
      delete globalThis.WebAssembly;
    });
    const fallbackRequests = trackFallbackWorker(page);
    const answerResponse = waitForAnswer(page, 303);

    await page.goto('/soft/foo.iso', { waitUntil: 'commit' });

    await expect(page.getByText('Your browser does not support WebAssembly. Computation may be slower.')).toBeVisible();

    await answerResponse;
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();
    expect(fallbackRequests).not.toHaveLength(0);
  });
});

test.describe('cerberus disabled', () => {
  test('must show real content immediately', async ({ page }) => {
    const response = await page.goto('/foo');

    expect(response?.headers()['x-cerberus-status']).toBe('DISABLED');
    await expect(page.getByText('Hello, foo!')).toBeVisible();
  });
});

test.describe(() => {
  test.setTimeout(60000);

  // NOTE This test runs slowly in Firefox due to Playwright's devtools integration causing WebAssembly performance degradation
  // NOTE See: https://github.com/microsoft/playwright/issues/11102
  test('must perform browser checks', async ({ page }) => {
    const fallbackRequests = trackFallbackWorker(page);
    const answerResponse = waitForAnswer(page, 303);

    await deferAnswer(page);

    const response = await page.goto('/foo.iso', { waitUntil: 'commit' });

    expect(response?.headers()['x-cerberus-status']).toBe('CHALLENGE');
    await expect(page.getByText('Verification Complete!')).toBeVisible();
    await expect(page.getByText(/^Took \d+ms, [1-9]\d* iterations$/)).toBeVisible();

    await expectMascot(page, 'mascot-pass');
    await submitAnswer(page);
    await answerResponse;
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();
    expect(fallbackRequests).toHaveLength(0);
  });

  for (const path of ['/foo.iso', '/nowasm/soft/foo.iso']) {
    test(`must stop all workers without terminating them on ${path}`, async ({ page }) => {
      await deferAnswer(page);
      await page.addInitScript(() => {
        Worker.prototype.terminate = () => { };
      });

      await page.goto(path, { waitUntil: 'commit' });

      await expect(page.getByText('Verification Complete!')).toBeVisible({ timeout: 20000 });
      await expect.poll(() => page.workers().length).toBe(0);
      await expect(page.getByText(/^Took \d+ms, [1-9]\d* iterations$/)).toBeVisible();
    });
  }

  test('must fail when response is incorrect', async ({ page }) => {
    await page.route('**/.cerberus/answer', async (route, request) => {
      const formData = new URLSearchParams(request.postData() ?? '');
      formData.set('response', '1145141919810');

      await route.continue({
        postData: formData.toString(),
      });
    });

    const answerResponse = waitForAnswer(page, 403);

    await page.goto('/foo.iso');

    await answerResponse;
    await expect(page.getByText('Server returned an error that we cannot handle.')).toBeVisible();
    await expectMascot(page, 'mascot-fail');
  });

  test('must support stepped difficulty, monotone pass-through, and step-up cookie retention', async ({ page }) => {
    await deferAnswer(page);

    // 1. Solve variable-escalated stepped route (/var-stepped/foo.iso -> difficulty 16 via difficulty_var).
    const varAnswer = waitForAnswer(page, 303);
    const varResp = await page.goto('/var-stepped/foo.iso', { waitUntil: 'commit' });
    expect(varResp?.headers()['x-cerberus-status']).toBe('CHALLENGE');
    expect(await challengeDifficulty(page)).toBe(16);
    await submitAnswer(page);
    await varAnswer;
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();

    // 2. Monotone pass-through: d=16 approval immediately satisfies the softer d=14 route (/soft/foo.iso).
    const softResp = await page.goto('/soft/foo.iso');
    expect(softResp?.headers()['x-cerberus-status']).toBe('PASS');
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();

    // 3. Step-up to baseline d=18 route (/foo.iso): challenges at difficulty 18 WITHOUT deleting the d=16 cookie.
    const stepResp = await page.goto('/foo.iso', { waitUntil: 'commit' });
    expect(stepResp?.headers()['x-cerberus-status']).toBe('CHALLENGE');
    expect(await challengeDifficulty(page)).toBe(18);

    // Abandoning the d=18 step-up and returning to /soft/foo.iso still passes with the preserved d=16 cookie.
    const returnResp = await page.goto('/soft/foo.iso');
    expect(returnResp?.headers()['x-cerberus-status']).toBe('PASS');
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();
  });
});
