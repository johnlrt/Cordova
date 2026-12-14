package observability

import (
	"fmt"
	"net/http"
	"sync/atomic"
)

// Metrics holds content-free operational counters and gauges exposed in Prometheus text format (B10 / I7).
// Never attach prompt content, account IDs, key IDs, or request IDs as metric labels.
type Metrics struct {
	RequestsTotal                atomic.Int64
	RequestsSettled              atomic.Int64
	RequestsFailed               atomic.Int64
	Requests5xx                  atomic.Int64
	TokensInputTotal             atomic.Int64
	TokensOutputTotal            atomic.Int64
	ReservationsActive           atomic.Int64
	UncertainWritesTotal         atomic.Int64
	LeasesActive                 atomic.Int64
	ActiveNodes                  atomic.Int64
	LedgerEntries                atomic.Int64
	TokenizerLatencyMS           atomic.Int64
	TokenizerQueueDepth          atomic.Int64
	CanaryFailuresTotal          atomic.Int64
	ShadowSamplesTotal           atomic.Int64
	OutboxLag                    atomic.Int64
	DepositLagBlocks             atomic.Int64
	PayoutsQueued                atomic.Int64
	PayoutsPrepared              atomic.Int64
	PayoutsUnknown               atomic.Int64
	ReconciliationDiffPiconero   atomic.Int64
	BackupAgeSeconds             atomic.Int64
	CircuitBillingClosed         atomic.Int64
	CircuitPayoutsClosed         atomic.Int64
	CircuitInferenceClosed       atomic.Int64
}

func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprintf(w, "# TYPE cordova_requests_total counter\ncordova_requests_total %d\n", m.RequestsTotal.Load())
		fmt.Fprintf(w, "# TYPE cordova_requests_settled_total counter\ncordova_requests_settled_total %d\n", m.RequestsSettled.Load())
		fmt.Fprintf(w, "# TYPE cordova_requests_failed_total counter\ncordova_requests_failed_total %d\n", m.RequestsFailed.Load())
		fmt.Fprintf(w, "# TYPE cordova_requests_5xx_total counter\ncordova_requests_5xx_total %d\n", m.Requests5xx.Load())
		fmt.Fprintf(w, "# TYPE cordova_tokens_input_total counter\ncordova_tokens_input_total %d\n", m.TokensInputTotal.Load())
		fmt.Fprintf(w, "# TYPE cordova_tokens_output_total counter\ncordova_tokens_output_total %d\n", m.TokensOutputTotal.Load())
		fmt.Fprintf(w, "# TYPE cordova_reservations_active gauge\ncordova_reservations_active %d\n", m.ReservationsActive.Load())
		fmt.Fprintf(w, "# TYPE cordova_uncertain_writes_total counter\ncordova_uncertain_writes_total %d\n", m.UncertainWritesTotal.Load())
		fmt.Fprintf(w, "# TYPE cordova_leases_active gauge\ncordova_leases_active %d\n", m.LeasesActive.Load())
		fmt.Fprintf(w, "# TYPE cordova_active_nodes gauge\ncordova_active_nodes %d\n", m.ActiveNodes.Load())
		fmt.Fprintf(w, "# TYPE cordova_ledger_entries_total gauge\ncordova_ledger_entries_total %d\n", m.LedgerEntries.Load())
		fmt.Fprintf(w, "# TYPE cordova_tokenizer_latency_ms gauge\ncordova_tokenizer_latency_ms %d\n", m.TokenizerLatencyMS.Load())
		fmt.Fprintf(w, "# TYPE cordova_tokenizer_queue_depth gauge\ncordova_tokenizer_queue_depth %d\n", m.TokenizerQueueDepth.Load())
		fmt.Fprintf(w, "# TYPE cordova_canary_failures_total counter\ncordova_canary_failures_total %d\n", m.CanaryFailuresTotal.Load())
		fmt.Fprintf(w, "# TYPE cordova_shadow_samples_total counter\ncordova_shadow_samples_total %d\n", m.ShadowSamplesTotal.Load())
		fmt.Fprintf(w, "# TYPE cordova_outbox_lag gauge\ncordova_outbox_lag %d\n", m.OutboxLag.Load())
		fmt.Fprintf(w, "# TYPE cordova_deposit_lag_blocks gauge\ncordova_deposit_lag_blocks %d\n", m.DepositLagBlocks.Load())
		fmt.Fprintf(w, "# TYPE cordova_payouts_queued gauge\ncordova_payouts_queued %d\n", m.PayoutsQueued.Load())
		fmt.Fprintf(w, "# TYPE cordova_payouts_prepared gauge\ncordova_payouts_prepared %d\n", m.PayoutsPrepared.Load())
		fmt.Fprintf(w, "# TYPE cordova_payouts_unknown gauge\ncordova_payouts_unknown %d\n", m.PayoutsUnknown.Load())
		fmt.Fprintf(w, "# TYPE cordova_reconciliation_diff_piconero gauge\ncordova_reconciliation_diff_piconero %d\n", m.ReconciliationDiffPiconero.Load())
		fmt.Fprintf(w, "# TYPE cordova_backup_age_seconds gauge\ncordova_backup_age_seconds %d\n", m.BackupAgeSeconds.Load())
		fmt.Fprintf(w, "# TYPE cordova_circuit_closed gauge\ncordova_circuit_closed{circuit=\"billing\"} %d\ncordova_circuit_closed{circuit=\"payouts\"} %d\ncordova_circuit_closed{circuit=\"inference\"} %d\n",
			m.CircuitBillingClosed.Load(), m.CircuitPayoutsClosed.Load(), m.CircuitInferenceClosed.Load())
	})
}
