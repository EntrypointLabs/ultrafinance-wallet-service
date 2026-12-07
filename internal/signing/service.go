// The one path from a movement leg to a Privy signature. Prepare runs the gate inside a transaction, reserves the
// EVM or HyperCore nonce on the leg, marks it signing and writes the provider_call intent, then commits; only then
// do SignEVM, SignSolana and SignTypedData call Privy, re-running the gate first and checking what Privy returns
// (sender, unchanged transaction or message). MarkBroadcast, MarkFailed and NewAttempt move the leg on afterwards.

package signing

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/nonce"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

var ErrAlreadySent = errors.New("signing: leg was already sent")

var ErrLegBusy = errors.New("signing: another replica is signing this leg")

var ErrLostClaim = errors.New("signing: this replica no longer holds the leg; do not send")

var ErrNotServerSigned = errors.New("signing: sending wallet is not a Privy wallet this service signs for")

var ErrLegMismatch = errors.New("signing: what is being signed does not match the prepared leg")

var ErrWrongTypedDataSigner = errors.New("signing: typed data signature is not from the sending account")

// Prepared is a leg that passed the gate, with its nonce reserved and both ends resolved.
type Prepared struct {
	Movement model.Movement
	Leg      model.MovementLeg
	Chain    model.Chain
	Asset    model.Asset
	From     Party
	To       string
}

// SignKey is the base Privy idempotency key for a leg attempt; it is stable across crashes and retries.
func (p Prepared) SignKey() string {
	return "sign-" + p.Leg.ID.String()
}

// Service turns prepared movement legs into Privy signatures.
type Service struct {
	db    *bun.DB
	gate  *Gate
	privy Privy
	rec   *Recorder
}

// NewService returns the signing service; db must connect as a uf_app member.
func NewService(db *bun.DB, gate *Gate, api Privy) *Service {
	return &Service{db: db, gate: gate, privy: api, rec: NewRecorder(db)}
}

// claimLease is how long a replica's claim on a leg lasts before another replica may take the leg over.
const claimLease = 2 * time.Minute

// Prepare claims the leg for this replica, checks it, reserves its nonce, marks it signing and records the Privy intent, all in one committed transaction.
func (s *Service) Prepare(ctx context.Context, legID uuid.UUID) (Prepared, error) {
	var p Prepared
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		if err := claimable(ctx, tx, legID); err != nil {
			return err
		}
		var err error
		if p, err = load(ctx, tx, legID); err != nil {
			return err
		}
		if p.From.PrivyWalletID == "" {
			return ErrNotServerSigned
		}
		if err := s.gate.Check(ctx, tx, p.Movement, p.Leg, p.From, true); err != nil {
			return err
		}
		if p.Leg.Nonce == nil {
			n, err := s.reserveNonce(ctx, tx, p)
			if err != nil {
				return err
			}
			p.Leg.Nonce = n
		}
		p.Leg.Status, p.Leg.UpdatedAt = "signing", store.Now()
		if _, err := tx.NewUpdate().Model(&p.Leg).Column("status", "nonce", "updated_at").WherePK().Exec(ctx); err != nil {
			return fmt.Errorf("signing: mark leg signing: %w", err)
		}
		return beginIntent(ctx, tx, p)
	})
	return p, err
}

// claimable locks the leg row and allows the claim only if the leg is pending or another replica's claim has lapsed.
func claimable(ctx context.Context, tx bun.Tx, legID uuid.UUID) error {
	var leg model.MovementLeg
	err := tx.NewSelect().Model(&leg).Column("status", "updated_at").Where("id = ?", legID).For("UPDATE").Scan(ctx)
	if err != nil {
		return fmt.Errorf("signing: lock leg: %w", err)
	}
	switch {
	case leg.Status == "pending":
		return nil
	case leg.Status == "signing" && time.Since(leg.UpdatedAt) > claimLease:
		return nil
	case leg.Status == "signing":
		return ErrLegBusy
	}
	return ErrAlreadySent
}

// reserveNonce takes the next EVM nonce for the sender, or a millisecond nonce for a HyperCore action; Solana needs none.
func (s *Service) reserveNonce(ctx context.Context, tx bun.Tx, p Prepared) (*int64, error) {
	switch p.Chain.Family {
	case "evm":
		n, err := nonce.Take(ctx, tx, p.Chain.ID, p.From.Address)
		return &n, err
	case "hypercore":
		n := store.Now().UnixMilli()
		return &n, nil
	}
	return nil, nil
}

// beginIntent writes the intent for a leg's signing call: in provider_call for a business, in platform_provider_call for ours.
func beginIntent(ctx context.Context, tx bun.IDB, p Prepared) error {
	_, err := providercall.Begin(ctx, tx, intentFor(p))
	return err
}

