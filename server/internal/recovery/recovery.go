package recovery

import (
	"context"
	"errors"
	"strings"

	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/router"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
)

type Report struct {
	NodesFenced       int `json:"nodes_fenced"`
	LeasesReaped      int `json:"leases_reaped"`
	OrphansRefunded   int `json:"orphans_refunded"`
	AlreadySettled    int `json:"already_settled"`
	UnreservedCleared int `json:"unreserved_cleared"`
}

func deriveRefundOpID(reserveOpID, requestID string) string {
	if strings.HasPrefix(reserveOpID, "reserve:") {
		return "refund:" + strings.TrimPrefix(reserveOpID, "reserve:")
	}
	return "refund:" + requestID + ":1"
}

func latchRecoveryClosed(ctx context.Context, st store.Store, reason string) {
	val := "closed:" + reason
	_ = store.SetControl(ctx, st, "billing", val)
	_ = store.SetControl(ctx, st, "payouts", val)
}

func markRecoveredUsage(st store.Store, requestID, status string, charged *types.Money) error {
	now := st.Now()
	return st.WithLock(func(tx *store.Tx) error {
		for i := len(tx.Usage) - 1; i >= 0; i-- {
			u := &tx.Usage[i]
			if u.RequestID != requestID {
				continue
			}
			if u.Status == "" || u.Status == "accepted" || u.Status == "running" || u.Status == "recovering" {
				u.Status = status
				if charged != nil {
					v := *charged
					u.ChargedPiconero = &v
				}
				if u.FinishedAt == nil {
					t := now
					u.FinishedAt = &t
				}
				store.EmitEventLocked(tx, u.AccountID, "usage", requestID)
			}
			break
		}
		return nil
	})
}

// RunStartupRecovery performs B7 startup recovery with gateway readiness held false:
//  1. Fence online node sessions offline and expire/reap active slot leases.
//  2. Scan active request metadata and idempotently refund only orphan reservations,
//     never touching already-settled requests or pre-reserve entries.
//  3. Verify ledger hash-chain continuity, non-negative buckets, and accounting conservation,
//     latching control:billing fail-closed on any integrity or recovery error.
func RunStartupRecovery(ctx context.Context, st store.Store, rtr *router.Router) (*Report, error) {
	rep := &Report{}

	var allNodeIDs []string
	if err := st.WithLock(func(tx *store.Tx) error {
		for id, n := range tx.Nodes {
			allNodeIDs = append(allNodeIDs, id)
			if n.Status != "offline" && n.Status != "revoked" && n.Status != "quarantined" {
				n.Status = "offline"
				n.ActiveSlots = 0
				for i := range n.Models {
					n.Models[i].ActiveSlots = 0
					if n.Models[i].State == "loading" {
						n.Models[i].State = "on_disk"
					}
				}
				rep.NodesFenced++
			} else if n.Status == "quarantined" {
				n.ActiveSlots = 0
				for i := range n.Models {
					n.Models[i].ActiveSlots = 0
				}
			}
		}
		return nil
	}); err != nil {
		return rep, err
	}

	if rtr != nil && rtr.Leases() != nil {
		for _, nodeID := range allNodeIDs {
			if err := rtr.Leases().MarkNodeOffline(ctx, nodeID, ""); err != nil {
				latchRecoveryClosed(ctx, st, "recovery_failure")
				return rep, err
			}
		}
		drained := false
		for i := 0; i < 1000; i++ {
			reaped, err := rtr.ReapOnce(ctx)
			if err != nil {
				latchRecoveryClosed(ctx, st, "recovery_failure")
				return rep, err
			}
			rep.LeasesReaped += len(reaped)
			if len(reaped) == 0 {
				drained = true
				break
			}
		}
		if !drained {
			latchRecoveryClosed(ctx, st, "recovery_failure")
			return rep, errors.New("recovery failed: exceeded lease reap limit")
		}
	}

	active, err := store.ListActiveRequests(ctx, st)
	if err != nil {
		latchRecoveryClosed(ctx, st, "recovery_failure")
		return rep, err
	}

	zero := types.Money(0)
	for _, ar := range active {
		if ar == nil || ar.RequestID == "" {
			continue
		}
		settledOp := "settle:" + ar.RequestID
		settled, err := store.HasOperation(ctx, st, settledOp)
		if err != nil {
			latchRecoveryClosed(ctx, st, "recovery_failure")
			return rep, err
		}
		if settled {
			var chargedPtr *types.Money
			if amt, ok, aErr := store.GetOperationAmount(ctx, st, settledOp); aErr == nil && ok {
				chargedPtr = &amt
			}
			_ = markRecoveredUsage(st, ar.RequestID, "settled", chargedPtr)
			if err := store.ClearActiveRequest(ctx, st, ar.RequestID); err != nil {
				latchRecoveryClosed(ctx, st, "recovery_failure")
				return rep, err
			}
			rep.AlreadySettled++
			continue
		}

		refundOpID := deriveRefundOpID(ar.ReserveOpID, ar.RequestID)
		alreadyRefunded, err := store.HasOperation(ctx, st, refundOpID)
		if err != nil {
			latchRecoveryClosed(ctx, st, "recovery_failure")
			return rep, err
		}
		if alreadyRefunded {
			_ = markRecoveredUsage(st, ar.RequestID, "refunded", &zero)
			if err := store.ClearActiveRequest(ctx, st, ar.RequestID); err != nil {
				latchRecoveryClosed(ctx, st, "recovery_failure")
				return rep, err
			}
			rep.OrphansRefunded++
			continue
		}

		reserved := false
		if ar.ReserveOpID != "" {
			reserved, err = store.HasOperation(ctx, st, ar.ReserveOpID)
			if err != nil {
				latchRecoveryClosed(ctx, st, "recovery_failure")
				return rep, err
			}
		}
		if !reserved {
			_ = markRecoveredUsage(st, ar.RequestID, "refunded", &zero)
			if err := store.ClearActiveRequest(ctx, st, ar.RequestID); err != nil {
				latchRecoveryClosed(ctx, st, "recovery_failure")
				return rep, err
			}
			rep.UnreservedCleared++
			continue
		}

		_, err = ledger.ExecRefund(
			ctx, st, refundOpID,
			ar.AccountID, ar.APIKeyID, ar.SpendDay,
			ar.RequestID, ar.AttemptID, ar.ReservedPiconero,
			st.Now(),
		)
		if errors.Is(err, ledger.ErrAlreadyTerminal) {
			var chargedPtr *types.Money
			if amt, ok, aErr := store.GetOperationAmount(ctx, st, settledOp); aErr == nil && ok {
				chargedPtr = &amt
			}
			_ = markRecoveredUsage(st, ar.RequestID, "settled", chargedPtr)
			if clrErr := store.ClearActiveRequest(ctx, st, ar.RequestID); clrErr != nil {
				latchRecoveryClosed(ctx, st, "recovery_failure")
				return rep, clrErr
			}
			rep.AlreadySettled++
			continue
		}
		if err != nil {
			latchRecoveryClosed(ctx, st, "recovery_failure")
			return rep, err
		}

		_ = markRecoveredUsage(st, ar.RequestID, "refunded", &zero)
		if err := store.ClearActiveRequest(ctx, st, ar.RequestID); err != nil {
			latchRecoveryClosed(ctx, st, "recovery_failure")
			return rep, err
		}
		rep.OrphansRefunded++
	}

	if err := ledger.VerifyLedgerIntegrity(ctx, st); err != nil {
		latchRecoveryClosed(ctx, st, "integrity_failure")
		return rep, err
	}

	return rep, nil
}
