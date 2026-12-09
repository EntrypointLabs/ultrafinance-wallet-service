// Package staffledger runs staff ledger operations on a uf_platform connection. Each posting keys itself on what it
// acts on, takes ledger_post's advisory lock on that key, audits the first time only and posts last. A claim and a
// return of one unattributed transfer share its lock, so only one happens. Results are stamped resolved on
// uf_reconciler, the only role allowed to.
package staffledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/housekeeping"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/reconcile"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
)

// These are the withdrawal sources staff may choose.
const (
	SourceEquity  = "equity"
	SourceRevenue = "revenue"
)

// reasonReturn is the reason code recorded on the posting of an unattributed return.
const reasonReturn = "unattributed_return"

var ErrLedgerMoved = errors.New("staffledger: the ledger changed since this result; run reconciliation again")

var ErrNotUnattributed = errors.New("staffledger: this transfer has no unattributed receipt to act on")

var ErrNoBusiness = errors.New("staffledger: this transfer is not tied to a business yet")

var ErrReturnInProgress = fmt.Errorf("staffledger: this transfer is being sent back to its sender, so it cannot be claimed: %w", store.ErrConflict)

var ErrAlreadyReturned = fmt.Errorf("staffledger: this transfer was already sent back to its sender, so it cannot be claimed: %w", store.ErrConflict)

// Runner starts a reconciliation run.
type Runner interface {
	Run(ctx context.Context, scope reconcile.Scope) (model.ReconciliationRun, error)
}

// ReturnRequester records a staff request and starts the return of unattributed funds in one transaction, starting one movement per transfer or attempt.
type ReturnRequester interface {
	RequestReturn(ctx context.Context, onchainTransferID uuid.UUID, actor audit.Actor, reason string) error
	RetryReturn(ctx context.Context, onchainTransferID uuid.UUID, attempt int, actor audit.Actor, reason string) (model.Movement, bool, error)
}

// ReturnPosting is a confirmed return of unattributed funds to record in the ledger.
type ReturnPosting struct {
	OnchainTransferID uuid.UUID
	MovementID        uuid.UUID
	Staff             uuid.UUID
}

// Service runs every staff ledger operation.
type Service struct {
	platform bun.IDB
	recon    bun.IDB
	runner   Runner
	periods  *housekeeping.Periods
	returns  ReturnRequester
}

// NewService returns a Service posting through platform (uf_platform) and stamping results through recon (uf_reconciler).
func NewService(platform, recon bun.IDB, runner Runner, returns ReturnRequester) *Service {
	return &Service{platform: platform, recon: recon, runner: runner, periods: housekeeping.NewPeriods(platform), returns: returns}
}

// post records event the first time and posts req, both in one transaction, and returns the ledger transaction id.
func (s *Service) post(ctx context.Context, event audit.Event, prepare func(ctx context.Context, tx bun.Tx) (ledger.PostRequest, error)) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.platform.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		req, err := prepare(ctx, tx)
		if err != nil {
			return err
		}
		if err := lockKey(ctx, tx, "ledger:"+req.IdempotencyKey); err != nil {
			return err
		}
		seen, err := tx.NewSelect().Table("ledger_transaction").Where("idempotency_key = ?", req.IdempotencyKey).Exists(ctx)
		if err != nil {
			return err
		}
		if !seen {
			if err := audit.Record(ctx, tx, event); err != nil {
				return err
			}
		}
		id, err = ledger.Post(ctx, tx, req)
		return err
	})
	return id, err
}

// lockKey takes a transaction advisory lock on key, so replicas handling the same request queue behind each other; posts use the same lock ledger_post takes on its key.
func lockKey(ctx context.Context, tx bun.Tx, key string) error {
	return lock.AdvisoryXact(ctx, tx, key)
}

// staffPost fills in the fields every staff-only posting shares.
func staffPost(kind string, staff uuid.UUID, reason string, key string) ledger.PostRequest {
	return ledger.PostRequest{
		Kind:           kind,
		IdempotencyKey: key,
		ActorType:      ledger.ActorPlatformUser,
		ActorID:        staff.String(),
		ReasonCode:     reason,
	}
}

