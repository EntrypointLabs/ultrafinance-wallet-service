// Ledger and signature record checkpoints. For each chain a pass, holding that chain's advisory lock so two replicas
// never overlap and it never forks, reads the last checkpoint, notes the highest visible seq and the transaction
// horizon, waits for older transactions to finish, hashes the rows after the last checkpoint up to that seq and
// stores the chained digest. Unanchored checkpoints of both chains are then copied to write-once storage and stamped.

package housekeeping

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// These are the defaults for one checkpoint pass.
const (
	defaultBatch = 1000
	defaultPoll  = 200 * time.Millisecond
	defaultWait  = 30 * time.Second
)

var ErrHorizonNotReached = errors.New("housekeeping: older ledger transactions are still running")

var ErrStoreNotConfigured = errors.New("housekeeping: no write-once store is configured, so checkpoints stay unanchored")

// WriteOnceStore keeps a copy of each digest outside the database where it can never be changed; putting the same key and digest again must return the same reference.
type WriteOnceStore interface {
	Put(ctx context.Context, key string, digest []byte) (string, error)
}

// NotConfiguredStore refuses every digest, so checkpoints are still written but stay unanchored until a real store is wired.
type NotConfiguredStore struct{}

// Put always refuses with ErrStoreNotConfigured.
func (NotConfiguredStore) Put(context.Context, string, []byte) (string, error) {
	return "", ErrStoreNotConfigured
}

var ErrChainBroken = errors.New("housekeeping: checkpoint chain does not match the ledger or its anchors")

// DigestReader reads back a digest copied to write-once storage, returning an error wrapping a not-found when there is none.
type DigestReader interface {
	Get(ctx context.Context, key string) ([]byte, error)
}

// VerifyResult counts the checkpoints a verification pass recomputed and how many it matched against their anchors.
type VerifyResult struct {
	Checked    int
	Anchored   int
	Unanchored int
}

// Row is one ledger entry with its transaction header and account identity, the unit a checkpoint hashes.
type Row struct {
	Seq                   int64        `bun:"seq"`
	TransactionID         uuid.UUID    `bun:"ledger_transaction_id"`
	AccountID             uuid.UUID    `bun:"ledger_account_id"`
	Unit                  string       `bun:"unit"`
	Direction             string       `bun:"direction"`
	Amount                model.Amount `bun:"amount"`
	BalanceAfter          model.Amount `bun:"balance_after"`
	MovementID            *uuid.UUID   `bun:"movement_id"`
	EffectiveAt           time.Time    `bun:"effective_at"`
	TxKind                string       `bun:"tx_kind"`
	TxAppID               *int         `bun:"tx_app_id"`
	TxCustomerID          *uuid.UUID   `bun:"tx_customer_id"`
	IdempotencyKey        string       `bun:"idempotency_key"`
	RequestHash           []byte       `bun:"request_hash"`
	ActorType             string       `bun:"actor_type"`
	ActorID               *string      `bun:"actor_id"`
	ReasonCode            *string      `bun:"reason_code"`
	ExternalRef           *string      `bun:"external_ref"`
	ReversesTransactionID *uuid.UUID   `bun:"reverses_transaction_id"`
	AccountKind           string       `bun:"account_kind"`
	AssetID               *int         `bun:"asset_id"`
	AccountAppID          *int         `bun:"account_app_id"`
	CustomerID            *uuid.UUID   `bun:"customer_id"`
	PlatformWalletID      *uuid.UUID   `bun:"platform_wallet_id"`
	CustomerWalletID      *uuid.UUID   `bun:"customer_wallet_id"`
	DepositAddressID      *uuid.UUID   `bun:"deposit_address_id"`
	VenueAccountID        *uuid.UUID   `bun:"venue_account_id"`
	TransitRoute          *string      `bun:"transit_route"`
	HoldSource            *string      `bun:"hold_source"`
	NormalSide            string       `bun:"normal_side"`
}

// hashed is one row of a checkpointed table: its seq and every field the digest covers, in order.
type hashed struct {
	seq    int64
	fields []*string
}

