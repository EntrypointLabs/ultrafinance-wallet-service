// The worker that carries out hypercore_action movements. One pass opens a leg attempt under a row lock (nonce,
// gate, intent, and the hl:<sender>:<nonce> reference the chain reader matches) and commits; every send, resends
// included, passes the gate again; the outcome and the Completer's ledger post share one transaction. A rerun
// reuses the stored nonce and checks ledger updates first. A movement whose pass fails waits in work_backoff, so a
// stuck movement never blocks the ones behind it.

package movement

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/nonce"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
)

const (
	defaultBatch   = 20
	operationSend  = "usd_send"
	targetLeg      = "movement_leg"
	failureRefused = "venue_refused"
	failureLedger  = "ledger_refused"
	firstLegSeq    = 1
	landedLookBack = time.Minute
	sendLease      = 30 * time.Second
	backoffPrefix  = "movement_worker:"
)

var ErrNoCompleter = errors.New("movement: no completer for this movement kind")

var ErrUnsupported = errors.New("movement: route or endpoints not handled by this worker")

// Mover sends USDC inside HyperCore and reads back what landed, so the worker never holds a key.
type Mover interface {
	UsdSend(ctx context.Context, from, to string, amount model.Amount, decimals int16, nonce int64) error
	Landed(ctx context.Context, from, to string, amount model.Amount, decimals int16, nonce int64, since time.Time) (string, bool, error)
	Withdrawable(ctx context.Context, account string, decimals int16) (model.Amount, error)
}

// Gate is the last check before signing: app pause, wallet status, open mismatches and till caps.
type Gate interface {
	Check(ctx context.Context, db bun.IDB, mv model.Movement, leg model.MovementLeg, from signing.Party, lockCaps bool) error
}

// Completer is the owner of a movement kind: it posts the ledger and webhook when the movement finishes.
type Completer interface {
	Confirmed(ctx context.Context, tx bun.Tx, m model.Movement) error
	Failed(ctx context.Context, tx bun.Tx, m model.Movement, code string) error
}

// Worker carries out open hypercore_action movements.
type Worker struct {
	db         *bun.DB
	mover      Mover
	gate       Gate
	completers map[string]Completer
	log        *zap.Logger
	now        func() time.Time
	batch      int
	lease      time.Duration
	alerts     Alerter
	sol        *SolanaOptions
}

// SignError is a usdSend that failed while getting the signature, so nothing reached Hyperliquid.
type SignError struct {
	Err error
}

// Error describes the failed signature.
func (e *SignError) Error() string {
	return "movement: sign usdSend: " + e.Err.Error()
}

// Unwrap returns the signer's error.
func (e *SignError) Unwrap() error {
	return e.Err
}

// retryable reports whether signing again may work: Privy was busy, failing or unreachable, not refusing by policy or request.
func (e *SignError) retryable() bool {
	var api *privy.APIError
	if errors.As(e.Err, &api) {
		return api.Retryable() && !errors.Is(api, privy.ErrPolicyViolation)
	}
	return true
}

// attempt is one leg attempt ready to send, with everything needed to send it again.
type attempt struct {
	movement model.Movement
	leg      model.MovementLeg
	from     signing.Party
	to       string
	ref      string
	decimals int16
	mint     string
	done     bool
	feeAsset *int
	fee      *model.Amount
}

// sendIntent is what the provider_call row records for a usdSend.
type sendIntent struct {
	From   string       `json:"from"`
	To     string       `json:"to"`
	Amount model.Amount `json:"amount"`
	Nonce  int64        `json:"nonce"`
}

// NewWorker returns a Worker; completers are keyed by movement kind (fund_customer, customer_return).
func NewWorker(db *bun.DB, mover Mover, gate Gate, completers map[string]Completer, log *zap.Logger) *Worker {
	return &Worker{db: db, mover: mover, gate: gate, completers: completers, log: log, now: time.Now, batch: defaultBatch, lease: sendLease}
}

// WithAlerter sets who hears about a movement whose ledger post was refused; without one it is only logged.
func (w *Worker) WithAlerter(a Alerter) *Worker {
	w.alerts = a
	return w
}

// WithSendLease sets how long a replica owns a send before another may resend it after checking it did not land.
func (w *Worker) WithSendLease(d time.Duration) *Worker {
	w.lease = d
	return w
}

