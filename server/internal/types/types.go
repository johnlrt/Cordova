package types

import (
	"fmt"
	"strconv"
	"time"

	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
)

// Money represents piconero as an integer, serialized as a decimal string in JSON per C1.
type Money int64

func (m Money) String() string {
	return strconv.FormatInt(int64(m), 10)
}

func (m Money) MarshalJSON() ([]byte, error) {
	formatted, err := contracts.FormatMoney(int64(m))
	if err != nil {
		return nil, err
	}
	return []byte(`"` + string(formatted) + `"`), nil
}

func (m *Money) UnmarshalJSON(data []byte) error {
	var cm contracts.Money
	if err := cm.UnmarshalJSON(data); err != nil {
		return err
	}
	v, err := cm.Int64()
	if err != nil {
		return err
	}
	*m = Money(v)
	return nil
}

type APIErrorBody = contracts.ErrorDetail

type APIError struct {
	Error             APIErrorBody `json:"error"`
	RequestID         string       `json:"request_id"`
	OriginalRequestID *string      `json:"original_request_id,omitempty"`
}

type Account = contracts.Account
type SessionView = contracts.SessionView
type APIKey = contracts.ApiKey
type Hardware = contracts.Hardware
type NodeModel = contracts.NodeModel
type Node = contracts.Node
type Model = contracts.Model
type ModelList = contracts.ModelList
type Balance = contracts.Balance
type DepositAddress = contracts.DepositAddress
type Deposit = contracts.Deposit
type LedgerView = contracts.LedgerView
type PayoutSettings = contracts.PayoutSettings
type Payout = contracts.Payout
type UsageRow = contracts.UsageRow
type AnalyticsBucket = contracts.AnalyticsBucket
type Analytics = contracts.Analytics
type LiveTicket = contracts.LiveTicket

type Page[T any] struct {
	Data       []T     `json:"data"`
	NextCursor *string `json:"next_cursor"`
}

func ContractMoney(m Money) contracts.Money {
	s, err := contracts.FormatMoney(int64(m))
	if err != nil {
		return contracts.Money("0")
	}
	return s
}

func NullableContractMoney(m *Money) *contracts.Money {
	if m == nil {
		return nil
	}
	v := ContractMoney(*m)
	return &v
}

func SignedMoneyString(s string) contracts.SignedMoney {
	return contracts.SignedMoney(s)
}

func BoolPtr(b bool) *bool {
	return &b
}

func Int64Ptr(v int64) *int64 {
	return &v
}

func IntPtr(v int) *int {
	return &v
}

func Uint64Ptr(v uint64) *uint64 {
	return &v
}

func Float64Ptr(v float64) *float64 {
	return &v
}

func FormatTS(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func FormatTSPtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

func ErrPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func SafeErrorCodeStatus(code string) (status int, errType string) {
	switch code {
	case contracts.ErrCodeInvalidRequest, contracts.ErrCodeUnsupportedParameter:
		return 400, contracts.ErrTypeInvalidRequest
	case contracts.ErrCodeUnauthenticated:
		return 401, contracts.ErrTypeAuthentication
	case contracts.ErrCodeForbidden, contracts.ErrCodeCSRFFailed, contracts.ErrCodeVerificationRequired:
		return 403, contracts.ErrTypePermission
	case contracts.ErrCodeNotFound, contracts.ErrCodeModelNotFound:
		return 404, contracts.ErrTypeInvalidRequest
	case contracts.ErrCodeConflict, contracts.ErrCodeReplayUnavailable:
		return 409, contracts.ErrTypeInvalidRequest
	case contracts.ErrCodeEnrollmentPending:
		return 428, contracts.ErrTypeInvalidRequest
	case contracts.ErrCodeInsufficientFunds, contracts.ErrCodeSpendCapExceeded, contracts.ErrCodeRateLimited:
		return 429, contracts.ErrTypeRateLimit
	case contracts.ErrCodeModelWarming, contracts.ErrCodeNoCapacity, contracts.ErrCodeNodeFailed, contracts.ErrCodeTimeout, contracts.ErrCodeStorageUnavailable, contracts.ErrCodeTokenizerUnavailable, contracts.ErrCodeWalletUnavailable:
		return 503, contracts.ErrTypeServer
	default:
		return 500, contracts.ErrTypeServer
	}
}

func ParseMoney(s string) (Money, error) {
	cm, err := contracts.ParseMoney(s)
	if err != nil {
		return 0, fmt.Errorf("invalid money %q: %w", s, err)
	}
	v, err := cm.Int64()
	if err != nil {
		return 0, fmt.Errorf("invalid money %q: %w", s, err)
	}
	return Money(v), nil
}
