// Writes every signature we make, and every refusal to sign, to the append-only signature_record table. A signature
// is written as an attempted row before Privy is called and a signed or failed row after, linked by one attempt id,
// so a crash while Privy signs still leaves the attempt on record. Refusals are kept once per wallet, purpose and
// reason in each five-minute window. What is signed is hashed exactly and decoded into a short summary.

package signing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
)

// These are the outcomes and purposes a signature record is written with.
const (
	OutcomeAttempted = "attempted"
	OutcomeSigned    = "signed"
	OutcomeFailed    = "failed"
	OutcomeRefused   = "refused"
	OutcomeProposed  = "proposed"

	PurposeTrade          = "trade"
	PurposeTransfer       = "transfer"
	PurposeNativeTransfer = "native_transfer"
	PurposeBurn           = "burn"
	PurposeMint           = "mint"
	PurposeApprove        = "approve"
	PurposePull           = "pull"
	PurposeNonceFill      = "nonce_fill"
	PurposeUsdSend        = "usd_send"
	PurposeWithdraw       = "withdraw"
	PurposeEVMCall        = "evm_call"
	PurposeSolanaTx       = "solana_tx"
	PurposeTypedData      = "typed_data"
	PurposeBuilderApprove = "builder_approval"
	PurposeBuilderClaim   = "builder_claim"

	kindPlatform  = "platform"
	kindDeposit   = "deposit"
	callerSystem  = "system"
	refusalWindow = 5 * time.Minute
	maxReasonLen  = 1000
)

// legPurposes names what a movement leg's action signs, for payloads that cannot be decoded.
var legPurposes = map[string]string{
	"transfer": PurposeTransfer, "spending_limit_pull": PurposePull, "cctp_burn": PurposeBurn, "cctp_mint": PurposeMint,
	"hypercore_send": PurposeUsdSend, "hypercore_withdraw": PurposeWithdraw,
}

// refusals are the reasons we decline to sign, each with the code its record is kept under.
var refusals = []struct {
	err  error
	code string
}{
	{ErrSigningPaused, "signing_paused"},
	{ErrWalletNotActive, "wallet_not_active"},
	{ErrReconciliationMismatch, "reconciliation_mismatch"},
	{ErrDestinationNotReady, "destination_not_ready"},
	{ErrDestinationNotAllowlisted, "destination_not_allowlisted"},
	{ErrNoFloatRule, "no_float_rule"},
	{ErrOverTransferCap, "over_transfer_cap"},
	{ErrOverDailyCap, "over_daily_cap"},
	{ErrEVMTillCall, "evm_till_call"},
	{ErrTillRecipient, "till_recipient"},
	{ErrHyperCoreTillAction, "hypercore_till_action"},
	{ErrTillDestinationChain, "till_destination_chain"},
	{ErrCustomerSignature, "customer_signature"},
	{ErrBuilderFee, "builder_fee_mismatch"},
	{ErrBuilderMissing, "builder_missing"},
	{ErrBuilderAction, "builder_action"},
	{ErrSolanaTillInstruction, "solana_till_instruction"},
	{ErrSolanaTxRefused, "solana_tx_refused"},
	{ErrSolanaTillBurnsOff, "solana_till_burns_off"},
	{ErrTillBurnNotOurs, "till_burn_not_ours"},
	{ErrTillNoMovement, "till_no_movement"},
	{ErrTillAmount, "till_amount"},
	{ErrTradeRefused, "trade_refused"},
	{ErrCustomerNotActive, "customer_not_active"},
	{ErrNoTradingAccount, "no_trading_account"},
	{hyperliquid.ErrNotTradeAction, "not_trade_action"},
	{hyperliquid.ErrBadTradeNonce, "bad_trade_nonce"},
}

// RefusalCode returns the code a refusal is recorded under, or false when err is not a refusal to sign.
func RefusalCode(err error) (string, bool) {
	for _, r := range refusals {
		if errors.Is(err, r.err) {
			return r.code, true
		}
	}
	return "", false
}