// SetAccountStatus freezes, unfreezes or closes a ledger account; asking for the status it already has changes nothing.
func (s *Service) SetAccountStatus(ctx context.Context, actor audit.Actor, id uuid.UUID, status, reason string) (model.LedgerAccount, error) {
	var account model.LedgerAccount
	err := s.platform.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockKey(ctx, tx, "ledger_account_status:"+id.String()); err != nil {
			return err
		}
		if err := tx.NewSelect().Model(&account).Where("id = ?", id).Scan(ctx); err != nil {
			return store.Wrap(err)
		}
		if account.Status == status {
			return nil
		}
		event := audit.Platform(actor, "ledger.account_status", "ledger_account", id.String()).
			With(map[string]string{"status": account.Status}, map[string]string{"status": status}).Because(reason)
		if err := audit.Record(ctx, tx, event); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "select ledger_set_account_status(?, ?, ?)", id, status, reason); err != nil {
			return store.Wrap(err)
		}
		return tx.NewSelect().Model(&account).Where("id = ?", id).Scan(ctx)
	})
	return account, err
}

// receipt is the unattributed_receipt posting of one on-chain transfer: where the coins sit and who is owed them.
type receipt struct {
	Transfer     model.OnchainTransfer
	Unattributed model.LedgerEntry
	Holding      model.LedgerEntry
}

// findReceipt loads an on-chain transfer and the two sides of its unattributed_receipt posting.
func findReceipt(ctx context.Context, db bun.IDB, transferID uuid.UUID) (receipt, error) {
	var r receipt
	if err := db.NewSelect().Model(&r.Transfer).Where("id = ?", transferID).Scan(ctx); err != nil {
		return r, store.Wrap(err)
	}
	var entries []model.LedgerEntry
	err := db.NewSelect().Model(&entries).
		Join("JOIN ledger_transaction AS t ON t.id = ledger_entry.ledger_transaction_id").
		Where("t.onchain_transfer_id = ?", transferID).
		Where("t.kind = ?", ledger.KindUnattributedReceipt).
		Scan(ctx)
	if err != nil {
		return r, store.Wrap(err)
	}
	for _, e := range entries {
		if e.Direction == ledger.Credit {
			r.Unattributed = e
		} else {
			r.Holding = e
		}
	}
	if len(entries) != 2 {
		return r, ErrNotUnattributed
	}
	return r, nil
}

// Claim credits unattributed funds to their business's treasury and marks the transfer claimed, refusing one that was or may still be sent back.
func (s *Service) Claim(ctx context.Context, actor audit.Actor, staff, transferID uuid.UUID, reason string) (uuid.UUID, error) {
	event := audit.Platform(actor, "ledger.unattributed_claim", "onchain_transfer", transferID.String()).Because(reason)
	return s.post(ctx, event, func(ctx context.Context, tx bun.Tx) (ledger.PostRequest, error) {
		t, err := transit.LockUnattributed(ctx, tx, transferID)
		if err != nil {
			return ledger.PostRequest{}, err
		}
		r, err := findReceipt(ctx, tx, transferID)
		if err != nil {
			return ledger.PostRequest{}, err
		}
		if r.Transfer.AppID == nil {
			return ledger.PostRequest{}, ErrNoBusiness
		}
		if t.Attribution != transit.AttributionClaimed {
			if err := markClaimed(ctx, tx, t); err != nil {
				return ledger.PostRequest{}, err
			}
		}
		treasury, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountBusinessTreasury, Unit: r.Unattributed.Unit, AppID: r.Transfer.AppID})
		if err != nil {
			return ledger.PostRequest{}, err
		}
		req := staffPost(ledger.KindUnattributedClaim, staff, reason, ledger.Key(ledger.KindUnattributedClaim, transferID))
		req.AppID, req.OnchainTransferID = r.Transfer.AppID, &transferID
		req.Entries = []ledger.Entry{
			{AccountID: r.Unattributed.LedgerAccountID, Direction: ledger.Debit, Amount: r.Unattributed.Amount},
			{AccountID: treasury.ID, Direction: ledger.Credit, Amount: r.Unattributed.Amount},
		}
		return req, nil
	})
}

