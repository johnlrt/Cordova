package antifraud_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/antifraud"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/observability"
	"github.com/johnlrt/deliciouscow/server/internal/router"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/worker"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
	"github.com/redis/go-redis/v9"
)

func dialTestWSNode(t *testing.T, ts *httptest.Server, authCfg *auth.Config, nodeID string, models []types.NodeModel, now time.Time) {
	t.Helper()
	tok, _, err := authCfg.MintNodeJWT(nodeID, 1, uuid.NewString(), now)
	if err != nil {
		t.Fatalf("MintNodeJWT: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
	})
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "test end") })

	hw := types.Hardware{
		Platform: "linux", Arch: "x86_64", Backend: "cpu", RAMBytes: 8 * 1024 * 1024 * 1024,
	}
	hp, _ := json.Marshal(map[string]any{
		"node_id":           nodeID,
		"node_version":      "0.2.0",
		"protocol_versions": []int{1},
		"hardware":          hw,
		"hwid_hash":         strings.Repeat("a", 64),
	})
	hb, _ := json.Marshal(ws.Envelope{
		V: 1, Type: "hello", MessageID: uuid.NewString(), Seq: 1,
		SentAt: now.UTC().Format(time.RFC3339), Payload: hp,
	})
	if err := conn.Write(ctx, websocket.MessageText, hb); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_, rawWelcome, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	var welcome ws.Envelope
	_ = json.Unmarshal(rawWelcome, &welcome)
	if welcome.Type != "welcome" || welcome.SessionID == nil {
		t.Fatalf("expected welcome, got %s", welcome.Type)
	}
	seq := uint32(2)
	for _, m := range models {
		if m.State != "loaded" {
			continue
		}
		mrp, _ := json.Marshal(ws.ModelReadyResp{
			ModelID:               m.ModelID,
			CommandID:             uuid.NewString(),
			ArtifactSHA256:        strings.Repeat("b", 64),
			TokenizerSHA256:       strings.Repeat("c", 64),
			TemplateSHA256:        strings.Repeat("d", 64),
			MaxSlots:              m.MaxSlots,
			VerifiedCapacityBytes: 8_000_000_000,
		})
		mrf, _ := json.Marshal(ws.Envelope{
			V: 1, Type: "model.ready", MessageID: uuid.NewString(), SessionID: welcome.SessionID, Seq: seq,
			SentAt: now.UTC().Format(time.RFC3339), Payload: mrp,
		})
		if err := conn.Write(ctx, websocket.MessageText, mrf); err != nil {
			t.Fatalf("write model.ready: %v", err)
		}
		seq++
	}
	hbp, _ := json.Marshal(map[string]any{
		"active_leases": []string{},
		"hardware":      hw,
		"models":        models,
	})
	hbf, _ := json.Marshal(ws.Envelope{
		V: 1, Type: "heartbeat", MessageID: uuid.NewString(), SessionID: welcome.SessionID, Seq: seq,
		SentAt: now.UTC().Format(time.RFC3339), Payload: hbp,
	})
	if err := conn.Write(ctx, websocket.MessageText, hbf); err != nil {
		t.Fatalf("write heartbeat: %v", err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("read heartbeat.ack: %v", err)
	}
	go func() {
		for {
			if _, _, rErr := conn.Read(context.Background()); rErr != nil {
				return
			}
		}
	}()
}