// intentFor describes the Privy signing call for a leg in the shape provider_call stores.
func intentFor(p Prepared) providercall.Intent {
	return providercall.Intent{
		AppID:          p.Movement.AppID,
		Provider:       providercall.ProviderPrivy,
		Operation:      "sign:" + p.Leg.Action,
		IdempotencyKey: p.SignKey(),
		Request:        map[string]any{"leg_id": p.Leg.ID, "nonce": p.Leg.Nonce},
		TargetType:     "movement_leg",
		TargetID:       &p.Leg.ID,
	}
}

// signer binds Privy to the leg's sender and marks ctx with the leg, so the signature is recorded against its movement.
func (s *Service) signer(ctx context.Context, p Prepared) (context.Context, privySigner) {
	w := walletRef{Address: p.From.Address, Kind: p.From.Kind, ChainID: &p.Leg.ChainID}
	return ForMovement(ctx, p.Movement, p.Leg), privySigner{api: s.privy, walletID: p.From.PrivyWalletID, key: p.SignKey(), rec: s.rec, wallet: w}
}

// recheck reloads the sender and runs the gate again, without the cap lock, immediately before Privy is called.
func (s *Service) recheck(ctx context.Context, p Prepared) error {
	from, err := sender(ctx, s.db, p.Movement)
	if err != nil {
		return err
	}
	return s.gate.Check(ctx, s.db, p.Movement, p.Leg, from, false)
}

// SignEVM has Privy sign tx for the leg's sender and returns the raw bytes only if they are exactly tx, signed by that sender.
func (s *Service) SignEVM(ctx context.Context, p Prepared, tx *types.Transaction) ([]byte, *types.Transaction, error) {
	if p.Leg.Nonce == nil || tx.Nonce() != uint64(*p.Leg.Nonce) {
		return nil, nil, ErrLegMismatch
	}
	if err := s.recheck(ctx, p); err != nil {
		return nil, nil, err
	}
	ctx, signer := s.signer(ctx, p)
	return evm.SignAndVerify(ctx, signer, common.HexToAddress(p.From.Address), tx)
}

// SignSolana has Privy sign tx for the leg's sender and returns it only if the message is unchanged and fully signed.
func (s *Service) SignSolana(ctx context.Context, p Prepared, tx *sol.Transaction) (*sol.Transaction, error) {
	if err := s.recheck(ctx, p); err != nil {
		return nil, err
	}
	ctx, p0 := s.signer(ctx, p)
	signer := solanaSigner{p0}
	return solana.Sign(ctx, signer, p.From.Address, tx)
}

// SignTypedData has Privy sign a HyperCore action for the leg's sender and checks the signature recovers to that sender.
func (s *Service) SignTypedData(ctx context.Context, p Prepared, a hyperliquid.Action) (hyperliquid.Signature, error) {
	if !strings.EqualFold(a.Signer, p.From.Address) || p.Leg.Nonce == nil || a.Nonce != *p.Leg.Nonce {
		return hyperliquid.Signature{}, ErrLegMismatch
	}
	if err := s.recheck(ctx, p); err != nil {
		return hyperliquid.Signature{}, err
	}
	payload, err := a.TypedData()
	if err != nil {
		return hyperliquid.Signature{}, err
	}
	ctx, signer := s.signer(ctx, p)
	sig, err := signer.SignTypedData(ctx, p.From.Address, payload)
	if err != nil {
		return hyperliquid.Signature{}, err
	}
	if err := checkTypedDataSigner(payload, sig, p.From.Address); err != nil {
		return hyperliquid.Signature{}, err
	}
	return hyperliquid.SplitSignature(sig)
}

// checkTypedDataSigner recovers the address that made sig over the EIP-712 payload and compares it with want.
func checkTypedDataSigner(payload, sig []byte, want string) error {
	var td apitypes.TypedData
	if err := json.Unmarshal(payload, &td); err != nil {
		return fmt.Errorf("signing: decode typed data: %w", err)
	}
	hash, _, err := apitypes.TypedDataAndHash(td)
	if err != nil {
		return fmt.Errorf("signing: hash typed data: %w", err)
	}
	if len(sig) != 65 {
		return ErrWrongTypedDataSigner
	}
	rsv := append([]byte(nil), sig...)
	if rsv[64] >= 27 {
		rsv[64] -= 27
	}
	pub, err := crypto.SigToPub(hash, rsv)
	if err != nil || !strings.EqualFold(pubAddress(pub), want) {
		return ErrWrongTypedDataSigner
	}
	return nil
}

// pubAddress returns the hex address of a public key.
func pubAddress(pub *ecdsa.PublicKey) string {
	return crypto.PubkeyToAddress(*pub).Hex()
}

