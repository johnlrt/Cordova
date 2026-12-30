import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import { ApiError } from '../api/errors';
import { LiveConnection, type LiveSocketLike } from './connection';
import { InvalidationTracker } from './invalidation';
import type { LiveConnectionState, LiveTopic, WsLiveEventPayload } from '../types';

class FakeSocket implements LiveSocketLike {
	onopen: ((ev: Event) => unknown) | null = null;
	onmessage: ((ev: MessageEvent) => unknown) | null = null;
	onclose: ((ev: CloseEvent) => unknown) | null = null;
	onerror: ((ev: Event) => unknown) | null = null;
	sent: string[] = [];
	closed = false;

	send(data: string): void {
		this.sent.push(data);
	}
	close(): void {
		this.closed = true;
	}
	emitOpen(): void {
		this.onopen?.(new Event('open'));
	}
	emitFrame(frame: Record<string, unknown>): void {
		this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(frame) }));
	}
	emitClose(code = 1000, reason = ''): void {
		this.onclose?.({ code, reason } as CloseEvent);
	}
}

const SID = '11111111-1111-4111-8111-111111111111';
const AID = '22222222-2222-4222-8222-222222222222';
const RID = '33333333-3333-4333-8333-333333333333';
const MID = '44444444-4444-4444-8444-444444444444';

