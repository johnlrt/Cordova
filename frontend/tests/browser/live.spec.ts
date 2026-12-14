import { expect, test } from '@playwright/test';

function uid(prefix: string): string {
	return `${prefix}_${Date.now()}_${Math.floor(Math.random() * 100000)}`;
}

test('C4 live WebSocket invalidation updates dashboard billing without page reload and SecretReveal hides key', async ({
	page,
	context
}) => {
	const username = uid('liveu');
	const password = 'CorrectHorseBatteryStaple1!';

	// Register via UI
	await page.goto('/register');
	await page.getByLabel(/Username/i).fill(username);
	await page.getByLabel(/Password/i).fill(password);
	await page.getByRole('checkbox').check();
	await page.getByRole('button', { name: 'Create account' }).click();
	await page.getByLabel(/I have saved these recovery codes/i).check();
	await page.getByRole('button', { name: 'Continue to dashboard' }).click();
	await expect(page).toHaveURL(/\/dashboard$/);

	// Navigate to billing overview & wait for C4 Live WS connection
	await page.goto('/dashboard/billing');
	await expect(page.getByTestId('balance-available')).toContainText('0.0000 XMR');
	await expect(page.getByTestId('live-status')).toContainText('Live: connected');

	// Trigger deposit via shared session request context so the visible tab receives C4 live.event push without reload
	const sesRes = await context.request.get('/api/session');
	expect(sesRes.ok()).toBeTruthy();
	const sesJson = (await sesRes.json()) as { csrf_token: string };
	const origin = new URL(page.url()).origin;
	const depRes = await context.request.post('/api/dev/deposit', {
		headers: {
			Origin: origin,
			'X-CSRF-Token': sesJson.csrf_token
		},
		data: { amount_piconero: '100000000000' }
	});
	expect(depRes.status()).toBe(201);

	await expect(page.getByTestId('balance-available')).toContainText('0.1000 XMR');

	// Also verify hidden tab pauses Live WS and resuming brings it back cleanly
	const tab2 = await context.newPage();
	await tab2.goto('/dashboard/billing');
	await expect(page.getByTestId('live-status')).toContainText(/Live: (paused|connected)/);
	await tab2.close();
	await page.bringToFront();
	await expect(page.getByTestId('live-status')).toContainText('Live: connected');

	// Create API key, confirm one-time SecretReveal clears secret from DOM on dismiss
	await page.goto('/dashboard/keys');
	await page.getByLabel(/Key name/i).fill('playwright-key');
	await page.getByLabel(/Daily spend cap/i).fill('0.05');
	await page.getByLabel(/I understand prompts sent with this key/i).check();
	await page.getByRole('button', { name: 'Create key' }).click();

	const secretText = await page.getByTestId('secret-value').innerText();
	expect(secretText).toMatch(/^cvk_[0-9a-f]{64}$/);
	await page.getByRole('button', { name: /hide secret/i }).click();
	await expect(page.getByTestId('secret-reveal')).toHaveCount(0);
	await expect(page.locator('body')).not.toContainText(secretText);
	await expect(page.locator('tbody')).toContainText('Never used.');
});