func TestBenchmarkCanaryAndDetectors(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", CreatedAt: now}
		tx.Nodes["n1"] = &store.NodeRecord{
			ID: "n1", OwnerAccountID: "o1", Status: "online", CreatedAt: now,
			Models: []types.NodeModel{{ModelID: "m1", State: "loaded", MaxSlots: 4}},
		}
		return nil
	})
	bus := events.NewMemoryBus()
	bt := antifraud.NewBenchmarkTracker(st, bus)
	ctx := context.Background()

	// 1. Passing benchmark caps slots with 20% headroom:
	// peak VRAM 10_000_000_000 -> safeCap 8_000_000_000 -> at 3_000_000_000/slot => calibratedMaxSlots=2
	ch := antifraud.NewChallenge("n1", "m1", "v1", 4, []string{"l1", "l2", "l3", "l4"})
	res, err := bt.RecordResult(ctx, ch, 4, 200, 4*time.Second, 500*time.Millisecond, 10_000_000_000, 3_000_000_000)
	if err != nil || !res.Passed || res.CalibratedMaxSlots != 2 || res.SafeCapacityBytes != 8_000_000_000 {
		t.Fatalf("unexpected benchmark result: %+v err=%v", res, err)
	}

	// 2. Two successive <2 tok/s failures disqualify model
	rFail1, _ := bt.RecordResult(ctx, ch, 4, 10, 10*time.Second, time.Second, 10_000_000_000, 3_000_000_000)
	if rFail1.Passed || rFail1.Disqualified {
		t.Fatalf("1st failure should not yet disqualify: %+v", rFail1)
	}
	rFail2, _ := bt.RecordResult(ctx, ch, 4, 10, 10*time.Second, 35*time.Second, 10_000_000_000, 3_000_000_000)
	if !rFail2.Disqualified {
		t.Fatalf("2nd failure must disqualify: %+v", rFail2)
	}

	// 3. Property canary
	can := antifraud.GenerateCanary([]byte("0123456789abcdef"))
	validOut := fmt.Sprintf("Here is your JSON:\n{\"sum\": %d, \"parity\": %q, \"nonce\": %q}", can.ExpectedSum, can.ExpectedParity, can.Nonce)
	if ok, r := antifraud.VerifyCanary(can, validOut); !ok {
		t.Fatalf("expected valid canary output to pass, got reason %q", r)
	}
	if ok, _ := antifraud.VerifyCanary(can, fmt.Sprintf(`{"sum": %d, "parity": %q, "nonce": "bad"}`, can.ExpectedSum, can.ExpectedParity)); ok {
		t.Fatal("expected wrong nonce to fail canary verification")
	}

	// 4. T01 claim deviation & T03 throughput anomaly
	if antifraud.CheckClaimDeviation(102, 100) {
		t.Fatal("expected within 2% tolerance to pass")
	}
	if !antifraud.CheckClaimDeviation(110, 100) {
		t.Fatal("expected >2% deviation to flag T01")
	}
	if sig := antifraud.CheckThroughputAnomaly(500, 2*time.Second, 50); sig != antifraud.SignalT03InflatedTPS {
		t.Fatalf("expected t03_inflated_tps, got %q", sig)
	}
	if sig := antifraud.CheckThroughputAnomaly(32, 20*time.Second, 50); sig != antifraud.SignalT03Stalled {
		t.Fatalf("expected t03_stalled_quality, got %q", sig)
	}
}