// RunOnce processes one batch of open movements not waiting out a failure, oldest first, and returns how many it looked at.
func (w *Worker) RunOnce(ctx context.Context) (int, error) {
	var ids []uuid.UUID
	q := w.db.NewSelect().Model((*model.Movement)(nil)).Column("id").
		WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			q = q.Where("route = ?", RouteHyperCoreAction)
			if w.sol != nil {
				q = q.WhereOr("route = ? and kind in (?)", transit.RouteSameChain, bun.In(solanaKinds))
			}
			return q
		}).
		Where("status in (?)", bun.In([]string{StatusRequested, StatusQueued, StatusInProgress}))
	err := backoff.Ready(q, backoffPrefix, "movement.id").Order("created_at", "id").Limit(int64(w.batch)).Scan(ctx, &ids)
	if err != nil {
		return 0, fmt.Errorf("movement: list open: %w", err)
	}
	for _, id := range ids {
		if err := w.record(ctx, id, w.Process(ctx, id)); err != nil {
			w.log.Warn("movement not finished this pass", zap.Stringer("movement_id", id), zap.Error(err))
		}
	}
	return len(ids), nil
}

// record makes a movement whose pass failed wait before its next one, and forgets the wait once a pass succeeds.
func (w *Worker) record(ctx context.Context, id uuid.UUID, err error) error {
	key := backoffPrefix + id.String()
	if err == nil {
		return backoff.Cleared(ctx, w.db, key)
	}
	if _, berr := backoff.Failed(ctx, w.db, key, err); berr != nil {
		return errors.Join(err, berr)
	}
	return err
}

// Process moves one movement as far as it can go now; it is safe to call any number of times.
func (w *Worker) Process(ctx context.Context, id uuid.UUID) error {
	a, err := w.prepare(ctx, id)
	if err != nil || a == nil {
		return err
	}
	if isSolana(a.movement) {
		return w.processSolana(ctx, a)
	}
	if a.done {
		return w.confirm(ctx, a)
	}
	if a.leg.Status == LegBroadcast {
		landed, err := w.landed(ctx, a)
		if err != nil {
			return err
		}
		if landed {
			return w.confirm(ctx, a)
		}
	}
	claimed, err := w.claimSend(ctx, a)
	if err != nil || !claimed {
		return err
	}
	sendErr := w.mover.UsdSend(signing.ForMovement(ctx, a.movement, a.leg), a.leg.SignerAddress, a.to, a.movement.Amount, a.decimals, *a.leg.Nonce)
	if sendErr == nil {
		return w.confirm(ctx, a)
	}
	if errors.Is(sendErr, venue.ErrUnconfirmed) {
		return w.markUnknown(ctx, a, sendErr)
	}
	var signErr *SignError
	if errors.As(sendErr, &signErr) && signErr.retryable() {
		return sendErr
	}
	landed, err := w.landed(ctx, a)
	if err != nil {
		return errors.Join(sendErr, err)
	}
	if landed {
		return w.confirm(ctx, a)
	}
	return w.fail(ctx, a, sendErr)
}

// prepare locks the movement and returns its current attempt, opening a new one if none is in flight.
func (w *Worker) prepare(ctx context.Context, id uuid.UUID) (*attempt, error) {
	var out *attempt
	err := w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var rows []model.Movement
		if err := tx.NewSelect().Model(&rows).Where("id = ?", id).For("update skip locked").Scan(ctx); err != nil {
			return fmt.Errorf("movement: claim: %w", err)
		}
		if len(rows) == 0 {
			return nil
		}
		m := rows[0]
		if Closed(m.Status) {
			return nil
		}
		from, to, err := w.parties(ctx, tx, m)
		if err != nil {
			return err
		}
		var asset model.Asset
		if err := tx.NewSelect().Model(&asset).Where("id = ?", m.AssetID).Scan(ctx); err != nil {
			return fmt.Errorf("movement: read asset: %w", err)
		}
		last, found, err := latestLeg(ctx, tx, m.ID)
		if err != nil {
			return err
		}
		a := &attempt{movement: m, from: from, to: to, decimals: asset.Decimals, mint: ledger.Value(asset.ContractAddress)}
		if found && last.Status != LegFailed && last.Status != transit.LegDropped {
			a.leg, a.done = last, last.Status == LegConfirmed
			out = a
			return nil
		}
		open := w.openLeg
		if isSolana(m) {
			open = w.openSolanaLeg(asset.ChainID)
		}
		leg, err := open(ctx, tx, m, from, last.Attempt+1)
		if err != nil {
			return err
		}
		a.leg = leg
		out = a
		return nil
	})
	return out, err
}

