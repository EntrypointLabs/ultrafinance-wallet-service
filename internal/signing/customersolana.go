// Signs a customer's Jupiter, Phoenix, World and Jupiter prediction transactions with their own Privy Solana wallet for
// routing. The customer pays the fee and signs only its own slot; other signers must be the venue's, and their signatures
// are kept. Programs are on the venue's list, nothing leaves outside a venue program, the order passes tradelimits.go,
// and the intent is keyed by the message's SHA-256. phoenixsolana.go holds Phoenix's exceptions.

package signing

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	sol "github.com/gagliardetto/solana-go"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/seed"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// These are the Solana venues, the intent's operation, the compute budget price instruction, refusal codes and the intent key prefix.
const (
	venueJupiter                    = "jupiter"
	venuePhoenix                    = "phoenix"
	venueWorld                      = "world"
	venueJupiterPM                  = "jupiter_pm"
	opSignSolanaTrade               = "sign_solana_trade"
	computeUnitPriceIx              = 3
	CodeSolanaTxRefused             = "solana_tx_refused"
	CodeRequestIDReused             = "request_id_reused"
	CodePredictionVenuesUnavailable = "prediction_venues_unavailable"
	solanaTradeKeyPrefix            = "sol_tx_"
)

var ErrSolanaTxRefused = errors.New("signing: the Solana transaction breaks the venue's signing rules")

var ErrRequestReused = errors.New("signing: this request id was already used for a different transaction")

var ErrSolanaBadSignature = errors.New("signing: Privy's Solana signature does not verify for the customer's account")

// solanaCommonPrograms are the programs a transaction on any Solana venue may call: compute budget, both token programs and associated token accounts.
var solanaCommonPrograms = []sol.PublicKey{sol.ComputeBudget, sol.TokenProgramID, sol.Token2022ProgramID, sol.SPLAssociatedTokenAccountProgramID}

// SolanaVenues holds each venue's programs, the compute unit price cap, Phoenix's onboarder and each venue's pinned co-signers.
type SolanaVenues struct {
	Programs            map[string][]sol.PublicKey
	MaxComputeUnitPrice uint64
	Onboarder           sol.PublicKey
	CoSigners           map[string][]sol.PublicKey
}

// SolanaSignRequest is one Solana venue transaction to sign for a business's customer, with what routing says about
// its order or, for a Phoenix deposit or withdrawal, its collateral move.
type SolanaSignRequest struct {
	AppID       int
	CustomerID  uuid.UUID
	Account     string
	Transaction []byte
	RequestID   string
	Order       SolanaOrder
	Collateral  *SolanaCollateral
}

// SolanaSignature is the signed transaction and its signature, the transaction's id on chain.
type SolanaSignature struct {
	Transaction []byte
	Signature   string
}

// SolanaTradeSigner signs customers' Solana venue transactions through Privy, once they pass the venue and business rules.
type SolanaTradeSigner struct {
	db     *bun.DB
	privy  Privy
	limits *TradeLimits
	venues SolanaVenues
	now    func() time.Time
	rec    *Recorder
}

// NewSolanaTradeSigner returns a SolanaTradeSigner; db must connect as a uf_app member and now may be nil for the clock.
func NewSolanaTradeSigner(db *bun.DB, api Privy, limits *TradeLimits, venues SolanaVenues, now func() time.Time) *SolanaTradeSigner {
	if now == nil {
		now = time.Now
	}
	return &SolanaTradeSigner{db: db, privy: api, limits: limits, venues: venues, now: now, rec: NewRecorder(db)}
}

// solanaIntent is what the intent row records for one Solana trade signature: the venue, the account and the message's hash.
type solanaIntent struct {
	Venue       string `json:"venue"`
	Account     string `json:"account"`
	MessageHash string `json:"message_hash"`
}

