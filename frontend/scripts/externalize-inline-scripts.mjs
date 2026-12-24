import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';

const buildDir = path.resolve(process.cwd(), 'build');

function walkHtml(dir, out = []) {
	if (!fs.existsSync(dir)) return out;
	for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
		const full = path.join(dir, entry.name);
		if (entry.isDirectory()) {
			walkHtml(full, out);
		} else if (entry.isFile() && entry.name.endsWith('.html')) {
			out.push(full);
		}
	}
	return out;
}

const appDir = path.join(buildDir, '_app');
fs.mkdirSync(appDir, { recursive: true });
for (const entry of fs.readdirSync(appDir)) {
	if (entry.startsWith('boot-') && entry.endsWith('.js')) {
		fs.unlinkSync(path.join(appDir, entry));
	}
}

let extractedCount = 0;
for (const htmlFile of walkHtml(buildDir)) {
	const original = fs.readFileSync(htmlFile, 'utf8');
	const updated = original.replace(/<script\b([^>]*)>([\s\S]*?)<\/script>/gi, (full, attrs, body) => {
		if (/\bsrc\s*=/i.test(attrs)) {
			return full;
		}
		const trimmed = body.trim();
		if (!trimmed) {
			return '';
		}
		const wrapped = [
			'(function () {',
			'\tconst __cordovaReportBootError = (err) => {',
			'\t\twindow.__cordovaBootError = err instanceof Error ? err.message : String(err);',
			'\t\tconsole.error("[cordova-boot]", err);',
			'\t};',
			'\ttry {',
			trimmed,
			'\t} catch (err) {',
			'\t\t__cordovaReportBootError(err);',
			'\t}',
			'})();'
		]
			.join('\n')
			.replace(
				'const element = document.currentScript.parentElement;',
				'const element = document.currentScript?.parentElement ?? document.body.firstElementChild;\n\tif (!element) { throw new Error("missing app root element"); }'
			)
			.replace(
				/kit\.start\(app,\s*([^)]+)\);\s*\}\);/,
				'return kit.start(app, $1);\n\t\t\t\t\t}).catch(__cordovaReportBootError);'
			);
		const hash = crypto.createHash('sha256').update(wrapped, 'utf8').digest('hex').slice(0, 12);
		const fileName = `boot-${hash}.js`;
		const destPath = path.join(appDir, fileName);
		fs.writeFileSync(destPath, `${wrapped}\n`, 'utf8');
		extractedCount += 1;
		return `<script src="/_app/${fileName}"></script>`;
	});
	if (updated !== original) {
		fs.writeFileSync(htmlFile, updated, 'utf8');
	}
}

console.log(`externalize-inline-scripts: extracted ${extractedCount} inline script block(s) for strict CSP`);