func TestForeignOwnerShadowSamplingA19AndQuarantineHolds(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var stores []store.Store
	ms, _ := store.NewMemoryStore("", func() time.Time { return now })
	stores = append(stores, ms)
	if addr := os.Getenv("REDIS_ADDR"); addr != "" {
		rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
		prefix := "test:af:" + uuid.NewString() + ":"
		rs := store.NewRedisStoreFromClient(rdb, prefix, false, func() time.Time { return now })
		t.Cleanup(func() {
			keys, _ := rdb.Keys(context.Background(), prefix+"*").Result()
			if len(keys) > 0 {
				_ = rdb.Del(context.Background(), keys...).Err()
			}
			_ = rdb.Close()
		})
		stores = append(stores, rs)
	}

	ctx := context.Background()
	for idx, st := range stores {
		authCfg, err := auth.NewConfigStrict("", "", "", true, true)
		if err != nil {
			t.Fatal(err)
		}
		cat := tokenizer.DefaultCatalog()
		bus := events.NewMemoryBus()
		hub := ws.NewHub(st, authCfg, cat, bus)
		rtr := router.New(st, hub)
		wsSrv := httptest.NewServer(http.HandlerFunc(hub.ServeNodeWS))
		defer wsSrv.Close()

		_ = st.WithLock(func(tx *store.Tx) error {
			tx.Accounts["user1"] = &store.Account{ID: "user1", Username: "user1", BalanceUpdatedAt: now}
			tx.Accounts["owner1"] = &store.Account{ID: "owner1", Username: "owner1", BalanceUpdatedAt: now}
			tx.Accounts["owner2"] = &store.Account{ID: "owner2", Username: "owner2", BalanceUpdatedAt: now}
			rank50 := 50
			tx.Nodes["n-o1"] = &store.NodeRecord{
				ID: "n-o1", OwnerAccountID: "owner1", Status: "online", Rank: &rank50, RankScore: 50, SecretVersion: 1,
				Models:          []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}},
				LastBenchmarkAt: &now,
				CreatedAt:       now,
			}
			tx.Nodes["n-o2"] = &store.NodeRecord{
				ID: "n-o2", OwnerAccountID: "owner2", Status: "online", Rank: &rank50, RankScore: 50, SecretVersion: 1,
				Models:          []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}},
				LastBenchmarkAt: &now,
				CreatedAt:       now,
			}
			return nil
		})
		dialTestWSNode(t, wsSrv, authCfg, "n-o1", []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, now)
		dialTestWSNode(t, wsSrv, authCfg, "n-o2", []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, now)

		if _, err := ledger.ExecDeposit(ctx, st, "dep-u1", "user1", "tx-u1", 5_000_000_000, now); err != nil {
			t.Fatal(err)
		}

		// 1. Foreign-owner shadow sampling funded strictly by A19 (user1 balance untouched!)
		sampler := antifraud.NewShadowSampler(1.0)
		so, err := sampler.Execute(ctx, st, rtr, cat[0], "req-sh-1", "n-o1", "owner1", "Here is a helpful stochastic explanation.", 100,
			func(_ context.Context, targetNodeID, _ string) (string, int, time.Duration, bool, error) {
				if targetNodeID != "n-o2" {
					t.Fatalf("expected foreign owner n-o2, got %s", targetNodeID)
				}
				return "Different wording via Tor latency.", 50, 12 * time.Second, true, nil
			})
		if err != nil || !so.Sampled || so.ForeignOwnerID != "owner2" || !so.Plausible || so.SuspiciousMismatch || so.PaidPiconero == 0 {
			t.Fatalf("store[%d] unexpected shadow outcome (must tolerate stochastic Tor variation): %+v err=%v", idx, so, err)
		}
		u1Bal, _ := ledger.GetBalance(ctx, st, "user1")
		if u1Bal.AvailablePiconero != "5000000000" {
			t.Fatalf("store[%d] shadow work must never charge user1, got %+v", idx, u1Bal)
		}
		if err := ledger.VerifyLedgerIntegrity(ctx, st); err != nil {
			t.Fatalf("store[%d] ledger integrity after shadow pay: %v", idx, err)
		}

		// 2. Quarantining owner1's node moves matured lots BACK to pending and cancels ONLY queued payouts
		lotTime := now.Add(-48 * time.Hour)
		if _, err := ledger.ExecReserve(ctx, st, "res-q", "user1", "", "req-q", "att1", 100_000, lotTime); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecSettle(ctx, st, "settle:req-q", "user1", "owner1", "", lotTime.Format("2006-01-02"), "req-q", "att1", 100_000, 50_000, 40_000, lotTime); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ExecMatureEarnings(ctx, st, "mat-q", "owner1", 40_000, lotTime.Add(25*time.Hour)); err != nil {
			t.Fatal(err)
		}
		_ = store.RecordEarningLot(ctx, st, &store.EarningLot{
			ID: "lot-1", SettlementID: "req-q", NodeID: "n-o1", OwnerAccountID: "owner1",
			AmountPiconero: 40_000, Status: "available", MaturesAt: lotTime.Add(24 * time.Hour), CreatedAt: lotTime,
		})

		sum, err := antifraud.QuarantineAndHoldNode(ctx, st, rtr, hub, bus, "n-o1", "op-1", "t01_claim_deviation", now)
		if err != nil {
			t.Fatalf("store[%d] QuarantineAndHoldNode: %v", idx, err)
		}
		if sum.MovedBackToPending != 40_000 {
			t.Fatalf("store[%d] expected 40000 moved back to pending, got %d", idx, sum.MovedBackToPending)
		}
		o1Bal, _ := ledger.GetBalance(ctx, st, "owner1")
		if o1Bal.EarningsAvailablePiconero != "0" || o1Bal.EarningsPendingPiconero != "40000" {
			t.Fatalf("store[%d] expected owner1 available=0 pending=40000 on hold, got %+v", idx, o1Bal)
		}
		var nRank int
		var nStatus string
		_ = st.WithReadLock(func(tx *store.Tx) error {
			nStatus = tx.Nodes["n-o1"].Status
			if tx.Nodes["n-o1"].Rank != nil {
				nRank = *tx.Nodes["n-o1"].Rank
			}
			return nil
		})
		if nStatus != "quarantined" || nRank != 0 {
			t.Fatalf("store[%d] expected quarantined/rank 0, got %s/%d", idx, nStatus, nRank)
		}

		// 3. Audited release of false-positive hold restores eligibility
		if err := antifraud.ReleaseNodeHold(ctx, st, bus, "n-o1", "op-2", "false_positive_confirmed", now); err != nil {
			t.Fatalf("store[%d] ReleaseNodeHold: %v", idx, err)
		}
		hold, _ := store.GetHold(ctx, st, "n-o1")
		if hold == nil || hold.Active {
			t.Fatalf("store[%d] expected hold inactive after release, got %+v", idx, hold)
		}
		if err := ledger.VerifyLedgerIntegrity(ctx, st); err != nil {
			t.Fatalf("store[%d] final integrity failed: %v", idx, err)
		}
	}
}

