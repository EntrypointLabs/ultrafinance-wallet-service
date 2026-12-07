// Runs one reconciliation pass: lists the holding accounts in scope, a batch at a time, with their address and asset,
// compares each ledger balance (a Solana wallet's with its positions at cost) with the chain's or the venue's, each
// read under a timeout, writes a reconciliation_result per comparison and a reconciliation_skip per holding left for
// the next run, confirms a mismatch with a second read before acting on it, pauses a platform wallet that does not
// match and tells staff. Runs and results are written as
// uf_reconciler; the pause is written as uf_platform, the only role that may change a platform wallet's status.

package reconcile

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/provisioning"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the scopes a run can cover, as reconciliation_run.scope stores them.
const (
	ScopeAll    = "all"
	ScopeChain  = "chain"
	ScopeWallet = "wallet"
	ScopeApp    = "app"
)

// These are the outcomes of a run and of one comparison.
const (
	RunRunning     = "running"
	RunBalanced    = "balanced"
	RunMismatch    = "mismatch"
	RunFailed      = "failed"
	ResultOK       = "ok"
	ResultMismatch = "mismatch"
)

// readAttempts is how many times a holding is read again when the ledger moves while the chain is being read.
const readAttempts = 3

// These are the defaults of how many holdings are listed at a time, how long one holding's read may take, and how
// long to wait before reading a mismatched holding again to confirm it.
const (
	defaultBatch        = 100
	defaultReadTimeout  = 30 * time.Second
	defaultConfirmDelay = 2 * time.Second
)

var ErrUnsupported = errors.New("reconcile: no balance reader for this holding")

var ErrBadScope = errors.New("reconcile: unknown scope or missing scope reference")

var ErrRunInProgress = errors.New("reconcile: another replica is running a reconciliation")

var ErrInFlight = errors.New("reconcile: the venue shows money the ledger has not booked yet")

var errUnconfirmed = errors.New("reconcile: the mismatch changed when read again")

// runLockKey names the advisory lock that lets only one replica reconcile at a time.
const runLockKey = "reconciliation_run"

// Holding is one ledger location account with the address and asset it stands for on chain, and for a Solana wallet its position_holding and tokens at cost.
type Holding struct {
	AccountID         uuid.UUID         `bun:"account_id"`
	Kind              string            `bun:"kind"`
	AppID             *int              `bun:"app_id"`
	PlatformWalletID  *uuid.UUID        `bun:"platform_wallet_id"`
	WalletRole        *string           `bun:"wallet_role"`
	CustomerWalletID  *uuid.UUID        `bun:"customer_wallet_id"`
	DepositAddressID  *uuid.UUID        `bun:"deposit_address_id"`
	VenueAccountID    *uuid.UUID        `bun:"venue_account_id"`
	CustomerID        *uuid.UUID        `bun:"customer_id"`
	PositionAccountID *uuid.UUID        `bun:"position_account_id"`
	Venue             *string           `bun:"venue"`
	VenueCreatedAt    *time.Time        `bun:"venue_created_at"`
	Family            string            `bun:"family"`
	Address           *string           `bun:"address"`
	Asset             model.Asset       `bun:"asset,embed:asset_"`
	Positions         []Position        `bun:"-"`
	Cursors           map[string]Cursor `bun:"-"`
}

// Cursor is how far the settlement worker has booked one stream of a venue account, and whether that stream is stalled.
type Cursor struct {
	SyncedToMS int64
	Stalled    bool
}

// cursor returns a stream's cursor, or the venue account's creation time when the stream has none yet, as the settlement worker starts there.
func (h Holding) cursor(stream string) Cursor {
	if c, ok := h.Cursors[stream]; ok {
		return c
	}
	if h.VenueCreatedAt != nil {
		return Cursor{SyncedToMS: h.VenueCreatedAt.UnixMilli()}
	}
	return Cursor{}
}

// Position is a customer's holding of one Solana token: its quantity in the mint's base units and its cost in USDC base units.
type Position struct {
	Mint     string       `bun:"mint"`
	Quantity model.Amount `bun:"quantity"`
	Cost     model.Amount `bun:"cost"`
}

// Reading is one balance read from a chain or venue, the block, slot or time it was read at, and a note on what was compared.
type Reading struct {
	Amount model.Amount
	Block  int64
	Note   string
}

