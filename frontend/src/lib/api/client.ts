import {
	PRIVACY_NOTICE_VERSION,
	assertAnalytics,
	assertApiKeyCreateResponse,
	assertApiKeyPage,
	assertBalance,
	assertDepositAddress,
	assertDepositPage,
	assertErrorResponse,
	assertLedgerPage,
	assertLiveTicket,
	assertModelList,
	assertNode,
	assertNodePage,
	assertPayoutPage,
	assertPayoutSettings,
	assertRegistrationResult,
	assertSessionView,
	assertStepUpResponse,
	assertTOTPSetupResponse,
	assertUsagePage,
	assertUsageRow,
	isHash,
	isId,
	isMoney,
	type Analytics,
	type APIKeyCreateRequest,
	type APIKeyCreateResponse,
	type APIKeyList,
	type Balance,
	type DepositAddress,
	type DepositPage,
	type LedgerPage,
	type LiveTicket,
	type ModelList,
	type Node,
	type NodePage,
	type PayoutPage,
	type PayoutSettings,
	type RegistrationResult,
	type SessionView,
	type StepUpResponse,
	type TOTPSetupResponse,
	type UsagePage,
	type UsageRow
} from './generated/contracts';
import { ApiError, toSafeUserMessage } from './errors';

let currentCsrf = '';

export function setCsrfToken(token: string): void {
	currentCsrf = token;
}

export function getCsrfToken(): string {
	return currentCsrf;
}

export function validateSafeNextPath(next: string | null | undefined): string {
	if (!next) return '/dashboard';
	if (next.includes('\\') || next.includes('\t')) {
		return '/dashboard';
	}
	for (let i = 0; i < next.length; i += 1) {
		const code = next.charCodeAt(i);
		if (code <= 0x1f || code === 0x7f) {
			return '/dashboard';
		}
	}
	if (!next.startsWith('/') || next.startsWith('//') || next.startsWith('/\\')) {
		return '/dashboard';
	}
	return next;
}

export interface DevDepositResponse {
	deposit_id: string;
	txid: string;
	available_piconero: string;
}

export function assertDevDepositResponse(v: unknown, ctx = 'DevDepositResponse'): DevDepositResponse {
	if (typeof v !== 'object' || v === null || Array.isArray(v)) {
		throw new TypeError(`${ctx}: expected object`);
	}
	const rec = v as Record<string, unknown>;
	const allowed = new Set(['deposit_id', 'txid', 'available_piconero']);
	for (const k of Object.keys(rec)) {
		if (!allowed.has(k)) throw new TypeError(`${ctx}.${k}: unexpected field`);
	}
	if (!isId(rec.deposit_id)) {
		throw new TypeError(`${ctx}.deposit_id: expected UUIDv4`);
	}
	if (!isHash(rec.txid)) {
		throw new TypeError(`${ctx}.txid: expected 64-char lowercase hex hash`);
	}
	if (!isMoney(rec.available_piconero)) {
		throw new TypeError(`${ctx}.available_piconero: expected decimal money string`);
	}
	return rec as unknown as DevDepositResponse;
}

const USE_MOCK = import.meta.env.VITE_MOCK === '1';

function parseRetryAfter(header: string | null): number | null {
	if (!header) return null;
	const n = Number.parseInt(header.trim(), 10);
	return Number.isFinite(n) && n > 0 ? n : null;
}

