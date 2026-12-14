export class ApiError extends Error {
	constructor(
		public readonly status: number,
		public readonly code: string,
		message: string,
		public readonly requestId: string | null = null,
		public readonly originalRequestId: string | null = null,
		public readonly retryAfterSeconds: number | null = null,
		public readonly param: string | null = null
	) {
		super(message);
		this.name = 'ApiError';
	}
}

const SAFE_ERROR_MESSAGES: Record<string, string> = {
	invalid_request: 'Invalid input. Check the highlighted fields and try again.',
	unsupported_parameter: 'One or more parameters are not supported.',
	unauthenticated: 'Authentication required. Please sign in again.',
	forbidden: 'You do not have permission to perform this action.',
	csrf_failed: 'Security verification failed or session token changed. Refresh and retry.',
	not_found: 'The requested resource was not found.',
	conflict: 'A conflicting operation is already in progress. Please wait and retry.',
	insufficient_funds: 'Insufficient available XMR balance for this reservation.',
	spend_cap_exceeded: 'Daily spend cap for this API key has been reached.',
	rate_limited: 'Rate limit reached. Wait before retrying.',
	model_not_found: 'The requested model is not in the active catalog.',
	model_warming: 'The model is currently warming up on a community node. Retry shortly.',
	no_capacity: 'No online node capacity is currently available for this model.',
	node_failed: 'The serving node failed during execution; your reservation was not settled.',
	timeout: 'The request timed out waiting for execution.',
	storage_unavailable: 'Persistence storage is temporarily unavailable; billing actions are paused.',
	tokenizer_unavailable: 'The trusted tokenizer service is temporarily unavailable.',
	wallet_unavailable: 'The Monero wallet service is temporarily unavailable. Your balance is safe.',
	replay_unavailable: 'Previous idempotent response could not be replayed; inspect request status.',
	verification_required: 'Step-up verification with your password and authenticator code is required.',
	enrollment_pending: 'Waiting for owner link approval in the dashboard.'
};

export function toSafeUserMessage(
	status: number,
	code: string,
	serverMessage?: string,
	retryAfterSeconds?: number | null
): string {
	if (code === 'rate_limited' && retryAfterSeconds && retryAfterSeconds > 0) {
		return `Rate limit reached. Retry after ${retryAfterSeconds} second${retryAfterSeconds === 1 ? '' : 's'}.`;
	}
	if (SAFE_ERROR_MESSAGES[code]) {
		return SAFE_ERROR_MESSAGES[code];
	}
	if (serverMessage && typeof serverMessage === 'string' && serverMessage.length <= 200) {
		return serverMessage;
	}
	return `Request failed with status ${status}.`;
}
