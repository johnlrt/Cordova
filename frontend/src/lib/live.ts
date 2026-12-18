import { api } from './api';
import { LiveConnection } from './live/connection';
import type { LiveConnectionState, LiveTopic } from './types';

export type LiveHandler = (topic: LiveTopic) => void;

const listeners = new Set<LiveHandler>();
const stateListeners = new Set<(state: LiveConnectionState) => void>();
let sharedConn: LiveConnection | null = null;
let currentState: LiveConnectionState = 'offline';
let visHooked = false;
let unauthorizedHandler: (() => void) | null = null;

export function setLiveUnauthorizedHandler(fn: (() => void) | null): void {
	unauthorizedHandler = fn;
}

function notifyState(next: LiveConnectionState): void {
	currentState = next;
	for (const fn of stateListeners) fn(next);
}

function onVisibilityChange(): void {
	if (typeof document === 'undefined' || !sharedConn) return;
	sharedConn.setVisibility(document.hidden);
}

function ensureSharedConnection(): void {
	if (typeof window === 'undefined' || import.meta.env.VITE_MOCK === '1') {
		return;
	}
	if (!sharedConn) {
		sharedConn = new LiveConnection({
			getTicket: () => api.getLiveTicket(),
			createSocket: (url) => new WebSocket(url),
			wsUrl: () => `${window.location.protocol === 'https:' ? 'wss' : 'ws'}://${window.location.host}/api/live`,
			onInvalidate: (topic) => {
				for (const fn of listeners) fn(topic);
			},
			onResync: () => {
				for (const fn of listeners) {
					fn('nodes');
					fn('usage');
					fn('billing');
				}
			},
			onPollFallback: () => {
				for (const fn of listeners) {
					fn('nodes');
					fn('usage');
					fn('billing');
				}
			},
			onStateChange: notifyState,
			onUnauthorized: () => {
				unauthorizedHandler?.();
			}
		});
	}
	if (!visHooked && typeof document !== 'undefined') {
		document.addEventListener('visibilitychange', onVisibilityChange);
		visHooked = true;
	}
	if (sharedConn.getState() === 'offline') {
		sharedConn.start();
	}
}

export function stopLiveConnection(): void {
	if (sharedConn) {
		sharedConn.stop();
	}
	notifyState('offline');
}

export function getLiveState(): LiveConnectionState {
	return currentState;
}

export function subscribeLiveState(fn: (state: LiveConnectionState) => void): () => void {
	stateListeners.add(fn);
	fn(currentState);
	return () => {
		stateListeners.delete(fn);
	};
}

export function connectLive(onTopic: LiveHandler): () => void {
	listeners.add(onTopic);
	ensureSharedConnection();
	return () => {
		listeners.delete(onTopic);
		if (listeners.size === 0 && sharedConn) {
			sharedConn.stop();
			if (visHooked && typeof document !== 'undefined') {
				document.removeEventListener('visibilitychange', onVisibilityChange);
				visHooked = false;
			}
		}
	};
}
