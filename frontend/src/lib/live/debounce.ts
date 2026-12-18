export interface DebouncedReloader {
	runNow(): void;
	schedule(): void;
	dispose(): void;
}

export function createDebouncedReloader(
	loadFn: (signal: AbortSignal) => Promise<void>,
	delayMs = 250
): DebouncedReloader {
	let timer: ReturnType<typeof setTimeout> | null = null;
	let activeCtrl: AbortController | null = null;
	let disposed = false;

	const clearPendingTimer = () => {
		if (timer !== null) {
			clearTimeout(timer);
			timer = null;
		}
	};

	const runNow = () => {
		if (disposed) return;
		clearPendingTimer();
		activeCtrl?.abort();
		const ctrl = new AbortController();
		activeCtrl = ctrl;
		void loadFn(ctrl.signal);
	};

	const schedule = () => {
		if (disposed) return;
		clearPendingTimer();
		timer = setTimeout(() => {
			timer = null;
			runNow();
		}, delayMs);
	};

	const dispose = () => {
		disposed = true;
		clearPendingTimer();
		activeCtrl?.abort();
		activeCtrl = null;
	};

	return { runNow, schedule, dispose };
}