// markClaimed marks a still unattributed transfer claimed, refusing it once returned or while a return of it could still pay.
func markClaimed(ctx context.Context, tx bun.Tx, t model.OnchainTransfer) error {
	if t.Attribution == "returned" {
		return ErrAlreadyReturned
	}
	if t.Attribution != transit.AttributionUnattributed {
		return ErrNotUnattributed
	}
	closed, err := transit.ReturnsClosed(ctx, tx, t.ID)
	if err != nil {
		return err
	}
	if !closed {
		return ErrReturnInProgress
	}
	_, err = tx.NewUpdate().Table("onchain_transfer").
		Set("attribution = ?", transit.AttributionClaimed).Set("updated_at = now()").
		Where("id = ?", t.ID).Where("attribution = ?", transit.AttributionUnattributed).Exec(ctx)
	return store.Wrap(err)
}

// RequestReturn checks the transfer has an unattributed receipt, then records the request and starts the return of its coins to their sender in one transaction.
func (s *Service) RequestReturn(ctx context.Context, actor audit.Actor, _, transferID uuid.UUID, reason string) error {
	if _, err := findReceipt(ctx, s.platform, transferID); err != nil {
		return err
	}
	return s.returns.RequestReturn(ctx, transferID, actor, reason)
}

// RetryReturn starts attempt number attempt of a failed return and audits it with it; asking again for the same attempt returns the same movement.
func (s *Service) RetryReturn(ctx context.Context, actor audit.Actor, transferID uuid.UUID, attempt int, reason string) (model.Movement, bool, error) {
	if _, err := findReceipt(ctx, s.platform, transferID); err != nil {
		return model.Movement{}, false, err
	}
	return s.returns.RetryReturn(ctx, transferID, attempt, actor, reason)
}

// PostReturn records, once the return movement is confirmed, that the unattributed coins left the reserve that paid them.
func (s *Service) PostReturn(ctx context.Context, p ReturnPosting) (uuid.UUID, error) {
	actor := audit.Actor{Type: ledger.ActorPlatformUser, ID: p.Staff.String()}
	event := audit.Platform(actor, "ledger.unattributed_return", "onchain_transfer", p.OnchainTransferID.String())
	return s.post(ctx, event, func(ctx context.Context, tx bun.Tx) (ledger.PostRequest, error) {
		r, err := findReceipt(ctx, tx, p.OnchainTransferID)
		if err != nil {
			return ledger.PostRequest{}, err
		}
		var mv model.Movement
		if err := tx.NewSelect().Model(&mv).Where("id = ?", p.MovementID).Scan(ctx); err != nil {
			return ledger.PostRequest{}, store.Wrap(err)
		}
		if mv.FromPlatformWalletID == nil {
			return ledger.PostRequest{}, store.ErrInvalid
		}
		paidFrom, err := walletHolding(ctx, tx, *mv.FromPlatformWalletID, mv.AssetID, "")
		if err != nil {
			return ledger.PostRequest{}, err
		}
		req := staffPost(ledger.KindUnattributedReturn, p.Staff, reasonReturn, ledger.Key(ledger.KindUnattributedReturn, p.OnchainTransferID))
		req.AppID, req.MovementID, req.OnchainTransferID = r.Transfer.AppID, &p.MovementID, &p.OnchainTransferID
		req.Entries = []ledger.Entry{
			{AccountID: r.Unattributed.LedgerAccountID, Direction: ledger.Debit, Amount: r.Unattributed.Amount},
			{AccountID: paidFrom.ID, Direction: ledger.Credit, Amount: r.Unattributed.Amount},
		}
		return req, nil
	})
}

