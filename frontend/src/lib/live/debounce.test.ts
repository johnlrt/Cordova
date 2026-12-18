import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createDebouncedReloader } from './debounce';

describe('createDebouncedReloader', () => {
	beforeEach(() => {
		vi.useFakeTimers();
	});
	afterEach(() => {
		vi.useRealTimers();
	});

	it('coalesces burst schedule() calls into a single invocation after 250ms', async () => {
		const signals: AbortSignal[] = [];
		const reloader = createDebouncedReloader(async (signal) => {
			signals.push(signal);
		}, 250);

		reloader.schedule();
		await vi.advanceTimersByTimeAsync(100);
		reloader.schedule();
		await vi.advanceTimersByTimeAsync(150);
		reloader.schedule();
		expect(signals).toHaveLength(0);

		await vi.advanceTimersByTimeAsync(249);
		expect(signals).toHaveLength(0);

		await vi.advanceTimersByTimeAsync(1);
		expect(signals).toHaveLength(1);
		expect(signals[0].aborted).toBe(false);
		reloader.dispose();
	});

	it('aborts prior in-flight AbortSignal on new runNow() and on dispose()', async () => {
		const signals: AbortSignal[] = [];
		const reloader = createDebouncedReloader(async (signal) => {
			signals.push(signal);
		}, 250);

		reloader.runNow();
		expect(signals).toHaveLength(1);
		expect(signals[0].aborted).toBe(false);

		reloader.runNow();
		expect(signals).toHaveLength(2);
		expect(signals[0].aborted).toBe(true);
		expect(signals[1].aborted).toBe(false);

		reloader.schedule();
		reloader.dispose();
		expect(signals[1].aborted).toBe(true);

		await vi.advanceTimersByTimeAsync(500);
		expect(signals).toHaveLength(2);
	});
});