// isGateRefusal reports whether err is a refusal the gate has already recorded.
func isGateRefusal(err error) bool {
	return isAny(err, gateRefusals) || errors.Is(err, ErrDestinationNotAllowlisted)
}

// Meta says what a signature is for, and for a customer's order the USDC it moves, set by the caller on the context;
// the movement set by ForMovement fills in the rest.
type Meta struct {
	Purpose        string
	AppID          *int
	CustomerID     *uuid.UUID
	MovementID     *uuid.UUID
	LegID          *uuid.UUID
	ProviderCallID *uuid.UUID
	Caller         string
	Turnover       *Turnover
}

// metaKey keys a signature's Meta in a context.
type metaKey struct{}

// WithMeta marks ctx with what the signatures made under it are for.
func WithMeta(ctx context.Context, m Meta) context.Context {
	return context.WithValue(ctx, metaKey{}, m)
}

// metaOf returns the Meta on ctx, filled in from the movement leg ForMovement put there.
func metaOf(ctx context.Context) Meta {
	m, _ := ctx.Value(metaKey{}).(Meta)
	if ml, ok := ctx.Value(movementKey{}).(movementLeg); ok {
		m = withMovement(m, ml.mv, ml.leg)
	}
	return m
}

// withMovement fills the movement, leg, business and customer of m from a movement leg where m leaves them empty.
func withMovement(m Meta, mv model.Movement, leg model.MovementLeg) Meta {
	if m.MovementID == nil {
		m.MovementID = &mv.ID
	}
	if m.LegID == nil && leg.ID != uuid.Nil {
		m.LegID = &leg.ID
	}
	if m.AppID == nil {
		m.AppID = mv.AppID
	}
	if m.CustomerID == nil {
		m.CustomerID = mv.CustomerID
	}
	if m.Purpose == "" {
		m.Purpose = legPurposes[leg.Action]
	}
	return m
}

// walletRef is the wallet a signature is made with, as far as the signer knows it.
type walletRef struct {
	Address    string
	Kind       string
	ChainID    *string
	AppID      *int
	CustomerID *uuid.UUID
}

// signed is what one signature is about: its purpose, the hash of exactly what is signed and its decoded summary.
type signed struct {
	purpose string
	hash    []byte
	summary map[string]any
}

// Recorder writes signature records through its own connection, so they stay even when the caller's work rolls back.
type Recorder struct {
	db bun.IDB
}

// NewRecorder returns a Recorder writing through db, which must connect as a uf_app member.
func NewRecorder(db bun.IDB) *Recorder {
	return &Recorder{db: db}
}

// row builds the record common to every outcome of one signature.
func row(ctx context.Context, w walletRef, s signed, attempt uuid.UUID, outcome string) model.SignatureRecord {
	m := metaOf(ctx)
	purpose := s.purpose
	if m.Purpose != "" && (purpose == PurposeSolanaTx || purpose == PurposeTypedData || purpose == PurposeEVMCall || m.Purpose == PurposeBuilderClaim) {
		purpose = m.Purpose
	}
	r := model.SignatureRecord{
		AttemptID: attempt, AppID: m.AppID, ChainID: w.ChainID, WalletKind: w.Kind, Purpose: purpose, Outcome: outcome,
		MovementID: m.MovementID, LegID: m.LegID, CustomerID: m.CustomerID, ProviderCallID: m.ProviderCallID,
		RequestHash: s.hash, Summary: summaryJSON(m.Turnover.addTo(s.summary)), Caller: m.Caller,
	}
	if w.Address != "" {
		r.WalletAddress = &w.Address
	}
	if r.AppID == nil {
		r.AppID = w.AppID
	}
	if r.CustomerID == nil {
		r.CustomerID = w.CustomerID
	}
	if r.Caller == "" {
		r.Caller = callerSystem
	}
	if id := logger.RequestIDFromContext(ctx); id != "" {
		r.RequestID = &id
	}
	return r
}

