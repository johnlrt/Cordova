import { describe, expect, it } from 'vitest';
import { ApiError, setCsrfToken, getCsrfToken, toSafeUserMessage, validateSafeNextPath } from './api';
import { C2_ERROR_CODES } from './types';

describe('API error taxonomy and safe routing', () => {
	it('covers every C2 error code with non-empty English user guidance', () => {
		for (const code of C2_ERROR_CODES) {
			const msg = toSafeUserMessage(500, code);
			expect(msg.length).toBeGreaterThan(10);
		}
		expect(toSafeUserMessage(429, 'rate_limited', undefined, 12)).toContain('12 seconds');
	});

	it('rejects external and protocol-relative redirect paths', () => {
		expect(validateSafeNextPath('/dashboard/nodes')).toBe('/dashboard/nodes');
		expect(validateSafeNextPath('//evil.invalid/phish')).toBe('/dashboard');
		expect(validateSafeNextPath('https://evil.invalid')).toBe('/dashboard');
		expect(validateSafeNextPath('/\\evil.invalid')).toBe('/dashboard');
		expect(validateSafeNextPath(null)).toBe('/dashboard');
	});

	it('tracks CSRF tokens and ApiError metadata', () => {
		setCsrfToken('csrf-test-123');
		expect(getCsrfToken()).toBe('csrf-test-123');
		const err = new ApiError(429, 'rate_limited', 'Retry later', 'req-123', null, 5, null);
		expect(err.status).toBe(429);
		expect(err.requestId).toBe('req-123');
		expect(err.retryAfterSeconds).toBe(5);
	});
});
