import { describe, expect, it } from 'vitest';
import { formatBytes, formatUTC, formatXMR, parseXMRToPiconero } from './format';

describe('money and time formatting', () => {
	it('formats canonical piconero strings without binary float loss (above 2^53)', () => {
		expect(formatXMR('0')).toBe('0.0000 XMR');
		expect(formatXMR('1')).toBe('0.000000000001 XMR');
		expect(formatXMR('1000000000000')).toBe('1.0000 XMR');
		expect(formatXMR('9007199254740993')).toBe('9007.199254740993 XMR');
		expect(formatXMR('9000000000000000000')).toBe('9000000.0000 XMR');
		expect(formatXMR('-500000000000')).toBe('-0.5000 XMR');
	});

	it('returns Unavailable for null or undefined money, bytes, and timestamps', () => {
		expect(formatXMR(null)).toBe('Unavailable');
		expect(formatXMR(undefined)).toBe('Unavailable');
		expect(formatBytes(null)).toBe('Unavailable');
		expect(formatBytes(undefined)).toBe('Unavailable');
		expect(formatUTC(null)).toBe('Unavailable');
		expect(formatUTC(undefined)).toBe('Unavailable');
	});

	it('parses decimal XMR user inputs accurately using BigInt', () => {
		expect(parseXMRToPiconero('0.05')).toBe('50000000000');
		expect(parseXMRToPiconero('1.000000000001')).toBe('1000000000001');
		expect(parseXMRToPiconero('9000000')).toBe('9000000000000000000');
		expect(parseXMRToPiconero('0')).toBeNull();
		expect(parseXMRToPiconero('-1')).toBeNull();
		expect(parseXMRToPiconero('1.1234567890123')).toBeNull();
		expect(parseXMRToPiconero('9000001')).toBeNull();
	});

	it('formats byte sizes and UTC timestamps', () => {
		expect(formatBytes(512)).toBe('512 B');
		expect(formatBytes(1024 * 1024 * 1024)).toBe('1.0 GiB');
		expect(formatUTC('2026-10-09T10:00:00Z')).toBe('2026-10-09 10:00:00 UTC');
	});
});