// Reverse posts the exact mirror of a ledger transaction; a transaction can be reversed once.
func (s *Service) Reverse(ctx context.Context, actor audit.Actor, staff, txID uuid.UUID, reason string) (uuid.UUID, error) {
	event := audit.Platform(actor, "ledger.reversal", "ledger_transaction", txID.String()).Because(reason)
	return s.post(ctx, event, func(ctx context.Context, tx bun.Tx) (ledger.PostRequest, error) {
		var original model.LedgerTransaction
		if err := tx.NewSelect().Model(&original).Where("id = ?", txID).Scan(ctx); err != nil {
			return ledger.PostRequest{}, store.Wrap(err)
		}
		var entries []model.LedgerEntry
		if err := tx.NewSelect().Model(&entries).Where("ledger_transaction_id = ?", txID).OrderExpr("seq").Scan(ctx); err != nil {
			return ledger.PostRequest{}, err
		}
		req := staffPost(ledger.KindReversal, staff, reason, ledger.Key(ledger.KindReversal, txID))
		req.AppID, req.CustomerID, req.ReversesTransactionID = original.AppID, original.CustomerID, &txID
		for _, e := range entries {
			req.Entries = append(req.Entries, ledger.Entry{AccountID: e.LedgerAccountID, Direction: opposite(e.Direction), Amount: e.Amount, MovementID: e.MovementID})
		}
		return req, nil
	})
}

// opposite returns the other side of an entry.
func opposite(direction string) string {
	if direction == ledger.Debit {
		return ledger.Credit
	}
	return ledger.Debit
}

// walletHolding loads a platform wallet and an asset on its chain and returns the wallet's holding account for that asset.
func walletHolding(ctx context.Context, tx bun.Tx, walletID uuid.UUID, assetID int, role string) (model.LedgerAccount, error) {
	var wallet model.PlatformWallet
	if err := tx.NewSelect().Model(&wallet).Where("id = ?", walletID).Scan(ctx); err != nil {
		return model.LedgerAccount{}, store.Wrap(err)
	}
	var asset model.Asset
	if err := tx.NewSelect().Model(&asset).Where("id = ?", assetID).Scan(ctx); err != nil {
		return model.LedgerAccount{}, store.Wrap(err)
	}
	if asset.ChainID != wallet.ChainID || (role != "" && wallet.Role != role) {
		return model.LedgerAccount{}, store.ErrInvalid
	}
	return ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: asset.Unit, AssetID: &assetID, PlatformWalletID: &walletID})
}

// Contribute records UltraFinance putting its own coins into one of its wallets.
func (s *Service) Contribute(ctx context.Context, actor audit.Actor, staff uuid.UUID, key string, in EquityInput) (uuid.UUID, error) {
	event := audit.Platform(actor, "ledger.equity_contribution", "platform_wallet", in.PlatformWalletID.String()).With(nil, in).Because(in.ReasonCode)
	return s.post(ctx, event, func(ctx context.Context, tx bun.Tx) (ledger.PostRequest, error) {
		holding, err := walletHolding(ctx, tx, in.PlatformWalletID, in.AssetID, "")
		if err != nil {
			return ledger.PostRequest{}, err
		}
		equity, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: holding.Unit})
		if err != nil {
			return ledger.PostRequest{}, err
		}
		req := staffPost(ledger.KindEquityContribution, staff, in.ReasonCode, ledger.Key(ledger.KindEquityContribution, key))
		req.ExternalRef = in.ExternalRef
		req.Entries = []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: in.Amount},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: in.Amount},
		}
		return req, nil
	})
}