// BalanceReader reads what one holding holds on its chain right now.
type BalanceReader interface {
	Read(ctx context.Context, h Holding) (Reading, error)
}

// Alert is what staff are told when a holding does not match the ledger.
type Alert struct {
	RunID    uuid.UUID
	ResultID uuid.UUID
	Holding  Holding
	Ledger   model.Amount
	Onchain  model.Amount
	Paused   bool
}

// Alerter tells staff about a mismatch, by whatever channel the service is wired with.
type Alerter interface {
	Mismatch(ctx context.Context, a Alert) error
}

// Scope says which holdings a run covers; Ref is the chain id, platform wallet id or app id it names, and Key, when set, makes asking again return the first run.
type Scope struct {
	Kind string
	Ref  string
	Key  string
}

// Reconciler compares ledger and chain balances and acts on mismatches.
type Reconciler struct {
	recon        *bun.DB
	platform     bun.IDB
	readers      map[string]BalanceReader
	alert        Alerter
	log          *zap.Logger
	batch        int
	readTimeout  time.Duration
	confirmDelay time.Duration
}

// New returns a Reconciler that writes results through recon, pauses wallets through platform and reads chains
// through readers keyed by chain id or, failing that, chain family; Phoenix holdings use the reader keyed
// provisioning.VenuePhoenix and nothing else.
func New(recon *bun.DB, platform bun.IDB, readers map[string]BalanceReader, alert Alerter, log *zap.Logger) *Reconciler {
	return &Reconciler{
		recon: recon, platform: platform, readers: readers, alert: alert, log: log,
		batch: defaultBatch, readTimeout: defaultReadTimeout, confirmDelay: defaultConfirmDelay,
	}
}

// WithLimits sets how many holdings are listed at a time, how long one read may take and how long to wait before confirming a mismatch; a value of zero or less keeps the default, except confirm, which may be zero.
func (r *Reconciler) WithLimits(batch int, readTimeout, confirm time.Duration) *Reconciler {
	if batch > 0 {
		r.batch = batch
	}
	if readTimeout > 0 {
		r.readTimeout = readTimeout
	}
	r.confirmDelay = max(confirm, 0)
	return r
}

// CheckWallet reconciles one platform wallet now and reports whether every asset it holds matches the ledger.
func (r *Reconciler) CheckWallet(ctx context.Context, platformWalletID uuid.UUID) (bool, error) {
	run, err := r.Run(ctx, Scope{Kind: ScopeWallet, Ref: platformWalletID.String()})
	if err != nil {
		return false, err
	}
	return run.Status == RunBalanced, nil
}

// Run reconciles every holding in scope, records the run and its results, and returns the finished run; it refuses with ErrRunInProgress while another replica runs one.
func (r *Reconciler) Run(ctx context.Context, scope Scope) (model.ReconciliationRun, error) {
	if err := scope.validate(); err != nil {
		return model.ReconciliationRun{}, err
	}
	if done, found, err := r.keyedRun(ctx, scope); err != nil || found {
		return done, err
	}
	var run model.ReconciliationRun
	ran, err := lock.TryAdvisory(ctx, r.recon, runLockKey, func(ctx context.Context) error {
		var err error
		run, err = r.runLocked(ctx, scope)
		return err
	})
	if err == nil && !ran {
		return run, ErrRunInProgress
	}
	return run, err
}

// runLocked records and runs one reconciliation while this replica holds the run lock, so no transaction stays open during chain reads.
func (r *Reconciler) runLocked(ctx context.Context, scope Scope) (model.ReconciliationRun, error) {
	if done, found, err := r.keyedRun(ctx, scope); err != nil || found {
		return done, err
	}
	run := model.ReconciliationRun{Scope: scope.Kind}
	if scope.Ref != "" {
		run.ScopeRef = ledger.Ptr(scope.Ref)
	}
	if scope.Key != "" {
		run.IdempotencyKey = ledger.Ptr(scope.Key)
	}
	if _, err := r.recon.NewInsert().Model(&run).Returning("*").Exec(ctx); err != nil {
		return run, fmt.Errorf("reconcile: start run: %w", err)
	}
	status, runErr := r.compareAll(ctx, run.ID, scope)
	if runErr != nil {
		status = RunFailed
	}
	run.Status = status
	run.FinishedAt = ledger.Ptr(time.Now())
	if _, err := r.recon.NewUpdate().Model(&run).Column("status", "finished_at").WherePK().Exec(ctx); err != nil {
		return run, errors.Join(runErr, fmt.Errorf("reconcile: finish run: %w", err))
	}
	return run, runErr
}