func TestHoldReleaseReMaturityAndSiblingLotRestoration(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	clk := now
	st, err := store.NewMemoryStore("", func() time.Time { return clk })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	bus := events.NoopBus{}

	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["owner1"] = &store.Account{
			ID:                      "owner1",
			Username:                "owner1",
			EarningsPendingPiconero: 30_000,
			PayoutReservedPiconero:  10_000,
			BalanceUpdatedAt:        now,
		}
		tx.CashHot = 40_000
		tx.Nodes["n-bad"] = &store.NodeRecord{ID: "n-bad", OwnerAccountID: "owner1", Status: "online"}
		tx.Nodes["n-good"] = &store.NodeRecord{ID: "n-good", OwnerAccountID: "owner1", Status: "online"}
		tx.Payouts = append(tx.Payouts, store.PayoutRecord{
			ID: "pay-1", AccountID: "owner1", AmountPiconero: 10_000, Status: "queued",
		})
		tx.Tombstones["payout:pay-1:reserve"] = &store.OperationTombstone{
			OperationID: "payout:pay-1:reserve", Kind: "payout_reserve", Success: true, Amount: 10_000, CreatedAt: now,
		}
		tx.EarningLots["lot-bad"] = &store.EarningLot{
			ID: "lot-bad", SettlementID: "s1", NodeID: "n-bad", OwnerAccountID: "owner1",
			AmountPiconero: 30_000, Status: "pending", MaturesAt: now.Add(-time.Hour), CreatedAt: now.Add(-25 * time.Hour),
		}
		tx.EarningLots["lot-good"] = &store.EarningLot{
			ID: "lot-good", SettlementID: "s2", NodeID: "n-good", OwnerAccountID: "owner1",
			AmountPiconero: 10_000, Status: "payout_reserved", PayoutID: "pay-1", MaturesAt: now.Add(-time.Hour), CreatedAt: now.Add(-25 * time.Hour),
		}
		return nil
	})

	// 1. First maturity moves lot-bad (30_000) to available under opID "mature-lot:lot-bad".
	worker.MaturePendingEarnings(st)
	bal, _ := ledger.GetBalance(ctx, st, "owner1")
	if bal.EarningsAvailablePiconero != "30000" || bal.EarningsPendingPiconero != "0" {
		t.Fatalf("expected 30000 available after first maturity, got %+v", bal)
	}

	// 2. Quarantining n-bad cancels pay-1 (restoring sibling lot-good to available!) and reverses lot-bad to held.
	if _, err := antifraud.QuarantineAndHoldNode(ctx, st, nil, nil, bus, "n-bad", "op-1", "fraud", now); err != nil {
		t.Fatal(err)
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if got := tx.EarningLots["lot-good"].Status; got != "available" {
			t.Fatalf("sibling node lot-good must be restored to available on batch cancel, got %q", got)
		}
		if got := tx.EarningLots["lot-bad"].Status; got != "held" {
			t.Fatalf("expected lot-bad status held, got %q", got)
		}
		return nil
	})

	// 3. Release hold and run MaturePendingEarnings: HoldGeneration increment must avoid tombstone collision and re-mature lot-bad.
	if err := antifraud.ReleaseNodeHold(ctx, st, bus, "n-bad", "op-2", "false_positive", now); err != nil {
		t.Fatal(err)
	}
	worker.MaturePendingEarnings(st)
	balAfter, _ := ledger.GetBalance(ctx, st, "owner1")
	if balAfter.EarningsPendingPiconero != "0" || balAfter.EarningsAvailablePiconero != "40000" {
		t.Fatalf("expected released lot-bad to re-mature cleanly (avail=40000, pending=0), got %+v", balAfter)
	}
}

