import { expect, test } from '@playwright/test';
import AxeBuilder from '@axe-core/playwright';
import { PRIVACY_NOTICE_TEXT } from '../../src/lib/api/generated/contracts';

function uid(prefix: string): string {
	return `${prefix}_${Date.now()}_${Math.floor(Math.random() * 100000)}`;
}

async function setTheme(page: import('@playwright/test').Page, target: 'light' | 'dark'): Promise<void> {
	const themeBtn = page.getByRole('button', { name: /Theme:/i });
	for (let i = 0; i < 3; i += 1) {
		const current = await page.locator('html').getAttribute('data-theme');
		if (current === target) return;
		await themeBtn.click();
	}
	await expect(page.locator('html')).toHaveAttribute('data-theme', target);
}

async function expectWcagPassBothThemes(
	page: import('@playwright/test').Page,
	disableRegion = true
): Promise<void> {
	for (const theme of ['light', 'dark'] as const) {
		await setTheme(page, theme);
		let builder = new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag22aa']);
		if (disableRegion) {
			builder = builder.disableRules(['region']);
		}
		const res = await builder.analyze();
		expect(
			res.violations.filter((v) => v.impact === 'critical' || v.impact === 'serious'),
			`WCAG 2.2 AA critical/serious violations in ${theme} theme`
		).toEqual([]);
	}
}

test('WCAG 2.2 AA, mobile 360px layout, keyboard skip-link, dialog focus restore, billing QR, and analytics table', async ({
	page
}) => {
	test.setTimeout(90_000);
	const username = uid('a11yu');
	const password = 'CorrectHorseBatteryStaple1!';

	// 1. Mobile 360x740 responsiveness + skip-link keyboard focus + theme toggle
	await page.setViewportSize({ width: 360, height: 740 });
	await page.goto('/');
	await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
	await page.keyboard.press('Tab');
	const skipLink = page.getByRole('link', { name: 'Skip to main content' });
	await expect(skipLink).toBeFocused();
	await skipLink.press('Enter');
	await expect(page.locator('#main-content')).toBeFocused();

	const themeBtn = page.getByRole('button', { name: /Theme:/i });
	await themeBtn.click(); // auto -> light
	await expect(page.locator('html')).toHaveAttribute('data-theme', 'light');
	await themeBtn.click(); // light -> dark
	await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark');

	// Axe WCAG 2.2 AA check at 360px on public landing (both light and dark themes)
	await expectWcagPassBothThemes(page, false);

	const overflowMobile = await page.evaluate(
		() => document.documentElement.scrollWidth > window.innerWidth + 2
	);
	expect(overflowMobile).toBe(false);

	// 2. Switch to desktop 1280x800, register & navigate dashboard views
	await page.setViewportSize({ width: 1280, height: 800 });
	await page.goto('/register');
	await expect(page.locator('body')).toContainText(PRIVACY_NOTICE_TEXT);
	await page.getByLabel(/Username/i).fill(username);
	await page.getByLabel(/Password/i).fill(password);
	await page.getByRole('checkbox').check();
	await page.getByRole('button', { name: 'Create account' }).click();
	await page.getByLabel(/I have saved these recovery codes/i).check();
	await page.getByRole('button', { name: 'Continue to dashboard' }).click();
	await expect(page).toHaveURL(/\/dashboard$/);

	// 3. API Keys page: create key, open Revoke modal Dialog, Escape closes & restores focus to Revoke button
	await page.goto('/dashboard/keys');
	await page.getByLabel(/Key name/i).fill('a11y-key');
	await page.getByLabel(/I understand prompts sent with this key reach community nodes in plaintext/i).check();
	await page.getByRole('button', { name: 'Create key' }).click();

	const revokeBtn = page.getByRole('button', { name: 'Revoke' }).first();
	await expect(revokeBtn).toBeVisible();
	await revokeBtn.click();
	const dialog = page.locator('dialog.modal[open]');
	await expect(dialog).toBeVisible();
	await page.keyboard.press('Escape');
	await expect(dialog).toHaveCount(0);
	await expect(revokeBtn).toBeFocused();

	await expectWcagPassBothThemes(page, true);

	// 4. Billing page: 5 non-fungible buckets and Monero URI QR SVG
	await page.goto('/dashboard/billing');
	const buckets = page.getByTestId('balance-buckets');
	await expect(buckets).toContainText('Available balance');
	await expect(buckets).toContainText('Reserved for active requests');
	await expect(buckets).toContainText('Owner earnings (available)');
	await expect(buckets).toContainText('Owner earnings (pending maturity)');
	await expect(buckets).toContainText('Reserved for payout');
	await expect(page.locator('svg[aria-label="Monero deposit URI QR code"]')).toBeVisible();

	await expectWcagPassBothThemes(page, true);

	// 5. Billing payouts page: 6h UTC note + Axe in both themes (.badge.warn contrast)
	await page.goto('/dashboard/billing/payouts');
	await expect(page.locator('body')).toContainText('UTC');
	await expectWcagPassBothThemes(page, true);

	// 6. Analytics page: explicit accessible UTC table equivalent + Axe in both themes
	await page.goto('/dashboard/analytics');
	await expect(
		page.getByRole('table', { name: 'Hourly request volume and latency in UTC' })
	).toBeVisible();
	await expectWcagPassBothThemes(page, true);
});