describe('C4 LiveConnection protocol and deduplication', () => {
	beforeEach(() => {
		vi.useFakeTimers();
	});
	afterEach(() => {
		vi.useRealTimers();
	});

	it('completes live.auth -> live.ready -> live.subscribe and dedupes/reorders live.event frames', async () => {
		const sockets: FakeSocket[] = [];
		const invalidations: Array<{ topic: LiveTopic; ev: WsLiveEventPayload }> = [];
		const resyncs: string[] = [];
		const states: LiveConnectionState[] = [];

		const conn = new LiveConnection({
			getTicket: async () => ({
				ticket: 't'.repeat(32),
				expires_at: '2026-10-10T10:00:30Z'
			}),
			createSocket: () => {
				const s = new FakeSocket();
				sockets.push(s);
				return s;
			},
			wsUrl: () => 'wss://localhost:8443/api/live',
			onInvalidate: (topic, ev) => invalidations.push({ topic, ev }),
			onResync: (reason) => resyncs.push(reason),
			onStateChange: (s) => states.push(s),
			randomFn: () => 0.5
		});

		conn.start();
		await vi.advanceTimersByTimeAsync(0);
		expect(sockets).toHaveLength(1);
		const ws = sockets[0];
		ws.emitOpen();

		expect(ws.sent).toHaveLength(1);
		const authFrame = JSON.parse(ws.sent[0]);
		expect(authFrame.type).toBe('live.auth');
		expect(authFrame.session_id).toBeNull();
		expect(authFrame.seq).toBe(1);

		ws.emitFrame({
			v: 1,
			type: 'live.ready',
			message_id: MID,
			request_id: null,
			session_id: SID,
			seq: 1,
			sent_at: '2026-10-10T10:00:00Z',
			payload: { session_id: SID, account_id: AID, heartbeat_interval_ms: 15000 },
			error: null
		});
		expect(states.at(-1)).toBe('connected');
		const subFrame = JSON.parse(ws.sent[1]);
		expect(subFrame.type).toBe('live.subscribe');
		expect(subFrame.session_id).toBe(SID);
		expect(subFrame.seq).toBe(2);

		// Accept revision 2
		ws.emitFrame({
			v: 1,
			type: 'live.event',
			message_id: MID,
			request_id: null,
			session_id: SID,
			seq: 2,
			sent_at: '2026-10-10T10:00:01Z',
			payload: { event_id: 'ev-2', topic: 'billing', resource_id: RID, revision: 2, action: 'invalidate' },
			error: null
		});
		// Duplicate event_id ignored
		ws.emitFrame({
			v: 1,
			type: 'live.event',
			message_id: MID,
			request_id: null,
			session_id: SID,
			seq: 3,
			sent_at: '2026-10-10T10:00:02Z',
			payload: { event_id: 'ev-2', topic: 'billing', resource_id: RID, revision: 2, action: 'invalidate' },
			error: null
		});
		// Stale out-of-order revision 1 ignored
		ws.emitFrame({
			v: 1,
			type: 'live.event',
			message_id: MID,
			request_id: null,
			session_id: SID,
			seq: 4,
			sent_at: '2026-10-10T10:00:03Z',
			payload: { event_id: 'ev-1', topic: 'billing', resource_id: RID, revision: 1, action: 'invalidate' },
			error: null
		});
		expect(invalidations).toHaveLength(1);
		expect(conn.getLastEventId()).toBe('ev-2');

		// Resync clears cursor
		ws.emitFrame({
			v: 1,
			type: 'live.resync',
			message_id: MID,
			request_id: null,
			session_id: SID,
			seq: 5,
			sent_at: '2026-10-10T10:00:04Z',
			payload: { reason: 'cursor_expired' },
			error: null
		});
		expect(resyncs).toEqual(['cursor_expired']);
		expect(conn.getLastEventId()).toBeNull();

		// Foreign WS frame closes and triggers reconnect
		ws.emitFrame({
			v: 1,
			type: 'hello',
			message_id: MID,
			request_id: null,
			session_id: null,
			seq: 6,
			sent_at: '2026-10-10T10:00:05Z',
			payload: {},
			error: null
		});
		expect(ws.closed).toBe(true);
		expect(conn.getState()).toBe('reconnecting');

		conn.stop();
		expect(conn.getState()).toBe('offline');
	});

	it('triggers poll fallback while ticket fails and pauses/resumes on visibility changes', async () => {
		let shouldFailTicket = true;
		let polls = 0;
		const resyncs: string[] = [];
		const sockets: FakeSocket[] = [];

		const conn = new LiveConnection({
			getTicket: async () => {
				if (shouldFailTicket) throw new Error('503');
				return { ticket: 't'.repeat(32), expires_at: '2026-10-10T10:00:30Z' };
			},
			createSocket: () => {
				const s = new FakeSocket();
				sockets.push(s);
				return s;
			},
			wsUrl: () => 'wss://localhost:8443/api/live',
			onInvalidate: () => {},
			onResync: (r) => resyncs.push(r),
			onPollFallback: () => {
				polls += 1;
			},
			pollIntervalMs: 5000,
			baseReconnectMs: 1000,
			randomFn: () => 0.5
		});

		conn.start();
		await vi.advanceTimersByTimeAsync(0);
		expect(conn.getState()).toBe('reconnecting');
		await vi.advanceTimersByTimeAsync(5000);
		expect(polls).toBeGreaterThanOrEqual(1);

		shouldFailTicket = false;
		conn.setVisibility(true);
		expect(conn.getState()).toBe('paused');
		conn.setVisibility(false);
		expect(resyncs).toContain('visibility_resume');
		await vi.advanceTimersByTimeAsync(0);
		expect(sockets.length).toBeGreaterThanOrEqual(1);
		conn.stop();
	});

	it('closes and reconnects on out-of-sequence frame (seq !== inSeq + 1)', async () => {
		const sockets: FakeSocket[] = [];
		const invalidations: Array<{ topic: LiveTopic; ev: WsLiveEventPayload }> = [];

		const conn = new LiveConnection({
			getTicket: async () => ({
				ticket: 't'.repeat(32),
				expires_at: '2026-10-10T10:00:30Z'
			}),
			createSocket: () => {
				const s = new FakeSocket();
				sockets.push(s);
				return s;
			},
			wsUrl: () => 'wss://localhost:8443/api/live',
			onInvalidate: (topic, ev) => invalidations.push({ topic, ev }),
			onResync: () => {},
			randomFn: () => 0.5
		});

		conn.start();
		await vi.advanceTimersByTimeAsync(0);
		const ws = sockets[0];
		ws.emitOpen();

		ws.emitFrame({
			v: 1,
			type: 'live.ready',
			message_id: MID,
			request_id: null,
			session_id: SID,
			seq: 1,
			sent_at: '2026-10-10T10:00:00Z',
			payload: { session_id: SID, account_id: AID, heartbeat_interval_ms: 15000 },
			error: null
		});

		// Skipped seq (3 instead of 2) must trigger protocol error close + reconnect
		ws.emitFrame({
			v: 1,
			type: 'live.event',
			message_id: MID,
			request_id: null,
			session_id: SID,
			seq: 3,
			sent_at: '2026-10-10T10:00:01Z',
			payload: { event_id: 'ev-skip', topic: 'billing', resource_id: RID, revision: 1, action: 'invalidate' },
			error: null
		});

		expect(ws.closed).toBe(true);
		expect(conn.getState()).toBe('reconnecting');
		expect(invalidations).toHaveLength(0);
		conn.stop();
	});

	it('closes and reconnects on mismatched session_id frame', async () => {
		const sockets: FakeSocket[] = [];
		const invalidations: Array<{ topic: LiveTopic; ev: WsLiveEventPayload }> = [];

		const conn = new LiveConnection({
			getTicket: async () => ({
				ticket: 't'.repeat(32),
				expires_at: '2026-10-10T10:00:30Z'
			}),
			createSocket: () => {
				const s = new FakeSocket();
				sockets.push(s);
				return s;
			},
			wsUrl: () => 'wss://localhost:8443/api/live',
			onInvalidate: (topic, ev) => invalidations.push({ topic, ev }),
			onResync: () => {},
			randomFn: () => 0.5
		});

		conn.start();
		await vi.advanceTimersByTimeAsync(0);
		const ws = sockets[0];
		ws.emitOpen();

		ws.emitFrame({
			v: 1,
			type: 'live.ready',
			message_id: MID,
			request_id: null,
			session_id: SID,
			seq: 1,
			sent_at: '2026-10-10T10:00:00Z',
			payload: { session_id: SID, account_id: AID, heartbeat_interval_ms: 15000 },
			error: null
		});

		// Mismatched session_id must trigger protocol error close + reconnect
		ws.emitFrame({
			v: 1,
			type: 'live.event',
			message_id: MID,
			request_id: null,
			session_id: '99999999-9999-4999-8999-999999999999',
			seq: 2,
			sent_at: '2026-10-10T10:00:01Z',
			payload: { event_id: 'ev-bad-sid', topic: 'billing', resource_id: RID, revision: 1, action: 'invalidate' },
			error: null
		});

		expect(ws.closed).toBe(true);
		expect(conn.getState()).toBe('reconnecting');
		expect(invalidations).toHaveLength(0);
		conn.stop();
	});

	it('stops reconnecting and polling on close code 4001 and invokes onUnauthorized', async () => {
		const sockets: FakeSocket[] = [];
		let unauthorizedCalls = 0;
		let pollCalls = 0;
		let ticketCalls = 0;

		const conn = new LiveConnection({
			getTicket: async () => {
				ticketCalls += 1;
				return {
					ticket: 't'.repeat(32),
					expires_at: '2026-10-10T10:00:30Z'
				};
			},
			createSocket: () => {
				const s = new FakeSocket();
				sockets.push(s);
				return s;
			},
			wsUrl: () => 'wss://localhost:8443/api/live',
			onInvalidate: () => {},
			onResync: () => {},
			onPollFallback: () => {
				pollCalls += 1;
			},
			onUnauthorized: () => {
				unauthorizedCalls += 1;
			},
			randomFn: () => 0.5
		});

		conn.start();
		await vi.advanceTimersByTimeAsync(0);
		expect(ticketCalls).toBe(1);
		const ws = sockets[0];
		ws.emitOpen();
		ws.emitFrame({
			v: 1,
			type: 'live.ready',
			message_id: MID,
			request_id: null,
			session_id: SID,
			seq: 1,
			sent_at: '2026-10-10T10:00:00Z',
			payload: { session_id: SID, account_id: AID, heartbeat_interval_ms: 15000 },
			error: null
		});
		expect(conn.getState()).toBe('connected');

		ws.emitClose(4001, 'unauthenticated');
		expect(conn.getState()).toBe('offline');
		expect(unauthorizedCalls).toBe(1);

		await vi.advanceTimersByTimeAsync(120_000);
		expect(ticketCalls).toBe(1);
		expect(pollCalls).toBe(0);
		expect(conn.getState()).toBe('offline');
	});

	it('rejects live.ready with null session_id as protocol error', async () => {
		const sockets: FakeSocket[] = [];
		const conn = new LiveConnection({
			getTicket: async () => ({
				ticket: 't'.repeat(32),
				expires_at: '2026-10-10T10:00:30Z'
			}),
			createSocket: () => {
				const s = new FakeSocket();
				sockets.push(s);
				return s;
			},
			wsUrl: () => 'wss://localhost:8443/api/live',
			onInvalidate: () => {},
			onResync: () => {},
			randomFn: () => 0.5
		});

		conn.start();
		await vi.advanceTimersByTimeAsync(0);
		const ws = sockets[0];
		ws.emitOpen();
		ws.emitFrame({
			v: 1,
			type: 'live.ready',
			message_id: MID,
			request_id: null,
			session_id: null,
			seq: 1,
			sent_at: '2026-10-10T10:00:00Z',
			payload: { session_id: SID, account_id: AID, heartbeat_interval_ms: 15000 },
			error: null
		});

		expect(ws.closed).toBe(true);
		expect(conn.getState()).toBe('reconnecting');
		conn.stop();
	});

	it('falls back to crypto.getRandomValues UUIDv4 when crypto.randomUUID is unavailable', async () => {
		const sockets: FakeSocket[] = [];
		const originalRandomUUID = crypto.randomUUID;
		Object.defineProperty(crypto, 'randomUUID', { value: undefined, configurable: true });
		try {
			const conn = new LiveConnection({
				getTicket: async () => ({
					ticket: 't'.repeat(32),
					expires_at: '2026-10-10T10:00:30Z'
				}),
				createSocket: () => {
					const s = new FakeSocket();
					sockets.push(s);
					return s;
				},
				wsUrl: () => 'wss://localhost:8443/api/live',
				onInvalidate: () => {},
				onResync: () => {},
				randomFn: () => 0.5
			});
			conn.start();
			await vi.advanceTimersByTimeAsync(0);
			const ws = sockets[0];
			ws.emitOpen();
			const authFrame = JSON.parse(ws.sent[0]) as { message_id: string; request_id: string };
			const uuidV4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;
			expect(authFrame.message_id).toMatch(uuidV4);
			expect(authFrame.request_id).toMatch(uuidV4);
			conn.stop();
		} finally {
			Object.defineProperty(crypto, 'randomUUID', { value: originalRandomUUID, configurable: true });
		}
	});

	it('ignores stale getTicket resolution after stop() and invokes onUnauthorized on 401 ApiError', async () => {
		let resolveTicket!: (v: { ticket: string; expires_at: string }) => void;
		const sockets: FakeSocket[] = [];
		const onUnauthorized = vi.fn();

		const conn = new LiveConnection({
			getTicket: () =>
				new Promise((resolve) => {
					resolveTicket = resolve;
				}),
			createSocket: () => {
				const s = new FakeSocket();
				sockets.push(s);
				return s;
			},
			wsUrl: () => 'wss://localhost:8443/api/live',
			onInvalidate: () => {},
			onResync: () => {},
			onUnauthorized,
			randomFn: () => 0.5
		});

		conn.start();
		conn.stop();
		resolveTicket({ ticket: 't'.repeat(32), expires_at: '2026-10-10T10:00:30Z' });
		await vi.advanceTimersByTimeAsync(0);
		expect(sockets).toHaveLength(0);

		const conn401 = new LiveConnection({
			getTicket: async () => {
				throw new ApiError(401, 'unauthenticated', 'Auth required');
			},
			createSocket: () => new FakeSocket(),
			wsUrl: () => 'wss://localhost:8443/api/live',
			onInvalidate: () => {},
			onResync: () => {},
			onUnauthorized,
			randomFn: () => 0.5
		});
		conn401.start();
		await vi.advanceTimersByTimeAsync(0);
		expect(onUnauthorized).toHaveBeenCalledTimes(1);
		expect(conn401.getState()).toBe('offline');
	});

	it('bounds InvalidationTracker revisions map size', () => {
		const tracker = new InvalidationTracker(2, 2);
		expect(
			tracker.shouldAccept({ event_id: 'e1', topic: 'nodes', resource_id: 'r1', revision: 1, action: 'invalidate' })
		).toBe(true);
		expect(
			tracker.shouldAccept({ event_id: 'e2', topic: 'nodes', resource_id: 'r2', revision: 1, action: 'invalidate' })
		).toBe(true);
		expect(
			tracker.shouldAccept({ event_id: 'e3', topic: 'nodes', resource_id: 'r3', revision: 1, action: 'invalidate' })
		).toBe(true);
		// r1 was evicted so a new event_id with revision 1 is accepted again
		expect(
			tracker.shouldAccept({ event_id: 'e4', topic: 'nodes', resource_id: 'r1', revision: 1, action: 'invalidate' })
		).toBe(true);
	});
});
