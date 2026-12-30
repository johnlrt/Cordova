package observability

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/store"
)

// Metrics holds content-free operational counters and gauges exposed in Prometheus text format (B10 / I7).
// Never attach prompt content, account IDs, key IDs, or request IDs as metric labels.
type Metrics struct {
	RequestsTotal              atomic.Int64
	RequestsSettled            atomic.Int64
	RequestsFailed             atomic.Int64
	Requests5xx                atomic.Int64
	TokensInputTotal           atomic.Int64
	TokensOutputTotal          atomic.Int64
	ReservationsActive         atomic.Int64
	UncertainWritesTotal       atomic.Int64
	LeasesActive               atomic.Int64
	ActiveNodes                atomic.Int64
	LedgerEntries              atomic.Int64
	TokenizerLatencyMS         atomic.Int64
	TokenizerQueueDepth        atomic.Int64
	CanaryFailuresTotal        atomic.Int64
	ShadowSamplesTotal         atomic.Int64
	OutboxLag                  atomic.Int64
	DepositLagBlocks           atomic.Int64
	PayoutsQueued              atomic.Int64
	PayoutsPrepared            atomic.Int64
	PayoutsUnknown             atomic.Int64
	ReconciliationDiffPiconero atomic.Int64
	BackupAgeSeconds           atomic.Int64
	CircuitBillingClosed       atomic.Int64
	CircuitPayoutsClosed       atomic.Int64
	CircuitInferenceClosed     atomic.Int64
}

func appendPromLine(sb *strings.Builder, typ, name string, val int64) {
	sb.WriteString("# TYPE ")
	sb.WriteString(name)
	sb.WriteByte(' ')
	sb.WriteString(typ)
	sb.WriteByte('\n')
	sb.WriteString(name)
	sb.WriteByte(' ')
	sb.WriteString(strconv.FormatInt(val, 10))
	sb.WriteByte('\n')
}

// RefreshFromStore samples live store gauges (circuits, active reservations, leases,
// ledger count, payout states, outbox lag, and optional backup stamp age).
func (m *Metrics) RefreshFromStore(ctx context.Context, st store.Store) {
	if m == nil || st == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	setCircuit := func(dom string, target *atomic.Int64) {
		if v, err := store.GetControl(ctx, st, dom); err == nil && store.IsControlClosed(v) {
			target.Store(1)
		} else {
			target.Store(0)
		}
	}
	setCircuit("billing", &m.CircuitBillingClosed)
	setCircuit("payouts", &m.CircuitPayoutsClosed)
	setCircuit("inference", &m.CircuitInferenceClosed)

	if reqs, err := store.ListActiveRequests(ctx, st); err == nil {
		m.ReservationsActive.Store(int64(len(reqs)))
	}

	if rs, ok := st.(*store.RedisStore); ok && rs != nil {
		rCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if n, err := rs.Client().XLen(rCtx, rs.KeyPrefix()+"ledger").Result(); err == nil {
			m.LedgerEntries.Store(n)
		}
		var outboxTotal int64
		for _, s := range []string{"outbox:node", "outbox:usage", "outbox:financial"} {
			sk := rs.KeyPrefix() + s
			groups, gErr := rs.Client().XInfoGroups(rCtx, sk).Result()
			if gErr == nil && len(groups) > 0 {
				var streamLag int64
				hasLag := false
				for _, g := range groups {
					l := g.Pending
					if g.Lag >= 0 {
						l += g.Lag
						hasLag = true
					}
					if l > streamLag {
						streamLag = l
					}
				}
				if hasLag {
					outboxTotal += streamLag
					continue
				}
			}
			if n, err := rs.Client().XLen(rCtx, sk).Result(); err == nil {
				outboxTotal += n
			}
		}
		m.OutboxLag.Store(outboxTotal)

		var onlineNodes, activeLeases int64
		if nodeIDs, err := rs.Client().SMembers(rCtx, rs.KeyPrefix()+"nodes:idx").Result(); err == nil && len(nodeIDs) > 0 {
			keys := make([]string, len(nodeIDs))
			for i, id := range nodeIDs {
				keys[i] = rs.KeyPrefix() + "node:" + id
			}
			if vals, mErr := rs.Client().MGet(rCtx, keys...).Result(); mErr == nil {
				for _, v := range vals {
					raw, _ := v.(string)
					if raw == "" {
						continue
					}
					var nr store.NodeRecord
					if json.Unmarshal([]byte(raw), &nr) == nil && nr.RevokedAt == nil {
						if nr.Status == "online" {
							onlineNodes++
						}
						activeLeases += int64(nr.ActiveSlots)
					}
				}
			}
		}
		m.ActiveNodes.Store(onlineNodes)
		m.LeasesActive.Store(activeLeases)

		var queued, prepared, unknown int64
		const payoutScanBatch int64 = 500
		for start := int64(0); ; start += payoutScanBatch {
			payIDs, err := rs.Client().LRange(rCtx, rs.KeyPrefix()+"payouts:idx", start, start+payoutScanBatch-1).Result()
			if err != nil || len(payIDs) == 0 {
				break
			}
			keys := make([]string, len(payIDs))
			for i, id := range payIDs {
				keys[i] = rs.KeyPrefix() + "payout:" + id
			}
			if vals, mErr := rs.Client().MGet(rCtx, keys...).Result(); mErr == nil {
				for _, v := range vals {
					raw, _ := v.(string)
					if raw == "" {
						continue
					}
					var pr store.PayoutRecord
					if json.Unmarshal([]byte(raw), &pr) == nil {
						switch pr.Status {
						case "queued":
							queued++
						case "prepared":
							prepared++
						case "unknown", "uncertain":
							unknown++
						}
					}
				}
			}
			if int64(len(payIDs)) < payoutScanBatch {
				break
			}
		}
		m.PayoutsQueued.Store(queued)
		m.PayoutsPrepared.Store(prepared)
		m.PayoutsUnknown.Store(unknown)

		backupAgeFound := false
		if tsStr, err := rs.Client().Get(rCtx, rs.KeyPrefix()+"backup:last_ok_unix").Result(); err == nil {
			if ts, pErr := strconv.ParseInt(strings.TrimSpace(tsStr), 10, 64); pErr == nil && ts > 0 {
				if age := st.Now().Unix() - ts; age >= 0 {
					m.BackupAgeSeconds.Store(age)
					backupAgeFound = true
				}
			}
		}
		if !backupAgeFound {
			m.BackupAgeSeconds.Store(math.MaxInt64)
		}
	} else {
		var onlineNodes, activeLeases, queued, prepared, unknown, ledgerCount int64
		_ = st.WithReadLock(func(tx *store.Tx) error {
			for _, n := range tx.Nodes {
				if n == nil || n.RevokedAt != nil {
					continue
				}
				if n.Status == "online" {
					onlineNodes++
				}
				activeLeases += int64(n.ActiveSlots)
			}
			for _, p := range tx.Payouts {
				switch p.Status {
				case "queued":
					queued++
				case "prepared":
					prepared++
				case "unknown", "uncertain":
					unknown++
				}
			}
			ledgerCount = int64(len(tx.Ledger))
			return nil
		})
		m.ActiveNodes.Store(onlineNodes)
		m.LeasesActive.Store(activeLeases)
		m.PayoutsQueued.Store(queued)
		m.PayoutsPrepared.Store(prepared)
		m.PayoutsUnknown.Store(unknown)
		m.LedgerEntries.Store(ledgerCount)
	}

	if stampFile := strings.TrimSpace(os.Getenv("BACKUP_STAMP_FILE")); stampFile != "" {
		if stInfo, err := os.Stat(filepath.Clean(stampFile)); err == nil { // #nosec G304 G703 -- operator-configured stamp path
			if age := int64(st.Now().Sub(stInfo.ModTime()).Seconds()); age >= 0 {
				m.BackupAgeSeconds.Store(age)
			}
		}
	}
}