func TestCanarySchedulerBudgetAndQuarantineOnFailure(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	st, err := store.NewMemoryStore("", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	bus := events.NoopBus{}
	model := tokenizer.DefaultCatalog()[0]
	rank := 50
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["owner1"] = &store.Account{ID: "owner1", Username: "owner1", CreatedAt: now}
		tx.Nodes["n-good"] = &store.NodeRecord{
			ID:              "n-good",
			OwnerAccountID:  "owner1",
			Status:          "online",
			Rank:            &rank,
			LastBenchmarkAt: &now,
			Models:          []types.NodeModel{{ModelID: model.ID, State: "loaded", MaxSlots: 1}},
		}
		tx.Nodes["n-bad"] = &store.NodeRecord{
			ID:              "n-bad",
			OwnerAccountID:  "owner1",
			Status:          "online",
			Rank:            &rank,
			LastBenchmarkAt: &now,
			Models:          []types.NodeModel{{ModelID: model.ID, State: "loaded", MaxSlots: 1}},
		}
		return nil
	})

	metrics := &observability.Metrics{}
	// 1. Valid canary response keeps node online and does not increment failures.
	goodSched := antifraud.NewCanaryScheduler(st, nil, nil, bus, metrics, []types.Model{model}, func(_ context.Context, _ string, _ string, _ types.Model, prompt string) (string, int, error) {
		var a, b, c int64
		var nonce string
		_, _ = fmt.Sscanf(prompt, "Compute (%d * %d) + %d. Reply with strictly valid JSON matching {\"sum\": <integer>, \"parity\": \"even\"|\"odd\", \"nonce\": %q}.", &a, &b, &c, &nonce)
		sum := (a * b) + c
		parity := "odd"
		if sum%2 == 0 {
			parity = "even"
		}
		return fmt.Sprintf(`{"sum": %d, "parity": %q, "nonce": %q}`, sum, parity, nonce), 12, nil
	})
	passed, skipped, err := goodSched.CheckNode(ctx, "n-good", model)
	if err != nil || skipped || !passed {
		t.Fatalf("expected valid canary pass, got passed=%v skipped=%v err=%v", passed, skipped, err)
	}
	if metrics.CanaryFailuresTotal.Load() != 0 {
		t.Fatalf("expected 0 canary failures, got %d", metrics.CanaryFailuresTotal.Load())
	}

	// 2. Invalid canary response increments CanaryFailuresTotal and quarantines node (T02).
	badSched := antifraud.NewCanaryScheduler(st, nil, nil, bus, metrics, []types.Model{model}, func(_ context.Context, _ string, _ string, _ types.Model, _ string) (string, int, error) {
		return `{"sum": 0, "parity": "even", "nonce": "wrong"}`, 8, nil
	})
	passed, skipped, err = badSched.CheckNode(ctx, "n-bad", model)
	if err != nil || skipped || passed {
		t.Fatalf("expected invalid canary failure, got passed=%v skipped=%v err=%v", passed, skipped, err)
	}
	if metrics.CanaryFailuresTotal.Load() != 1 {
		t.Fatalf("expected 1 canary failure metric, got %d", metrics.CanaryFailuresTotal.Load())
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		rec := tx.Nodes["n-bad"]
		if rec.Status != "quarantined" || rec.Rank == nil || *rec.Rank != 0 {
			t.Fatalf("expected n-bad quarantined with rank=0, got status=%s rank=%v", rec.Status, rec.Rank)
		}
		return nil
	})

	// 3. Exhausted A19 budget skips dispatch cleanly without calling runner.
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.VerificationExpense = antifraud.DefaultSeedBudget + 100
		return nil
	})
	runnerCalled := false
	exhaustedSched := antifraud.NewCanaryScheduler(st, nil, nil, bus, metrics, []types.Model{model}, func(_ context.Context, _ string, _ string, _ types.Model, _ string) (string, int, error) {
		runnerCalled = true
		return "", 0, nil
	})
	passed, skipped, err = exhaustedSched.CheckNode(ctx, "n-good", model)
	if err != nil || !skipped || passed || runnerCalled {
		t.Fatalf("expected skipped when A19 budget exhausted, got passed=%v skipped=%v runnerCalled=%v err=%v", passed, skipped, runnerCalled, err)
	}
}

func TestP16CanaryStrictTargetNoPayOnFailAndIntegerBudget(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()
	cat := tokenizer.DefaultCatalog()
	bus := events.NewMemoryBus()
	authCfg, err := auth.NewConfigStrict("", "", "", true, true)
	if err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub(st, authCfg, cat, bus)
	rtr := router.New(st, hub)
	wsSrv := httptest.NewServer(http.HandlerFunc(hub.ServeNodeWS))
	defer wsSrv.Close()

	rankHi, rankLow := 95, 20
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", BalanceUpdatedAt: now}
		tx.Accounts["o2"] = &store.Account{ID: "o2", Username: "o2", BalanceUpdatedAt: now}
		tx.Nodes["n-high"] = &store.NodeRecord{
			ID: "n-high", OwnerAccountID: "o1", Status: "online", Rank: &rankHi, RankScore: 95, SecretVersion: 1,
			LastBenchmarkAt: &now, LastSeenAt: &now,
			Models: []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}},
		}
		tx.Nodes["n-target"] = &store.NodeRecord{
			ID: "n-target", OwnerAccountID: "o2", Status: "online", Rank: &rankLow, RankScore: 20, SecretVersion: 1,
			LastBenchmarkAt: &now, LastSeenAt: &now,
			Models: []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}},
		}
		tx.PlatformEquity = 100_000_000_000
		return nil
	})
	dialTestWSNode(t, wsSrv, authCfg, "n-high", []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, now)
	dialTestWSNode(t, wsSrv, authCfg, "n-target", []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, now)

	// 1. Failed canary on lower-ranked n-target MUST target n-target (not n-high) and MUST NOT pay ExecPayShadow (LOG-H8).
	var seenTargets []string
	sched := antifraud.NewCanaryScheduler(st, rtr, hub, bus, &observability.Metrics{}, cat, func(_ context.Context, targetNodeID, _ string, _ types.Model, _ string) (string, int, error) {
		seenTargets = append(seenTargets, targetNodeID)
		return `{"sum": 1, "parity": "odd", "nonce": "bad"}`, 10, nil
	})
	passed, skipped, err := sched.CheckNode(ctx, "n-target", cat[0])
	if err != nil || skipped || passed {
		t.Fatalf("expected failed canary, got passed=%v skipped=%v err=%v", passed, skipped, err)
	}
	if len(seenTargets) != 1 || seenTargets[0] != "n-target" {
		t.Fatalf("expected canary strictly routed to n-target, got %v", seenTargets)
	}
	pb, _ := ledger.GetPlatformBalances(ctx, st)
	if pb.VerificationExpense != 0 {
		t.Fatalf("failed canary must NOT receive ExecPayShadow payment, got verification_expense=%d", pb.VerificationExpense)
	}
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if len(tx.EarningLots) != 0 || tx.Nodes["n-target"].Status != "quarantined" || tx.Nodes["n-high"].Status != "online" {
			t.Fatalf("unexpected node/lot state: lots=%d n-target=%s n-high=%s", len(tx.EarningLots), tx.Nodes["n-target"].Status, tx.Nodes["n-high"].Status)
		}
		return nil
	})

	// 2. Integer budget math preserves 1-piconero accuracy above 2^53 (LOG-M3).
	stBig, _ := store.NewMemoryStore("", func() time.Time { return now })
	_ = stBig.WithLock(func(tx *store.Tx) error {
		tx.PlatformEquity = 8_999_999_999_999_999_980
		return nil
	})
	rem, err := antifraud.RemainingVerificationBudget(ctx, stBig, antifraud.DefaultSeedBudget)
	if err != nil {
		t.Fatal(err)
	}
	wantRem := antifraud.DefaultSeedBudget + types.Money(8_999_999_999_999_999_980/20)
	if rem != wantRem {
		t.Fatalf("expected exact integer budget %d, got %d", wantRem, rem)
	}
}