async function request<T>(
	path: string,
	init: RequestInit = {},
	validator?: (v: unknown) => T
): Promise<T> {
	if (USE_MOCK) {
		return mockFetch<T>(path, validator);
	}
	const method = (init.method || 'GET').toUpperCase();
	const headers: Record<string, string> = {
		Accept: 'application/json',
		...(init.headers as Record<string, string> | undefined)
	};
	if (init.body !== undefined && !headers['Content-Type']) {
		headers['Content-Type'] = 'application/json';
	}
	if (method !== 'GET' && method !== 'HEAD' && currentCsrf) {
		headers['X-CSRF-Token'] = currentCsrf;
	}

	const res = await fetch(path, {
		...init,
		credentials: 'include',
		headers
	});
	const headerReqId = res.headers.get('X-Request-ID');
	const retryAfter = parseRetryAfter(res.headers.get('Retry-After'));

	if (res.status === 204) {
		return undefined as T;
	}

	const rawData: unknown = await res.json().catch(() => null);
	if (!res.ok) {
		let code = 'unknown_error';
		let serverMsg: string | undefined;
		let param: string | null = null;
		let bodyReqId = headerReqId;
		let origReqId: string | null = null;
		try {
			const parsedErr = assertErrorResponse(rawData);
			code = parsedErr.error.code;
			serverMsg = parsedErr.error.message;
			param = parsedErr.error.param;
			bodyReqId = parsedErr.request_id || headerReqId;
			origReqId = parsedErr.original_request_id ?? null;
		} catch {
			if (rawData && typeof rawData === 'object' && 'error' in rawData) {
				const errObj = (rawData as { error?: { code?: string; message?: string; param?: string | null }; request_id?: string }).error;
				if (errObj?.code) code = errObj.code;
				if (errObj?.message) serverMsg = errObj.message;
				if (errObj?.param !== undefined) param = errObj.param;
			}
		}
		if (res.status === 401) {
			currentCsrf = '';
		}
		throw new ApiError(
			res.status,
			code,
			toSafeUserMessage(res.status, code, serverMsg, retryAfter),
			bodyReqId,
			origReqId,
			retryAfter,
			param
		);
	}

	if (validator) {
		return validator(rawData);
	}
	return rawData as T;
}

