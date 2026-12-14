import { describe, expect, it } from 'vitest';
import { generateQrMatrix, qrSvgPath } from './qr';

describe('pure-TS ISO 18004 QR generator', () => {
	it('encodes standard and integrated Monero URIs with valid finder patterns and SVG path', () => {
		const standardUri =
			'monero:55LTR8KniP4LQGJSPtbYDacR7dz8RBFnsfAKMaM4BKj6B7aJ5Y9fN3hKxK6R4W8fQx9j8P7y6M2r1L3k5N8p2T4v';
		const matrix = generateQrMatrix(standardUri);
		expect(matrix.length).toBe(37); // Version 5-L handles up to 106 bytes
		expect(matrix[0][0]).toBe(true);
		expect(matrix[0][6]).toBe(true);
		expect(matrix[6][0]).toBe(true);
		expect(matrix[1][1]).toBe(false);
		expect(matrix[matrix.length - 8][8]).toBe(true);
		expect(qrSvgPath(matrix).startsWith('M0,0h1v1h-1z')).toBe(true);

		const integratedUri = `monero:${'5'.repeat(106)}`;
		const bigMatrix = generateQrMatrix(integratedUri);
		expect(bigMatrix.length).toBe(41); // Version 6-L handles 113-byte integrated URIs
	});
});
