import { test, expect, type Page } from '@playwright/test';

const waitForAnswer = (page: Page, status: number) => page.waitForResponse(
  (response) =>
    response.url().endsWith('/.cerberus/answer') &&
    response.request().method() === 'POST' &&
    response.status() === status,
  { timeout: 60000 },
);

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
    const answerResponse = waitForAnswer(page, 303);

    await page.goto('/nowasm/foo.iso', { waitUntil: 'commit' });

    await expect(page.getByText('Your browser does not support WebAssembly. Computation may be slower.')).toBeVisible();

    await answerResponse;
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();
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
    const answerResponse = waitForAnswer(page, 303);

    const response = await page.goto('/foo.iso', { waitUntil: 'commit' });

    expect(response?.headers()['x-cerberus-status']).toBe('CHALLENGE');
    await expect(page.getByText('Performing browser checks...')).toBeVisible();
    await expect(page.getByText('Difficulty:')).toHaveText(/Difficulty: \d+, Speed: \d+(\.\d+)?kH\/s/);

    await answerResponse;
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();
  });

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
  });

  test('must support stepped difficulty, monotone pass-through, and step-up cookie retention', async ({ page }) => {
    // 1. Solve variable-escalated stepped route (/var-stepped/foo.iso -> difficulty 10 via difficulty_var).
    const varAnswer = waitForAnswer(page, 303);
    const varResp = await page.goto('/var-stepped/foo.iso', { waitUntil: 'commit' });
    expect(varResp?.headers()['x-cerberus-status']).toBe('CHALLENGE');
    await expect(page.getByText('Difficulty:')).toHaveText(/Difficulty: 10,/);
    await varAnswer;
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();

    // 2. Monotone pass-through: d=10 approval immediately satisfies the softer d=8 route (/soft/foo.iso).
    const softResp = await page.goto('/soft/foo.iso');
    expect(softResp?.headers()['x-cerberus-status']).toBe('PASS');
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();

    // 3. Step-up to baseline d=12 route (/foo.iso): challenges at difficulty 12 WITHOUT deleting the d=10 cookie.
    const stepResp = await page.goto('/foo.iso', { waitUntil: 'commit' });
    expect(stepResp?.headers()['x-cerberus-status']).toBe('CHALLENGE');
    await expect(page.getByText('Difficulty:')).toHaveText(/Difficulty: 12,/);

    // Abandoning the d=12 step-up and returning to /soft/foo.iso still passes with the preserved d=10 cookie.
    const returnResp = await page.goto('/soft/foo.iso');
    expect(returnResp?.headers()['x-cerberus-status']).toBe('PASS');
    await expect(page.getByText('Hello, foo.iso!')).toBeVisible();
  });
});