// chain is one append-only table kept tamper-evident by checkpoints: where its rows and checkpoints live and how a row is read.
type chain struct {
	name        string
	rows        string
	checkpoints string
	read        func(ctx context.Context, db bun.IDB, after, to int64, limit int) ([]hashed, error)
}

// ledgerChain checkpoints ledger entries with their transaction header and account identity.
var ledgerChain = chain{name: "ledger", rows: "ledger_entry", checkpoints: "ledger_checkpoint", read: readLedger}

// signatureChain checkpoints the signature record.
var signatureChain = chain{name: "signature", rows: "signature_record", checkpoints: "signature_checkpoint", read: readSignatures}

// Checkpointer writes and anchors ledger and signature record checkpoints; it runs as uf_reconciler.
type Checkpointer struct {
	db    bun.IDB
	store WriteOnceStore
	batch int
	poll  time.Duration
	wait  time.Duration
}

// NewCheckpointer returns a Checkpointer that reads and writes through db and anchors digests in store.
func NewCheckpointer(db bun.IDB, store WriteOnceStore) *Checkpointer {
	return &Checkpointer{db: db, store: store, batch: defaultBatch, poll: defaultPoll, wait: defaultWait}
}

// Run writes one ledger checkpoint and one signature record checkpoint covering every finished row since the last ones,
// then anchors every unanchored checkpoint; it returns the ledger checkpoint, or nil when there was nothing new or
// another replica holds the lock.
func (c *Checkpointer) Run(ctx context.Context) (*model.LedgerCheckpoint, error) {
	made, err := c.checkpoint(ctx, ledgerChain)
	if err != nil {
		return nil, err
	}
	if _, err := c.checkpoint(ctx, signatureChain); err != nil {
		return nil, err
	}
	if err := c.anchor(ctx, ledgerChain); err != nil {
		return nil, err
	}
	return made, c.anchor(ctx, signatureChain)
}

// checkpoint writes the next checkpoint of ch in its own transaction.
func (c *Checkpointer) checkpoint(ctx context.Context, ch chain) (*model.LedgerCheckpoint, error) {
	var made *model.LedgerCheckpoint
	err := c.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		made, err = c.write(ctx, tx, ch)
		return err
	})
	return made, err
}

// write takes ch's checkpoint lock and writes its next checkpoint inside tx.
func (c *Checkpointer) write(ctx context.Context, tx bun.Tx, ch chain) (*model.LedgerCheckpoint, error) {
	var got bool
	if err := tx.QueryRowContext(ctx, "select pg_try_advisory_xact_lock(hashtextextended(?, 0))", ch.checkpoints).Scan(&got); err != nil {
		return nil, fmt.Errorf("housekeeping: checkpoint lock: %w", err)
	}
	if !got {
		return nil, nil
	}
	last, err := lastCheckpoint(ctx, tx, ch)
	if err != nil {
		return nil, err
	}
	upTo, err := c.finishedUpTo(ctx, tx, ch)
	if err != nil {
		return nil, err
	}
	if upTo <= last.ToSeq {
		return nil, nil
	}
	h := sha256.New()
	h.Write(last.Digest)
	count, err := hashRange(ctx, tx, ch, h, last.ToSeq, upTo, c.batch)
	if err != nil {
		return nil, err
	}
	cp := model.LedgerCheckpoint{FromSeq: last.ToSeq + 1, ToSeq: upTo, EntryCount: count, Digest: h.Sum(nil), PrevDigest: last.Digest}
	if _, err := tx.NewInsert().Model(&cp).ModelTableExpr(ch.checkpoints).ExcludeColumn("id", "anchored_at", "anchor_ref", "created_at").Returning("*").Exec(ctx); err != nil {
		return nil, fmt.Errorf("housekeeping: write checkpoint: %w", err)
	}
	return &cp, nil
}