// openLeg takes a nonce, marks the movement in_progress, runs the signing gate, and writes the leg, named by sender and nonce, and its provider_call intent.
func (w *Worker) openLeg(ctx context.Context, tx bun.Tx, m model.Movement, from signing.Party, n int16) (model.MovementLeg, error) {
	if err := nonce.AtLeast(ctx, tx, ChainHyperCore, from.Address, w.now().UnixMilli()); err != nil {
		return model.MovementLeg{}, err
	}
	next, err := nonce.Take(ctx, tx, ChainHyperCore, from.Address)
	if err != nil {
		return model.MovementLeg{}, err
	}
	ref := signing.HyperCoreRef(from.Address, next)
	return w.startLeg(ctx, tx, m, from, model.MovementLeg{
		ID: store.NewID(), MovementID: m.ID, Seq: firstLegSeq, Attempt: n, ChainID: ChainHyperCore,
		Action: ActionHyperCoreSend, SignerAddress: from.Address, Nonce: &next, TxHash: &ref, Status: LegSigning,
	})
}

// startLeg marks the movement in_progress, runs the signing gate, and writes the new leg and its provider_call intent.
func (w *Worker) startLeg(ctx context.Context, tx bun.Tx, m model.Movement, from signing.Party, leg model.MovementLeg) (model.MovementLeg, error) {
	_, err := tx.NewUpdate().Model((*model.Movement)(nil)).
		Set("status = ?", StatusInProgress).Set("updated_at = now()").
		Where("id = ?", m.ID).Where("status in (?)", bun.In([]string{StatusRequested, StatusQueued})).
		Exec(ctx)
	if err != nil {
		return model.MovementLeg{}, fmt.Errorf("movement: mark in progress: %w", err)
	}
	m.Status = StatusInProgress
	if err := w.gate.Check(ctx, tx, m, leg, from, true); err != nil {
		return model.MovementLeg{}, err
	}
	if _, err := tx.NewInsert().Model(&leg).Returning("*").Exec(ctx); err != nil {
		return model.MovementLeg{}, store.Wrap(err)
	}
	if _, err := w.intent(ctx, tx, m, leg); err != nil {
		return model.MovementLeg{}, err
	}
	return leg, nil
}

// intent writes or reads back the provider_call row for a leg's usdSend or Solana transfer; platform movements have none.
func (w *Worker) intent(ctx context.Context, db bun.IDB, m model.Movement, leg model.MovementLeg) (*model.ProviderCall, error) {
	if m.AppID == nil {
		return nil, nil
	}
	in := providercall.Intent{
		AppID: m.AppID, Provider: providercall.ProviderHyperliquid, Operation: operationSend,
		IdempotencyKey: operationSend + ":" + leg.ID.String(), TargetType: targetLeg, TargetID: &leg.ID,
	}
	if leg.Action == transit.ActionTransfer {
		in.Provider, in.Operation, in.IdempotencyKey = providercall.ProviderPrivy, transit.ActionTransfer, "leg:"+leg.ID.String()
		in.Request = solanaIntent{MovementID: m.ID, From: leg.SignerAddress, Amount: m.Amount, Attempt: leg.Attempt}
	} else {
		in.Request = sendIntent{From: leg.SignerAddress, Amount: m.Amount, Nonce: *leg.Nonce}
	}
	call, err := providercall.Begin(ctx, db, in)
	if err != nil {
		return nil, err
	}
	return &call, nil
}

// parties works out who signs and where the coins go for the supported movement shapes.
func (w *Worker) parties(ctx context.Context, db bun.IDB, m model.Movement) (signing.Party, string, error) {
	if isSolana(m) && w.sol != nil {
		return solanaParties(ctx, db, m)
	}
	if m.Route != RouteHyperCoreAction {
		return signing.Party{}, "", ErrUnsupported
	}
	if m.Kind == KindBuilderSweep && m.AppID == nil && m.FromPlatformWalletID != nil && m.ToPlatformWalletID != nil {
		from, err := platformParty(ctx, db, *m.FromPlatformWalletID)
		if err != nil {
			return signing.Party{}, "", err
		}
		till, err := platformParty(ctx, db, *m.ToPlatformWalletID)
		return from, till.Address, err
	}
	if m.AppID == nil {
		return signing.Party{}, "", ErrUnsupported
	}
	switch {
	case m.FromPlatformWalletID != nil && m.ToVenueAccountID != nil:
		from, err := platformParty(ctx, db, *m.FromPlatformWalletID)
		if err != nil {
			return signing.Party{}, "", err
		}
		to, err := venueAddress(ctx, db, *m.AppID, *m.ToVenueAccountID)
		return from, to, err
	case m.FromVenueAccountID != nil && m.ToPlatformWalletID != nil:
		from, err := customerParty(ctx, db, *m.AppID, *m.FromVenueAccountID, familyEVM)
		if err != nil {
			return signing.Party{}, "", err
		}
		till, err := platformParty(ctx, db, *m.ToPlatformWalletID)
		return from, till.Address, err
	}
	return signing.Party{}, "", ErrUnsupported
}

