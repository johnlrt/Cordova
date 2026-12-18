import { expect, test } from '@playwright/test';

function uid(prefix: string): string {
	return `${prefix}_${Date.now()}_${Math.floor(Math.random() * 100000)}`;
}

test('cross-account isolation across browser contexts prevents any balance, key, or live leak', async ({
	browser
}) => {
	const pass = 'CorrectHorseBatteryStaple1!';
	const userA = uid('isoA');
	const userB = uid('isoB');

	const ctxA = await browser.newContext({ ignoreHTTPSErrors: true });
	const ctxB = await browser.newContext({ ignoreHTTPSErrors: true });
	const pageA = await ctxA.newPage();
	const pageB = await ctxB.newPage();

	// Register Account A, deposit 0.1 XMR, create unique key
	await pageA.goto('/register');
	await pageA.getByLabel(/Username/i).fill(userA);
	await pageA.getByLabel(/Password/i).fill(pass);
	await pageA.getByRole('checkbox').check();
	await pageA.getByRole('button', { name: 'Create account' }).click();
	await pageA.getByLabel(/I have saved these recovery codes/i).check();
	await pageA.getByRole('button', { name: 'Continue to dashboard' }).click();
	await expect(pageA).toHaveURL(/\/dashboard$/);

	await pageA.goto('/dashboard/keys');
	await pageA.getByLabel(/Key name/i).fill('secret-account-a-only-key');
	await pageA.getByLabel(/I understand prompts sent with this key/i).check();
	await pageA.getByRole('button', { name: 'Create key' }).click();
	await expect(pageA.locator('tbody')).toContainText('secret-account-a-only-key');

	// Register Account B in parallel context and connect Live WS
	await pageB.goto('/register');
	await pageB.getByLabel(/Username/i).fill(userB);
	await pageB.getByLabel(/Password/i).fill(pass);
	await pageB.getByRole('checkbox').check();
	await pageB.getByRole('button', { name: 'Create account' }).click();
	await pageB.getByLabel(/I have saved these recovery codes/i).check();
	await pageB.getByRole('button', { name: 'Continue to dashboard' }).click();
	await expect(pageB).toHaveURL(/\/dashboard$/);

	await pageB.goto('/dashboard/billing');
	await expect(pageB.getByTestId('live-status')).toContainText('Live: connected');
	await expect(pageB.getByTestId('balance-available')).toContainText('0.0000 XMR');

	// Account A deposits via authenticated API; Account B balance must remain 0.0000 XMR and keys list must stay empty
	await pageA.goto('/dashboard/billing');
	await expect(pageA.getByTestId('live-status')).toContainText('Live: connected');
	await expect(pageA.getByTestId('balance-available')).toContainText('0.0000 XMR');
	const sesRes = await ctxA.request.get('/api/session');
	expect(sesRes.ok()).toBeTruthy();
	const sesJson = (await sesRes.json()) as { csrf_token: string };
	const origin = new URL(pageA.url()).origin;
	const depRes = await ctxA.request.post('/api/dev/deposit', {
		headers: {
			Origin: origin,
			'X-CSRF-Token': sesJson.csrf_token
		},
		data: { amount_piconero: '100000000000' }
	});
	expect(depRes.status()).toBe(201);
	await expect(pageA.getByTestId('balance-available')).toContainText('0.1000 XMR');

	await pageB.waitForTimeout(500);
	await expect(pageB.getByTestId('balance-available')).toContainText('0.0000 XMR');
	await pageB.goto('/dashboard/keys');
	await expect(pageB.locator('body')).not.toContainText('secret-account-a-only-key');
	await expect(pageB.locator('tbody')).toContainText('No active API keys yet.');

	await ctxA.close();
	await ctxB.close();
});
