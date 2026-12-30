import { ApiError } from '../api/errors';
import { assertLiveFrame, type LiveConnectionState, type LiveTicket, type LiveTopic, type WsLiveEventPayload } from '../types';
import { InvalidationTracker } from './invalidation';

export interface LiveSocketLike {
	onopen: ((ev: Event) => unknown) | null;
	onmessage: ((ev: MessageEvent) => unknown) | null;
	onclose: ((ev: CloseEvent) => unknown) | null;
	onerror: ((ev: Event) => unknown) | null;
	send(data: string): void;
	close(code?: number, reason?: string): void;
}

export interface LiveConnectionOptions {
	getTicket: () => Promise<LiveTicket>;
	createSocket: (url: string) => LiveSocketLike;
	wsUrl: () => string;
	topics?: LiveTopic[];
	onInvalidate: (topic: LiveTopic, event: WsLiveEventPayload) => void;
	onResync: (reason: string) => void;
	onPollFallback?: () => void;
	onStateChange?: (state: LiveConnectionState) => void;
	onUnauthorized?: () => void;
	heartbeatMs?: number;
	pongTimeoutMs?: number;
	pollIntervalMs?: number;
	baseReconnectMs?: number;
	maxReconnectMs?: number;
	randomFn?: () => number;
}

function makeUuidV4(): string {
	if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
		return crypto.randomUUID();
	}
	if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
		const bytes = new Uint8Array(16);
		crypto.getRandomValues(bytes);
		bytes[6] = (bytes[6] & 0x0f) | 0x40;
		bytes[8] = (bytes[8] & 0x3f) | 0x80;
		const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
		return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
	}
	throw new Error('CSPRNG unavailable: crypto.randomUUID and crypto.getRandomValues are missing');
}

export class LiveConnection {
	private state: LiveConnectionState = 'offline';
	private socket: LiveSocketLike | null = null;
	private sessionId: string | null = null;
	private outSeq = 0;
	private inSeq = 0;
	private lastEventId: string | null = null;
	private tracker = new InvalidationTracker();
	private stopped = true;
	private pausedHidden = false;
	private attemptCount = 0;
	private attemptId = 0;
	private pingTimer: ReturnType<typeof setInterval> | null = null;
	private pollTimer: ReturnType<typeof setInterval> | null = null;
	private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
	private lastInboundAt = 0;
	private staleWhileHidden = false;

	private readonly topics: LiveTopic[];
	private readonly heartbeatMs: number;
	private readonly pongTimeoutMs: number;
	private readonly pollIntervalMs: number;
	private readonly baseReconnectMs: number;
	private readonly maxReconnectMs: number;
	private readonly randomFn: () => number;

	constructor(private readonly opts: LiveConnectionOptions) {
		this.topics = opts.topics ?? ['nodes', 'usage', 'billing'];
		this.heartbeatMs = opts.heartbeatMs ?? 15_000;
		this.pongTimeoutMs = opts.pongTimeoutMs ?? 45_000;
		this.pollIntervalMs = opts.pollIntervalMs ?? 30_000;
		this.baseReconnectMs = opts.baseReconnectMs ?? 600;
		this.maxReconnectMs = opts.maxReconnectMs ?? 30_000;
		this.randomFn = opts.randomFn ?? (() => Math.random());
	}

	getState(): LiveConnectionState {
		return this.state;
	}

	getLastEventId(): string | null {
		return this.lastEventId;
	}

	private setState(next: LiveConnectionState): void {
		this.state = next;
		this.opts.onStateChange?.(next);
	}

	start(): void {
		this.stopped = false;
		this.pausedHidden = false;
		this.connectNow();
	}

	stop(): void {
		this.stopped = true;
		this.attemptId += 1;
		this.clearTimers();
		this.closeSocketOnly();
		this.sessionId = null;
		this.lastEventId = null;
		this.tracker.reset();
		this.attemptCount = 0;
		this.outSeq = 0;
		this.inSeq = 0;
		this.setState('offline');
	}