func TestMeshH1BenchmarkOutputCoherence(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", CreatedAt: now}
		tx.Nodes["n1"] = &store.NodeRecord{
			ID: "n1", OwnerAccountID: "o1", Status: "online", CreatedAt: now,
			Models: []types.NodeModel{{ModelID: "m1", State: "loaded", MaxSlots: 2}},
		}
		return nil
	})
	bt := antifraud.NewBenchmarkTracker(st, events.NewMemoryBus())
	ch := antifraud.NewChallenge("n1", "m1", "v1", 1, []string{"l1"})
	ctx := context.Background()

	// Coherent sequence passes.
	resOK, err := bt.RecordResultWithOutputs(ctx, ch, 1, 64, 2*time.Second, 200*time.Millisecond, 10_000_000_000, 2_500_000_000, []string{"1 2 3 4 5 6 7 8 9 10 11 12"})
	if err != nil || !resOK.Passed {
		t.Fatalf("expected coherent sequence to pass: %+v err=%v", resOK, err)
	}
	// Degenerate repetition fails.
	resDeg, err := bt.RecordResultWithOutputs(ctx, ch, 1, 64, 2*time.Second, 200*time.Millisecond, 10_000_000_000, 2_500_000_000, []string{strings.Repeat("a", 40)})
	if err != nil || resDeg.Passed || resDeg.FailureReason != "degenerate_output_repetition" {
		t.Fatalf("expected degenerate_output_repetition, got %+v err=%v", resDeg, err)
	}
	// Constant numeric loop fails.
	resNum, err := bt.RecordResultWithOutputs(ctx, ch, 1, 64, 2*time.Second, 200*time.Millisecond, 10_000_000_000, 2_500_000_000, []string{"1 1 1 1 1 1 1 1 1 1 1 1"})
	if err != nil || resNum.Passed || resNum.FailureReason != "incoherent_numeric_sequence" {
		t.Fatalf("expected incoherent_numeric_sequence, got %+v err=%v", resNum, err)
	}
}