// lastCheckpoint returns ch's newest checkpoint, or an empty one starting the chain at seq 0 with no digest.
func lastCheckpoint(ctx context.Context, tx bun.Tx, ch chain) (model.LedgerCheckpoint, error) {
	var last model.LedgerCheckpoint
	err := tx.NewSelect().Model(&last).ModelTableExpr(ch.checkpoints + " AS ledger_checkpoint").OrderExpr("to_seq DESC").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return model.LedgerCheckpoint{}, nil
	}
	if err != nil {
		return model.LedgerCheckpoint{}, fmt.Errorf("housekeeping: read last checkpoint: %w", err)
	}
	return last, nil
}

// horizon is the highest visible entry seq and the first transaction id not yet started, read in one snapshot.
type horizon struct {
	MaxSeq int64 `bun:"max_seq"`
	XMax   int64 `bun:"xmax"`
}

// finishedUpTo returns the highest seq of ch such that every row at or below it belongs to a finished transaction.
func (c *Checkpointer) finishedUpTo(ctx context.Context, tx bun.Tx, ch chain) (int64, error) {
	var hz horizon
	err := tx.NewRaw("select coalesce(max(seq), 0) as max_seq, pg_snapshot_xmax(pg_current_snapshot())::text::bigint as xmax from ?", bun.Ident(ch.rows)).
		Scan(ctx, &hz)
	if err != nil {
		return 0, fmt.Errorf("housekeeping: read horizon: %w", err)
	}
	deadline := time.Now().Add(c.wait)
	for {
		var xmin int64
		err := tx.NewRaw("select pg_snapshot_xmin(pg_current_snapshot())::text::bigint").Scan(ctx, &xmin)
		if err != nil {
			return 0, fmt.Errorf("housekeeping: read xmin: %w", err)
		}
		if xmin >= hz.XMax {
			return hz.MaxSeq, nil
		}
		if time.Now().After(deadline) {
			return 0, ErrHorizonNotReached
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(c.poll):
		}
	}
}

// hashRange feeds every row of ch with from < seq <= to into h in seq order and returns how many there were.
func hashRange(ctx context.Context, db bun.IDB, ch chain, h hash.Hash, from, to int64, batch int) (int64, error) {
	var count int64
	for after := from; ; {
		rows, err := ch.read(ctx, db, after, to, batch)
		if err != nil {
			return 0, err
		}
		for _, r := range rows {
			writeFields(h, r.fields)
		}
		count += int64(len(rows))
		if len(rows) < batch {
			return count, nil
		}
		after = rows[len(rows)-1].seq
	}
}

// readLedger returns up to limit ledger entries with after < seq <= to as the fields a checkpoint hashes.
func readLedger(ctx context.Context, db bun.IDB, after, to int64, limit int) ([]hashed, error) {
	rows, err := readRows(ctx, db, after, to, limit)
	if err != nil {
		return nil, err
	}
	out := make([]hashed, len(rows))
	for i, r := range rows {
		out[i] = hashed{seq: r.Seq, fields: rowFields(r)}
	}
	return out, nil
}

// readRows returns up to limit entries with after < seq <= to, joined to their transaction and account, in seq order.
func readRows(ctx context.Context, db bun.IDB, after, to int64, limit int) ([]Row, error) {
	var rows []Row
	err := db.NewSelect().
		TableExpr("ledger_entry AS e").
		ColumnExpr("e.seq, e.ledger_transaction_id, e.ledger_account_id, e.unit, e.direction, e.amount, e.balance_after, e.movement_id, e.effective_at").
		ColumnExpr("t.kind AS tx_kind, t.app_id AS tx_app_id, t.customer_id AS tx_customer_id, t.idempotency_key, t.request_hash").
		ColumnExpr("t.actor_type, t.actor_id, t.reason_code, t.external_ref, t.reverses_transaction_id").
		ColumnExpr("a.kind AS account_kind, a.asset_id, a.app_id AS account_app_id, a.customer_id, a.platform_wallet_id").
		ColumnExpr("a.customer_wallet_id, a.deposit_address_id, a.venue_account_id, a.transit_route, a.hold_source, a.normal_side").
		Join("JOIN ledger_transaction AS t ON t.id = e.ledger_transaction_id").
		Join("JOIN ledger_account AS a ON a.id = e.ledger_account_id").
		Where("e.seq > ?", after).
		Where("e.seq <= ?", to).
		OrderExpr("e.seq").
		Limit(int64(limit)).
		Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("housekeeping: read entries: %w", err)
	}
	return rows, nil
}