	setVisibility(hidden: boolean): void {
		if (this.stopped) return;
		if (hidden && !this.pausedHidden) {
			this.pausedHidden = true;
			this.attemptId += 1;
			this.staleWhileHidden = true;
			this.clearTimers();
			this.closeSocketOnly();
			this.sessionId = null;
			this.setState('paused');
		} else if (!hidden && this.pausedHidden) {
			this.pausedHidden = false;
			if (this.staleWhileHidden) {
				this.staleWhileHidden = false;
				this.tracker.reset();
				this.lastEventId = null;
				this.opts.onResync('visibility_resume');
			}
			this.connectNow();
		}
	}

	private clearConnectionTimers(): void {
		if (this.pingTimer) {
			clearInterval(this.pingTimer);
			this.pingTimer = null;
		}
		if (this.reconnectTimer) {
			clearTimeout(this.reconnectTimer);
			this.reconnectTimer = null;
		}
	}

	private clearTimers(): void {
		this.clearConnectionTimers();
		this.stopPollFallback();
	}

	private closeSocketOnly(): void {
		if (this.socket) {
			const s = this.socket;
			this.socket = null;
			s.onopen = null;
			s.onmessage = null;
			s.onclose = null;
			s.onerror = null;
			try {
				s.close();
			} catch {
				// ignore close errors
			}
		}
	}

	private startPollFallback(): void {
		if (this.pollTimer || this.stopped || this.pausedHidden || !this.opts.onPollFallback) {
			return;
		}
		this.pollTimer = setInterval(() => {
			if (!this.stopped && !this.pausedHidden && this.state !== 'connected') {
				this.opts.onPollFallback?.();
			}
		}, this.pollIntervalMs);
	}

	private stopPollFallback(): void {
		if (this.pollTimer) {
			clearInterval(this.pollTimer);
			this.pollTimer = null;
		}
	}

	private sendFrame(type: string, payload: Record<string, unknown>, sessionId: string | null): void {
		if (!this.socket) return;
		this.outSeq += 1;
		const frame = {
			v: 1,
			type,
			message_id: makeUuidV4(),
			request_id: makeUuidV4(),
			session_id: sessionId,
			seq: this.outSeq,
			sent_at: new Date().toISOString().replace(/\.\d{3}Z$/, 'Z'),
			payload,
			error: null
		};
		this.socket.send(JSON.stringify(frame));
	}