func TestMeshH2RepeatQuarantineHoldsNewLots(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()
	bus := events.NoopBus{}

	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", EarningsAvailablePiconero: 100_000, BalanceUpdatedAt: now}
		tx.CashHot = 100_000
		tx.Nodes["n1"] = &store.NodeRecord{ID: "n1", OwnerAccountID: "o1", Status: "online", CreatedAt: now}
		tx.EarningLots["lot-1"] = &store.EarningLot{
			ID: "lot-1", SettlementID: "s1", NodeID: "n1", OwnerAccountID: "o1",
			AmountPiconero: 40_000, Status: "available", MaturesAt: now.Add(-time.Hour), CreatedAt: now.Add(-25 * time.Hour),
		}
		return nil
	})

	sum1, err := antifraud.QuarantineAndHoldNode(ctx, st, nil, nil, bus, "n1", "op-1", "reason-1", now)
	if err != nil || sum1.MovedBackToPending != 40_000 {
		t.Fatalf("first quarantine failed: sum=%+v err=%v", sum1, err)
	}

	// Second lot becomes available while the hold is still active; repeat quarantine MUST hold it too.
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.EarningLots["lot-2"] = &store.EarningLot{
			ID: "lot-2", SettlementID: "s2", NodeID: "n1", OwnerAccountID: "o1",
			AmountPiconero: 60_000, Status: "available", MaturesAt: now.Add(-time.Minute), CreatedAt: now.Add(-24 * time.Hour),
		}
		return nil
	})

	sum2, err := antifraud.QuarantineAndHoldNode(ctx, st, nil, nil, bus, "n1", "op-1", "reason-2", now.Add(time.Minute))
	if err != nil || sum2.MovedBackToPending != 60_000 {
		t.Fatalf("repeat quarantine must hold new lot-2 (60000), got sum=%+v err=%v", sum2, err)
	}
	bal, _ := ledger.GetBalance(ctx, st, "o1")
	if bal.EarningsAvailablePiconero != "0" || bal.EarningsPendingPiconero != "100000" {
		t.Fatalf("expected available=0 pending=100000 after repeat quarantine, got %+v", bal)
	}
}

func TestMeshH4ShadowOutputValidationAndPlausibility(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()
	authCfg, err := auth.NewConfigStrict("", "", "", true, true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	bus := events.NewMemoryBus()
	hub := ws.NewHub(st, authCfg, cat, bus)
	rtr := router.New(st, hub)
	wsSrv := httptest.NewServer(http.HandlerFunc(hub.ServeNodeWS))
	defer wsSrv.Close()

	rank := 50
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", BalanceUpdatedAt: now}
		tx.Accounts["o2"] = &store.Account{ID: "o2", Username: "o2", BalanceUpdatedAt: now}
		tx.Nodes["n1"] = &store.NodeRecord{
			ID: "n1", OwnerAccountID: "o1", Status: "online", Rank: &rank, RankScore: 50, SecretVersion: 1,
			Models: []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, LastBenchmarkAt: &now, CreatedAt: now,
		}
		tx.Nodes["n2"] = &store.NodeRecord{
			ID: "n2", OwnerAccountID: "o2", Status: "online", Rank: &rank, RankScore: 50, SecretVersion: 1,
			Models: []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, LastBenchmarkAt: &now, CreatedAt: now,
		}
		return nil
	})
	dialTestWSNode(t, wsSrv, authCfg, "n1", []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, now)
	dialTestWSNode(t, wsSrv, authCfg, "n2", []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, now)

	// Degenerate/empty/invalid UTF-8 shadow outputs MUST NOT trigger payment.
	sampler := antifraud.NewShadowSampler(1.0)
	for _, tc := range []struct {
		name string
		out  string
	}{
		{"empty", "   "},
		{"invalid_utf8", string([]byte{0xff, 0xfe, 'a'})},
		{"char_repeat", strings.Repeat("z", 40)},
		{"word_repeat", strings.Repeat("ok ", 12)},
	} {
		so, err := sampler.Execute(ctx, st, rtr, cat[0], "req-bad-"+tc.name, "n1", "o1", "Valid primary response text.", 50,
			func(_ context.Context, _, _ string) (string, int, time.Duration, bool, error) {
				return tc.out, 20, time.Second, false, nil
			})
		if err != nil {
			t.Fatalf("%s: unexpected err=%v", tc.name, err)
		}
		if so.PaidPiconero != 0 || !strings.HasPrefix(so.ShortfallReason, "invalid_shadow_output:") {
			t.Fatalf("%s: expected unpaid invalid_shadow_output, got %+v", tc.name, so)
		}
	}

	// Strengthened ComparePlausibility checks.
	if plaus, susp := antifraud.ComparePlausibility("tiny", strings.Repeat("coherent substantive sentence ", 8), time.Second, false); plaus || !susp {
		t.Fatalf("expected extreme truncation flagged, got plaus=%v susp=%v", plaus, susp)
	}
	longA := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron pi rho sigma tau upsilon phi chi psi omega"
	longB := "one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen twenty twentyone twentytwo twentythree twentyfour"
	if plaus, susp := antifraud.ComparePlausibility(longA, longB, time.Second, false); plaus || !susp {
		t.Fatalf("expected zero token/bigram overlap on long outputs flagged, got plaus=%v susp=%v", plaus, susp)
	}
}