// Digest returns the checkpoint digest of rows chained to prev, exactly as Run computes it, for an independent verifier.
func Digest(prev []byte, rows []Row) []byte {
	h := sha256.New()
	h.Write(prev)
	for _, r := range rows {
		writeFields(h, rowFields(r))
	}
	return h.Sum(nil)
}

// rowFields lists every field of one ledger row in the order a checkpoint hashes them.
func rowFields(r Row) []*string {
	return []*string{
		text(strconv.FormatInt(r.Seq, 10)), text(r.TransactionID.String()), text(r.AccountID.String()), text(r.Unit),
		text(r.Direction), text(r.Amount.String()), text(r.BalanceAfter.String()), idText(r.MovementID),
		text(r.EffectiveAt.UTC().Format(time.RFC3339Nano)), text(r.TxKind), intText(r.TxAppID), idText(r.TxCustomerID),
		text(r.IdempotencyKey), text(fmt.Sprintf("%x", r.RequestHash)), text(r.ActorType), r.ActorID, r.ReasonCode,
		r.ExternalRef, idText(r.ReversesTransactionID), text(r.AccountKind), intText(r.AssetID), intText(r.AccountAppID),
		idText(r.CustomerID), idText(r.PlatformWalletID), idText(r.CustomerWalletID), idText(r.DepositAddressID),
		idText(r.VenueAccountID), r.TransitRoute, r.HoldSource, text(r.NormalSide),
	}
}

// writeFields writes each field into h as a length-prefixed text value, so no two rows can encode alike.
func writeFields(h hash.Hash, fields []*string) {
	for _, f := range fields {
		writeField(h, f)
	}
}

// writeField writes a length prefix and the value, or a reserved length for a missing value.
func writeField(h hash.Hash, f *string) {
	var size [4]byte
	if f == nil {
		binary.BigEndian.PutUint32(size[:], ^uint32(0))
		h.Write(size[:])
		return
	}
	binary.BigEndian.PutUint32(size[:], uint32(len(*f)))
	h.Write(size[:])
	h.Write([]byte(*f))
}

// text returns a pointer to s.
func text(s string) *string {
	return &s
}

// idText returns the id as text, or nil when it is missing.
func idText(id *uuid.UUID) *string {
	if id == nil {
		return nil
	}
	return text(id.String())
}

// intText returns the number as text, or nil when it is missing.
func intText(n *int) *string {
	if n == nil {
		return nil
	}
	return text(strconv.Itoa(*n))
}

// anchor copies every unanchored checkpoint of ch to write-once storage and stamps the checkpoint with where it went.
func (c *Checkpointer) anchor(ctx context.Context, ch chain) error {
	var pending []model.LedgerCheckpoint
	if err := c.db.NewSelect().Model(&pending).ModelTableExpr(ch.checkpoints + " AS ledger_checkpoint").Where("anchored_at IS NULL").OrderExpr("to_seq").Scan(ctx); err != nil {
		return fmt.Errorf("housekeeping: list unanchored %s checkpoints: %w", ch.name, err)
	}
	for _, cp := range pending {
		ref, err := c.store.Put(ctx, anchorKey(ch, cp.ToSeq), cp.Digest)
		if err != nil {
			return fmt.Errorf("housekeeping: anchor checkpoint %d: %w", cp.ID, err)
		}
		_, err = c.db.NewUpdate().
			Model((*model.LedgerCheckpoint)(nil)).ModelTableExpr(ch.checkpoints+" AS ledger_checkpoint").
			Set("anchored_at = now()").
			Set("anchor_ref = ?", ref).
			Where("id = ?", cp.ID).
			Where("anchored_at IS NULL").
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("housekeeping: stamp checkpoint %d: %w", cp.ID, err)
		}
	}
	return nil
}