	async connectNow(): Promise<void> {
		if (this.stopped || this.pausedHidden) return;
		const myAttempt = ++this.attemptId;
		this.clearConnectionTimers();
		this.closeSocketOnly();
		this.sessionId = null;
		this.outSeq = 0;
		this.inSeq = 0;
		this.setState('connecting');

		let ticket: LiveTicket;
		try {
			ticket = await this.opts.getTicket();
		} catch (err) {
			if (myAttempt !== this.attemptId || this.stopped || this.pausedHidden) return;
			if (err instanceof ApiError && err.status === 401) {
				this.stop();
				this.opts.onUnauthorized?.();
				return;
			}
			this.scheduleReconnect();
			return;
		}
		if (myAttempt !== this.attemptId || this.stopped || this.pausedHidden) return;

		const ws = this.opts.createSocket(this.opts.wsUrl());
		this.socket = ws;

		ws.onopen = () => {
			if (this.socket !== ws || this.stopped) return;
			this.sendFrame('live.auth', { ticket: ticket.ticket }, null);
		};

		ws.onmessage = (ev) => {
			if (this.socket !== ws || this.stopped) return;
			if (typeof ev.data !== 'string') {
				this.handleProtocolError();
				return;
			}
			let parsed: unknown;
			try {
				parsed = JSON.parse(ev.data);
			} catch {
				this.handleProtocolError();
				return;
			}
			let frame;
			try {
				frame = assertLiveFrame(parsed);
			} catch {
				this.handleProtocolError();
				return;
			}
			if (frame.seq !== this.inSeq + 1) {
				this.handleProtocolError();
				return;
			}
			this.inSeq = frame.seq;
			this.lastInboundAt = Date.now();

			if (frame.type === 'live.ready') {
				const readyPayload = frame.payload as { session_id: string };
				if (!frame.session_id || frame.session_id !== readyPayload.session_id) {
					this.handleProtocolError();
					return;
				}
				this.sessionId = readyPayload.session_id;
				this.attemptCount = 0;
				this.stopPollFallback();
				this.setState('connected');
				this.sendFrame(
					'live.subscribe',
					{
						topics: this.topics,
						last_event_id: this.lastEventId
					},
					this.sessionId
				);
				this.startHeartbeat();
				return;
			}

			if (frame.type !== 'error' && (!this.sessionId || frame.session_id !== this.sessionId)) {
				this.handleProtocolError();
				return;
			}

			if (frame.type === 'live.event') {
				const evPayload = frame.payload as WsLiveEventPayload;
				if (this.tracker.shouldAccept(evPayload)) {
					this.lastEventId = evPayload.event_id;
					this.opts.onInvalidate(evPayload.topic, evPayload);
				}
				return;
			}

			if (frame.type === 'live.resync') {
				const resyncPayload = frame.payload as { reason: string };
				this.lastEventId = null;
				this.tracker.reset();
				this.opts.onResync(resyncPayload.reason);
				return;
			}

			if (frame.type === 'live.ping') {
				this.sendFrame(
					'live.pong',
					{ time: new Date().toISOString().replace(/\.\d{3}Z$/, 'Z') },
					this.sessionId
				);
				return;
			}

			if (frame.type === 'live.pong') {
				return;
			}

			if (frame.type === 'error') {
				const errObj = frame.error;
				if (errObj && !errObj.retryable && errObj.code === 'unauthenticated') {
					this.stop();
					this.opts.onUnauthorized?.();
					return;
				}
				this.handleProtocolError();
			}
		};

		ws.onclose = (ev) => {
			if (this.socket !== ws) return;
			if (ev.code === 4001) {
				this.stop();
				this.opts.onUnauthorized?.();
				return;
			}
			this.socket = null;
			this.sessionId = null;
			if (this.pingTimer) {
				clearInterval(this.pingTimer);
				this.pingTimer = null;
			}
			if (!this.stopped && !this.pausedHidden) {
				this.scheduleReconnect();
			}
		};

		ws.onerror = () => {
			// onclose handles reconnect
		};
	}

	private handleProtocolError(): void {
		this.closeSocketOnly();
		this.sessionId = null;
		if (!this.stopped && !this.pausedHidden) {
			this.scheduleReconnect();
		}
	}

	private startHeartbeat(): void {
		if (this.pingTimer) clearInterval(this.pingTimer);
		this.lastInboundAt = Date.now();
		this.pingTimer = setInterval(() => {
			if (this.stopped || this.pausedHidden || !this.socket || !this.sessionId) return;
			if (Date.now() - this.lastInboundAt > this.pongTimeoutMs) {
				this.handleProtocolError();
				return;
			}
			this.sendFrame(
				'live.ping',
				{ time: new Date().toISOString().replace(/\.\d{3}Z$/, 'Z') },
				this.sessionId
			);
		}, this.heartbeatMs);
	}

	private scheduleReconnect(): void {
		if (this.stopped || this.pausedHidden) return;
		this.setState('reconnecting');
		this.startPollFallback();
		const exp = Math.min(this.maxReconnectMs, this.baseReconnectMs * 2 ** Math.min(this.attemptCount, 6));
		const jitter = Math.floor(exp * (0.5 + this.randomFn() * 0.5));
		this.attemptCount += 1;
		this.reconnectTimer = setTimeout(() => {
			this.reconnectTimer = null;
			void this.connectNow();
		}, jitter);
	}
}
