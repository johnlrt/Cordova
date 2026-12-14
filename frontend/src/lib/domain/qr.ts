// Pure-TypeScript ISO/IEC 18004 QR Code (Byte mode, ECC Level L, Versions 1..10).

interface QrVersionSpec {
	version: number;
	size: number;
	ecPerBlock: number;
	blocks: number[];
	alignments: number[];
}

const QR_L_SPECS: QrVersionSpec[] = [
	{ version: 1, size: 21, ecPerBlock: 7, blocks: [19], alignments: [] },
	{ version: 2, size: 25, ecPerBlock: 10, blocks: [34], alignments: [6, 18] },
	{ version: 3, size: 29, ecPerBlock: 15, blocks: [55], alignments: [6, 22] },
	{ version: 4, size: 33, ecPerBlock: 20, blocks: [80], alignments: [6, 26] },
	{ version: 5, size: 37, ecPerBlock: 26, blocks: [108], alignments: [6, 30] },
	{ version: 6, size: 41, ecPerBlock: 18, blocks: [68, 68], alignments: [6, 34] },
	{ version: 7, size: 45, ecPerBlock: 20, blocks: [78, 78], alignments: [6, 22, 38] },
	{ version: 8, size: 49, ecPerBlock: 24, blocks: [97, 97], alignments: [6, 24, 42] },
	{ version: 9, size: 53, ecPerBlock: 30, blocks: [116, 116], alignments: [6, 26, 46] },
	{ version: 10, size: 57, ecPerBlock: 18, blocks: [68, 68, 69, 69], alignments: [6, 28, 50] }
];

const GF_EXP = new Uint8Array(512);
const GF_LOG = new Uint8Array(256);
(() => {
	let x = 1;
	for (let i = 0; i < 255; i++) {
		GF_EXP[i] = x;
		GF_LOG[x] = i;
		x <<= 1;
		if (x & 0x100) x ^= 0x11d;
	}
	for (let i = 255; i < 512; i++) {
		GF_EXP[i] = GF_EXP[i - 255];
	}
})();

function gfMul(a: number, b: number): number {
	if (a === 0 || b === 0) return 0;
	return GF_EXP[GF_LOG[a] + GF_LOG[b]];
}

function rsGeneratorPoly(degree: number): Uint8Array {
	let poly = new Uint8Array([1]);
	for (let i = 0; i < degree; i++) {
		const next = new Uint8Array(poly.length + 1);
		const factor = GF_EXP[i];
		for (let j = 0; j < poly.length; j++) {
			next[j] ^= poly[j];
			next[j + 1] ^= gfMul(poly[j], factor);
		}
		poly = next;
	}
	return poly;
}

function rsRemainder(data: Uint8Array, ecCount: number): Uint8Array {
	const gen = rsGeneratorPoly(ecCount);
	const rem = new Uint8Array(ecCount);
	for (let i = 0; i < data.length; i++) {
		const factor = data[i] ^ rem[0];
		rem.copyWithin(0, 1);
		rem[ecCount - 1] = 0;
		if (factor !== 0) {
			for (let j = 0; j < ecCount; j++) {
				rem[j] ^= gfMul(gen[j + 1], factor);
			}
		}
	}
	return rem;
}

function selectSpec(byteLen: number): QrVersionSpec {
	for (const spec of QR_L_SPECS) {
		const totalData = spec.blocks.reduce((a, b) => a + b, 0);
		const countBits = spec.version <= 9 ? 8 : 16;
		const maxPayload = Math.floor((totalData * 8 - 4 - countBits) / 8);
		if (byteLen <= maxPayload) {
			return spec;
		}
	}
	throw new Error(`QR payload exceeds Version 10-L capacity (${byteLen} bytes)`);
}

function buildCodewords(bytes: Uint8Array, spec: QrVersionSpec): number[] {
	const totalData = spec.blocks.reduce((a, b) => a + b, 0);
	const bits: number[] = [];
	const pushBits = (val: number, len: number) => {
		for (let i = len - 1; i >= 0; i--) {
			bits.push((val >>> i) & 1);
		}
	};
	pushBits(0b0100, 4); // Byte mode
	pushBits(bytes.length, spec.version <= 9 ? 8 : 16);
	for (const b of bytes) pushBits(b, 8);
	const maxBits = totalData * 8;
	const term = Math.min(4, maxBits - bits.length);
	pushBits(0, term);
	while (bits.length % 8 !== 0) bits.push(0);

	const dataBytes: number[] = [];
	for (let i = 0; i < bits.length; i += 8) {
		let v = 0;
		for (let j = 0; j < 8; j++) v = (v << 1) | bits[i + j];
		dataBytes.push(v);
	}
	const pads = [0xec, 0x11];
	for (let idx = 0; dataBytes.length < totalData; idx++) {
		dataBytes.push(pads[idx & 1]);
	}

	const dataBlocks: Uint8Array[] = [];
	const ecBlocks: Uint8Array[] = [];
	let offset = 0;
	for (const len of spec.blocks) {
		const blk = Uint8Array.from(dataBytes.slice(offset, offset + len));
		offset += len;
		dataBlocks.push(blk);
		ecBlocks.push(rsRemainder(blk, spec.ecPerBlock));
	}

	const result: number[] = [];
	const maxDataBlock = Math.max(...spec.blocks);
	for (let i = 0; i < maxDataBlock; i++) {
		for (const blk of dataBlocks) {
			if (i < blk.length) result.push(blk[i]);
		}
	}
	for (let i = 0; i < spec.ecPerBlock; i++) {
		for (const blk of ecBlocks) {
			result.push(blk[i]);
		}
	}
	return result;
}