// summaryJSON encodes a decoded summary, or an empty object when there is none.
func summaryJSON(summary map[string]any) json.RawMessage {
	raw, err := json.Marshal(summary)
	if err != nil || summary == nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

// sign writes the attempted row, runs call, and writes the signed row with the reference call returns or the failed row with its error.
func (r *Recorder) sign(ctx context.Context, w walletRef, s signed, call func() (string, error)) error {
	if r == nil {
		_, err := call()
		return err
	}
	attempt := uuid.Must(uuid.NewV7())
	if err := r.insert(ctx, row(ctx, w, s, attempt, OutcomeAttempted), ""); err != nil {
		return err
	}
	ref, err := call()
	if err != nil {
		failed := row(ctx, w, s, attempt, OutcomeFailed)
		failed.Reason = reason(err)
		return errors.Join(err, r.insert(ctx, failed, "(attempt_id, outcome) WHERE outcome IN ('attempted','failed')"))
	}
	done := row(ctx, w, s, attempt, OutcomeSigned)
	done.Signature = &ref
	return r.insert(ctx, done, "(wallet_address, purpose, request_hash) WHERE outcome = 'signed'")
}

// refuse records that we declined to sign, once per business, customer, wallet, purpose and reason in each window, when err is a refusal.
func (r *Recorder) refuse(ctx context.Context, w walletRef, s signed, err error) error {
	code, ok := RefusalCode(err)
	if r == nil || !ok {
		return nil
	}
	rec := row(ctx, w, s, uuid.Must(uuid.NewV7()), OutcomeRefused)
	window := time.Now().UTC().Truncate(refusalWindow)
	rec.ReasonCode, rec.Reason, rec.RefusalWindow = &code, reason(err), &window
	return r.insert(ctx, rec, "(app_id, customer_id, wallet_address, purpose, reason_code, refusal_window) WHERE outcome = 'refused'")
}

// insert writes one record, doing nothing when conflict names a unique index the row already matches.
func (r *Recorder) insert(ctx context.Context, rec model.SignatureRecord, conflict string) error {
	q := r.db.NewInsert().Model(&rec).ExcludeColumn("seq", "id", "occurred_at")
	if conflict != "" {
		q = q.On("CONFLICT " + conflict + " DO NOTHING")
	}
	if _, err := q.Exec(ctx); err != nil {
		return fmt.Errorf("signing: write signature record: %w", err)
	}
	return nil
}

// reason returns err's text, cut to a length the record keeps.
func reason(err error) *string {
	s := err.Error()
	if len(s) > maxReasonLen {
		s = s[:maxReasonLen]
	}
	return &s
}

// digest returns the SHA-256 of b.
func digest(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

// evmSigned decodes an unsigned EVM transaction from from into its purpose, exact hash and summary.
func evmSigned(from common.Address, tx *types.Transaction) signed {
	raw, _ := tx.MarshalBinary()
	data := tx.Data()
	sum := map[string]any{"chain_id": tx.ChainId().String(), "nonce": tx.Nonce(), "value": orZero(tx.Value()).String()}
	if tx.To() != nil {
		sum["to"] = strings.ToLower(tx.To().Hex())
	}
	if len(data) >= 4 {
		sum["selector"] = hexutil.Encode(data[:4])
	}
	return signed{purpose: evmPurpose(from, tx, data, sum), hash: digest(raw), summary: sum}
}

// evmPurpose names what an EVM transaction does and adds its decoded fields to sum.
func evmPurpose(from common.Address, tx *types.Transaction, data []byte, sum map[string]any) string {
	if len(data) == 0 {
		if tx.To() != nil && *tx.To() == from && orZero(tx.Value()).Sign() == 0 {
			return PurposeNonceFill
		}
		return PurposeNativeTransfer
	}
	if to, amount, ok := evm.DecodeERC20Transfer(data); ok {
		sum["recipient"], sum["amount"] = strings.ToLower(to.Hex()), amount.String()
		return PurposeTransfer
	}
	if spender, amount, ok := evm.DecodeERC20Approve(data); ok {
		sum["spender"], sum["amount"] = strings.ToLower(spender.Hex()), amount.String()
		return PurposeApprove
	}
	if burn, err := cctp.DecodeDepositForBurn(data); err == nil {
		sum["amount"], sum["destination_domain"] = burn.Amount.String(), uint32(burn.DestinationDomain)
		sum["mint_recipient"], sum["destination_caller"] = hexutil.Encode(burn.MintRecipient[:]), hexutil.Encode(burn.DestinationCaller[:])
		sum["burn_token"], sum["hook_data"] = strings.ToLower(burn.BurnToken.Hex()), hexutil.Encode(burn.HookData)
		return PurposeBurn
	}
	if cctp.IsReceiveMessage(data) {
		return PurposeMint
	}
	if pull, _, err := safe.DecodeExecuteAllowanceTransfer(data); err == nil {
		sum["safe"], sum["recipient"], sum["amount"] = strings.ToLower(pull.Safe.Hex()), strings.ToLower(pull.To.Hex()), pull.Amount.String()
		return PurposePull
	}
	return PurposeEVMCall
}

// evmRef returns the hash of a signed EVM transaction.
func evmRef(raw []byte) (string, error) {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(raw); err != nil {
		return "", fmt.Errorf("signing: decode signed transaction: %w", err)
	}
	return strings.ToLower(tx.Hash().Hex()), nil
}

// solanaSigned hashes an unsigned Solana transaction; its purpose comes from the movement leg being signed.
func solanaSigned(unsigned []byte) signed {
	return signed{purpose: PurposeSolanaTx, hash: digest(unsigned), summary: map[string]any{"size": len(unsigned)}}
}

// solanaRef returns the first signature of a signed Solana transaction.
func solanaRef(raw []byte) (string, error) {
	tx, err := sol.TransactionFromBytes(raw)
	if err != nil || len(tx.Signatures) == 0 {
		return "", fmt.Errorf("signing: decode signed Solana transaction: %w", err)
	}
	return tx.Signatures[0].String(), nil
}

// typedSigned decodes EIP-712 typed data into its purpose, exact hash and summary.
func typedSigned(raw []byte) signed {
	var in typedDataJSON
	_ = json.Unmarshal(raw, &in)
	purpose := PurposeTypedData
	switch in.PrimaryType {
	case privy.HyperliquidUsdSend:
		purpose = PurposeUsdSend
	case privy.HyperliquidSendToEvm:
		purpose = PurposeWithdraw
	case privy.HyperliquidApproveBuilderFee:
		purpose = PurposeBuilderApprove
	case "Agent":
		purpose = PurposeTrade
	}
	return signed{purpose: purpose, hash: digest(raw), summary: map[string]any{"primary_type": in.PrimaryType, "message": in.Message}}
}

// tradeSummary is the decoded form of a customer's trading action kept with its record.
func tradeSummary(a hyperliquid.TradeAction) map[string]any {
	return map[string]any{"type": a.Type, "nonce": a.Nonce, "connection_id": a.ConnectionID, "orders": a.Orders, "leverage": a.Leverage}
}

// gateSigned describes a movement leg the gate refused: nothing was built yet, so it is keyed by the leg.
func gateSigned(leg model.MovementLeg) signed {
	purpose := legPurposes[leg.Action]
	if purpose == "" {
		purpose = PurposeEVMCall
	}
	return signed{purpose: purpose, hash: digest([]byte("leg:" + leg.ID.String())), summary: map[string]any{"leg_action": leg.Action}}
}

// hexSig returns a typed-data signature as hex.
func hexSig(sig []byte) string {
	return "0x" + hex.EncodeToString(sig)
}
