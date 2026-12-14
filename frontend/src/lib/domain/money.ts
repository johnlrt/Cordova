export const PICOS_PER_XMR = 1_000_000_000_000n;
export const MAX_PICONERO_BIGINT = 9_000_000_000_000_000_000n;

const CANONICAL_SIGNED_INT_RE = /^(?:0|-?[1-9][0-9]*)$/;
const POSITIVE_XMR_DECIMAL_RE = /^(?:0|[1-9][0-9]{0,7})(?:\.([0-9]{1,12}))?$/;

/**
 * Formats an exact piconero decimal string as XMR without any binary float conversion.
 * Returns "Unavailable" for null or undefined authoritative metrics.
 */
export function formatXMR(pico: string | number | bigint | null | undefined): string {
	if (pico === null || pico === undefined) return 'Unavailable';
	const raw = typeof pico === 'string' ? pico.trim() : pico.toString();
	if (!raw) return 'Unavailable';
	if (!CANONICAL_SIGNED_INT_RE.test(raw)) {
		return 'Invalid amount';
	}
	const val = BigInt(raw);
	const neg = val < 0n;
	const abs = neg ? -val : val;
	const whole = abs / PICOS_PER_XMR;
	const frac = (abs % PICOS_PER_XMR).toString().padStart(12, '0');
	let trimmedFrac = frac.replace(/0+$/, '');
	if (trimmedFrac.length < 4) {
		trimmedFrac = frac.slice(0, 4);
	}
	return `${neg ? '-' : ''}${whole}.${trimmedFrac} XMR`;
}

/**
 * Parses a decimal XMR user input (up to 12 fractional digits, > 0, <= 9e18 piconero)
 * into a canonical integer piconero decimal string. Returns null if invalid.
 */
export function parseXMRToPiconero(input: string): string | null {
	const cleaned = input.trim();
	if (!cleaned) return null;
	const match = POSITIVE_XMR_DECIMAL_RE.exec(cleaned);
	if (!match) return null;
	const [wholeStr] = cleaned.split('.');
	const fracStr = (match[1] ?? '').padEnd(12, '0');
	const total = BigInt(wholeStr) * PICOS_PER_XMR + BigInt(fracStr);
	if (total <= 0n || total > MAX_PICONERO_BIGINT) {
		return null;
	}
	return total.toString();
}

export function formatBytes(bytes: number | null | undefined): string {
	if (bytes === null || bytes === undefined || !Number.isFinite(bytes) || bytes < 0) {
		return 'Unavailable';
	}
	if (bytes < 1024) return `${bytes} B`;
	const units = ['KiB', 'MiB', 'GiB', 'TiB'];
	let val = bytes / 1024;
	let i = 0;
	while (val >= 1024 && i < units.length - 1) {
		val /= 1024;
		i++;
	}
	return `${val.toFixed(1)} ${units[i]}`;
}