// AnchorKey names where the digest of the ledger checkpoint ending at toSeq is kept, so a retried anchor writes the same key.
func AnchorKey(toSeq int64) string {
	return anchorKey(ledgerChain, toSeq)
}

// SignatureAnchorKey names where the digest of the signature record checkpoint ending at toSeq is kept.
func SignatureAnchorKey(toSeq int64) string {
	return anchorKey(signatureChain, toSeq)
}

// anchorKey names where the digest of ch's checkpoint ending at toSeq is kept.
func anchorKey(ch chain, toSeq int64) string {
	return fmt.Sprintf("%s-checkpoint/%020d", ch.name, toSeq)
}

// Verify recomputes every ledger checkpoint from the ledger in seq order, checks each links to the one before, and
// compares every anchored digest with the copy in write-once storage; the first difference is returned as ErrChainBroken.
func Verify(ctx context.Context, db bun.IDB, store DigestReader) (VerifyResult, error) {
	return verify(ctx, db, store, ledgerChain)
}

// VerifySignatures does for the signature record what Verify does for the ledger.
func VerifySignatures(ctx context.Context, db bun.IDB, store DigestReader) (VerifyResult, error) {
	return verify(ctx, db, store, signatureChain)
}

// verify recomputes every checkpoint of ch, checks the links and compares anchored digests with their copies.
func verify(ctx context.Context, db bun.IDB, store DigestReader, ch chain) (VerifyResult, error) {
	var res VerifyResult
	var prev model.LedgerCheckpoint
	for {
		var page []model.LedgerCheckpoint
		err := db.NewSelect().Model(&page).ModelTableExpr(ch.checkpoints+" AS ledger_checkpoint").Where("to_seq > ?", prev.ToSeq).OrderExpr("to_seq").Limit(defaultBatch).Scan(ctx)
		if err != nil {
			return res, fmt.Errorf("housekeeping: list checkpoints: %w", err)
		}
		for _, cp := range page {
			if err := verifyOne(ctx, db, store, ch, prev, cp); err != nil {
				return res, err
			}
			res.Checked++
			if cp.AnchoredAt != nil {
				res.Anchored++
			} else {
				res.Unanchored++
			}
			prev = cp
		}
		if len(page) < defaultBatch {
			return res, nil
		}
	}
}

// verifyOne checks one checkpoint of ch against the one before it, the rows it covers and its anchored copy.
func verifyOne(ctx context.Context, db bun.IDB, store DigestReader, ch chain, prev, cp model.LedgerCheckpoint) error {
	if cp.FromSeq != prev.ToSeq+1 || !bytes.Equal(cp.PrevDigest, prev.Digest) {
		return fmt.Errorf("%w: %s checkpoint %d does not follow checkpoint ending at seq %d", ErrChainBroken, ch.name, cp.ID, prev.ToSeq)
	}
	h := sha256.New()
	h.Write(prev.Digest)
	count, err := hashRange(ctx, db, ch, h, prev.ToSeq, cp.ToSeq, defaultBatch)
	if err != nil {
		return err
	}
	if count != cp.EntryCount || !bytes.Equal(h.Sum(nil), cp.Digest) {
		return fmt.Errorf("%w: %s checkpoint %d (seq %d-%d) no longer matches its rows", ErrChainBroken, ch.name, cp.ID, cp.FromSeq, cp.ToSeq)
	}
	if cp.AnchoredAt == nil {
		return nil
	}
	anchored, err := store.Get(ctx, anchorKey(ch, cp.ToSeq))
	if err != nil {
		return fmt.Errorf("%w: checkpoint %d anchor: %w", ErrChainBroken, cp.ID, err)
	}
	if !bytes.Equal(anchored, cp.Digest) {
		return fmt.Errorf("%w: checkpoint %d differs from its anchored copy", ErrChainBroken, cp.ID)
	}
	return nil
}