function makeMatrix(spec: QrVersionSpec, codewords: number[]): boolean[][] {
	const n = spec.size;
	const modules = Array.from({ length: n }, () => new Array<boolean>(n).fill(false));
	const isFunc = Array.from({ length: n }, () => new Array<boolean>(n).fill(false));

	const setFunc = (r: number, c: number, dark: boolean) => {
		if (r >= 0 && r < n && c >= 0 && c < n) {
			modules[r][c] = dark;
			isFunc[r][c] = true;
		}
	};

	const drawFinder = (r0: number, c0: number) => {
		for (let dr = -1; dr <= 7; dr++) {
			for (let dc = -1; dc <= 7; dc++) {
				const r = r0 + dr;
				const c = c0 + dc;
				if (r < 0 || r >= n || c < 0 || c >= n) continue;
				const border = dr === -1 || dr === 7 || dc === -1 || dc === 7;
				const dark =
					!border &&
					(dr === 0 ||
						dr === 6 ||
						dc === 0 ||
						dc === 6 ||
						(dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4));
				setFunc(r, c, dark);
			}
		}
	};
	drawFinder(0, 0);
	drawFinder(0, n - 7);
	drawFinder(n - 7, 0);

	for (let i = 8; i < n - 8; i++) {
		setFunc(6, i, i % 2 === 0);
		setFunc(i, 6, i % 2 === 0);
	}
	setFunc(n - 8, 8, true);

	const pos = spec.alignments;
	for (const r of pos) {
		for (const c of pos) {
			if ((r <= 8 && c <= 8) || (r <= 8 && c >= n - 9) || (r >= n - 9 && c <= 8)) continue;
			for (let dr = -2; dr <= 2; dr++) {
				for (let dc = -2; dc <= 2; dc++) {
					const dark = Math.max(Math.abs(dr), Math.abs(dc)) !== 1;
					setFunc(r + dr, c + dc, dark);
				}
			}
		}
	}

	// Reserve format info + version info areas
	for (let i = 0; i <= 8; i++) {
		if (!isFunc[8][i]) setFunc(8, i, false);
		if (!isFunc[i][8]) setFunc(i, 8, false);
		if (i < 8) {
			if (!isFunc[8][n - 1 - i]) setFunc(8, n - 1 - i, false);
			if (!isFunc[n - 1 - i][8]) setFunc(n - 1 - i, 8, false);
		}
	}
	if (spec.version >= 7) {
		let rem = spec.version;
		for (let i = 0; i < 12; i++) {
			rem = (rem << 1) ^ ((rem >>> 11) * 0x1f25);
		}
		const bits = (spec.version << 12) | rem;
		for (let i = 0; i < 18; i++) {
			const dark = ((bits >>> i) & 1) === 1;
			const a = Math.floor(i / 3);
			const b = n - 11 + (i % 3);
			setFunc(a, b, dark);
			setFunc(b, a, dark);
		}
	}

	// Place data bits in upward/downward zigzag
	let bitIdx = 0;
	const totalBits = codewords.length * 8;
	let upward = true;
	for (let right = n - 1; right >= 1; right -= 2) {
		if (right === 6) right = 5;
		for (let step = 0; step < n; step++) {
			const r = upward ? n - 1 - step : step;
			for (let j = 0; j < 2; j++) {
				const c = right - j;
				if (isFunc[r][c]) continue;
				let bit = false;
				if (bitIdx < totalBits) {
					const cw = codewords[bitIdx >>> 3];
					bit = ((cw >>> (7 - (bitIdx & 7))) & 1) === 1;
					bitIdx++;
				}
				modules[r][c] = bit;
			}
		}
		upward = !upward;
	}

	// Apply mask 0 ((r + c) % 2 === 0) deterministically and write ECC-L Mask 0 format bits
	const maskId = 0;
	for (let r = 0; r < n; r++) {
		for (let c = 0; c < n; c++) {
			if (!isFunc[r][c] && (r + c) % 2 === 0) {
				modules[r][c] = !modules[r][c];
			}
		}
	}

	const data = (0b01 << 3) | maskId; // ECC L = 01
	let rem = data;
	for (let i = 0; i < 10; i++) {
		rem = (rem << 1) ^ ((rem >>> 9) * 0x537);
	}
	const fmt = ((data << 10) | rem) ^ 0x5412;
	for (let i = 0; i <= 5; i++) modules[8][i] = ((fmt >>> i) & 1) === 1;
	modules[8][7] = ((fmt >>> 6) & 1) === 1;
	modules[8][8] = ((fmt >>> 7) & 1) === 1;
	modules[7][8] = ((fmt >>> 8) & 1) === 1;
	for (let i = 9; i < 15; i++) modules[14 - i][8] = ((fmt >>> i) & 1) === 1;
	for (let i = 0; i < 8; i++) modules[n - 1 - i][8] = ((fmt >>> i) & 1) === 1;
	for (let i = 8; i < 15; i++) modules[8][n - 15 + i] = ((fmt >>> i) & 1) === 1;

	return modules;
}

export function generateQrMatrix(text: string): boolean[][] {
	const bytes = new TextEncoder().encode(text);
	const spec = selectSpec(bytes.length);
	const codewords = buildCodewords(bytes, spec);
	return makeMatrix(spec, codewords);
}

export function qrSvgPath(matrix: boolean[][]): string {
	const parts: string[] = [];
	for (let r = 0; r < matrix.length; r++) {
		for (let c = 0; c < matrix[r].length; c++) {
			if (matrix[r][c]) {
				parts.push(`M${c},${r}h1v1h-1z`);
			}
		}
	}
	return parts.join('');
}