// platformParty reads one of our platform wallets, a till or the builder, as a signing party.
func platformParty(ctx context.Context, db bun.IDB, id uuid.UUID) (signing.Party, error) {
	var pw model.PlatformWallet
	if err := db.NewSelect().Model(&pw).Where("id = ?", id).Scan(ctx); err != nil {
		return signing.Party{}, fmt.Errorf("movement: read platform wallet: %w", err)
	}
	if pw.Address == nil || pw.PrivyWalletID == nil {
		return signing.Party{}, ErrUnsupported
	}
	return signing.Party{
		Address: *pw.Address, PrivyWalletID: *pw.PrivyWalletID, PlatformWalletID: &pw.ID,
		PlatformRole: pw.Role, Status: pw.Status,
	}, nil
}

// customerParty reads the customer wallet of a chain family behind a venue account as a signing party.
func customerParty(ctx context.Context, db bun.IDB, appID int, venueAccountID uuid.UUID, family string) (signing.Party, error) {
	address, err := venueAddress(ctx, db, appID, venueAccountID)
	if err != nil {
		return signing.Party{}, err
	}
	var cw model.CustomerWallet
	err = db.NewSelect().Model(&cw).Where("app_id = ?", appID).Where("chain_family = ?", family).Where("address = ?", address).Scan(ctx)
	if err != nil {
		return signing.Party{}, fmt.Errorf("movement: read customer wallet: %w", err)
	}
	return signing.Party{Address: cw.Address, PrivyWalletID: cw.PrivyWalletID, Status: cw.Status}, nil
}

// venueAddress returns a venue account's address on the venue.
func venueAddress(ctx context.Context, db bun.IDB, appID int, id uuid.UUID) (string, error) {
	var va model.VenueAccount
	if err := db.NewSelect().Model(&va).Where("app_id = ?", appID).Where("id = ?", id).Scan(ctx); err != nil {
		return "", fmt.Errorf("movement: read venue account: %w", err)
	}
	return va.AccountAddress, nil
}

// latestLeg returns the newest attempt of a movement's single step, if there is one.
func latestLeg(ctx context.Context, db bun.IDB, movementID uuid.UUID) (model.MovementLeg, bool, error) {
	var legs []model.MovementLeg
	err := db.NewSelect().Model(&legs).Where("movement_id = ?", movementID).Where("seq = ?", firstLegSeq).
		OrderExpr("attempt desc").Limit(1).Scan(ctx)
	if err != nil {
		return model.MovementLeg{}, false, fmt.Errorf("movement: read latest leg: %w", err)
	}
	if len(legs) == 0 {
		return model.MovementLeg{}, false, nil
	}
	return legs[0], true, nil
}

// landed asks the venue whether this attempt's send already went through, keeping the reference it was found under.
func (w *Worker) landed(ctx context.Context, a *attempt) (bool, error) {
	since := a.leg.CreatedAt.Add(-landedLookBack)
	ref, ok, err := w.mover.Landed(ctx, a.leg.SignerAddress, a.to, a.movement.Amount, a.decimals, *a.leg.Nonce, since)
	if ok {
		a.ref = ref
	}
	return ok, err
}

// claimSend lets one replica per lease send an attempt, moving the leg to broadcast only from signing or a lapsed broadcast, and only if the gate still passes.
func (w *Worker) claimSend(ctx context.Context, a *attempt) (bool, error) {
	claimed := false
	err := w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := w.gate.Check(ctx, tx, a.movement, a.leg, a.from, false); err != nil {
			return err
		}
		res, err := tx.NewUpdate().Model((*model.MovementLeg)(nil)).
			Set("status = ?", LegBroadcast).Set("broadcast_at = coalesce(broadcast_at, now())").Set("updated_at = now()").
			Where("id = ?", a.leg.ID).
			WhereGroup(" AND ", func(q *bun.UpdateQuery) *bun.UpdateQuery {
				return q.Where("status = ?", LegSigning).
					WhereOr("status = ? and updated_at < now() - ?::interval", LegBroadcast, w.lease.String())
			}).
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("movement: claim send: %w", err)
		}
		n, _ := res.RowsAffected()
		claimed = n == 1
		return nil
	})
	if err != nil {
		return false, err
	}
	a.leg.Status = LegBroadcast
	return claimed, nil
}