// Sign checks the transaction, the customer and the order and returns the customer's signed transaction, the same one again on a replay.
func (s *SolanaTradeSigner) Sign(ctx context.Context, req SolanaSignRequest) (SolanaSignature, error) {
	if err := s.limits.Allow(ctx, req.AppID); err != nil {
		return SolanaSignature{}, err
	}
	m := metaOf(ctx)
	m.Purpose, m.AppID, m.CustomerID = PurposeTrade, &req.AppID, &req.CustomerID
	ctx = WithMeta(ctx, m)
	w := walletRef{Address: req.Account, Kind: ownerCustomer, AppID: &req.AppID, CustomerID: &req.CustomerID, ChainID: ledger.Ptr(seed.ChainSolana)}
	what := signed{purpose: PurposeTrade, hash: digest(req.Transaction), summary: solanaSummary(req)}
	tx, message, venue, err := s.check(ctx, req)
	if err != nil {
		return SolanaSignature{}, errors.Join(err, s.rec.refuse(ctx, w, what, err))
	}
	hash := digest(message)
	m.Turnover = solanaTurnover(hex.EncodeToString(hash), req.Order)
	ctx = WithMeta(ctx, m)
	if err := s.claimRequest(ctx, req, hash); err != nil {
		return SolanaSignature{}, err
	}
	in := providercall.Intent{
		AppID: &req.AppID, Provider: providercall.ProviderPrivy, Operation: opSignSolanaTrade,
		IdempotencyKey: solanaTradeKeyPrefix + req.CustomerID.String() + "_" + hex.EncodeToString(hash),
		Request:        solanaIntent{Venue: req.Order.Venue, Account: req.Account, MessageHash: hex.EncodeToString(hash)},
		TargetType:     targetVenueAcc, TargetID: &venue.ID,
	}
	var out SolanaSignature
	refuse := func(err error) error { return s.rec.refuse(ctx, w, what, err) }
	err = lock.Advisory(ctx, s.db, providercall.LockName(in), func(ctx context.Context) error {
		return s.limits.withTurnover(ctx, s.db, in, req.CustomerID, m.Turnover, refuse, func(ctx context.Context) error {
			var err error
			out, err = s.sign(ctx, in, tx, message, venue.walletID, w)
			return err
		})
	})
	return out, err
}

// solanaVenueAccount is the customer's account on a Solana venue and the Privy wallet that signs for it.
type solanaVenueAccount struct {
	ID       uuid.UUID
	walletID string
}

// check decodes the transaction and refuses it unless the customer, their venue account, the transaction's shape and the order all pass.
func (s *SolanaTradeSigner) check(ctx context.Context, req SolanaSignRequest) (*sol.Transaction, []byte, solanaVenueAccount, error) {
	allowed, ok := s.venues.Programs[req.Order.Venue]
	if !ok {
		return nil, nil, solanaVenueAccount{}, fmt.Errorf("%w: %q is not a Solana venue", ErrSolanaTxRefused, req.Order.Venue)
	}
	kind := accountKind{venue: req.Order.Venue, family: "solana", chain: seed.ChainSolana}
	wallet, venue, tier, err := tradingAccount(ctx, s.db, req.AppID, req.CustomerID, kind)
	if err != nil {
		return nil, nil, solanaVenueAccount{}, err
	}
	if venue.AccountAddress != req.Account {
		return nil, nil, solanaVenueAccount{}, fmt.Errorf("%w: %s is not the customer's %s account", ErrNoTradingAccount, req.Account, req.Order.Venue)
	}
	account, err := sol.PublicKeyFromBase58(req.Account)
	if err != nil {
		return nil, nil, solanaVenueAccount{}, fmt.Errorf("%w: account %q is not a public key", ErrSolanaTxRefused, req.Account)
	}
	if req.Collateral != nil && (req.Order.Venue != venuePhoenix || req.Order.Market != "" || req.Order.NotionalUSDC != nil || req.Order.Leverage != nil) {
		return nil, nil, solanaVenueAccount{}, fmt.Errorf("%w: only a Phoenix transaction that is not an order may carry a collateral move", ErrSolanaTxRefused)
	}
	rules := venueRules{venue: req.Order.Venue, onboarder: s.venues.Onboarder, collateral: req.Collateral, coSigners: s.venues.CoSigners[req.Order.Venue]}
	tx, message, err := checkVenueTransaction(req.Transaction, account, append(slices.Clone(solanaCommonPrograms), allowed...), s.venues.MaxComputeUnitPrice, rules)
	if err != nil {
		return nil, nil, solanaVenueAccount{}, err
	}
	if err := s.limits.CheckSolana(ctx, req.AppID, tier, req.Order); err != nil {
		return nil, nil, solanaVenueAccount{}, err
	}
	return tx, message, solanaVenueAccount{ID: venue.ID, walletID: wallet.PrivyWalletID}, nil
}