export const api = {
	getSession: async (signal?: AbortSignal): Promise<SessionView> => {
		const s = await request<SessionView>('/api/session', { signal }, assertSessionView);
		setCsrfToken(s.csrf_token);
		return s;
	},
	register: async (
		username: string,
		password: string,
		privacy_notice_version: string = PRIVACY_NOTICE_VERSION
	): Promise<RegistrationResult> => {
		const s = await request<RegistrationResult>(
			'/api/auth/register',
			{
				method: 'POST',
				body: JSON.stringify({ username, password, privacy_notice_version })
			},
			assertRegistrationResult
		);
		setCsrfToken(s.csrf_token);
		return s;
	},
	login: async (username: string, password: string, totp_code?: string): Promise<SessionView> => {
		const s = await request<SessionView>(
			'/api/auth/login',
			{
				method: 'POST',
				body: JSON.stringify({ username, password, ...(totp_code ? { totp_code } : {}) })
			},
			assertSessionView
		);
		setCsrfToken(s.csrf_token);
		return s;
	},
	recover: async (
		username: string,
		recovery_code: string,
		new_password: string
	): Promise<SessionView> => {
		const s = await request<SessionView>(
			'/api/auth/recover',
			{
				method: 'POST',
				body: JSON.stringify({ username, recovery_code, new_password })
			},
			assertSessionView
		);
		setCsrfToken(s.csrf_token);
		return s;
	},
	logout: async (): Promise<void> => {
		try {
			await request<void>('/api/auth/logout', { method: 'POST', body: '{}' });
		} finally {
			setCsrfToken('');
		}
	},
	getLiveTicket: async (signal?: AbortSignal): Promise<LiveTicket> =>
		request<LiveTicket>('/api/live-ticket', { method: 'POST', body: '{}', signal }, assertLiveTicket),
	setupTOTP: (password: string, totp_code?: string): Promise<TOTPSetupResponse> =>
		request<TOTPSetupResponse>(
			'/api/auth/totp/setup',
			{
				method: 'POST',
				body: JSON.stringify({ password, ...(totp_code ? { totp_code } : {}) })
			},
			assertTOTPSetupResponse
		),
	confirmTOTP: (setup_id: string, code: string): Promise<void> =>
		request<void>('/api/auth/totp/confirm', {
			method: 'POST',
			body: JSON.stringify({ setup_id, code })
		}),
	stepUp: (password: string, totp_code: string): Promise<StepUpResponse> =>
		request<StepUpResponse>(
			'/api/auth/step-up',
			{
				method: 'POST',
				body: JSON.stringify({ password, totp_code })
			},
			assertStepUpResponse
		),

	listKeys: (signal?: AbortSignal): Promise<APIKeyList> =>
		request<APIKeyList>('/api/keys', { signal }, assertApiKeyPage),
	createKey: (payload: APIKeyCreateRequest): Promise<APIKeyCreateResponse> =>
		request<APIKeyCreateResponse>(
			'/api/keys',
			{
				method: 'POST',
				body: JSON.stringify(payload)
			},
			assertApiKeyCreateResponse
		),
	deleteKey: (id: string): Promise<void> =>
		request<void>(`/api/keys/${encodeURIComponent(id)}`, { method: 'DELETE' }),

	listNodes: (
		params: { status?: string; search?: string; cursor?: string } = {},
		signal?: AbortSignal
	): Promise<NodePage> => {
		const qs = new URLSearchParams();
		if (params.status && params.status !== 'all') qs.set('status', params.status);
		if (params.search) qs.set('search', params.search);
		if (params.cursor) qs.set('cursor', params.cursor);
		const suffix = qs.toString() ? `?${qs.toString()}` : '';
		return request<NodePage>(`/api/nodes${suffix}`, { signal }, assertNodePage);
	},
	getNode: (id: string, signal?: AbortSignal): Promise<Node> =>
		request<Node>(`/api/nodes/${encodeURIComponent(id)}`, { signal }, assertNode),
	linkNode: (user_code: string, name: string): Promise<Node> =>
		request<Node>(
			'/api/nodes/link',
			{
				method: 'POST',
				body: JSON.stringify({ user_code, name })
			},
			assertNode
		),
	renameNode: (id: string, name: string): Promise<Node> =>
		request<Node>(
			`/api/nodes/${encodeURIComponent(id)}`,
			{
				method: 'PATCH',
				body: JSON.stringify({ name })
			},
			assertNode
		),
	revokeNode: (id: string): Promise<void> =>
		request<void>(`/api/nodes/${encodeURIComponent(id)}/revoke`, {
			method: 'POST',
			body: '{}'
		}),

	getDepositAddress: (signal?: AbortSignal): Promise<DepositAddress> =>
		request<DepositAddress>('/api/billing/address', { signal }, assertDepositAddress),
	getBalance: (signal?: AbortSignal): Promise<Balance> =>
		request<Balance>('/api/billing/balance', { signal }, assertBalance),
	listDeposits: (signal?: AbortSignal): Promise<DepositPage> =>
		request<DepositPage>('/api/billing/deposits', { signal }, assertDepositPage),
	listLedgerHistory: (signal?: AbortSignal): Promise<LedgerPage> =>
		request<LedgerPage>('/api/billing/history', { signal }, assertLedgerPage),
	getPayoutSettings: (signal?: AbortSignal): Promise<PayoutSettings> =>
		request<PayoutSettings>('/api/billing/payout-settings', { signal }, assertPayoutSettings),
	updatePayoutSettings: (address: string, step_up_token: string): Promise<PayoutSettings> =>
		request<PayoutSettings>(
			'/api/billing/payout-settings',
			{
				method: 'PUT',
				body: JSON.stringify({ address, step_up_token })
			},
			assertPayoutSettings
		),
	listPayouts: (signal?: AbortSignal): Promise<PayoutPage> =>
		request<PayoutPage>('/api/billing/payouts', { signal }, assertPayoutPage),
	devDeposit: (amount_piconero: string): Promise<DevDepositResponse> =>
		request<DevDepositResponse>(
			'/api/dev/deposit',
			{
				method: 'POST',
				body: JSON.stringify({ amount_piconero })
			},
			assertDevDepositResponse
		),

	listUsage: (
		params: string | { model?: string; model_id?: string; cursor?: string } = {},
		signal?: AbortSignal
	): Promise<UsagePage> => {
		const opts = typeof params === 'string' ? { model: params } : params;
		const qs = new URLSearchParams();
		const model = opts.model ?? opts.model_id;
		if (model) qs.set('model', model);
		if (opts.cursor) qs.set('cursor', opts.cursor);
		const suffix = qs.toString() ? `?${qs.toString()}` : '';
		return request<UsagePage>(`/api/usage${suffix}`, { signal }, assertUsagePage);
	},
	getRequestStatus: (id: string, signal?: AbortSignal): Promise<UsageRow> =>
		request<UsageRow>(`/api/requests/${encodeURIComponent(id)}`, { signal }, assertUsageRow),
	getAnalytics: (
		params: 'hour' | 'day' | { bucket?: 'hour' | 'day'; model?: string; model_id?: string; from?: string; to?: string } = 'day',
		signal?: AbortSignal
	): Promise<Analytics> => {
		const opts = typeof params === 'string' ? { bucket: params } : params;
		const qs = new URLSearchParams();
		qs.set('bucket', opts.bucket ?? 'day');
		const model = opts.model ?? opts.model_id;
		if (model) qs.set('model', model);
		if (opts.from) qs.set('from', opts.from);
		if (opts.to) qs.set('to', opts.to);
		return request<Analytics>(`/api/analytics?${qs.toString()}`, { signal }, assertAnalytics);
	},
	listModels: (signal?: AbortSignal): Promise<ModelList> =>
		request<ModelList>('/v1/models', { signal }, assertModelList)
};

