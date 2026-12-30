package worker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/observability"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/wallet"
)

const (
	DefaultWorkerInterval    = 15 * time.Second
	DefaultReconcileInterval = 5 * time.Minute
	DepositOverlapBlocks     = uint64(60)
	DepositFullRecheckPeriod = 24 * time.Hour
)

var subaddrAllocMu sync.Mutex

type Config struct {
	TxMetadataKey         []byte
	TxMetadataKeyID       string
	Reconcile             ReconcileConfig
	BypassBatchWindow     bool
	StrictC8              bool
	AfterPrepareHook      func(payoutID string) error
	AfterPartialRelayHook func(payoutID string, relayedIdx int) error
	ReconcileInterval     time.Duration
	Metrics               *observability.Metrics
	Lease                 LeaseVerifier
}

func verifyPaymentsLease(ctx context.Context, lease LeaseVerifier) error {
	if lease == nil {
		return nil
	}
	return lease.Verify(ctx)
}

// AllocateDepositSubaddresses serializes C8 idempotent subaddress allocation for accounts without a DepositAddress.
// It labels each subaddress with the opaque accountID, verifies wallet `store` persistence, and recovers by label on timeout.
func AllocateDepositSubaddresses(ctx context.Context, st store.Store, wal wallet.Wallet) (int, error) {
	if wal == nil {
		return 0, errors.New("wallet unavailable")
	}
	subaddrAllocMu.Lock()
	defer subaddrAllocMu.Unlock()

	var pendingIDs []string
	usedAddrs := make(map[string]string)
	if err := st.WithReadLock(func(tx *store.Tx) error {
		for accID, acc := range tx.Accounts {
			if acc == nil {
				continue
			}
			if acc.DepositAddress == "" {
				pendingIDs = append(pendingIDs, accID)
			} else {
				usedAddrs[acc.DepositAddress] = accID
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if len(pendingIDs) == 0 {
		return 0, nil
	}
	sort.Strings(pendingIDs)

	rpc, isRPC := wal.(wallet.RPCClient)
	var byLabel map[string]wallet.SubaddressEntry
	if isRPC {
		addrs, err := rpc.GetAddress(ctx)
		if err != nil {
			return 0, fmt.Errorf("monero get_address: %w", err)
		}
		byLabel = indexSubaddressesByLabel(addrs)
	}

	allocated := 0
	for _, accID := range pendingIDs {
		if err := ctx.Err(); err != nil {
			return allocated, err
		}

		var addr string
		if isRPC {
			if existing, ok := byLabel[accID]; ok {
				if err := rpc.StoreWallet(ctx); err != nil {
					return allocated, fmt.Errorf("store wallet for recovered subaddress %s: %w", accID, err)
				}
				addr = existing.Address
			}
		}
		if addr == "" {
			a, cErr := wal.CreateSubaddress(accID)
			if cErr != nil {
				if isRPC {
					if addrs, gErr := rpc.GetAddress(ctx); gErr == nil {
						recMap := indexSubaddressesByLabel(addrs)
						if recovered, ok := recMap[accID]; ok {
							if sErr := rpc.StoreWallet(ctx); sErr != nil {
								return allocated, fmt.Errorf("store wallet after subaddress recovery %s: %w", accID, sErr)
							}
							addr = recovered.Address
						}
					}
				}
				if addr == "" {
					return allocated, fmt.Errorf("allocate subaddress for %s: %w", accID, cErr)
				}
			} else {
				addr = a
			}
		}
		if addr == "" {
			return allocated, fmt.Errorf("allocate subaddress for %s: empty address", accID)
		}
		if owner, taken := usedAddrs[addr]; taken && owner != accID {
			return allocated, fmt.Errorf("refusing duplicate subaddress assignment for %s (already owned by %s)", accID, owner)
		}

		assigned := false
		if err := st.WithLock(func(tx *store.Tx) error {
			acc := tx.Accounts[accID]
			if acc == nil || acc.DepositAddress != "" {
				return nil
			}
			for otherID, other := range tx.Accounts {
				if otherID != accID && other != nil && other.DepositAddress == addr {
					return fmt.Errorf("%w: subaddress already assigned to %s", store.ErrConflict, otherID)
				}
			}
			tCopy := st.Now().UTC()
			acc.DepositAddress = addr
			acc.DepositAddrCreatedAt = &tCopy
			store.EmitEventLocked(tx, accID, "billing", accID)
			assigned = true
			return nil
		}); err != nil {
			return allocated, err
		}
		usedAddrs[addr] = accID
		if byLabel != nil {
			if _, exists := byLabel[accID]; !exists {
				byLabel[accID] = wallet.SubaddressEntry{Address: addr, Label: accID}
			}
		}
		if assigned {
			allocated++
		}
	}
	return allocated, nil
}

func indexSubaddressesByLabel(addrs []wallet.SubaddressEntry) map[string]wallet.SubaddressEntry {
	byLabel := make(map[string]wallet.SubaddressEntry)
	for _, a := range addrs {
		if a.Label == "" || a.Address == "" {
			continue
		}
		if prev, exists := byLabel[a.Label]; !exists || a.AddressIndex < prev.AddressIndex {
			byLabel[a.Label] = a
		}
	}
	return byLabel
}

// Run executes periodic background tasks: subaddress allocation, earnings maturity, deposit scanning, payouts, and reconciliation.
func Run(ctx context.Context, st store.Store, wal wallet.Wallet, interval time.Duration) {
	RunWithConfig(ctx, st, wal, interval, Config{
		BypassBatchWindow: true,
		ReconcileInterval: DefaultReconcileInterval,
	})
}

func RunWithConfig(ctx context.Context, st store.Store, wal wallet.Wallet, interval time.Duration, cfg Config) {
	if interval <= 0 {
		interval = DefaultWorkerInterval
	}
	reconcileInterval := cfg.ReconcileInterval
	if reconcileInterval <= 0 {
		reconcileInterval = DefaultReconcileInterval
	}
	if wal != nil {
		if _, err := AllocateDepositSubaddresses(ctx, st, wal); err != nil {
			log.Printf("startup deposit subaddress allocation error: %v", err)
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var lastReconcile time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			MaturePendingEarnings(st)
			if wal != nil {
				if _, err := AllocateDepositSubaddresses(ctx, st, wal); err != nil {
					log.Printf("deposit subaddress allocation error: %v", err)
				}
			}
			if rpc, ok := wal.(wallet.RPCClient); ok {
				if err := ScanMoneroDepositsWithConfig(ctx, st, rpc, cfg); err != nil {
					log.Printf("monero deposit scan error: %v", err)
				}
				now := st.Now()
				if cfg.StrictC8 && (lastReconcile.IsZero() || now.Sub(lastReconcile) >= reconcileInterval) {
					if ctrl, cErr := store.GetControl(ctx, st, "payouts"); cErr == nil && !store.IsControlClosed(ctrl) {
						if rErr := resumePreparedPayouts(ctx, st, rpc, cfg, now.UTC()); rErr != nil {
							log.Printf("pre-reconcile resumePreparedPayouts error: %v", rErr)
						}
					}
					rep, recErr := ReconcileWalletAndLedger(ctx, st, rpc, cfg.Reconcile)
					if recErr != nil {
						log.Printf("reconciliation failed (control:payouts closed): %v", recErr)
					}
					if cfg.Metrics != nil && rep != nil {
						cfg.Metrics.ReconciliationDiffPiconero.Store(rep.DiffPiconero)
					}
					lastReconcile = now
				}
				if err := ProcessPayoutsWithConfig(ctx, st, rpc, cfg); err != nil {
					log.Printf("payout cycle notice: %v", err)
					if cfg.Metrics != nil {
						cfg.Metrics.UncertainWritesTotal.Add(1)
					}
				}
				if cfg.Metrics != nil {
					cfg.Metrics.RefreshFromStore(ctx, st)
				}
			}
		}
	}
}

// IsInBatchWindow checks the 6-hour UTC payout batch cadence (00:00, 06:00, 12:00, 18:00 UTC),
// returning true during the hour of the scheduled boundary and the deterministic slot key.
func BatchSlotUTC(t time.Time) (slot string, active bool) {
	utc := t.UTC()
	alignedHour := (utc.Hour() / 6) * 6
	slot = fmt.Sprintf("%sT%02d", utc.Format("2006-01-02"), alignedHour)
	return slot, utc.Hour()%6 == 0
}

func ProcessPayouts(ctx context.Context, st store.Store, rpc *wallet.MoneroRPCWallet) {
	_ = ProcessPayoutsWithConfig(ctx, st, rpc, Config{
		BypassBatchWindow: true,
		StrictC8:          false,
	})
}

func ProcessPayoutsWithConfig(ctx context.Context, st store.Store, rpc wallet.RPCClient, cfg Config) error {
	ctrl, err := store.GetControl(ctx, st, "payouts")
	if err != nil {
		return err
	}
	if store.IsControlClosed(ctrl) {
		return fmt.Errorf("%w: %s", ErrPayoutsCircuitClosed, ctrl)
	}

	now := st.Now().UTC()
	reqConfsInt := rpc.ConfirmationsRequired()
	if reqConfsInt < 0 {
		reqConfsInt = 0
	}
	reqConfs := uint64(reqConfsInt)

	// 1. Advance broadcast payouts to confirmed once all constituent txs hit 10 confirmations.
	if err := advanceBroadcastPayouts(ctx, st, rpc, reqConfs, now, cfg.StrictC8); err != nil {
		log.Printf("advanceBroadcastPayouts: %v", err)
	}

	// 2. Resume previously prepared batches without ever regenerating tx_metadata (C8).
	if err := resumePreparedPayouts(ctx, st, rpc, cfg, now); err != nil {
		return err
	}

	// Re-check circuit after resuming.
	ctrl, err = store.GetControl(ctx, st, "payouts")
	if err != nil {
		return err
	}
	if store.IsControlClosed(ctrl) {
		return fmt.Errorf("%w: %s", ErrPayoutsCircuitClosed, ctrl)
	}

	slot, inWindow := BatchSlotUTC(now)
	if !cfg.BypassBatchWindow && !inWindow {
		return nil
	}

	if cfg.StrictC8 && len(cfg.TxMetadataKey) != 32 {
		return ErrMissingMetadataEncryption
	}

	minPayout := rpc.MinimumPayoutPiconero()

	type eligibleAcc struct {
		accountID string
		address   string
	}
	var eligible []eligibleAcc
	var queuedPayouts []store.PayoutRecord
	var accountNodeIDs = map[string][]string{}
	var hasOpenPayout = map[string]bool{}
	var frozenAccs = map[string]bool{}

	if err := st.WithReadLock(func(tx *store.Tx) error {
		for _, p := range tx.Payouts {
			if p.Status == "queued" || p.Status == "prepared" || p.Status == "unknown" {
				hasOpenPayout[p.AccountID] = true
			}
			if p.Status == "queued" {
				queuedPayouts = append(queuedPayouts, p)
			}
		}
		for _, n := range tx.Nodes {
			accountNodeIDs[n.OwnerAccountID] = append(accountNodeIDs[n.OwnerAccountID], n.ID)
		}
		for accID, acc := range tx.Accounts {
			if acc.Frozen {
				frozenAccs[accID] = true
			}
			if acc.Frozen || hasOpenPayout[accID] {
				continue
			}
			if acc.PayoutAddress == nil || *acc.PayoutAddress == "" {
				continue
			}
			if acc.PayoutEligibleAfter != nil && now.Before(*acc.PayoutEligibleAfter) {
				continue
			}
			if cfg.StrictC8 && !rpc.ValidateAddress(*acc.PayoutAddress) {
				continue
			}
			eligible = append(eligible, eligibleAcc{
				accountID: accID,
				address:   *acc.PayoutAddress,
			})
		}
		return nil
	}); err != nil {
		return fmt.Errorf("process payouts load state: %w", err)
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].accountID < eligible[j].accountID })

	var cands []batchCand
	var totalBatchAmount types.Money

	// Resume any previously queued (un-prepared) payouts first, or cancel if now frozen/held.
	for _, qp := range queuedPayouts {
		reserveOpID := "payout:" + qp.ID + ":reserve"
		held := frozenAccs[qp.AccountID]
		holdReadErr := false
		for _, nid := range accountNodeIDs[qp.AccountID] {
			h, hErr := store.GetHold(ctx, st, nid)
			if hErr != nil {
				log.Printf("worker: GetHold(%s) failed for queued payout %s: %v (skipping cycle)", nid, qp.ID, hErr)
				holdReadErr = true
				break
			}
			if h != nil && h.Active {
				held = true
				break
			}
		}
		if holdReadErr {
			continue
		}
		if held {
			reserved, opErr := store.HasOperation(ctx, st, reserveOpID)
			if opErr != nil {
				return opErr
			}
			if reserved {
				if _, err := ledger.ExecCancelPayoutReserve(ctx, st, "payout:"+qp.ID+":cancel-held", qp.AccountID, qp.ID, qp.AmountPiconero, now); err != nil {
					if errors.Is(err, store.ErrStorageDurability) {
						return err
					}
					continue
				}
			}
			_ = st.WithLock(func(tx *store.Tx) error {
				for i := range tx.Payouts {
					if tx.Payouts[i].ID == qp.ID && tx.Payouts[i].Status == "queued" {
						tx.Payouts[i].Status = "cancelled"
						tx.Payouts[i].UpdatedAt = now
					}
				}
				for _, lot := range tx.EarningLots {
					if lot.OwnerAccountID == qp.AccountID && lot.Status == "payout_reserved" && lot.PayoutID == qp.ID {
						lot.Status = "available"
						lot.PayoutID = ""
					}
				}
				return nil
			})
			continue
		}
		addr := ""
		if len(qp.Destinations) > 0 {
			addr = qp.Destinations[0].Address
		}
		if addr == "" || qp.AmountPiconero <= 0 {
			continue
		}
		// Idempotently ensure the queued payout is reserved in the ledger before adding to cands (GOL-C1).
		if _, err := ledger.ExecReservePayout(ctx, st, reserveOpID, qp.AccountID, qp.ID, qp.AmountPiconero, now); err != nil {
			if errors.Is(err, store.ErrStorageDurability) {
				return err
			}
			_ = st.WithLock(func(tx *store.Tx) error {
				for i := range tx.Payouts {
					if tx.Payouts[i].ID == qp.ID && tx.Payouts[i].Status == "queued" {
						tx.Payouts[i].Status = "cancelled"
						tx.Payouts[i].UpdatedAt = now
					}
				}
				for _, lot := range tx.EarningLots {
					if lot.OwnerAccountID == qp.AccountID && lot.Status == "payout_reserved" && lot.PayoutID == qp.ID {
						lot.Status = "available"
						lot.PayoutID = ""
					}
				}
				return nil
			})
			continue
		}
		nextTotal, sumErr := addMoneyChecked(totalBatchAmount, qp.AmountPiconero)
		if sumErr != nil {
			return sumErr
		}
		totalBatchAmount = nextTotal
		cands = append(cands, batchCand{
			accountID: qp.AccountID,
			address:   addr,
			amount:    qp.AmountPiconero,
			payoutID:  qp.ID,
		})
	}

	type plannedPayout struct {
		accountID string
		address   string
		amount    types.Money
	}
	var planned []plannedPayout
	plannedTotal := totalBatchAmount

	for _, e := range eligible {
		// Verify zero active antifraud holds across any node owned by this operator (C8/B9).
		// Fail closed on GetHold read errors (PAY-H1).
		held := false
		for _, nid := range accountNodeIDs[e.accountID] {
			h, hErr := store.GetHold(ctx, st, nid)
			if hErr != nil {
				log.Printf("worker: GetHold(%s) failed for account %s: %v (skipping payout)", nid, e.accountID, hErr)
				held = true
				break
			}
			if h != nil && h.Active {
				held = true
				break
			}
		}
		if held {
			continue
		}

		// Wallet-level RPC address validation in strict mode (C8).
		if cfg.StrictC8 {
			valid, integrated, _, _, vErr := rpc.ValidateAddressRPC(ctx, e.address)
			if vErr != nil || !valid || integrated {
				continue
			}
		}

		bal, err := ledger.GetBalance(ctx, st, e.accountID)
		if err != nil {
			continue
		}
		amt, err := types.ParseMoney(string(bal.EarningsAvailablePiconero))
		if err != nil || amt < minPayout {
			continue
		}
		nextPlanned, pErr := addMoneyChecked(plannedTotal, amt)
		if pErr != nil {
			return pErr
		}
		plannedTotal = nextPlanned
		planned = append(planned, plannedPayout{
			accountID: e.accountID,
			address:   e.address,
			amount:    amt,
		})
	}

	if len(cands) == 0 && len(planned) == 0 {
		return nil
	}

	// Pre-batch C5/C8 reconciliation & liquidity check BEFORE reserving newly queued accounts or invoking transfer_split.
	if cfg.StrictC8 {
		rcfg := cfg.Reconcile
		rcfg.NextBatchPiconero = plannedTotal
		if _, err := ReconcileWalletAndLedger(ctx, st, rpc, rcfg); err != nil {
			return err
		}
	}

	for _, pl := range planned {
		pid := uuid.NewString()
		if err := st.WithLock(func(tx *store.Tx) error {
			tx.Payouts = append(tx.Payouts, store.PayoutRecord{
				ID:             pid,
				AccountID:      pl.accountID,
				AmountPiconero: pl.amount,
				Status:         "queued",
				TxIDs:          []string{},
				Destinations: []store.PayoutDest{{
					AccountID:      pl.accountID,
					Address:        pl.address,
					AmountPiconero: pl.amount,
				}},
				ScheduleSlot: slot,
				CreatedAt:    now,
				UpdatedAt:    now,
			})
			for _, lot := range tx.EarningLots {
				if lot.OwnerAccountID == pl.accountID && lot.Status == "available" {
					lot.Status = "payout_reserved"
					lot.PayoutID = pid
				}
			}
			return nil
		}); err != nil {
			return err
		}

		_, err := ledger.ExecReservePayout(ctx, st, "payout:"+pid+":reserve", pl.accountID, pid, pl.amount, now)
		if err != nil {
			if errors.Is(err, store.ErrStorageDurability) {
				return err
			}
			_ = st.WithLock(func(tx *store.Tx) error {
				for i := range tx.Payouts {
					if tx.Payouts[i].ID == pid && tx.Payouts[i].Status == "queued" {
						tx.Payouts[i].Status = "cancelled"
						tx.Payouts[i].UpdatedAt = now
					}
				}
				for _, lot := range tx.EarningLots {
					if lot.OwnerAccountID == pl.accountID && lot.Status == "payout_reserved" && lot.PayoutID == pid {
						lot.Status = "available"
						lot.PayoutID = ""
					}
				}
				return nil
			})
			continue
		}

		nextBatch, bErr := addMoneyChecked(totalBatchAmount, pl.amount)
		if bErr != nil {
			return bErr
		}
		totalBatchAmount = nextBatch
		cands = append(cands, batchCand{
			accountID: pl.accountID,
			address:   pl.address,
			amount:    pl.amount,
			payoutID:  pid,
		})
	}

	if len(cands) == 0 {
		return nil
	}

	destinations := make([]map[string]any, 0, len(cands))
	for _, c := range cands {
		if c.amount <= 0 {
			continue
		}
		destinations = append(destinations, map[string]any{
			"address": c.address,
			"amount":  uint64(c.amount),
		})
	}

	if err := verifyPaymentsLease(ctx, cfg.Lease); err != nil {
		return err
	}
	prep, err := rpc.PreparePayout(ctx, destinations)
	if err != nil || prep == nil || len(prep.TxMetadataList) == 0 {
		// PreparePayout runs with do_not_relay=true, so RPC failure/empty metadata has not broadcast on-chain.
		// Keep records in "queued" so the next cycle can safely resume/retry them; reserve "unknown" strictly
		// for ambiguous post-RelayTx states.
		_ = st.WithLock(func(tx *store.Tx) error {
			candSet := map[string]bool{}
			for _, c := range cands {
				candSet[c.payoutID] = true
			}
			for i := range tx.Payouts {
				if candSet[tx.Payouts[i].ID] && tx.Payouts[i].Status == "queued" {
					tx.Payouts[i].UpdatedAt = st.Now().UTC()
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		return fmt.Errorf("prepare_payout returned empty metadata")
	}

	var encMeta []string
	keyID := cfg.TxMetadataKeyID
	if len(cfg.TxMetadataKey) == 32 {
		if keyID == "" {
			keyID = "k1"
		}
		for _, metaHex := range prep.TxMetadataList {
			enc, encErr := EncryptTxMetadata(cfg.TxMetadataKey, keyID, metaHex)
			if encErr != nil {
				return encErr
			}
			encMeta = append(encMeta, enc)
		}
	} else {
		keyID = "plain"
		for _, metaHex := range prep.TxMetadataList {
			encMeta = append(encMeta, "plain:"+metaHex)
		}
	}

	var totalFee types.Money
	for _, f := range prep.FeeList {
		if f > math.MaxInt64 || totalFee > types.Money(math.MaxInt64)-types.Money(f) {
			return fmt.Errorf("payout fee overflow: %d", f)
		}
		totalFee += types.Money(f)
	}

	// Allocate fees deterministically across batch participants using big.Int so totalFee * amount never overflows int64.
	amounts := make([]types.Money, len(cands))
	for i, c := range cands {
		amounts[i] = c.amount
	}
	feePerCand, err := AllocateBatchFees(totalFee, amounts)
	if err != nil {
		return err
	}

	// Persist encrypted metadata with WAITAOF (enforced by RedisStore.WithLock) BEFORE relay_tx!
	leadPID := cands[0].payoutID
	if err := st.WithLock(func(tx *store.Tx) error {
		idxMap := map[string]int{}
		for i, c := range cands {
			idxMap[c.payoutID] = i
		}
		for i := range tx.Payouts {
			ci, ok := idxMap[tx.Payouts[i].ID]
			if !ok {
				continue
			}
			tx.Payouts[i].Status = "prepared"
			tx.Payouts[i].FeePiconero = feePerCand[ci]
			tx.Payouts[i].TxIDs = append([]string(nil), prep.TxHashList...)
			tx.Payouts[i].KeyID = keyID
			if ci == 0 {
				// Lead record holds canonical batch tx_metadata list for single-relay restart safety.
				tx.Payouts[i].TxMetadataEnc = encMeta
			}
			tx.Payouts[i].UpdatedAt = st.Now().UTC()
		}
		return nil
	}); err != nil {
		_ = store.SetControl(ctx, st, "payouts", "closed:waitaof_failure")
		return err
	}

	if cfg.AfterPrepareHook != nil {
		if hErr := cfg.AfterPrepareHook(leadPID); hErr != nil {
			return hErr
		}
	}

	return relayPreparedList(ctx, st, rpc, leadPID, prep.TxMetadataList, prep.TxHashList, cands, feePerCand, cfg.AfterPartialRelayHook, cfg.StrictC8, cfg.Lease)
}

type batchCand struct {
	accountID string
	address   string
	payoutID  string
	amount    types.Money
}

// AllocateBatchFees splits totalFee proportionally across amounts using arbitrary-precision
// integers so piconero products above math.MaxInt64 never wrap negative.
func AllocateBatchFees(totalFee types.Money, amounts []types.Money) ([]types.Money, error) {
	if totalFee < 0 {
		return nil, fmt.Errorf("negative total fee: %d", totalFee)
	}
	fees := make([]types.Money, len(amounts))
	if totalFee == 0 || len(amounts) == 0 {
		return fees, nil
	}
	totalBig := new(big.Int)
	for _, a := range amounts {
		if a < 0 {
			return nil, fmt.Errorf("negative batch amount: %d", a)
		}
		totalBig.Add(totalBig, big.NewInt(int64(a)))
	}
	if totalBig.Sign() <= 0 {
		return nil, fmt.Errorf("non-positive total batch amount")
	}
	feeBig := big.NewInt(int64(totalFee))
	var assigned types.Money
	for i, a := range amounts {
		if i == len(amounts)-1 {
			rem := totalFee - assigned
			if rem < 0 || rem > totalFee {
				return nil, fmt.Errorf("fee allocation remainder out of bounds: %d", rem)
			}
			fees[i] = rem
			break
		}
		prod := new(big.Int).Mul(feeBig, big.NewInt(int64(a)))
		q := new(big.Int).Div(prod, totalBig)
		if !q.IsInt64() {
			return nil, fmt.Errorf("fee share overflow")
		}
		share := types.Money(q.Int64())
		if share < 0 || share > totalFee-assigned {
			return nil, fmt.Errorf("fee share out of bounds: %d", share)
		}
		fees[i] = share
		assigned += share
	}
	return fees, nil
}

func relayPreparedList(
	ctx context.Context,
	st store.Store,
	rpc wallet.RPCClient,
	leadPID string,
	plainMetaList []string,
	expectedTxIDs []string,
	cands []batchCand,
	fees []types.Money,
	partialHook func(payoutID string, relayedIdx int) error,
	strict bool,
	lease LeaseVerifier,
) error {
	// Respect emergency circuit closure between prepare and relay (C8 / PLAN-back B9).
	if ctrl, err := store.GetControl(ctx, st, "payouts"); err == nil && store.IsControlClosed(ctrl) {
		return fmt.Errorf("%w: interrupted before relay (%s)", ErrPayoutsCircuitClosed, ctrl)
	}

	// Verify ledger CashHot covers batch principal + fees BEFORE relaying any transaction (GOL-H2).
	var batchNeeded types.Money
	for i, c := range cands {
		var err error
		batchNeeded, err = addMoneyChecked(batchNeeded, c.amount)
		if err != nil {
			return err
		}
		if i < len(fees) && fees[i] > 0 {
			batchNeeded, err = addMoneyChecked(batchNeeded, fees[i])
			if err != nil {
				return err
			}
		}
	}
	pb, pbErr := ledger.GetPlatformBalances(ctx, st)
	if pbErr != nil {
		return pbErr
	}
	if pb.CashHot < batchNeeded {
		return fmt.Errorf("%w: cash_hot=%d needed=%d", ErrInsufficientHotLiquidity, pb.CashHot, batchNeeded)
	}

	txids := make([]string, 0, len(plainMetaList))
	for i, meta := range plainMetaList {
		// Split partial-relay crash recovery: skip metadata entries whose tx hash already reached chain/mempool.
		alreadyRelayed := false
		if strict && i < len(expectedTxIDs) && expectedTxIDs[i] != "" {
			if infos, err := rpc.GetTransferByTxID(ctx, expectedTxIDs[i]); err == nil && len(infos) > 0 {
				for _, info := range infos {
					if info.Type != "failed" {
						alreadyRelayed = true
						txids = append(txids, expectedTxIDs[i])
						break
					}
				}
			}
		}
		if !alreadyRelayed {
			if err := verifyPaymentsLease(ctx, lease); err != nil {
				return err
			}
			txid, err := rpc.RelayTx(ctx, meta)
			if err != nil {
				// On ambiguous/lost relay reply, verify via GetTransferByTxID before deciding.
				verified := false
				if strict && i < len(expectedTxIDs) && expectedTxIDs[i] != "" {
					if infos, gErr := rpc.GetTransferByTxID(ctx, expectedTxIDs[i]); gErr == nil && len(infos) > 0 {
						for _, info := range infos {
							if info.Type != "failed" {
								verified = true
								txids = append(txids, expectedTxIDs[i])
								break
							}
						}
					}
				}
				if !verified {
					return fmt.Errorf("relay_tx split[%d] failed: %w", i, err)
				}
			} else if txid != "" {
				txids = append(txids, txid)
			}
		}
		if partialHook != nil {
			if hErr := partialHook(leadPID, i); hErr != nil {
				return hErr
			}
		}
	}

	now := st.Now().UTC()
	for i, c := range cands {
		var fee types.Money
		if i < len(fees) {
			fee = fees[i]
		}
		if _, err := ledger.ExecBroadcastPayout(ctx, st, "payout:"+c.payoutID+":broadcast", c.accountID, c.payoutID, c.amount, fee, now); err != nil {
			return err
		}
	}

	return st.WithLock(func(tx *store.Tx) error {
		candSet := map[string]bool{}
		for _, c := range cands {
			candSet[c.payoutID] = true
		}
		for i := range tx.Payouts {
			if candSet[tx.Payouts[i].ID] {
				tx.Payouts[i].Status = "broadcast"
				tx.Payouts[i].TxIDs = append([]string(nil), txids...)
				tx.Payouts[i].UpdatedAt = st.Now().UTC()
			}
		}
		for _, lot := range tx.EarningLots {
			if lot.Status == "payout_reserved" && candSet[lot.PayoutID] {
				lot.Status = "paid"
			}
		}
		return nil
	})
}

func resumePreparedPayouts(ctx context.Context, st store.Store, rpc wallet.RPCClient, cfg Config, now time.Time) error {
	var allPayouts []store.PayoutRecord
	if err := st.WithReadLock(func(tx *store.Tx) error {
		allPayouts = append(allPayouts, tx.Payouts...)
		return nil
	}); err != nil {
		return err
	}

	// Group prepared payouts that share the same batch txids (or process singletons independently).
	processed := map[string]bool{}
	for _, p := range allPayouts {
		if p.Status != "prepared" || len(p.TxMetadataEnc) == 0 || processed[p.ID] {
			continue
		}
		if ctrl, err := store.GetControl(ctx, st, "payouts"); err == nil && store.IsControlClosed(ctrl) {
			return fmt.Errorf("%w: %s", ErrPayoutsCircuitClosed, ctrl)
		}

		var plainList []string
		for _, enc := range p.TxMetadataEnc {
			_, pt, err := DecryptTxMetadata(cfg.TxMetadataKey, enc)
			if err != nil {
				return err
			}
			plainList = append(plainList, pt)
		}

		// Collect lead + any co-prepared sibling payouts sharing the same prepared TxIDs/Slot.
		var cands []batchCand
		var fees []types.Money
		cands = append(cands, batchCand{accountID: p.AccountID, payoutID: p.ID, amount: p.AmountPiconero})
		fees = append(fees, p.FeePiconero)
		processed[p.ID] = true

		leadSig := strings.Join(p.TxIDs, ",")
		if leadSig != "" {
			for _, other := range allPayouts {
				if processed[other.ID] || other.Status != "prepared" || len(other.TxMetadataEnc) > 0 {
					continue
				}
				if strings.Join(other.TxIDs, ",") == leadSig && other.ScheduleSlot == p.ScheduleSlot {
					cands = append(cands, batchCand{accountID: other.AccountID, payoutID: other.ID, amount: other.AmountPiconero})
					fees = append(fees, other.FeePiconero)
					processed[other.ID] = true
				}
			}
		}

		if err := relayPreparedList(ctx, st, rpc, p.ID, plainList, p.TxIDs, cands, fees, nil, cfg.StrictC8, cfg.Lease); err != nil {
			return err
		}
	}
	_ = now
	return nil
}

func advanceBroadcastPayouts(ctx context.Context, st store.Store, rpc wallet.RPCClient, reqConfs uint64, now time.Time, strict bool) error {
	if !strict {
		return nil
	}
	var broadcastList []store.PayoutRecord
	if err := st.WithReadLock(func(tx *store.Tx) error {
		for _, p := range tx.Payouts {
			if p.Status == "broadcast" && len(p.TxIDs) > 0 {
				broadcastList = append(broadcastList, p)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if len(broadcastList) == 0 {
		return nil
	}

	confirmedIDs := map[string]bool{}
	for _, p := range broadcastList {
		allConf := true
		for _, txid := range p.TxIDs {
			infos, err := rpc.GetTransferByTxID(ctx, txid)
			if err != nil || len(infos) == 0 {
				allConf = false
				break
			}
			txConf := false
			for _, info := range infos {
				if !info.Locked && !info.DoubleSpend && info.Confirmations >= reqConfs && info.Type != "failed" {
					txConf = true
					break
				}
			}
			if !txConf {
				allConf = false
				break
			}
		}
		if allConf {
			confirmedIDs[p.ID] = true
		}
	}
	if len(confirmedIDs) == 0 {
		return nil
	}
	return st.WithLock(func(tx *store.Tx) error {
		for i := range tx.Payouts {
			if confirmedIDs[tx.Payouts[i].ID] && tx.Payouts[i].Status == "broadcast" {
				tx.Payouts[i].Status = "confirmed"
				tx.Payouts[i].UpdatedAt = now
			}
		}
		return nil
	})
}

func MaturePendingEarnings(st store.Store) {
	now := st.Now().UTC()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var lotsToMature []*store.EarningLot
	frozenAccounts := map[string]bool{}

	if err := st.WithReadLock(func(tx *store.Tx) error {
		for accID, acc := range tx.Accounts {
			if acc.Frozen {
				frozenAccounts[accID] = true
			}
		}
		for _, lot := range tx.EarningLots {
			if lot.Status == "pending" && !now.Before(lot.MaturesAt) {
				cp := *lot
				lotsToMature = append(lotsToMature, &cp)
			}
		}
		return nil
	}); err != nil {
		log.Printf("MaturePendingEarnings read error: %v", err)
		return
	}

	sort.Slice(lotsToMature, func(i, j int) bool { return lotsToMature[i].ID < lotsToMature[j].ID })

	var maturedIDs []string
	for _, lot := range lotsToMature {
		if frozenAccounts[lot.OwnerAccountID] {
			continue
		}
		hold, err := store.GetHold(ctx, st, lot.NodeID)
		if err != nil {
			log.Printf("MaturePendingEarnings: GetHold(%s) failed for lot %s: %v (skipping)", lot.NodeID, lot.ID, err)
			continue
		}
		if hold != nil && hold.Active {
			continue
		}
		matOpID := "mature-lot:" + lot.ID
		if lot.HoldGeneration > 0 {
			matOpID = fmt.Sprintf("mature-lot:%s:g%d", lot.ID, lot.HoldGeneration)
		}
		if _, err := ledger.ExecMatureEarnings(ctx, st, matOpID, lot.OwnerAccountID, lot.AmountPiconero, now); err == nil {
			maturedIDs = append(maturedIDs, lot.ID)
		}
	}
	if len(maturedIDs) > 0 {
		idSet := map[string]bool{}
		for _, id := range maturedIDs {
			idSet[id] = true
		}
		_ = st.WithLock(func(tx *store.Tx) error {
			for id := range idSet {
				if l, ok := tx.EarningLots[id]; ok {
					l.Status = "available"
				}
			}
			return nil
		})
	}
}

func ScanMoneroDeposits(ctx context.Context, st store.Store, rpc *wallet.MoneroRPCWallet) {
	_ = ScanMoneroDepositsWithConfig(ctx, st, rpc, Config{StrictC8: false})
}

func ScanMoneroDepositsWithConfig(ctx context.Context, st store.Store, rpc wallet.RPCClient, cfg Config) error {
	now := st.Now().UTC()
	cursor, err := store.GetWalletCursor(ctx, st)
	if err != nil {
		return err
	}

	fullRecheck := cursor.LastFullRecheckAt == nil || now.Sub(*cursor.LastFullRecheckAt) >= DepositFullRecheckPeriod || cursor.LastHeight <= DepositOverlapBlocks
	var minHeight uint64
	if !fullRecheck && cursor.LastHeight > DepositOverlapBlocks {
		minHeight = cursor.LastHeight - DepositOverlapBlocks
	}

	transfersRes, err := rpc.GetTransfers(ctx, minHeight)
	if err != nil {
		return fmt.Errorf("monero scan get_transfers: %w", err)
	}

	var chainHeight uint64
	if h, hErr := rpc.GetHeight(ctx); hErr != nil {
		if cfg.StrictC8 {
			return fmt.Errorf("monero scan get_height: %w", hErr)
		}
	} else {
		chainHeight = h
	}
	if cfg.StrictC8 {
		if chainHeight == 0 {
			return errors.New("monero scan: wallet/daemon height is 0 (unsynced)")
		}
		if cursor.LastHeight > 0 && chainHeight < cursor.LastHeight {
			return fmt.Errorf("monero scan: wallet/daemon behind cursor (%d < %d)", chainHeight, cursor.LastHeight)
		}
	}

	reqConfsInt := rpc.ConfirmationsRequired()
	if reqConfsInt < 0 {
		reqConfsInt = 0
	}
	reqConfs := uint64(reqConfsInt)

	addrToAcc := make(map[string]string)
	if err := st.WithReadLock(func(tx *store.Tx) error {
		for accID, acc := range tx.Accounts {
			if acc.DepositAddress != "" {
				addrToAcc[acc.DepositAddress] = accID
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("monero scan load accounts: %w", err)
	}

	// Aggregate confirmed cumulative receipts per (txid, address), handling multi-output subaddresses
	// and multiple users receiving outputs in the same Monero transaction cleanly.
	observed := make(map[string]types.Money)
	observedHeight := make(map[string]uint64)
	seenInWindow := make(map[string]bool)

	for _, tr := range transfersRes.In {
		if tr.Height > chainHeight {
			chainHeight = tr.Height
		}
		if _, ok := addrToAcc[tr.Address]; !ok {
			continue
		}
		key := tr.TxID + ":" + tr.Address
		seenInWindow[key] = true
		if tr.Locked || tr.DoubleSpend || tr.Confirmations < reqConfs || tr.Amount == 0 {
			continue
		}
		if tr.UnlockTime > 0 {
			if tr.UnlockTime < 500_000_000 {
				if chainHeight == 0 || tr.UnlockTime > chainHeight {
					continue
				}
			} else {
				nowUnix := now.Unix()
				if nowUnix <= 0 || tr.UnlockTime > uint64(nowUnix) {
					continue
				}
			}
		}
		if tr.Amount > math.MaxInt64 {
			return fmt.Errorf("deposit transfer amount exceeds int64: %d", tr.Amount)
		}
		amt := types.Money(tr.Amount)
		if observed[key] > types.Money(math.MaxInt64)-amt {
			return fmt.Errorf("accumulated deposit overflow for %s", key)
		}
		observed[key] += amt
		if tr.Height > observedHeight[key] {
			observedHeight[key] = tr.Height
		}
	}
	// Mark pool / failed / unconfirmed appearances as seen in window (without ever crediting them!)
	// so reorged transactions moving back into mempool are detected for reversal.
	for _, tr := range transfersRes.Pool {
		if _, ok := addrToAcc[tr.Address]; !ok {
			continue
		}
		seenInWindow[tr.TxID+":"+tr.Address] = true
	}
	for _, tr := range transfersRes.Failed {
		if _, ok := addrToAcc[tr.Address]; !ok {
			continue
		}
		seenInWindow[tr.TxID+":"+tr.Address] = true
	}

	// Deterministic pass 1: credit any positive cumulative deltas.
	obsKeys := make([]string, 0, len(observed))
	for k := range observed {
		obsKeys = append(obsKeys, k)
	}
	sort.Strings(obsKeys)

	for _, key := range obsKeys {
		obsAmt := observed[key]
		credited := cursor.CumulativeCredits[key]
		if obsAmt <= credited {
			continue
		}
		parts := strings.SplitN(key, ":", 2)
		if len(parts) != 2 {
			continue
		}
		txid, addr := parts[0], parts[1]
		accID := addrToAcc[addr]
		if accID == "" {
			continue
		}
		delta := obsAmt - credited
		gen := cursor.CreditGeneration[key] + 1
		opID := fmt.Sprintf("deposit:%s:%d", key, gen)

		if err := verifyPaymentsLease(ctx, cfg.Lease); err != nil {
			return err
		}
		applied, dErr := ledger.ExecDepositWithCursor(ctx, st, opID, accID, txid, delta, now, addr, gen, observedHeight[key])
		if dErr != nil {
			return dErr
		}
		cursor.CumulativeCredits[key] = obsAmt
		cursor.CreditGeneration[key] = gen
		if observedHeight[key] > 0 {
			cursor.TxHeights[key] = observedHeight[key]
		}
		if applied {
			_ = st.WithLock(func(tx *store.Tx) error {
				tx.Deposits = append(tx.Deposits, store.DepositRecord{
					ID:             uuid.NewString(),
					AccountID:      accID,
					TxID:           txid,
					AmountPiconero: delta,
					Confirmations:  reqConfsInt,
					Status:         "credited",
					ObservedAt:     now,
					CreditedAt:     &now,
				})
				return nil
			})
		}
	}

	// Deterministic pass 2: detect and reverse any reorged / dropped receipts below confirmations.
	curKeys := make([]string, 0, len(cursor.CumulativeCredits))
	for k, v := range cursor.CumulativeCredits {
		if v > 0 {
			curKeys = append(curKeys, k)
		}
	}
	sort.Strings(curKeys)

	var reorgDeferredErr error
	for _, key := range curKeys {
		credited := cursor.CumulativeCredits[key]
		obsAmt := observed[key]
		if obsAmt >= credited {
			continue
		}
		h := cursor.TxHeights[key]
		inScope := fullRecheck || minHeight == 0 || seenInWindow[key] || h == 0 || h >= minHeight
		if !inScope {
			continue
		}
		parts := strings.SplitN(key, ":", 2)
		if len(parts) != 2 {
			continue
		}
		txid, addr := parts[0], parts[1]
		accID := addrToAcc[addr]
		if accID == "" {
			// Fallback lookup from DepositRecords if account changed
			if err := st.WithReadLock(func(tx *store.Tx) error {
				for _, d := range tx.Deposits {
					if d.TxID == txid {
						accID = d.AccountID
						break
					}
				}
				return nil
			}); err != nil {
				return fmt.Errorf("monero scan deposit lookup: %w", err)
			}
		}
		if accID == "" {
			continue
		}

		drop := credited - obsAmt
		gen := cursor.CreditGeneration[key] + 1
		opID := fmt.Sprintf("reorg:%s:%d", key, gen)

		if err := verifyPaymentsLease(ctx, cfg.Lease); err != nil {
			return err
		}
		applied, deficit, rErr := ledger.ExecReorgReversalWithCursor(ctx, st, opID, accID, txid, drop, now, addr, gen)
		if rErr != nil {
			if errors.Is(rErr, ledger.ErrInsufficientCashHot) {
				_ = store.SetControl(ctx, st, "payouts", "closed:reorg_insufficient_cash_hot")
				if reorgDeferredErr == nil {
					reorgDeferredErr = rErr
				}
				continue
			}
			return rErr
		}
		cursor.CumulativeCredits[key] = obsAmt
		cursor.CreditGeneration[key] = gen
		if applied && deficit > 0 {
			_ = store.SetControl(ctx, st, "payouts", "closed:reorg_deficit")
		}
		if applied {
			_ = st.WithLock(func(tx *store.Tx) error {
				for i := range tx.Deposits {
					if tx.Deposits[i].TxID == txid && tx.Deposits[i].AccountID == accID {
						tx.Deposits[i].Status = "reversed"
					}
				}
				return nil
			})
		}
	}

	if chainHeight > cursor.LastHeight {
		if cfg.Metrics != nil {
			diff := chainHeight - cursor.LastHeight
			if diff > uint64(math.MaxInt64) {
				diff = uint64(math.MaxInt64)
			}
			cfg.Metrics.DepositLagBlocks.Store(int64(diff))
		}
		cursor.LastHeight = chainHeight
	} else if cfg.Metrics != nil {
		cfg.Metrics.DepositLagBlocks.Store(0)
	}
	if fullRecheck && reorgDeferredErr == nil {
		tCopy := now
		cursor.LastFullRecheckAt = &tCopy
	}
	if err := verifyPaymentsLease(ctx, cfg.Lease); err != nil {
		return err
	}
	if err := store.SaveWalletCursor(ctx, st, cursor); err != nil {
		return err
	}
	return reorgDeferredErr
}