func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		var sb strings.Builder
		appendPromLine(&sb, "counter", "cordova_requests_total", m.RequestsTotal.Load())
		appendPromLine(&sb, "counter", "cordova_requests_settled_total", m.RequestsSettled.Load())
		appendPromLine(&sb, "counter", "cordova_requests_failed_total", m.RequestsFailed.Load())
		appendPromLine(&sb, "counter", "cordova_requests_5xx_total", m.Requests5xx.Load())
		appendPromLine(&sb, "counter", "cordova_tokens_input_total", m.TokensInputTotal.Load())
		appendPromLine(&sb, "counter", "cordova_tokens_output_total", m.TokensOutputTotal.Load())
		appendPromLine(&sb, "gauge", "cordova_reservations_active", m.ReservationsActive.Load())
		appendPromLine(&sb, "counter", "cordova_uncertain_writes_total", m.UncertainWritesTotal.Load())
		appendPromLine(&sb, "gauge", "cordova_leases_active", m.LeasesActive.Load())
		appendPromLine(&sb, "gauge", "cordova_active_nodes", m.ActiveNodes.Load())
		appendPromLine(&sb, "gauge", "cordova_ledger_entries_total", m.LedgerEntries.Load())
		appendPromLine(&sb, "gauge", "cordova_tokenizer_latency_ms", m.TokenizerLatencyMS.Load())
		appendPromLine(&sb, "gauge", "cordova_tokenizer_queue_depth", m.TokenizerQueueDepth.Load())
		appendPromLine(&sb, "counter", "cordova_canary_failures_total", m.CanaryFailuresTotal.Load())
		appendPromLine(&sb, "counter", "cordova_shadow_samples_total", m.ShadowSamplesTotal.Load())
		appendPromLine(&sb, "gauge", "cordova_outbox_lag", m.OutboxLag.Load())
		appendPromLine(&sb, "gauge", "cordova_deposit_lag_blocks", m.DepositLagBlocks.Load())
		appendPromLine(&sb, "gauge", "cordova_payouts_queued", m.PayoutsQueued.Load())
		appendPromLine(&sb, "gauge", "cordova_payouts_prepared", m.PayoutsPrepared.Load())
		appendPromLine(&sb, "gauge", "cordova_payouts_unknown", m.PayoutsUnknown.Load())
		appendPromLine(&sb, "gauge", "cordova_reconciliation_diff_piconero", m.ReconciliationDiffPiconero.Load())
		if m.BackupAgeSeconds.Load() == math.MaxInt64 {
			sb.WriteString("# TYPE cordova_backup_age_seconds gauge\ncordova_backup_age_seconds +Inf\n")
		} else {
			appendPromLine(&sb, "gauge", "cordova_backup_age_seconds", m.BackupAgeSeconds.Load())
		}
		sb.WriteString("# TYPE cordova_circuit_closed gauge\n")
		sb.WriteString("cordova_circuit_closed{circuit=\"billing\"} ")
		sb.WriteString(strconv.FormatInt(m.CircuitBillingClosed.Load(), 10))
		sb.WriteString("\ncordova_circuit_closed{circuit=\"payouts\"} ")
		sb.WriteString(strconv.FormatInt(m.CircuitPayoutsClosed.Load(), 10))
		sb.WriteString("\ncordova_circuit_closed{circuit=\"inference\"} ")
		sb.WriteString(strconv.FormatInt(m.CircuitInferenceClosed.Load(), 10))
		sb.WriteByte('\n')
		if _, err := w.Write([]byte(sb.String())); err != nil {
			return
		}
	})
}
