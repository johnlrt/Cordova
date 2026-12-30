import { api, ApiError } from '$lib/api';
import { setLiveUnauthorizedHandler, stopLiveConnection } from '$lib/live';
import type { SessionView } from '$lib/types';

class SessionStore {
	session = $state<SessionView | null>(null);
	loaded = $state(false);
	generation = $state(0);
	incident = $state<{ message: string; requestId?: string | null } | null>(null);

	private activeCtrl: AbortController | null = null;

	async refresh(): Promise<SessionView | null> {
		this.activeCtrl?.abort();
		const ctrl = new AbortController();
		this.activeCtrl = ctrl;
		const gen = this.generation;
		try {
			const s = await api.getSession(ctrl.signal);
			if (ctrl.signal.aborted || gen !== this.generation) return this.session;
			if (this.session && this.session.account.id !== s.account.id) {
				stopLiveConnection();
				this.generation += 1;
			}
			this.session = s;
			return s;
		} catch (err) {
			if (!ctrl.signal.aborted && err instanceof ApiError && err.status === 401) {
				this.session = null;
				stopLiveConnection();
			}
			return null;
		} finally {
			if (!ctrl.signal.aborted) {
				this.loaded = true;
			}
		}
	}

	setAuthenticated(s: SessionView): void {
		this.activeCtrl?.abort();
		if (this.session && this.session.account.id !== s.account.id) {
			stopLiveConnection();
		}
		this.generation += 1;
		this.session = s;
		this.loaded = true;
	}

	async logout(): Promise<void> {
		this.activeCtrl?.abort();
		this.generation += 1;
		stopLiveConnection();
		this.session = null;
		this.incident = null;
		try {
			await api.logout();
		} catch {
			// Best-effort server session revocation
		}
	}

	clearLocal(): void {
		this.activeCtrl?.abort();
		this.generation += 1;
		stopLiveConnection();
		this.session = null;
		this.incident = null;
	}

	reportIncident(message: string, requestId?: string | null): void {
		this.incident = { message, requestId };
	}

	dismissIncident(): void {
		this.incident = null;
	}
}

export const sessionStore = new SessionStore();

setLiveUnauthorizedHandler(() => {
	sessionStore.clearLocal();
});