// solanaSignRequest is one row of solana_sign_request: a caller's request id and the hash of the message it named.
type solanaSignRequest struct {
	bun.BaseModel `bun:"table:solana_sign_request"`

	AppID       int       `bun:"app_id,pk"`
	CustomerID  uuid.UUID `bun:"customer_id,pk"`
	RequestID   string    `bun:"request_id,pk"`
	Venue       string    `bun:"venue"`
	MessageHash []byte    `bun:"message_hash"`
}

// claimRequest ties the request id to the message's hash the first time it is seen, and refuses it later for any other message.
func (s *SolanaTradeSigner) claimRequest(ctx context.Context, req SolanaSignRequest, hash []byte) error {
	row := solanaSignRequest{AppID: req.AppID, CustomerID: req.CustomerID, RequestID: req.RequestID, Venue: req.Order.Venue, MessageHash: hash}
	if _, err := s.db.NewInsert().Model(&row).On("CONFLICT (app_id, customer_id, request_id) DO NOTHING").Exec(ctx); err != nil {
		return fmt.Errorf("signing: record solana sign request: %w", err)
	}
	var stored solanaSignRequest
	err := s.db.NewSelect().Model(&stored).
		Where("app_id = ?", req.AppID).Where("customer_id = ?", req.CustomerID).Where("request_id = ?", req.RequestID).
		Scan(ctx)
	if err != nil {
		return fmt.Errorf("signing: read solana sign request: %w", err)
	}
	if !slices.Equal(stored.MessageHash, hash) {
		return ErrRequestReused
	}
	return nil
}

// sign does the work of Sign while the intent's lock is held: it returns the stored signature or has Privy sign and checks it.
func (s *SolanaTradeSigner) sign(ctx context.Context, in providercall.Intent, tx *sol.Transaction, message []byte, walletID string, w walletRef) (SolanaSignature, error) {
	row, err := providercall.Begin(ctx, s.db, in)
	if err != nil {
		return SolanaSignature{}, err
	}
	if row.Status == providercall.StatusSucceeded && row.ProviderRef != nil {
		sig, err := sol.SignatureFromBase58(*row.ProviderRef)
		if err != nil {
			return SolanaSignature{}, fmt.Errorf("signing: stored Solana signature: %w", err)
		}
		tx.Signatures[0] = sig
		return solanaResult(tx)
	}
	m := metaOf(ctx)
	m.ProviderCallID = &row.ID
	ctx = WithMeta(ctx, m)
	signer := solanaSigner{privySigner{api: s.privy, walletID: walletID, key: fmt.Sprintf("%s-a%d", row.IdempotencyKey, row.Attempts), rec: s.rec, wallet: w}}
	done, err := solana.SignFor(ctx, signer, w.Address, tx)
	if err == nil && !done.Signatures[0].Verify(tx.Message.AccountKeys[0], message) {
		err = ErrSolanaBadSignature
	}
	if err != nil {
		return SolanaSignature{}, errors.Join(err, providercall.MarkUnknown(ctx, s.db, row, err))
	}
	if err := providercall.MarkSucceeded(ctx, s.db, row, done.Signatures[0].String()); err != nil {
		return SolanaSignature{}, err
	}
	tx.Signatures[0] = done.Signatures[0]
	return solanaResult(tx)
}

// solanaResult encodes a signed transaction and names its signature.
func solanaResult(tx *sol.Transaction) (SolanaSignature, error) {
	raw, err := tx.MarshalBinary()
	if err != nil {
		return SolanaSignature{}, fmt.Errorf("signing: encode signed Solana transaction: %w", err)
	}
	return SolanaSignature{Transaction: raw, Signature: tx.Signatures[0].String()}, nil
}

// solanaSummary is the decoded form of a customer's Solana venue transaction kept with its record.
func solanaSummary(req SolanaSignRequest) map[string]any {
	return map[string]any{
		"venue": req.Order.Venue, "account": req.Account, "request_id": req.RequestID, "market": req.Order.Market,
		"notional_usdc": req.Order.NotionalUSDC, "leverage": req.Order.Leverage, "reduce_only": req.Order.ReduceOnly,
		"collateral": req.Collateral,
	}
}