// Withdraw records UltraFinance taking its own money out of a reserve, from its equity or its revenue.
func (s *Service) Withdraw(ctx context.Context, actor audit.Actor, staff uuid.UUID, key string, in WithdrawalInput) (uuid.UUID, error) {
	event := audit.Platform(actor, "ledger.reserve_withdrawal", "platform_wallet", in.PlatformWalletID.String()).With(nil, in).Because(in.ReasonCode)
	return s.post(ctx, event, func(ctx context.Context, tx bun.Tx) (ledger.PostRequest, error) {
		holding, err := walletHolding(ctx, tx, in.PlatformWalletID, in.AssetID, "reserve")
		if err != nil {
			return ledger.PostRequest{}, err
		}
		kind := ledger.AccountPlatformEquity
		if in.Source == SourceRevenue {
			kind = ledger.AccountPlatformRevenue
		}
		owner, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: kind, Unit: holding.Unit})
		if err != nil {
			return ledger.PostRequest{}, err
		}
		req := staffPost(ledger.KindReserveWithdrawal, staff, in.ReasonCode, ledger.Key(ledger.KindReserveWithdrawal, key))
		req.ExternalRef = in.ExternalRef
		req.Entries = []ledger.Entry{
			{AccountID: owner.ID, Direction: ledger.Debit, Amount: in.Amount},
			{AccountID: holding.ID, Direction: ledger.Credit, Amount: in.Amount},
		}
		return req, nil
	})
}

// Resolve corrects a reconciliation mismatch against reconciliation_difference and links the correction to the result.
func (s *Service) Resolve(ctx context.Context, actor audit.Actor, staff, resultID uuid.UUID, in ResolveInput) (model.ReconciliationResult, error) {
	var result model.ReconciliationResult
	if err := s.platform.NewSelect().Model(&result).Where("id = ?", resultID).Scan(ctx); err != nil {
		return result, store.Wrap(err)
	}
	if result.Status == reconcile.ResultOK {
		return result, store.ErrInvalid
	}
	event := audit.Platform(actor, "ledger.reconciliation_adjustment", "reconciliation_result", resultID.String()).Because(in.Note)
	txID, err := s.post(ctx, event, func(ctx context.Context, tx bun.Tx) (ledger.PostRequest, error) {
		return adjustment(ctx, tx, result, staff, in.ReasonCode)
	})
	if err != nil {
		return result, err
	}
	_, err = s.recon.NewUpdate().Model((*model.ReconciliationResult)(nil)).
		Set("status = 'resolved'").
		Set("resolved_by = ?", staff).
		Set("resolution_transaction_id = ?", txID).
		Set("note = ?", in.Note).
		Set("updated_at = now()").
		Where("id = ?", resultID).
		Where("status = 'mismatch'").
		Exec(ctx)
	if err != nil {
		return result, fmt.Errorf("staffledger: stamp result: %w", err)
	}
	err = s.platform.NewSelect().Model(&result).Where("id = ?", resultID).Scan(ctx)
	return result, err
}

// adjustment builds the posting that moves a holding to what the chain showed, refusing if the ledger moved since the result.
func adjustment(ctx context.Context, tx bun.Tx, result model.ReconciliationResult, staff uuid.UUID, reason string) (ledger.PostRequest, error) {
	var holding model.LedgerAccount
	if err := tx.NewSelect().Model(&holding).Where("id = ?", result.LedgerAccountID).Scan(ctx); err != nil {
		return ledger.PostRequest{}, store.Wrap(err)
	}
	key := ledger.Key(ledger.KindReconciliationAdjustment, result.ID)
	seen, err := tx.NewSelect().Table("ledger_transaction").Where("idempotency_key = ?", key).Exists(ctx)
	if err != nil {
		return ledger.PostRequest{}, err
	}
	current, err := ledger.Balance(ctx, tx, holding.ID)
	if err != nil {
		return ledger.PostRequest{}, err
	}
	if !seen && current.Cmp(result.LedgerBalance) != 0 {
		return ledger.PostRequest{}, ErrLedgerMoved
	}
	diff := result.OnchainBalance.Sub(result.LedgerBalance)
	counterpart, err := ledger.EnsureAccount(ctx, tx, ledger.AccountKey{Kind: ledger.AccountReconciliationDifference, Unit: holding.Unit})
	if err != nil {
		return ledger.PostRequest{}, err
	}
	req := staffPost(ledger.KindReconciliationAdjustment, staff, reason, key)
	req.AppID = holding.AppID
	debit, credit := holding.ID, counterpart.ID
	if diff.Sign() < 0 {
		debit, credit, diff = counterpart.ID, holding.ID, diff.Neg()
	}
	req.Entries = []ledger.Entry{
		{AccountID: debit, Direction: ledger.Debit, Amount: diff},
		{AccountID: credit, Direction: ledger.Credit, Amount: diff},
	}
	return req, nil
}

