export function formatUTC(iso: string | null | undefined, emptyLabel = 'Unavailable'): string {
	if (!iso) return emptyLabel;
	const d = new Date(iso);
	if (Number.isNaN(d.getTime())) return 'Unavailable';
	return d.toISOString().replace('T', ' ').replace(/\.\d+Z$/, ' UTC');
}

export function formatLocalWithZone(iso: string | null | undefined): string {
	if (!iso) return 'Unavailable';
	const d = new Date(iso);
	if (Number.isNaN(d.getTime())) return 'Unavailable';
	try {
		return new Intl.DateTimeFormat('en-US', {
			dateStyle: 'medium',
			timeStyle: 'short',
			timeZoneName: 'short'
		}).format(d);
	} catch {
		return formatUTC(iso);
	}
}

export function utcRangeDays(daysBack: number): { from: string; to: string } {
	const to = new Date();
	const from = new Date(to.getTime() - Math.max(1, daysBack) * 86_400_000);
	return {
		from: from.toISOString().replace(/\.\d{3}Z$/, 'Z'),
		to: to.toISOString().replace(/\.\d{3}Z$/, 'Z')
	};
}