function mockFetch<T>(path: string, validator?: (v: unknown) => T): Promise<T> {
	const now = new Date().toISOString().replace(/\.\d{3}Z$/, 'Z');
	let payload: unknown = { data: [], next_cursor: null };
	if (path === '/api/session') {
		payload = {
			account: {
				id: '00000000-0000-4000-8000-000000000010',
				username: 'demo',
				created_at: now,
				totp_enabled: false,
				privacy_notice_version: PRIVACY_NOTICE_VERSION
			},
			csrf_token: 'mock-csrf-token-0123456789abcdef',
			expires_at: new Date(Date.now() + 3600e3).toISOString().replace(/\.\d{3}Z$/, 'Z')
		};
	} else if (path === '/api/billing/balance') {
		payload = {
			available_piconero: '150000000000',
			reserved_piconero: '0',
			earnings_pending_piconero: '25000000000',
			earnings_available_piconero: '50000000000',
			payout_reserved_piconero: '0',
			currency: 'XMR',
			updated_at: now
		};
	} else if (path === '/api/dev/deposit') {
		payload = {
			deposit_id: '00000000-0000-4000-8000-000000000020',
			txid: 'a'.repeat(64),
			available_piconero: '250000000000'
		};
	} else if (path === '/v1/models') {
		payload = {
			object: 'list',
			data: [
				{
					id: 'cordova-chat-small-v1',
					object: 'model',
					created: 1735689600,
					owned_by: 'cordova',
					context_tokens: 8192,
					max_output_tokens: 2048,
					availability: 'ready',
					input_rate_piconero_per_million: '10000000000',
					output_rate_piconero_per_million: '20000000000',
					owner_share_bps: 8000,
					price_version: '00000000-0000-4000-8000-000000000001'
				}
			]
		};
	} else if (path.startsWith('/api/analytics')) {
		payload = {
			from: new Date(Date.now() - 86400e3 * 7).toISOString().replace(/\.\d{3}Z$/, 'Z'),
			to: now,
			bucket: 'day',
			buckets: []
		};
	}
	return Promise.resolve(validator ? validator(payload) : (payload as T));
}