// solanaInstructions decodes a Solana transaction and each instruction's program, refusing with refusal anything malformed.
func solanaInstructions(unsigned []byte, refusal error) (*sol.Transaction, []sol.PublicKey, error) {
	tx, err := sol.TransactionFromBytes(unsigned)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", refusal, err)
	}
	programs := make([]sol.PublicKey, len(tx.Message.Instructions))
	for i, ix := range tx.Message.Instructions {
		if int(ix.ProgramIDIndex) >= len(tx.Message.AccountKeys) {
			return nil, nil, fmt.Errorf("%w: instruction %d names no program of its own", refusal, i)
		}
		programs[i] = tx.Message.AccountKeys[ix.ProgramIDIndex]
	}
	return tx, programs, nil
}

// checkVenueTransaction refuses a venue transaction the account does not pay for, that names a signer the venue does
// not add, or that breaks the program or token rules; co-signatures given are checked and kept, and a withdrawal may carry its one approval.
func checkVenueTransaction(unsigned []byte, account sol.PublicKey, allowed []sol.PublicKey, maxPrice uint64, rules venueRules) (*sol.Transaction, []byte, error) {
	tx, programs, err := solanaInstructions(unsigned, ErrSolanaTxRefused)
	if err != nil {
		return nil, nil, err
	}
	msg := &tx.Message
	if msg.GetVersion() == sol.MessageVersionV1 {
		return nil, nil, fmt.Errorf("%w: v1 transactions are not supported", ErrSolanaTxRefused)
	}
	if len(msg.AccountKeys) == 0 || !msg.AccountKeys[0].Equals(account) {
		return nil, nil, fmt.Errorf("%w: the fee payer must be the customer's account %s", ErrSolanaTxRefused, account)
	}
	signers := int(msg.Header.NumRequiredSignatures)
	if signers < 1 || signers > len(msg.AccountKeys) {
		return nil, nil, fmt.Errorf("%w: the transaction has a malformed signer header", ErrSolanaTxRefused)
	}
	coSigned := rules.coSigned(msg)
	if !coSigned {
		if err := rules.checkCoSigners(msg); err != nil {
			return nil, nil, err
		}
	}
	message, err := msg.MarshalBinary()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrSolanaTxRefused, err)
	}
	if err := keepCoSignatures(tx, message); err != nil {
		return nil, nil, err
	}
	if coSigned {
		if err := checkRegistration(msg, programs, account, rules.onboarder); err != nil {
			return nil, nil, err
		}
	}
	approval, err := rules.withdrawApproval(msg, programs, account)
	if err != nil {
		return nil, nil, err
	}
	for i, ix := range msg.Instructions {
		if !slices.ContainsFunc(allowed, programs[i].Equals) {
			return nil, nil, fmt.Errorf("%w: instruction %d calls program %s, which this venue may not use", ErrSolanaTxRefused, i, programs[i])
		}
		if programs[i].Equals(sol.TokenProgramID) && approval.allows(msg, ix) {
			continue
		}
		if err := checkVenueInstruction(i, programs[i], ix, maxPrice); err != nil {
			return nil, nil, err
		}
	}
	return tx, message, nil
}

// keepCoSignatures refuses a filled customer slot, extra signatures or a co-signature that does not verify, and pads the rest with empty slots.
func keepCoSignatures(tx *sol.Transaction, message []byte) error {
	signers := int(tx.Message.Header.NumRequiredSignatures)
	if len(tx.Signatures) > signers {
		return fmt.Errorf("%w: the transaction carries %d signatures for %d signers", ErrSolanaTxRefused, len(tx.Signatures), signers)
	}
	for i, sig := range tx.Signatures {
		switch {
		case sig.IsZero():
		case i == 0:
			return fmt.Errorf("%w: the customer's signature slot must come empty", ErrSolanaTxRefused)
		case !sig.Verify(tx.Message.AccountKeys[i], message):
			return fmt.Errorf("%w: the signature of %s does not verify", ErrSolanaTxRefused, tx.Message.AccountKeys[i])
		}
	}
	tx.Signatures = append(tx.Signatures, make([]sol.Signature, signers-len(tx.Signatures))...)
	return nil
}

