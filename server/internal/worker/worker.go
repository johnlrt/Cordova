package worker

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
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

type Config struct {
	TxMetadataKey         []byte
	TxMetadataKeyID       string
	Reconcile             ReconcileConfig
	BypassBatchWindow     bool
	StrictC8              bool
	AfterPrepareHook      func(payoutID string) error
	AfterPartialRelayHook func(payoutID string, relayedIdx int) error
	ReconcileInterval     time.Duration
}

// Run executes periodic background tasks: earnings maturity, deposit scanning, payouts, and reconciliation.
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
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var lastReconcile time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			MaturePendingEarnings(st)
			if rpc, ok := wal.(wallet.RPCClient); ok {
				if err := ScanMoneroDepositsWithConfig(ctx, st, rpc, cfg); err != nil {
					log.Printf("monero deposit scan error: %v", err)
				}
				now := st.Now()
				if cfg.StrictC8 && (lastReconcile.IsZero() || now.Sub(lastReconcile) >= reconcileInterval) {
					if _, err := ReconcileWalletAndLedger(ctx, st, rpc, cfg.Reconcile); err != nil {
						log.Printf("reconciliation failed (control:payouts closed): %v", err)
					}
					lastReconcile = now
				}
				if err := ProcessPayoutsWithConfig(ctx, st, rpc, cfg); err != nil {
					log.Printf("payout cycle notice: %v", err)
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
	reqConfs := uint64(rpc.ConfirmationsRequired())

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
	var accountNodeIDs = map[string][]string{}
	var hasOpenPayout = map[string]bool{}

	_ = st.WithReadLock(func(tx *store.Tx) error {
		for _, p := range tx.Payouts {
			if p.Status == "queued" || p.Status == "prepared" || p.Status == "unknown" {
				hasOpenPayout[p.AccountID] = true
			}
		}
		for _, n := range tx.Nodes {
			accountNodeIDs[n.OwnerAccountID] = append(accountNodeIDs[n.OwnerAccountID], n.ID)
		}
		for accID, acc := range tx.Accounts {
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
	})
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].accountID < eligible[j].accountID })

	var cands []batchCand
	var totalBatchAmount types.Money

	for _, e := range eligible {
		// Verify zero active antifraud holds across any node owned by this operator (C8/B9).
		held := false
		for _, nid := range accountNodeIDs[e.accountID] {
			if h, err := store.GetHold(ctx, st, nid); err == nil && h != nil && h.Active {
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

		pid := uuid.NewString()
		applied, err := ledger.ExecReservePayout(ctx, st, "payout:"+pid+":reserve", e.accountID, pid, amt, now)
		if err != nil || !applied {
			continue
		}
		if err := st.WithLock(func(tx *store.Tx) error {
			tx.Payouts = append(tx.Payouts, store.PayoutRecord{
				ID:             pid,
				AccountID:      e.accountID,
				AmountPiconero: amt,
				Status:         "queued",
				TxIDs:          []string{},
				Destinations: []store.PayoutDest{{
					AccountID:      e.accountID,
					Address:        e.address,
					AmountPiconero: amt,
				}},
				ScheduleSlot: slot,
				CreatedAt:    now,
				UpdatedAt:    now,
			})
			return nil
		}); err != nil {
			return err
		}

		totalBatchAmount += amt
		cands = append(cands, batchCand{
			accountID: e.accountID,
			address:   e.address,
			amount:    amt,
			payoutID:  pid,
		})
	}

	if len(cands) == 0 {
		return nil
	}

	// Pre-batch C5/C8 reconciliation & liquidity check BEFORE invoking transfer_split.
	if cfg.StrictC8 {
		rcfg := cfg.Reconcile
		rcfg.NextBatchPiconero = totalBatchAmount
		if _, err := ReconcileWalletAndLedger(ctx, st, rpc, rcfg); err != nil {
			return err
		}
	}

	destinations := make([]map[string]any, 0, len(cands))
	for _, c := range cands {
		destinations = append(destinations, map[string]any{
			"address": c.address,
			"amount":  uint64(c.amount),
		})
	}

	prep, err := rpc.PreparePayout(ctx, destinations)
	if err != nil || prep == nil || len(prep.TxMetadataList) == 0 {
		// Lost or failed PreparePayout reply -> mark queued records as "unknown", NEVER recreate or cancel blindly.
		_ = st.WithLock(func(tx *store.Tx) error {
			candSet := map[string]bool{}
			for _, c := range cands {
				candSet[c.payoutID] = true
			}
			for i := range tx.Payouts {
				if candSet[tx.Payouts[i].ID] {
					tx.Payouts[i].Status = "unknown"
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
		totalFee += types.Money(f)
	}

	// Allocate fees deterministically across batch participants so sum(fees) == totalFee.
	feePerCand := make([]types.Money, len(cands))
	if totalFee > 0 && len(cands) > 0 {
		var assigned types.Money
		for i := range cands {
			if i == len(cands)-1 {
				feePerCand[i] = totalFee - assigned
			} else {
				share := (totalFee * cands[i].amount) / totalBatchAmount
				feePerCand[i] = share
				assigned += share
			}
		}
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

	return relayPreparedList(ctx, st, rpc, leadPID, prep.TxMetadataList, prep.TxHashList, cands, feePerCand, cfg.AfterPartialRelayHook, cfg.StrictC8)
}

type batchCand struct {
	accountID string
	address   string
	payoutID  string
	amount    types.Money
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
) error {
	// Respect emergency circuit closure between prepare and relay (C8 / PLAN-back B9).
	if ctrl, err := store.GetControl(ctx, st, "payouts"); err == nil && store.IsControlClosed(ctrl) {
		return fmt.Errorf("%w: interrupted before relay (%s)", ErrPayoutsCircuitClosed, ctrl)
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
		return nil
	})
}

func resumePreparedPayouts(ctx context.Context, st store.Store, rpc wallet.RPCClient, cfg Config, now time.Time) error {
	var allPayouts []store.PayoutRecord
	_ = st.WithReadLock(func(tx *store.Tx) error {
		allPayouts = append(allPayouts, tx.Payouts...)
		return nil
	})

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

		if err := relayPreparedList(ctx, st, rpc, p.ID, plainList, p.TxIDs, cands, fees, nil, cfg.StrictC8); err != nil {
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
	_ = st.WithReadLock(func(tx *store.Tx) error {
		for _, p := range tx.Payouts {
			if p.Status == "broadcast" && len(p.TxIDs) > 0 {
				broadcastList = append(broadcastList, p)
			}
		}
		return nil
	})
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
	accountsWithLots := map[string]bool{}
	frozenAccounts := map[string]bool{}
	accountNodeIDs := map[string][]string{}
	legacyAccs := []string{}

	_ = st.WithReadLock(func(tx *store.Tx) error {
		for accID, acc := range tx.Accounts {
			if acc.Frozen {
				frozenAccounts[accID] = true
			}
		}
		for _, n := range tx.Nodes {
			accountNodeIDs[n.OwnerAccountID] = append(accountNodeIDs[n.OwnerAccountID], n.ID)
		}
		for _, lot := range tx.EarningLots {
			accountsWithLots[lot.OwnerAccountID] = true
			if lot.Status == "pending" && !now.Before(lot.MaturesAt) {
				cp := *lot
				lotsToMature = append(lotsToMature, &cp)
			}
		}
		for accID, acc := range tx.Accounts {
			if !accountsWithLots[accID] && acc.EarningsPendingPiconero > 0 {
				legacyAccs = append(legacyAccs, accID)
			}
		}
		return nil
	})

	sort.Slice(lotsToMature, func(i, j int) bool { return lotsToMature[i].ID < lotsToMature[j].ID })

	var maturedIDs []string
	for _, lot := range lotsToMature {
		if frozenAccounts[lot.OwnerAccountID] {
			continue
		}
		if hold, err := store.GetHold(ctx, st, lot.NodeID); err == nil && hold != nil && hold.Active {
			continue
		}
		applied, err := ledger.ExecMatureEarnings(ctx, st, "mature-lot:"+lot.ID, lot.OwnerAccountID, lot.AmountPiconero, now)
		if err == nil && applied {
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

	// Backward compatibility when accounts carry EarningsPendingPiconero with zero tracked lots.
	sort.Strings(legacyAccs)
	for _, accID := range legacyAccs {
		if frozenAccounts[accID] {
			continue
		}
		held := false
		for _, nid := range accountNodeIDs[accID] {
			if h, err := store.GetHold(ctx, st, nid); err == nil && h != nil && h.Active {
				held = true
				break
			}
		}
		if held {
			continue
		}
		bal, err := ledger.GetBalance(ctx, st, accID)
		if err != nil {
			continue
		}
		pend, err := types.ParseMoney(string(bal.EarningsPendingPiconero))
		if err != nil || pend <= 0 {
			continue
		}
		opID := fmt.Sprintf("mature:%s:%d", accID, now.UnixNano())
		_, _ = ledger.ExecMatureEarnings(ctx, st, opID, accID, pend, now)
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
	if cfg.StrictC8 {
		if h, hErr := rpc.GetHeight(ctx); hErr == nil {
			chainHeight = h
		}
	}

	reqConfs := uint64(rpc.ConfirmationsRequired())

	addrToAcc := make(map[string]string)
	_ = st.WithReadLock(func(tx *store.Tx) error {
		for accID, acc := range tx.Accounts {
			if acc.DepositAddress != "" {
				addrToAcc[acc.DepositAddress] = accID
			}
		}
		return nil
	})

	// Aggregate confirmed cumulative receipts per (txid, address), handling multi-output subaddresses
	// and multiple users receiving outputs in the same Monero transaction cleanly.
	observed := make(map[string]types.Money)
	observedHeight := make(map[string]uint64)
	seenInWindow := make(map[string]bool)

	for _, tr := range transfersRes.In {
		key := tr.TxID + ":" + tr.Address
		seenInWindow[key] = true
		if tr.Height > chainHeight {
			chainHeight = tr.Height
		}
		if _, ok := addrToAcc[tr.Address]; !ok {
			continue
		}
		if tr.Locked || tr.DoubleSpend || tr.Confirmations < reqConfs || tr.Amount == 0 {
			continue
		}
		observed[key] += types.Money(tr.Amount)
		if tr.Height > observedHeight[key] {
			observedHeight[key] = tr.Height
		}
	}
	// Mark pool / failed / unconfirmed appearances as seen in window (without ever crediting them!)
	// so reorged transactions moving back into mempool are detected for reversal.
	for _, tr := range transfersRes.Pool {
		seenInWindow[tr.TxID+":"+tr.Address] = true
	}
	for _, tr := range transfersRes.Failed {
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

		applied, dErr := ledger.ExecDeposit(ctx, st, opID, accID, txid, delta, now)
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
					Confirmations:  int(reqConfs),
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
			_ = st.WithReadLock(func(tx *store.Tx) error {
				for _, d := range tx.Deposits {
					if d.TxID == txid {
						accID = d.AccountID
						break
					}
				}
				return nil
			})
		}
		if accID == "" {
			continue
		}

		drop := credited - obsAmt
		gen := cursor.CreditGeneration[key] + 1
		opID := fmt.Sprintf("reorg:%s:%d", key, gen)

		applied, deficit, rErr := ledger.ExecReorgReversal(ctx, st, opID, accID, txid, drop, now)
		if rErr != nil {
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
		cursor.LastHeight = chainHeight
	}
	if fullRecheck {
		tCopy := now
		cursor.LastFullRecheckAt = &tCopy
	}
	return store.SaveWalletCursor(ctx, st, cursor)
}
