package observability_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/johnlrt/deliciouscow/server/internal/observability"
	"github.com/johnlrt/deliciouscow/server/internal/store"
)

func TestMetricsRefreshFromStoreAndHandler(t *testing.T) {
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Controls["billing"] = "closed:test"
		tx.Nodes["n1"] = &store.NodeRecord{ID: "n1", Status: "online", ActiveSlots: 2}
		tx.ActiveRequests["r1"] = &store.ActiveRequest{RequestID: "r1"}
		tx.Payouts = append(tx.Payouts,
			store.PayoutRecord{ID: "p1", Status: "queued"},
			store.PayoutRecord{ID: "p2", Status: "prepared"},
			store.PayoutRecord{ID: "p3", Status: "unknown"},
		)
		tx.Ledger = append(tx.Ledger, store.LedgerEntry{LedgerID: "l1"})
		return nil
	})
	stamp := filepath.Join(t.TempDir(), "backup.ok")
	_ = os.WriteFile(stamp, []byte("ok"), 0o600)
	_ = os.Chtimes(stamp, now.Add(-42*time.Second), now.Add(-42*time.Second))
	t.Setenv("BACKUP_STAMP_FILE", stamp)

	m := &observability.Metrics{}
	m.Requests5xx.Add(1)
	m.TokensInputTotal.Add(10)
	m.TokensOutputTotal.Add(20)
	m.RefreshFromStore(context.Background(), st)

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"cordova_requests_5xx_total 1",
		"cordova_tokens_input_total 10",
		"cordova_tokens_output_total 20",
		"cordova_reservations_active 1",
		"cordova_leases_active 2",
		"cordova_active_nodes 1",
		"cordova_ledger_entries_total 1",
		"cordova_payouts_queued 1",
		"cordova_payouts_prepared 1",
		"cordova_payouts_unknown 1",
		"cordova_backup_age_seconds 42",
		`cordova_circuit_closed{circuit="billing"} 1`,
		`cordova_circuit_closed{circuit="payouts"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected metric line %q in body:\n%s", want, body)
		}
	}
}