// checkVenueInstruction refuses a compute unit price above the cap and any token instruction the customer signs.
func checkVenueInstruction(i int, program sol.PublicKey, ix sol.CompiledInstruction, maxPrice uint64) error {
	data := []byte(ix.Data)
	switch {
	case program.Equals(sol.ComputeBudget):
		if len(data) == 0 || data[0] != computeUnitPriceIx {
			return nil
		}
		if len(data) < 9 {
			return fmt.Errorf("%w: instruction %d sets a malformed compute unit price", ErrSolanaTxRefused, i)
		}
		if price := binary.LittleEndian.Uint64(data[1:9]); maxPrice > 0 && price > maxPrice {
			return fmt.Errorf("%w: instruction %d offers %d micro-lamports per compute unit, above %d", ErrSolanaTxRefused, i, price, maxPrice)
		}
	case program.Equals(sol.TokenProgramID), program.Equals(sol.Token2022ProgramID):
		for _, idx := range ix.Accounts {
			if idx == 0 {
				return fmt.Errorf("%w: instruction %d is a token instruction signed by the customer outside a venue program", ErrSolanaTxRefused, i)
			}
		}
	}
	return nil
}

// SolanaCollateralBody is a Phoenix deposit's or withdrawal's collateral move: its kind and amount in USDC base units.
type SolanaCollateralBody struct {
	Kind   string `json:"kind" binding:"required,oneof=deposit withdraw"`
	Amount string `json:"amount" binding:"required,max=20"`
}

// SolanaSignBody is the request: venue, account, base64 unsigned transaction, request id, the order's market, USDC
// spent, leverage and reduce-only flag, or a Phoenix collateral move.
type SolanaSignBody struct {
	Venue        string                `json:"venue" binding:"required,oneof=jupiter phoenix world jupiter_pm"`
	Account      string                `json:"account" binding:"required,max=64"`
	Transaction  string                `json:"transaction" binding:"required"`
	RequestID    string                `json:"request_id" binding:"required,max=255"`
	Market       string                `json:"market" binding:"max=64"`
	NotionalUSDC *decimal.Decimal      `json:"notional_usdc" swaggertype:"string"`
	Leverage     *decimal.Decimal      `json:"leverage" swaggertype:"string"`
	ReduceOnly   bool                  `json:"reduce_only"`
	Collateral   *SolanaCollateralBody `json:"collateral"`
}

// SolanaSignView is the reply: the signed transaction in base64 and its base58 signature.
type SolanaSignView struct {
	Transaction string `json:"transaction"`
	Signature   string `json:"signature"`
}

// solanaHandler serves the Solana signing and account lookup routes.
type solanaHandler struct {
	deps   httpapi.Deps
	signer *SolanaTradeSigner
}

// SolanaModule registers the internal routes that sign a customer's Solana venue transaction and find the customer behind an account.
func SolanaModule(signer *SolanaTradeSigner) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := solanaHandler{deps: d, signer: signer}
		r.Internal.POST("/apps/:app_id/customers/:id/solana/sign", httpapi.RequireServiceScope(d, httpapi.ScopeSolanaSign), h.sign)
		r.Internal.GET("/solana/accounts/:address", httpapi.RequireServiceScope(d, httpapi.ScopeSolanaSign), h.account)
	}
}