// MarkBroadcast records the hash (or HyperCore reference) before sending, only while this replica still holds the claim and the movement is still open; on any error the caller must not send.
func (s *Service) MarkBroadcast(ctx context.Context, p Prepared, txHash string) error {
	return store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		if err := checkMovementOpen(ctx, tx, p.Movement.ID, true); err != nil {
			return err
		}
		res, err := tx.NewUpdate().Model((*model.MovementLeg)(nil)).
			Set("status = 'broadcast'").
			Set("tx_hash = ?", txHash).
			Set("broadcast_at = now()").
			Set("updated_at = now()").
			Where("id = ?", p.Leg.ID).
			Where("status = 'signing'").
			Where("updated_at = ?", p.Leg.UpdatedAt).
			Exec(ctx)
		if err := store.Affected(res, err); errors.Is(err, store.ErrNotFound) {
			return ErrLostClaim
		} else if err != nil {
			return fmt.Errorf("signing: mark leg broadcast: %w", err)
		}
		return s.markIntent(ctx, tx, p, nil, txHash)
	})
}

// MarkFailed records that the leg could not be signed or sent, or that the venue refused it, and keeps the reason.
func (s *Service) MarkFailed(ctx context.Context, p Prepared, cause error) error {
	return store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewUpdate().Model((*model.MovementLeg)(nil)).
			Set("status = 'failed'").
			Set("error = ?", cause.Error()).
			Set("updated_at = now()").
			Where("id = ?", p.Leg.ID).
			WhereGroup(" AND ", func(q *bun.UpdateQuery) *bun.UpdateQuery {
				return q.Where("status = 'broadcast'").WhereOr("status = 'signing' AND updated_at = ?", p.Leg.UpdatedAt)
			}).
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("signing: mark leg failed: %w", err)
		}
		return s.markIntent(ctx, tx, p, cause, "")
	})
}

// release puts this replica's signing leg back to pending, keeping its nonce, so it is signed again once the gate passes.
func (s *Service) release(ctx context.Context, p Prepared) error {
	_, err := s.db.NewUpdate().Model((*model.MovementLeg)(nil)).
		Set("status = 'pending'").Set("updated_at = now()").
		Where("id = ?", p.Leg.ID).Where("status = 'signing'").Where("updated_at = ?", p.Leg.UpdatedAt).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("signing: release leg: %w", err)
	}
	return nil
}

// markIntent closes the intent of a leg's signing call with its outcome.
func (s *Service) markIntent(ctx context.Context, tx bun.IDB, p Prepared, cause error, ref string) error {
	call, err := providercall.Begin(ctx, tx, intentFor(p))
	if err != nil {
		return err
	}
	if cause != nil {
		return providercall.MarkFailed(ctx, tx, call, cause)
	}
	return providercall.MarkSucceeded(ctx, tx, call, ref)
}

// NewAttempt marks a stuck or expired leg dropped and adds the next attempt of the same step; keepNonce reuses the EVM nonce to replace a stuck transaction.
func (s *Service) NewAttempt(ctx context.Context, legID uuid.UUID, reason string, keepNonce bool) (model.MovementLeg, error) {
	var next model.MovementLeg
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		var old model.MovementLeg
		if err := tx.NewSelect().Model(&old).Where("id = ?", legID).For("UPDATE").Scan(ctx); err != nil {
			return fmt.Errorf("signing: read leg: %w", err)
		}
		if _, err := tx.NewUpdate().Model((*model.MovementLeg)(nil)).
			Set("status = 'dropped'").Set("error = ?", reason).Set("updated_at = now()").
			Where("id = ?", legID).Where("status in ('signing', 'broadcast')").Exec(ctx); err != nil {
			return fmt.Errorf("signing: drop leg: %w", err)
		}
		next = model.MovementLeg{
			MovementID: old.MovementID, Seq: old.Seq, Attempt: old.Attempt + 1, ChainID: old.ChainID,
			Action: old.Action, SignerAddress: old.SignerAddress,
		}
		if keepNonce {
			next.Nonce = old.Nonce
		}
		if _, err := tx.NewInsert().Model(&next).On("conflict (movement_id, seq, attempt) do nothing").Returning("*").Exec(ctx); err != nil {
			return fmt.Errorf("signing: add attempt: %w", err)
		}
		return tx.NewSelect().Model(&next).
			Where("movement_id = ?", old.MovementID).Where("seq = ?", old.Seq).Where("attempt = ?", old.Attempt+1).Scan(ctx)
	})
	return next, err
}

// amountBig returns the movement amount as a big integer of base units.
func amountBig(p Prepared) *big.Int {
	return p.Movement.Amount.BigInt()
}
