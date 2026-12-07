// What the worker does when the ledger refuses a movement's closing post because a balance would go below zero,
// for example a refund after the customer lost the money trading. Retrying cannot help, so the worker records the
// leg's real outcome, closes the movement failed with ledger_refused, writes an audit event and the owner's
// failure webhook in one transaction, and only then alerts staff, who settle it by hand. No receivable is booked.

package movement

import (
	"context"
	"fmt"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These say which outcome the refused post was recording.
const (
	phaseConfirmed     = "confirmed"
	phaseFailed        = "failed"
	actionLedgerRefuse = "movement.ledger_refused"
	targetMovement     = "movement"
)

// Alerter tells staff about a movement whose ledger post was refused.
type Alerter interface {
	LedgerRefused(ctx context.Context, r Refusal) error
}

// Refusal describes a movement the ledger would not close, for staff to settle by hand.
type Refusal struct {
	MovementID uuid.UUID
	AppID      *int
	Kind       string
	Phase      string
	Cause      string
}

// Stuck is what a Completer may add to announce a movement closed as ledger_refused, inside the same transaction.
type Stuck interface {
	Refused(ctx context.Context, tx bun.Tx, m model.Movement) error
}

// refusalView is what the audit event records about a refused movement.
type refusalView struct {
	Movement View   `json:"movement"`
	Phase    string `json:"phase"`
	Cause    string `json:"cause"`
}

// workerActor is the actor recorded for changes the worker makes on its own.
var workerActor = audit.Actor{Type: audit.ActorSystem, ID: "movement-worker"}

// refused closes the movement as ledger_refused once and alerts staff; a replica that finds it closed does nothing.
func (w *Worker) refused(ctx context.Context, a *attempt, phase string, cause error) error {
	var closed model.Movement
	moved := false
	err := w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		if phase == phaseConfirmed {
			err = w.confirmLeg(ctx, tx, a)
		} else {
			err = w.failLeg(ctx, tx, a, cause)
		}
		if err != nil {
			return err
		}
		code := failureLedger
		closed, moved, err = closeMovement(ctx, tx, a.movement.ID, StatusFailed, &code)
		if err != nil || !moved {
			return err
		}
		if closed.AppID != nil {
			view := refusalView{Movement: ToView(closed, nil), Phase: phase, Cause: cause.Error()}
			e := audit.App(*closed.AppID, workerActor, actionLedgerRefuse, targetMovement, closed.ID.String()).With(nil, view)
			if err := audit.Record(ctx, tx, e); err != nil {
				return err
			}
		}
		if s, ok := w.completers[closed.Kind].(Stuck); ok {
			return s.Refused(ctx, tx, closed)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("movement: close refused movement: %w", err)
	}
	if !moved {
		return nil
	}
	w.log.Error("movement closed: ledger refused its post", zap.Stringer("movement_id", closed.ID), zap.String("phase", phase), zap.Error(cause))
	if w.alerts == nil {
		return nil
	}
	r := Refusal{MovementID: closed.ID, AppID: closed.AppID, Kind: closed.Kind, Phase: phase, Cause: cause.Error()}
	if err := w.alerts.LedgerRefused(ctx, r); err != nil {
		w.log.Error("staff alert for refused movement failed", zap.Stringer("movement_id", closed.ID), zap.Error(err))
	}
	return nil
}