func TestMeshH3PartialHoldClampsAndRollsBackExcessLots(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()
	bus := events.NoopBus{}

	// Owner has only 50_000 earnings_available, while two lots sum to 90_000 (lot-a=40_000, lot-b=50_000).
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", EarningsAvailablePiconero: 50_000, BalanceUpdatedAt: now}
		tx.CashHot = 50_000
		tx.Nodes["n1"] = &store.NodeRecord{ID: "n1", OwnerAccountID: "o1", Status: "online", CreatedAt: now}
		tx.EarningLots["lot-a"] = &store.EarningLot{
			ID: "lot-a", SettlementID: "s1", NodeID: "n1", OwnerAccountID: "o1",
			AmountPiconero: 40_000, Status: "available", MaturesAt: now.Add(-time.Hour), CreatedAt: now.Add(-25 * time.Hour),
		}
		tx.EarningLots["lot-b"] = &store.EarningLot{
			ID: "lot-b", SettlementID: "s2", NodeID: "n1", OwnerAccountID: "o1",
			AmountPiconero: 50_000, Status: "available", MaturesAt: now.Add(-time.Hour), CreatedAt: now.Add(-25 * time.Hour),
		}
		return nil
	})

	sum, err := antifraud.QuarantineAndHoldNode(ctx, st, nil, nil, bus, "n1", "op-1", "partial-hold", now)
	if err != nil {
		t.Fatalf("QuarantineAndHoldNode: %v", err)
	}
	if sum.MovedBackToPending != 40_000 {
		t.Fatalf("expected whole-lot clamp to 40000, got %d", sum.MovedBackToPending)
	}
	bal, _ := ledger.GetBalance(ctx, st, "o1")
	if bal.EarningsAvailablePiconero != "10000" || bal.EarningsPendingPiconero != "40000" {
		t.Fatalf("expected available=10000 pending=40000, got %+v", bal)
	}
	// lot-b (does not fit in remaining 10000) stays available; lot-a (40000 <= 50000) is held.
	_ = st.WithReadLock(func(tx *store.Tx) error {
		if tx.EarningLots["lot-a"].Status != "held" {
			t.Fatalf("expected lot-a held, got %q", tx.EarningLots["lot-a"].Status)
		}
		if tx.EarningLots["lot-b"].Status != "available" {
			t.Fatalf("expected excess lot-b available, got %q", tx.EarningLots["lot-b"].Status)
		}
		return nil
	})
}

func TestMeshH5ShadowAtomicBudgetEnforcement(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st, _ := store.NewMemoryStore("", func() time.Time { return now })
	ctx := context.Background()
	authCfg, err := auth.NewConfigStrict("", "", "", true, true)
	if err != nil {
		t.Fatal(err)
	}
	cat := tokenizer.DefaultCatalog()
	bus := events.NewMemoryBus()
	hub := ws.NewHub(st, authCfg, cat, bus)
	rtr := router.New(st, hub)
	wsSrv := httptest.NewServer(http.HandlerFunc(hub.ServeNodeWS))
	defer wsSrv.Close()

	rank := 50
	_ = st.WithLock(func(tx *store.Tx) error {
		tx.Accounts["o1"] = &store.Account{ID: "o1", Username: "o1", BalanceUpdatedAt: now}
		tx.Accounts["o2"] = &store.Account{ID: "o2", Username: "o2", BalanceUpdatedAt: now}
		tx.Nodes["n1"] = &store.NodeRecord{
			ID: "n1", OwnerAccountID: "o1", Status: "online", Rank: &rank, RankScore: 50, SecretVersion: 1,
			Models: []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, LastBenchmarkAt: &now, CreatedAt: now,
		}
		tx.Nodes["n2"] = &store.NodeRecord{
			ID: "n2", OwnerAccountID: "o2", Status: "online", Rank: &rank, RankScore: 50, SecretVersion: 1,
			Models: []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, LastBenchmarkAt: &now, CreatedAt: now,
		}
		// Seed budget almost exhausted so ExecPayShadowWithBudget rejects atomically.
		tx.VerificationExpense = antifraud.DefaultSeedBudget
		return nil
	})
	dialTestWSNode(t, wsSrv, authCfg, "n1", []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, now)
	dialTestWSNode(t, wsSrv, authCfg, "n2", []types.NodeModel{{ModelID: cat[0].ID, State: "loaded", MaxSlots: 2}}, now)

	sampler := antifraud.NewShadowSampler(1.0)
	so, err := sampler.Execute(ctx, st, rtr, cat[0], "req-budget-1", "n1", "o1", "Valid primary response text.", 50,
		func(_ context.Context, _, _ string) (string, int, time.Duration, bool, error) {
			return "Valid shadow response text.", 20, time.Second, false, nil
		})
	if err != nil {
		t.Fatalf("unexpected err=%v", err)
	}
	if so.PaidPiconero != 0 || so.ShortfallReason != "budget_exhausted" || sampler.ShortfallBudget.Load() != 1 {
		t.Fatalf("expected atomic budget_exhausted shortfall, got outcome=%+v shortfall=%d", so, sampler.ShortfallBudget.Load())
	}
}
