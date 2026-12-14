export {
	C2_ERROR_CODES,
	C2_ERROR_TYPES,
	C4_LIVE_MESSAGE_TYPES,
	PRIVACY_NOTICE_TEXT,
	PRIVACY_NOTICE_VERSION,
	assertLiveFrame,
	type APIKey,
	type APIKeyCreateRequest,
	type APIKeyCreateResponse,
	type APIKeyList,
	type Account,
	type Analytics,
	type AnalyticsBucket,
	type ApiKey,
	type Balance,
	type Deposit,
	type DepositAddress,
	type DepositPage,
	type ErrorResponse,
	type Hardware,
	type LedgerPage,
	type LedgerView,
	type LiveTicket,
	type Model,
	type ModelList,
	type Money,
	type Node,
	type NodeLinkRequest,
	type NodeModel,
	type NodePage,
	type Payout,
	type PayoutPage,
	type PayoutSettings,
	type RecoverRequest,
	type RegisterRequest,
	type RegistrationResult,
	type RequestStatus,
	type SessionResponse,
	type SessionView,
	type SignedMoney,
	type StepUpResponse,
	type TOTPSetupResponse,
	type UsagePage,
	type UsageRow,
	type WsErrorVariant,
	type WsLiveEventPayload,
	type WsLiveResyncPayload,
	type WsLiveVariant
} from './api/generated/contracts';

export interface Page<T> {
	data: T[];
	next_cursor: string | null;
}

export type LiveTopic = 'nodes' | 'usage' | 'billing';

export type LiveConnectionState = 'offline' | 'connecting' | 'connected' | 'reconnecting' | 'paused';