// keyedRun finds the run an earlier request with the same key started; the same key for another scope is a conflict.
func (r *Reconciler) keyedRun(ctx context.Context, scope Scope) (model.ReconciliationRun, bool, error) {
	if scope.Key == "" {
		return model.ReconciliationRun{}, false, nil
	}
	var run model.ReconciliationRun
	err := r.recon.NewSelect().Model(&run).Where("idempotency_key = ?", scope.Key).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return run, false, nil
	}
	if err != nil {
		return run, false, fmt.Errorf("reconcile: find keyed run: %w", err)
	}
	sameRef := (run.ScopeRef == nil && scope.Ref == "") || (run.ScopeRef != nil && *run.ScopeRef == scope.Ref)
	if run.Scope != scope.Kind || !sameRef {
		return run, false, store.ErrConflict
	}
	return run, true, nil
}

// validate refuses a scope kind that does not exist or that needs a reference and has none.
func (s Scope) validate() error {
	switch s.Kind {
	case ScopeAll:
		return nil
	case ScopeChain, ScopeWallet, ScopeApp:
		if s.Ref == "" {
			return ErrBadScope
		}
		return nil
	default:
		return ErrBadScope
	}
}

// compareAll compares every holding in scope, a batch at a time, and returns the run's outcome; a holding that could
// not be compared is recorded as skipped and fails the run unless something mismatched.
func (r *Reconciler) compareAll(ctx context.Context, runID uuid.UUID, scope Scope) (string, error) {
	status := RunBalanced
	after := uuid.Nil
	for {
		holdings, err := r.holdings(ctx, scope, after)
		if err != nil {
			return RunFailed, err
		}
		for _, h := range holdings {
			outcome, err := r.compare(ctx, runID, h)
			switch {
			case err != nil:
				r.log.Warn("reconcile: holding not compared", zap.Stringer("account", h.AccountID), zap.Error(err))
				if err := r.recordSkip(ctx, runID, h, err); err != nil {
					return RunFailed, err
				}
				if status == RunBalanced {
					status = RunFailed
				}
			case outcome == ResultMismatch:
				status = RunMismatch
			}
		}
		if len(holdings) < r.batch {
			return status, nil
		}
		after = holdings[len(holdings)-1].AccountID
	}
}

// recordSkip writes why a holding was left for the next run, once per run and holding.
func (r *Reconciler) recordSkip(ctx context.Context, runID uuid.UUID, h Holding, cause error) error {
	skip := model.ReconciliationSkip{ReconciliationRunID: runID, LedgerAccountID: h.AccountID, Reason: cause.Error()}
	_, err := r.recon.NewInsert().Model(&skip).On("conflict (reconciliation_run_id, ledger_account_id) do nothing").Exec(ctx)
	if err != nil {
		return fmt.Errorf("reconcile: record skip: %w", err)
	}
	return nil
}

