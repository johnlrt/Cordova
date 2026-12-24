import { expect, test } from '@playwright/test';
import AxeBuilder from '@axe-core/playwright';
import { PRIVACY_NOTICE_TEXT } from '../../src/lib/api/generated/contracts';

function uid(prefix: string): string {
	return `${prefix}_${Date.now()}_${Math.floor(Math.random() * 100000)}`;
}

test('registration, privacy-v1 disclosure, deep-link refresh, logout, login, recover, docs, and no playground', async ({
	page
}, testInfo) => {
	test.setTimeout(60_000);
	const diagnostics: string[] = [];
	page.on('pageerror', (e) => diagnostics.push(`pageerror: ${e.message}`));
	page.on('requestfailed', (r) => diagnostics.push(`requestfailed: ${r.url()} (${r.failure()?.errorText ?? 'unknown'})`));
	page.on('console', (m) => {
		if (m.type() === 'error') diagnostics.push(`console.error: ${m.text()}`);
	});
	try {
	const username = uid('authu');
	const password = 'CorrectHorseBatteryStaple1!';

	// 1. Public landing shows verbatim privacy-v1 disclosure
	await page.goto('/');
	await expect(page.locator('body')).toContainText(PRIVACY_NOTICE_TEXT);

	// 2. Playground was removed in v1 (fallback SPA has no Playground nav)
	await expect(page.locator('nav')).not.toContainText('Playground');

	// 3. Docs index + privacy route render cleanly
	await page.goto('/docs');
	await expect(page.locator('h1')).toContainText('Cordova Documentation');
	await page.goto('/docs/privacy');
	await expect(page.locator('body')).toContainText(PRIVACY_NOTICE_TEXT);
	await page.goto('/docs/api');
	await expect(page.locator('body')).toContainText('cordova-chat-small-v1');
	await page.goto('/docs/billing');
	await expect(page.locator('body')).toContainText('10 confirmations');
	await page.goto('/docs/node-setup');
	await expect(page.locator('body')).toContainText('socks5h://');
	await page.goto('/docs/troubleshooting');
	await expect(page.locator('body')).toContainText('Under reconciliation');

	// 4. Register user and verify one-time recovery codes + save confirmation gate
	await page.goto('/register');
	await expect(page.locator('body')).toContainText(PRIVACY_NOTICE_TEXT);
	await page.getByLabel(/Username/i).fill(username);
	await page.getByLabel(/Password/i).fill(password);
	await page.getByRole('checkbox').check();
	await page.getByRole('button', { name: 'Create account' }).click();

	const codesText = await page.getByTestId('recovery-codes').innerText();
	const firstRecoveryCode = codesText
		.split('\n')
		.map((s) => s.trim())
		.find((s) => s.startsWith('crv_'));
	expect(firstRecoveryCode).toBeTruthy();

	const continueBtn = page.getByRole('button', { name: 'Continue to dashboard' });
	await expect(continueBtn).toBeDisabled();
	await page.getByLabel(/I have saved these recovery codes/i).check();
	await expect(continueBtn).toBeEnabled();
	await continueBtn.click();

	await expect(page).toHaveURL(/\/dashboard$/);
	await expect(page.getByTestId('overview-cards')).toBeVisible();

	// 5. Direct deep-link refresh via nginx static fallback preserves route & auth session
	await page.goto('/dashboard/nodes');
	await page.reload();
	await expect(page.locator('h1')).toContainText('Community Nodes');

	// Axe accessibility check on protected dashboard view
	const axeResults = await new AxeBuilder({ page }).disableRules(['region']).analyze();
	const severe = axeResults.violations.filter(
		(v) => v.impact === 'critical' || v.impact === 'serious'
	);
	expect(severe).toEqual([]);

	// 6. Sign out and verify deep link redirects back to login safely
	await page.getByRole('button', { name: 'Sign out' }).click();
	await expect(page).toHaveURL(/\/$/);
	await page.goto('/dashboard/keys');
	await expect(page).toHaveURL(/\/login\?next=%2Fdashboard%2Fkeys/);

	// 7. Sign back in via login page with return path
	await page.getByLabel(/Username/i).fill(username);
	await page.getByLabel('Password', { exact: true }).fill(password);
	await page.getByRole('button', { name: 'Sign in' }).click();
	await expect(page).toHaveURL(/\/dashboard\/keys$/);

	// 8. Sign out and test password recovery using saved recovery code
	await page.getByRole('button', { name: 'Sign out' }).click();
	await page.goto('/recover');
	await expect(page.locator('body')).toContainText('24 hours');
	await page.getByLabel(/Username/i).fill(username);
	await page.getByLabel(/recovery code/i).fill(firstRecoveryCode!);
	await page.getByLabel(/New password/i).fill('NewCorrectHorseBatteryStaple2!');
	await page.getByRole('button', { name: 'Recover account' }).click();
	await expect(page).toHaveURL(/\/dashboard$/);
	} catch (err) {
		if (diagnostics.length > 0) {
			await testInfo.attach('browser-diagnostics', {
				body: diagnostics.join('\n'),
				contentType: 'text/plain'
			});
			console.error('[auth.spec diagnostics]\n' + diagnostics.join('\n'));
		}
		throw err;
	}
});
