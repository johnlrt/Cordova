package antifraud

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/events"
	"github.com/johnlrt/deliciouscow/server/internal/ledger"
	"github.com/johnlrt/deliciouscow/server/internal/router"
	"github.com/johnlrt/deliciouscow/server/internal/store"
	"github.com/johnlrt/deliciouscow/server/internal/types"
	"github.com/johnlrt/deliciouscow/server/internal/ws"
)

const DefaultHoldDuration = 7 * 24 * time.Hour

type HoldSummary struct {
	NodeID                 string
	OwnerAccountID         string
	MovedBackToPending     types.Money
	CancelledQueuedPayouts int
	HoldUntil              time.Time
}

// QuarantineAndHoldNode immediately quarantines nodeID (Status="quarantined", Rank=0) bypassing Kafka delay,
// disconnects active WS session / fences leases, moves matured eligible EarningLots back from available->pending
// with a >=7d hold deadline, and cancels ONLY unrelayed "queued" payout batches for the affected owner.
func QuarantineAndHoldNode(
	ctx context.Context,
	st store.Store,
	rtr *router.Router,
	hub *ws.Hub,
	bus events.Bus,
	nodeID, operatorID, reason string,
	now time.Time,
) (*HoldSummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if operatorID == "" {
		operatorID = "system:antifraud"
	}
	holdUntil := now.Add(DefaultHoldDuration)
	sum := &HoldSummary{
		NodeID:    nodeID,
		HoldUntil: holdUntil,
	}

	var ownerID string
	var availHoldAmt types.Money
	var heldLotIDs []string
	type queuedPayout struct {
		ID     string
		Amount types.Money
	}
	var cancelQueue []queuedPayout

	if err := st.WithLock(func(tx *store.Tx) error {
		rec, ok := tx.Nodes[nodeID]
		if !ok {
			return store.ErrNotFound
		}
		ownerID = rec.OwnerAccountID
		sum.OwnerAccountID = ownerID

		zero := 0
		rec.Status = "quarantined"
		rec.Rank = &zero
		rec.RankScore = 0
		rec.RankUpdatedAt = &now
		rec.HoldUntil = &holdUntil
		rec.ActiveSlots = 0

		// Cancel ONLY unrelayed "queued" payout batches belonging to affected owner before moving lots back
		for i := range tx.Payouts {
			p := &tx.Payouts[i]
			if p.AccountID == ownerID && p.Status == "queued" {
				cancelQueue = append(cancelQueue, queuedPayout{ID: p.ID, Amount: p.AmountPiconero})
			}
		}

		store.EmitEventLocked(tx, ownerID, "nodes", nodeID)
		return nil
	}); err != nil {
		return nil, err
	}

	// Immediately fence session & active leases without waiting for Kafka lag
	if hub != nil {
		hub.DisconnectNode(nodeID, "node quarantined")
		hub.NotifyAccount(ownerID, "nodes", nodeID)
	}
	if rtr != nil && rtr.Leases() != nil {
		_ = rtr.Leases().MarkNodeOffline(ctx, nodeID, "")
	}

	// Cancel unrelayed queued payouts atomically first so payout_reserved -> earnings_available (GOL-C1).
	for _, qp := range cancelQueue {
		reserved, opErr := store.HasOperation(ctx, st, "payout:"+qp.ID+":reserve")
		if opErr != nil {
			return nil, opErr
		}
		if reserved {
			opID := fmt.Sprintf("hold-cancel-payout:%s:%s", nodeID, qp.ID)
			_, err := ledger.ExecCancelPayoutReserve(ctx, st, opID, ownerID, qp.ID, qp.Amount, now)
			if err != nil {
				return nil, err
			}
		}
		cancelledNow := false
		if uErr := st.WithLock(func(tx *store.Tx) error {
			for i := range tx.Payouts {
				if tx.Payouts[i].ID == qp.ID && tx.Payouts[i].Status == "queued" {
					tx.Payouts[i].Status = "cancelled"
					tx.Payouts[i].HoldReason = &reason
					tx.Payouts[i].UpdatedAt = now
					cancelledNow = true
				}
			}
			for _, lot := range tx.EarningLots {
				if lot.OwnerAccountID == ownerID && lot.Status == "payout_reserved" && lot.PayoutID == qp.ID {
					lot.Status = "available"
					lot.PayoutID = ""
				}
			}
			return nil
		}); uErr != nil {
			return nil, uErr
		}
		if cancelledNow {
			sum.CancelledQueuedPayouts++
		}
	}

	// Derive a deterministic hold record & operation ID before moving funds (GOL-H5).
	existingHold, err := store.GetHold(ctx, st, nodeID)
	if err != nil {
		return nil, err
	}
	holdCreatedAt := now
	if existingHold != nil && existingHold.Active && !existingHold.CreatedAt.IsZero() {
		holdCreatedAt = existingHold.CreatedAt
		if existingHold.HoldUntil.After(holdUntil) {
			holdUntil = existingHold.HoldUntil
			sum.HoldUntil = holdUntil
		}
	}
	holdID := fmt.Sprintf("%s:%d", nodeID, holdCreatedAt.UTC().Unix())

	holdRec := &store.HoldRecord{
		NodeID:         nodeID,
		OwnerAccountID: ownerID,
		Active:         true,
		Reason:         reason,
		OperatorID:     operatorID,
		HoldUntil:      holdUntil,
		CreatedAt:      holdCreatedAt,
	}
	// Persist active HoldRecord BEFORE ledger debit so crashes or partial holds never lose hold visibility.
	if err := store.SaveHold(ctx, st, holdRec); err != nil {
		return nil, err
	}

	// Query current owner.earnings_available so lot transitions remain consistent with the actual held amount.
	bal, err := ledger.GetBalance(ctx, st, ownerID)
	if err != nil {
		return nil, err
	}
	curAvail, _ := types.ParseMoney(string(bal.EarningsAvailablePiconero))

	// Transition available lots to "held" only up to curAvail, keeping lot states consistent with ledger.
	if err := st.WithLock(func(tx *store.Tx) error {
		remaining := curAvail
		for _, lot := range tx.EarningLots {
			if lot.NodeID != nodeID {
				continue
			}
			if lot.MaturesAt.Before(holdUntil) {
				lot.MaturesAt = holdUntil
			}
			lot.HoldUntil = &holdUntil
			lot.HoldReason = &reason
			switch lot.Status {
			case "pending":
				// stays pending with extended >=7d maturity
			case "available":
				if lot.AmountPiconero <= remaining {
					lot.Status = "held"
					availHoldAmt += lot.AmountPiconero
					remaining -= lot.AmountPiconero
					heldLotIDs = append(heldLotIDs, lot.ID)
				}
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	if availHoldAmt > 0 {
		opID := fmt.Sprintf("hold:%s:apply", holdID)
		if _, err := ledger.ExecHoldEarnings(ctx, st, opID, ownerID, nodeID, availHoldAmt, now); err != nil {
			return nil, err
		}
		sum.MovedBackToPending = availHoldAmt
	}

	_ = events.AppendOutbox(ctx, st, bus, events.StreamOutboxNode, events.TopicNodeEvents, nodeID, events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "node.quarantined",
		OccurredAt: now.Format(time.RFC3339Nano),
		ObservedAt: now.Format(time.RFC3339Nano),
		NodeID:     &nodeID,
		Payload: map[string]any{
			"reason":             reason,
			"operator_id":        operatorID,
			"hold_until":         holdUntil.Format(time.RFC3339),
			"held_lot_count":     len(heldLotIDs),
			"moved_back_pending": sum.MovedBackToPending.String(),
		},
	})
	return sum, nil
}

// ReleaseNodeHold clears an active hold after human/operator review (false positive release) without automatically
// penalizing unrelated earnings. Restores held EarningLots to pending ready for immediate maturity.
func ReleaseNodeHold(ctx context.Context, st store.Store, bus events.Bus, nodeID, operatorID, releaseReason string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if operatorID == "" {
		operatorID = "operator:review"
	}

	holdRec, err := store.GetHold(ctx, st, nodeID)
	if err != nil {
		return err
	}
	if holdRec != nil {
		holdRec.Active = false
		t := now
		holdRec.ReleasedAt = &t
		holdRec.ReleaseReason = releaseReason
		holdRec.ReleaseOperator = operatorID
		if err := store.SaveHold(ctx, st, holdRec); err != nil {
			return err
		}
	}

	if err := st.WithLock(func(tx *store.Tx) error {
		rec, ok := tx.Nodes[nodeID]
		if !ok {
			return store.ErrNotFound
		}
		if rec.Status == "quarantined" {
			rec.Status = "offline"
		}
		prov := 10
		rec.Rank = &prov
		rec.RankScore = float64(prov)
		rec.RankUpdatedAt = &now
		rec.HoldUntil = nil
		for _, lot := range tx.EarningLots {
			if lot.NodeID == nodeID && (lot.Status == "held" || lot.HoldUntil != nil) {
				if lot.Status == "held" {
					lot.Status = "pending"
					lot.HoldGeneration++
				}
				lot.MaturesAt = now
				lot.HoldUntil = nil
				lot.HoldReason = nil
			}
		}
		store.EmitEventLocked(tx, rec.OwnerAccountID, "nodes", nodeID)
		return nil
	}); err != nil {
		return err
	}

	_ = events.AppendOutbox(ctx, st, bus, events.StreamOutboxNode, events.TopicNodeEvents, nodeID, events.EventEnvelope{
		V:          1,
		EventID:    uuid.NewString(),
		EventType:  "node.hold_released",
		OccurredAt: now.Format(time.RFC3339Nano),
		ObservedAt: now.Format(time.RFC3339Nano),
		NodeID:     &nodeID,
		Payload: map[string]any{
			"operator_id":    operatorID,
			"release_reason": releaseReason,
		},
	})
	return nil
}