// holdings lists up to a batch of the open wallet and venue holdings in scope after the given account, with chain
// family, address and asset; of Solana venue holdings only the shared wallet's and Phoenix's.
func (r *Reconciler) holdings(ctx context.Context, scope Scope, after uuid.UUID) ([]Holding, error) {
	q := r.recon.NewSelect().
		TableExpr("ledger_account AS a").
		ColumnExpr("a.id AS account_id, a.kind, a.app_id").
		ColumnExpr("a.platform_wallet_id, pw.role AS wallet_role, a.customer_wallet_id, a.deposit_address_id, a.venue_account_id").
		ColumnExpr("va.customer_id, pa.id AS position_account_id, va.venue, va.created_at AS venue_created_at").
		ColumnExpr("c.family").
		ColumnExpr("coalesce(pw.address, cw.address, da.address, va.account_address) AS address").
		ColumnExpr("s.id AS asset_id, s.chain_id AS asset_chain_id, s.symbol AS asset_symbol, s.unit AS asset_unit").
		ColumnExpr("s.contract_address AS asset_contract_address, s.decimals AS asset_decimals, s.is_native AS asset_is_native").
		Join("JOIN asset AS s ON s.id = a.asset_id").
		Join("JOIN chain AS c ON c.id = s.chain_id").
		Join("LEFT JOIN platform_wallet AS pw ON pw.id = a.platform_wallet_id").
		Join("LEFT JOIN customer_wallet AS cw ON cw.app_id = a.app_id AND cw.id = a.customer_wallet_id").
		Join("LEFT JOIN business_deposit_address AS da ON da.app_id = a.app_id AND da.id = a.deposit_address_id").
		Join("LEFT JOIN venue_account AS va ON va.app_id = a.app_id AND va.id = a.venue_account_id").
		Join("LEFT JOIN ledger_account AS pa ON pa.kind = ? AND pa.app_id = va.app_id AND pa.customer_id = va.customer_id AND c.family = ? AND va.venue = ?",
			ledger.AccountPositionHolding, FamilySolana, ledger.SolanaWalletVenue).
		Where("a.kind IN (?, ?)", ledger.AccountWalletHolding, ledger.AccountVenueHolding).
		Where("c.family <> ? OR va.venue IS NULL OR va.venue IN (?, ?)", FamilySolana, ledger.SolanaWalletVenue, provisioning.VenuePhoenix).
		Where("a.status <> 'closed'").
		Where("a.id > ?", after).
		OrderExpr("a.id").
		Limit(int64(r.batch))
	switch scope.Kind {
	case ScopeChain:
		q = q.Where("s.chain_id = ?", scope.Ref)
	case ScopeWallet:
		q = q.Where("a.platform_wallet_id = ?", scope.Ref)
	case ScopeApp:
		q = q.Where("a.app_id = ?", scope.Ref)
	}
	var rows []Holding
	if err := q.Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("reconcile: list holdings: %w", err)
	}
	return rows, nil
}

// ledgerState is an account's balance and the last entry that changed it.
type ledgerState struct {
	Balance model.Amount
	Seq     int64
}

// compare reads one holding from the ledger and the chain, records the result and acts on a mismatch.
func (r *Reconciler) compare(ctx context.Context, runID uuid.UUID, h Holding) (string, error) {
	if h.Address == nil {
		return "", fmt.Errorf("reconcile: holding has no address yet")
	}
	reader, ok := r.reader(h)
	if !ok {
		return "", ErrUnsupported
	}
	busy, err := r.inFlight(ctx, h)
	if err != nil || busy {
		return "", errors.Join(err, errSkipped(busy))
	}
	state, reading, err := r.stableRead(ctx, reader, h)
	if err != nil {
		return "", err
	}
	if state.Balance.Cmp(reading.Amount) != 0 {
		if state, reading, err = r.confirm(ctx, reader, h, state, reading); err != nil {
			return "", err
		}
	}
	result := model.ReconciliationResult{
		ReconciliationRunID: runID,
		LedgerAccountID:     h.AccountID,
		ChainID:             h.Asset.ChainID,
		Address:             *h.Address,
		AssetID:             h.Asset.ID,
		BlockNumber:         reading.Block,
		LedgerBalance:       state.Balance,
		LedgerEntrySeq:      state.Seq,
		OnchainBalance:      reading.Amount,
		Status:              ResultOK,
	}
	if reading.Note != "" {
		result.Note = ledger.Ptr(reading.Note)
	}
	if state.Balance.Cmp(reading.Amount) != 0 {
		result.Status = ResultMismatch
	}
	if _, err := r.recon.NewInsert().Model(&result).Returning("id").Exec(ctx); err != nil {
		return "", fmt.Errorf("reconcile: record result: %w", err)
	}
	if result.Status == ResultMismatch {
		return ResultMismatch, r.onMismatch(ctx, runID, result, h)
	}
	return ResultOK, nil
}

// reader picks a holding's reader: Phoenix's for a Phoenix account, else its chain's, else its chain family's.
func (r *Reconciler) reader(h Holding) (BalanceReader, bool) {
	if h.Venue != nil && *h.Venue == provisioning.VenuePhoenix {
		reader, ok := r.readers[provisioning.VenuePhoenix]
		return reader, ok
	}
	if reader, ok := r.readers[h.Asset.ChainID]; ok {
		return reader, true
	}
	reader, ok := r.readers[h.Family]
	return reader, ok
}