// Results returns one page of reconciliation results, newest first, optionally only those with the given status.
func (s *Service) Results(ctx context.Context, status string, page store.Page) ([]model.ReconciliationResult, error) {
	var rows []model.ReconciliationResult
	q := s.platform.NewSelect().Model(&rows).OrderExpr("id DESC").Limit(int64(page.Limit + 1))
	if status != "" {
		q = q.Where("status = ?", status)
	}
	if page.After != uuid.Nil {
		q = q.Where("id < ?", page.After)
	}
	return rows, q.Scan(ctx)
}

// RunFilter narrows a list of reconciliation runs; empty fields match everything.
type RunFilter struct {
	Status string
	Scope  string
	Window httpapi.Window
}

// Runs returns one page of reconciliation runs matching f, newest first, with one extra row for the cursor.
func (s *Service) Runs(ctx context.Context, f RunFilter, page store.Page) ([]model.ReconciliationRun, error) {
	var rows []model.ReconciliationRun
	q := s.platform.NewSelect().Model(&rows).OrderExpr("id DESC").Limit(int64(page.Limit + 1))
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.Scope != "" {
		q = q.Where("scope = ?", f.Scope)
	}
	q = f.Window.Narrow(q, "started_at")
	if page.After != uuid.Nil {
		q = q.Where("id < ?", page.After)
	}
	return rows, q.Scan(ctx)
}

// StartRun reconciles the given scope now and returns the finished run.
func (s *Service) StartRun(ctx context.Context, scope reconcile.Scope) (model.ReconciliationRun, error) {
	return s.runner.Run(ctx, scope)
}

// Run returns one reconciliation run.
func (s *Service) Run(ctx context.Context, id uuid.UUID) (model.ReconciliationRun, error) {
	var run model.ReconciliationRun
	err := s.platform.NewSelect().Model(&run).Where("id = ?", id).Scan(ctx)
	return run, store.Wrap(err)
}

// Skips returns the holdings a reconciliation run left for the next one, in the order it skipped them.
func (s *Service) Skips(ctx context.Context, runID uuid.UUID) ([]model.ReconciliationSkip, error) {
	var rows []model.ReconciliationSkip
	err := s.platform.NewSelect().Model(&rows).Where("reconciliation_run_id = ?", runID).OrderExpr("id").Scan(ctx)
	return rows, err
}

// OpenPeriod opens an accounting period, or returns the one already there with the same start and end.
func (s *Service) OpenPeriod(ctx context.Context, actor audit.Actor, startsAt, endsAt time.Time) (model.AccountingPeriod, bool, error) {
	return s.periods.Open(ctx, actor, startsAt, endsAt)
}

// Periods returns up to limit+1 accounting periods, newest first, optionally only those with the given status and those numbered below before.
func (s *Service) Periods(ctx context.Context, status string, limit int, before int64) ([]model.AccountingPeriod, error) {
	var rows []model.AccountingPeriod
	q := s.platform.NewSelect().Model(&rows).OrderExpr("id DESC").Limit(int64(limit + 1))
	if status != "" {
		q = q.Where("status = ?", status)
	}
	if before > 0 {
		q = q.Where("id < ?", before)
	}
	return rows, q.Scan(ctx)
}

// ClosePeriod takes a period one step toward closed.
func (s *Service) ClosePeriod(ctx context.Context, actor audit.Actor, staff uuid.UUID, id int) (model.AccountingPeriod, error) {
	return s.periods.Close(ctx, actor, staff, id)
}
