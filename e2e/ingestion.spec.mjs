import { test, expect } from '@playwright/test';

test.use({ actionTimeout: 12_000 });

test.skip(process.env.FINTRACK_INGESTION_E2E !== '1', 'Requires the disposable VND and Edge Function fixture');

test('notification delivery, automatic ledger posting and learning from a UI correction', async ({ page, request }) => {
  test.setTimeout(90_000);
  await page.goto('/login');
  await page.getByLabel('Email', { exact: true }).fill('alice@example.test');
  await page.getByLabel('Password', { exact: true }).fill('ci-only-password');
  await page.getByRole('button', { name: 'Login', exact: true }).click();
  await expect(page).toHaveURL(/\/home$/);
  await page.getByRole('menuitem', { name: 'Accounts', exact: true }).click();
  await page.getByRole('button', { name: 'Automatic tracking', exact: true }).click();
  const tracking = page.getByRole('dialog');
  await tracking.getByLabel('Bank', { exact: true }).click();
  await page.getByText('Techcombank', { exact: true }).click();
  await tracking.getByLabel('Last four digits of the bank account or card').fill('1234');
  const created = page.waitForResponse(r => r.url().endsWith('/channels') && r.request().method() === 'POST');
  await tracking.getByRole('button', { name: 'Add tracking channel' }).click();
  const createdResponse = await created;
  expect(createdResponse.status()).toBe(201);
  const { id, token } = await createdResponse.json();
  const post = data => request.post('http://127.0.0.1:54321/functions/v1/ingest-notification', {
    headers: { 'X-Ingestion-Token': token }, data: { channelId: id, ...data },
  });
  expect((await post({ deliveryId: 'test-delivery', test: true })).status()).toBe(202);
  await tracking.getByRole('button', { name: 'Refresh status' }).click();
  await expect(tracking.getByText('Verified', { exact: true })).toBeVisible();
  await tracking.getByRole('button', { name: 'Close', exact: true }).click();
  await page.getByRole('menuitem', { name: 'Transactions', exact: true }).click();
  const bankMessage = (ref, amount) =>
    `Techcombank TK **1234 | -${amount} VND | ${new Date(Date.now() - 1000).toISOString().replace(/\.\d+Z$/, 'Z')} | REF ${ref} | EXTERNAL | Synthetic Cafe | coffee`;

  const first = bankMessage('UIFIRST123', '125,000');
  expect((await post({ deliveryId: 'event-1', body: first })).status()).toBe(202);
  expect((await post({ deliveryId: 'event-1-retry', body: first })).status()).toBe(202);
  const unknown = page.getByRole('row').filter({ hasText: 'Uncategorized' });
  await expect(unknown).toHaveCount(1, { timeout: 25_000 });
  await expect(unknown.getByText('Needs review', { exact: true })).toBeVisible();
  await page.getByRole('button', { name: /Edit Mode$/ }).click();
  await unknown.getByRole('button', { name: /Edit transaction / }).click();
  const correction = page.getByRole('dialog');
  await correction.getByText('Uncategorized', { exact: true }).click();
  await page.getByText('Food', { exact: true }).last().click();
  await correction.getByLabel('Detail', { exact: true }).fill('Coffee');
  const save = page.waitForResponse(r => r.url().includes('/transactions/update/') && r.request().method() === 'PUT');
  await correction.getByRole('button', { name: 'Submit', exact: true }).click();
  expect((await save).status()).toBe(200);
  await expect(correction).toBeHidden();

  expect((await post({ deliveryId: 'event-2', body: bankMessage('UISECOND123', '135,000') })).status()).toBe(202);
  const learned = page.getByRole('row').filter({ hasText: /135.?000/ });
  await expect(learned).toHaveCount(1, { timeout: 25_000 });
  await expect(learned.getByText('Coffee', { exact: true })).toBeVisible();
  await expect(learned.getByText('Food', { exact: true })).toBeVisible();
  await expect(learned.getByText('Needs review', { exact: true })).toHaveCount(0);
});