// confirm waits, reads a mismatched holding again and returns the second read only when the ledger and the chain or venue both show what they showed the first time.
func (r *Reconciler) confirm(ctx context.Context, reader BalanceReader, h Holding, state ledgerState, reading Reading) (ledgerState, Reading, error) {
	if r.confirmDelay > 0 {
		t := time.NewTimer(r.confirmDelay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ledgerState{}, Reading{}, ctx.Err()
		case <-t.C:
		}
	}
	again, read, err := r.stableRead(ctx, reader, h)
	if err != nil {
		return ledgerState{}, Reading{}, err
	}
	if again.Seq != state.Seq || again.Balance.Cmp(state.Balance) != 0 || read.Amount.Cmp(reading.Amount) != 0 {
		return ledgerState{}, Reading{}, errUnconfirmed
	}
	return again, read, nil
}

// readOnce reads a holding's chain or venue balance, giving up after the read timeout.
func (r *Reconciler) readOnce(ctx context.Context, reader BalanceReader, h Holding) (Reading, error) {
	ctx, cancel := context.WithTimeout(ctx, r.readTimeout)
	defer cancel()
	return reader.Read(ctx, h)
}

// errSkipped returns why a holding was left for the next run, or nil when it was not skipped.
func errSkipped(busy bool) error {
	if busy {
		return errors.New("reconcile: a movement touching this wallet is in flight")
	}
	return nil
}

// stableRead reads the ledger, the positions, the chain and the ledger again, retrying while the ledger moves underneath the chain read.
func (r *Reconciler) stableRead(ctx context.Context, reader BalanceReader, h Holding) (ledgerState, Reading, error) {
	accounts := []uuid.UUID{h.AccountID}
	if h.PositionAccountID != nil {
		accounts = append(accounts, *h.PositionAccountID)
	}
	for range readAttempts {
		before, err := r.ledgerState(ctx, accounts)
		if err != nil {
			return ledgerState{}, Reading{}, err
		}
		if h.Positions, err = r.positions(ctx, h); err != nil {
			return ledgerState{}, Reading{}, err
		}
		if h.Cursors, err = r.cursors(ctx, h); err != nil {
			return ledgerState{}, Reading{}, err
		}
		reading, err := r.readOnce(ctx, reader, h)
		if err != nil {
			return ledgerState{}, Reading{}, fmt.Errorf("reconcile: read chain: %w", err)
		}
		after, err := r.ledgerState(ctx, accounts)
		if err != nil {
			return ledgerState{}, Reading{}, err
		}
		if before.Seq == after.Seq {
			return after, reading, nil
		}
	}
	return ledgerState{}, Reading{}, errors.New("reconcile: ledger kept moving while the chain was read")
}

// ledgerState returns the accounts' running balances added up and the last entry number among them, both zero when nothing was posted.
func (r *Reconciler) ledgerState(ctx context.Context, accounts []uuid.UUID) (ledgerState, error) {
	var state ledgerState
	err := r.recon.NewSelect().Model((*model.AccountBalance)(nil)).
		ColumnExpr("coalesce(sum(balance), 0) AS balance, coalesce(max(last_entry_seq), 0) AS seq").
		Where("ledger_account_id IN (?)", bun.In(accounts)).Scan(ctx, &state.Balance, &state.Seq)
	if err != nil {
		return ledgerState{}, fmt.Errorf("reconcile: read ledger balance: %w", err)
	}
	return state, nil
}

// positions reads the tokens a customer's Solana wallet holds at cost, or none for any other holding.
func (r *Reconciler) positions(ctx context.Context, h Holding) ([]Position, error) {
	if h.PositionAccountID == nil || h.CustomerID == nil {
		return nil, nil
	}
	var rows []Position
	err := r.recon.NewSelect().Table("solana_position").Column("mint", "quantity", "cost").
		Where("app_id = ?", *h.AppID).Where("customer_id = ?", *h.CustomerID).Where("quantity > 0").
		Order("mint").Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("reconcile: read positions: %w", err)
	}
	return rows, nil
}

