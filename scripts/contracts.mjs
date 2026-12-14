#!/usr/bin/env node
import { spawnSync } from 'node:child_process';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const ROOT = path.resolve(__dirname, '..');

const cmd = process.argv[2] || 'check';
let flag;
if (cmd === 'generate') {
	flag = '--generate';
} else if (cmd === 'check') {
	flag = '--check';
} else {
	console.error(`Unknown command: ${cmd}. Use "generate" or "check".`);
	process.exit(2);
}

const res = spawnSync('python3', [path.join(ROOT, 'scripts', 'contracts_gen.py'), flag], {
	cwd: ROOT,
	stdio: 'inherit'
});
process.exit(res.status ?? 1);