// sign has the customer's Solana wallet sign one venue transaction.
//
// @Summary  Sign a customer's Solana venue transaction
// @Description Signs a Jupiter, Phoenix, World or Jupiter prediction (jupiter_pm) transaction with the customer's own wallet. The customer's account must pay the fee and is the only signer, except that a World or jupiter_pm order may name one of the venue's pinned co-signers (SOLANA_VENUE_COSIGNERS_WORLD, empty by default so World orders carrying World's Lander are refused until it is pinned; SOLANA_VENUE_COSIGNERS_JUPITER_PM, Jupiter's authority by default): the customer signs only its own slot, a co-signature already on the transaction must verify and is kept, and an empty co-signer slot is left for the venue (World's Lander) to fill. A World or jupiter_pm buy (an order with a positive notional_usdc) is refused unless the business has switched that prediction venue on in the vendoring console, and answers 503 prediction_venues_unavailable when the switches cannot be read; a sell (notional_usdc 0) is signed whether the venue is on or off, so customers can exit positions, and never reads the switches. Otherwise every program must be compute budget, a token program, associated token or one of the venue's, and no token instruction outside a venue program may be signed by the customer. A Jupiter, World or jupiter_pm order must name its market and notional_usdc; a Phoenix order its market and leverage, and unless reduce_only the notional_usdc it moves, which counts against the order and daily turnover caps; a Phoenix transaction with neither is a cancel or collateral move. The same message replays the same signature; the same request_id with another message is refused. A Phoenix withdrawal names collateral {kind: withdraw, amount in base units}: its one SPL approval, to the Ember state from the customer's own canonical-token account that its Ember withdraw converts, must be for exactly that amount. A Phoenix registration may carry Phoenix's onboarder (PHOENIX_ONBOARDER) as a second signer when it only registers the customer's own trader account and has the onboarder grant it capabilities; the customer signs first and the onboarder's signature is left empty.
// @Tags     internal
// @Accept   json
// @Produce  json
// @Param    app_id path int true "Business id"
// @Param    id path string true "Customer id"
// @Param    body body SolanaSignBody true "Venue, account, unsigned transaction, request id and order"
// @Success  200 {object} SolanaSignView
// @Failure  400 {object} httperror.Response "Malformed body, account or transaction encoding"
// @Failure  403 {object} httperror.Response "Service token lacks the solana:sign scope"
// @Failure  404 {object} httperror.Response "The customer has no live account on this venue at that address"
// @Failure  409 {object} httperror.Response "request_id_reused: the request id was used for another message; conflict: the message was signed for another venue or account"
// @Failure  422 {object} httperror.Response "solana_tx_refused: the transaction breaks the venue's rules; trade_refused: the order is outside the business's trading rules"
// @Failure  423 {object} httperror.Response "Business paused (code signing_paused), customer not active (code customer_inactive), or the account has an open reconciliation mismatch (code signing_refused)"
// @Failure  429 {object} httperror.Response "The business is signing too quickly, or another order for this customer is being signed; see Retry-After"
// @Failure  503 {object} httperror.Response "The shared signing rate store is down (code unavailable), or the business's prediction venue switches cannot be read from vendoring (code prediction_venues_unavailable); nothing was signed"
// @Security ServiceAuth
// @Router   /internal/v1/apps/{app_id}/customers/{id}/solana/sign [post]
func (h solanaHandler) sign(c *gin.Context) {
	appID, err := strconv.Atoi(c.Param("app_id"))
	if err != nil || appID < 1 {
		h.deps.Fail(c, httperror.NotFound("not found"))
		return
	}
	customerID, err := httpapi.ParamID(c, "id")
	if err != nil {
		h.deps.Fail(c, err)
		return
	}
	var body SolanaSignBody
	if err := httpapi.Bind(c, &body); err != nil {
		h.deps.Fail(c, err)
		return
	}
	if _, err := sol.PublicKeyFromBase58(body.Account); err != nil {
		h.deps.Fail(c, httperror.BadRequest("account must be a Solana public key"))
		return
	}
	unsigned, err := base64.StdEncoding.DecodeString(body.Transaction)
	if err != nil {
		h.deps.Fail(c, httperror.BadRequest("transaction must be base64"))
		return
	}
	req := SolanaSignRequest{
		AppID: appID, CustomerID: customerID, Account: body.Account, Transaction: unsigned, RequestID: body.RequestID,
		Order: SolanaOrder{Venue: body.Venue, Market: body.Market, NotionalUSDC: body.NotionalUSDC, Leverage: body.Leverage, ReduceOnly: body.ReduceOnly},
	}
	if body.Collateral != nil {
		amount, err := strconv.ParseUint(body.Collateral.Amount, 10, 64)
		if err != nil || amount == 0 {
			h.deps.Fail(c, httperror.BadRequest("collateral amount must be a positive whole number of base units"))
			return
		}
		req.Collateral = &SolanaCollateral{Kind: body.Collateral.Kind, Amount: amount}
	}
	out, err := h.signer.Sign(WithMeta(c.Request.Context(), Meta{Caller: serviceCaller(c)}), req)
	if err != nil {
		setRetryAfter(c, err)
		h.deps.Fail(c, solanaError(err))
		return
	}
	c.JSON(http.StatusOK, SolanaSignView{Transaction: base64.StdEncoding.EncodeToString(out.Transaction), Signature: out.Signature})
}

// solanaError turns a refusal from the Solana trade signer into the HTTP error the caller sees.
func solanaError(err error) error {
	switch {
	case errors.Is(err, ErrSolanaTxRefused):
		return httperror.New(http.StatusUnprocessableEntity, CodeSolanaTxRefused, err.Error()).Wrap(err)
	case errors.Is(err, ErrRequestReused):
		return httperror.New(http.StatusConflict, CodeRequestIDReused, err.Error()).Wrap(err)
	case errors.Is(err, providercall.ErrKeyReused):
		return httperror.Conflict("this transaction was already signed for a different venue or account").Wrap(err)
	}
	return tradeError(err)
}