// cursors reads how far the settlement worker has booked each stream of a venue holding's account, or none for any other holding.
func (r *Reconciler) cursors(ctx context.Context, h Holding) (map[string]Cursor, error) {
	if h.VenueAccountID == nil || h.AppID == nil {
		return nil, nil
	}
	var rows []model.VenueSettlementCursor
	err := r.recon.NewSelect().Model(&rows).
		Where("app_id = ?", *h.AppID).Where("venue_account_id = ?", *h.VenueAccountID).Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("reconcile: read settlement cursors: %w", err)
	}
	out := make(map[string]Cursor, len(rows))
	for _, c := range rows {
		out[c.Stream] = Cursor{SyncedToMS: c.SyncedToMS, Stalled: c.StalledRef != nil}
	}
	return out, nil
}

// inFlight reports whether an unfinished movement, to any venue account on the holding's address too, or an unposted arrival touches the holding's wallet.
func (r *Reconciler) inFlight(ctx context.Context, h Holding) (bool, error) {
	from, to, id := movementColumns(h)
	if id == nil {
		return false, nil
	}
	var ids any = bun.In([]uuid.UUID{*id})
	if h.VenueAccountID != nil && h.AppID != nil && h.Address != nil {
		ids = r.recon.NewSelect().Table("venue_account").Column("id").
			Where("app_id = ?", *h.AppID).Where("account_address = ?", *h.Address)
	}
	moving, err := r.recon.NewSelect().
		TableExpr("movement AS m").
		Where("m.status NOT IN ('completed', 'failed', 'cancelled')").
		WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Where("? IN (?)", bun.Ident("m."+from), ids).WhereOr("? IN (?)", bun.Ident("m."+to), ids)
		}).
		Exists(ctx)
	if err != nil || moving {
		return moving, err
	}
	column := transferColumn(h)
	if column == "" {
		return false, nil
	}
	return r.recon.NewSelect().
		TableExpr("onchain_transfer AS o").
		Where("? = ?", bun.Ident("o."+column), *id).
		WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Where("o.status = 'seen'").WhereOr("o.status = 'confirmed' AND o.attribution = 'pending'")
		}).
		Exists(ctx)
}

// transferColumn names the onchain_transfer column that points at the holding's wallet, or "" for venue accounts.
func transferColumn(h Holding) string {
	switch {
	case h.PlatformWalletID != nil:
		return "platform_wallet_id"
	case h.CustomerWalletID != nil:
		return "customer_wallet_id"
	case h.DepositAddressID != nil:
		return "deposit_address_id"
	default:
		return ""
	}
}

// movementColumns names the movement columns that point at the holding's wallet, and the wallet's id.
func movementColumns(h Holding) (string, string, *uuid.UUID) {
	switch {
	case h.PlatformWalletID != nil:
		return "from_platform_wallet_id", "to_platform_wallet_id", h.PlatformWalletID
	case h.CustomerWalletID != nil:
		return "from_customer_wallet_id", "to_customer_wallet_id", h.CustomerWalletID
	case h.VenueAccountID != nil:
		return "from_venue_account_id", "to_venue_account_id", h.VenueAccountID
	case h.DepositAddressID != nil:
		return "from_deposit_address_id", "from_deposit_address_id", h.DepositAddressID
	default:
		return "", "", nil
	}
}

// onMismatch pauses a platform wallet that does not match and tells staff.
func (r *Reconciler) onMismatch(ctx context.Context, runID uuid.UUID, result model.ReconciliationResult, h Holding) error {
	paused := false
	if h.PlatformWalletID != nil {
		res, err := r.platform.NewUpdate().
			Table("platform_wallet").
			Set("status = 'paused'").
			Set("paused_reason = ?", "reconciliation mismatch "+result.ID.String()).
			Set("updated_at = now()").
			Where("id = ?", *h.PlatformWalletID).
			Where("status = 'active'").
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("reconcile: pause wallet: %w", err)
		}
		n, _ := res.RowsAffected()
		paused = n > 0
	}
	alert := Alert{RunID: runID, ResultID: result.ID, Holding: h, Ledger: result.LedgerBalance, Onchain: result.OnchainBalance, Paused: paused}
	if err := r.alert.Mismatch(ctx, alert); err != nil {
		return fmt.Errorf("reconcile: alert staff: %w", err)
	}
	return nil
}
