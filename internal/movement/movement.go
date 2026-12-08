// Package movement holds movement kinds, statuses and routes, the API view of a movement and its legs, and the reads
// behind GET /v1/movements: a keyset page of an app's movements, newest first, and one movement with every leg attempt
// in order.
package movement

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

const (
	KindFundCustomer   = "fund_customer"
	KindCustomerReturn = "customer_return"
	KindBuilderSweep   = ledger.KindBuilderSweep
)

const (
	StatusRequested  = "requested"
	StatusQueued     = "queued"
	StatusInProgress = "in_progress"
	StatusCompleted  = "completed"
	StatusFailed     = "failed"
	StatusCancelled  = "cancelled"
)

const (
	RouteHyperCoreAction = "hypercore_action"
	ActionHyperCoreSend  = "hypercore_send"
	ChainHyperCore       = "hypercore"
)

const (
	LegPending   = "pending"
	LegSigning   = "signing"
	LegBroadcast = "broadcast"
	LegConfirmed = "confirmed"
	LegFailed    = "failed"
)

// LegView is one attempt at one step of a movement, as the API shows it.
type LegView struct {
	ID          uuid.UUID  `json:"id"`
	Seq         int16      `json:"seq"`
	Attempt     int16      `json:"attempt"`
	ChainID     string     `json:"chain_id"`
	Action      string     `json:"action"`
	Status      string     `json:"status"`
	TxHash      *string    `json:"tx_hash,omitempty"`
	Error       *string    `json:"error,omitempty"`
	BroadcastAt *time.Time `json:"broadcast_at,omitempty"`
	ConfirmedAt *time.Time `json:"confirmed_at,omitempty"`
}

// View is a movement as the API shows it to the business that owns it.
type View struct {
	ID          uuid.UUID    `json:"id"`
	Kind        string       `json:"kind"`
	CustomerID  *uuid.UUID   `json:"customer_id,omitempty"`
	AssetID     int          `json:"asset_id"`
	Amount      model.Amount `json:"amount"`
	Route       string       `json:"route"`
	Status      string       `json:"status"`
	FailureCode *string      `json:"failure_code,omitempty"`
	CompletedAt *time.Time   `json:"completed_at,omitempty"`
	CreatedAt   time.Time    `json:"created_at"`
	Legs        []LegView    `json:"legs,omitempty"`
}

// Closed reports whether a movement status is final.
func Closed(status string) bool {
	return status == StatusCompleted || status == StatusFailed || status == StatusCancelled
}

// ToView turns a movement row and its legs into the API view.
func ToView(m model.Movement, legs []model.MovementLeg) View {
	v := View{
		ID: m.ID, Kind: m.Kind, CustomerID: m.CustomerID, AssetID: m.AssetID, Amount: m.Amount,
		Route: m.Route, Status: m.Status, FailureCode: m.FailureCode, CompletedAt: m.CompletedAt, CreatedAt: m.CreatedAt,
	}
	for _, l := range legs {
		v.Legs = append(v.Legs, LegView{
			ID: l.ID, Seq: l.Seq, Attempt: l.Attempt, ChainID: l.ChainID, Action: l.Action, Status: l.Status,
			TxHash: l.TxHash, Error: l.Error, BroadcastAt: l.BroadcastAt, ConfirmedAt: l.ConfirmedAt,
		})
	}
	return v
}

// Filter narrows a movement list to one customer when CustomerID is set.
type Filter struct {
	CustomerID *uuid.UUID
}

// List returns one page of an app's movements, newest first, with one extra row to tell if more follow.
func List(ctx context.Context, db bun.IDB, appID int, f Filter, page store.Page) ([]model.Movement, error) {
	var rows []model.Movement
	q := db.NewSelect().Model(&rows).Where("app_id = ?", appID).OrderExpr("id desc").Limit(int64(page.Limit) + 1)
	if f.CustomerID != nil {
		q = q.Where("customer_id = ?", *f.CustomerID)
	}
	if page.After != uuid.Nil {
		q = q.Where("id < ?", page.After)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, fmt.Errorf("movement: list: %w", err)
	}
	return rows, nil
}

// Get returns one movement of an app with all its leg attempts, or store.ErrNotFound.
func Get(ctx context.Context, db bun.IDB, appID int, id uuid.UUID) (model.Movement, []model.MovementLeg, error) {
	var m model.Movement
	if err := db.NewSelect().Model(&m).Where("app_id = ?", appID).Where("id = ?", id).Scan(ctx); err != nil {
		return model.Movement{}, nil, store.Wrap(err)
	}
	legs, err := Legs(ctx, db, id)
	return m, legs, err
}

// Legs returns every leg attempt of a movement in step and attempt order.
func Legs(ctx context.Context, db bun.IDB, movementID uuid.UUID) ([]model.MovementLeg, error) {
	var legs []model.MovementLeg
	err := db.NewSelect().Model(&legs).Where("movement_id = ?", movementID).Order("seq", "attempt").Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("movement: read legs: %w", err)
	}
	return legs, nil
}