// markUnknown keeps the leg broadcast and marks the provider call unknown, for the next pass to check.
func (w *Worker) markUnknown(ctx context.Context, a *attempt, cause error) error {
	w.log.Warn("send outcome unknown, will check before resending", zap.Stringer("movement_id", a.movement.ID), zap.Error(cause))
	call, err := w.intent(ctx, w.db, a.movement, a.leg)
	if err != nil || call == nil {
		return err
	}
	return providercall.MarkUnknown(ctx, w.db, *call, cause)
}

// confirm records the leg and movement as done and lets the owner post the ledger, all in one transaction.
func (w *Worker) confirm(ctx context.Context, a *attempt) error {
	completer, ok := w.completers[a.movement.Kind]
	if !ok {
		return ErrNoCompleter
	}
	err := w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := w.confirmLeg(ctx, tx, a); err != nil {
			return err
		}
		m, moved, err := closeMovement(ctx, tx, a.movement.ID, StatusCompleted, nil)
		if err != nil || !moved {
			return err
		}
		return completer.Confirmed(ctx, tx, m)
	})
	if errors.Is(err, ledger.ErrInsufficientFunds) {
		return w.refused(ctx, a, phaseConfirmed, err)
	}
	return err
}

// confirmLeg marks the leg confirmed and its intent succeeded, under the reference Hyperliquid's ledger showed when it found the send.
func (w *Worker) confirmLeg(ctx context.Context, tx bun.Tx, a *attempt) error {
	ref := a.ref
	if ref == "" {
		ref = signing.HyperCoreRef(a.leg.SignerAddress, *a.leg.Nonce)
	}
	_, err := withFee(tx.NewUpdate().Model((*model.MovementLeg)(nil)), a).
		Set("status = ?", LegConfirmed).Set("tx_hash = ?", ref).
		Set("confirmed_at = coalesce(confirmed_at, now())").Set("updated_at = now()").
		Where("id = ?", a.leg.ID).Where("status <> ?", LegConfirmed).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("movement: confirm leg: %w", err)
	}
	call, err := w.intent(ctx, tx, a.movement, a.leg)
	if err != nil || call == nil {
		return err
	}
	return providercall.MarkSucceeded(ctx, tx, *call, ref)
}

// fail records a clear refusal on the leg and movement and lets the owner undo its effect, in one transaction.
func (w *Worker) fail(ctx context.Context, a *attempt, cause error) error {
	completer, ok := w.completers[a.movement.Kind]
	if !ok {
		return ErrNoCompleter
	}
	err := w.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := w.failLeg(ctx, tx, a, cause); err != nil {
			return err
		}
		code := failureRefused
		m, moved, err := closeMovement(ctx, tx, a.movement.ID, StatusFailed, &code)
		if err != nil || !moved {
			return err
		}
		return completer.Failed(ctx, tx, m, code)
	})
	if errors.Is(err, ledger.ErrInsufficientFunds) {
		err = w.refused(ctx, a, phaseFailed, err)
	}
	return errors.Join(cause, err)
}

// failLeg marks the leg failed with the cause and its intent failed.
func (w *Worker) failLeg(ctx context.Context, tx bun.Tx, a *attempt, cause error) error {
	_, err := withFee(tx.NewUpdate().Model((*model.MovementLeg)(nil)), a).
		Set("status = ?", LegFailed).Set("error = ?", cause.Error()).Set("updated_at = now()").
		Where("id = ?", a.leg.ID).Where("status <> ?", LegConfirmed).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("movement: fail leg: %w", err)
	}
	call, err := w.intent(ctx, tx, a.movement, a.leg)
	if err != nil || call == nil {
		return err
	}
	return providercall.MarkFailed(ctx, tx, *call, cause)
}

// closeMovement moves an open movement to a final status and returns it; moved is false if it was already closed.
func closeMovement(ctx context.Context, tx bun.Tx, id uuid.UUID, status string, code *string) (model.Movement, bool, error) {
	var m model.Movement
	q := tx.NewUpdate().Model(&m).Set("status = ?", status).Set("failure_code = ?", code).Set("updated_at = now()").
		Where("id = ?", id).Where("status not in (?)", bun.In([]string{StatusCompleted, StatusFailed, StatusCancelled})).
		Returning("*")
	if status == StatusCompleted {
		q = q.Set("completed_at = now()")
	}
	res, err := q.Exec(ctx)
	if err != nil {
		return model.Movement{}, false, fmt.Errorf("movement: close: %w", err)
	}
	n, _ := res.RowsAffected()
	return m, n == 1, nil
}
