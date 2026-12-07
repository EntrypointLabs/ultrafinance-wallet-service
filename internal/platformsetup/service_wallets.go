// Tills and gas wallets, which are Privy wallets our server signs for. A new one is made with a policy that
// allows nothing and found again by its external id before Privy is asked a second time, so a retry never makes
// a second wallet. Applying the real policy makes the wallet active; an EVM till allowed to burn through CCTP is
// first given its one-time USDC approval of Circle's TokenMessenger. The Base till's policy always carries the
// rule that lets it pull from the Safe reserve only to itself.

package platformsetup

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/ethereum/go-ethereum/common/hexutil"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/cctp"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// providerPrivy names Privy in recorded intents.
const providerPrivy = "privy"

// allowanceModuleABI is the one Allowance Module function Privy has to read to check a till's pull.
const allowanceModuleABI = `[{"type":"function","name":"executeAllowanceTransfer","inputs":[{"name":"safe","type":"address"},{"name":"token","type":"address"},{"name":"to","type":"address"},{"name":"amount","type":"uint96"},{"name":"paymentToken","type":"address"},{"name":"payment","type":"uint96"},{"name":"delegate","type":"address"},{"name":"signature","type":"bytes"}],"outputs":[]}]`

// keyChars matches every character Privy refuses in an external id.
var keyChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

var (
	errNotPrivyWallet    = httperror.NotFound("till or gas wallet not found")
	errNeedsReserve      = httperror.Conflict("set up and activate this chain's reserve before the till's policy")
	errNeedsCap          = httperror.BadRequest("max_per_transfer is required, here or in the till's float rule")
	errGasPolicy         = httperror.Unprocessable("gas wallet policies exist only on EVM chains and Solana")
	errHyperCoreGas      = httperror.Unprocessable("HyperCore has no gas wallet: Hyperliquid charges no gas, and fees come out of the till's own USDC")
	errBadExternalID     = httperror.BadRequest("the Idempotency-Key cannot be turned into a Privy external id")
	errWalletRetired     = httperror.Conflict("the wallet is retired")
	errStatusMove        = httperror.Conflict("the wallet cannot move to that status from the one it is in")
	errChainNotForRole   = httperror.Unprocessable("this chain cannot hold that kind of wallet")
	errBuilderChain      = httperror.Unprocessable("the builder wallet collects Hyperliquid builder fees, so it lives on HyperCore")
	errBuilderRecipients = httperror.BadRequest("the builder wallet may send only to our HyperCore tills, which its policy names itself; leave recipients out")
	errCCTPDailyCap      = httperror.BadRequest("daily_cap is required for a till that burns through CCTP, so burns count against a daily limit")
	errCCTPSameChain     = httperror.BadRequest("a CCTP destination must be on another chain")
	errCCTPNotTill       = httperror.BadRequest("a CCTP destination must be one of our own tills that is not retired")
	errCCTPNoDomain      = httperror.BadRequest("Circle CCTP does not reach that chain")
)

// externalID turns a role and a request's idempotency key into the id Privy stores on the wallet.
func externalID(role, key string) (string, error) {
	id := "uf_" + role + "_" + keyChars.ReplaceAllString(key, "-")
	if !privy.ValidExternalID(id) {
		return "", errBadExternalID
	}
	return id, nil
}

// privyChainType returns the Privy wallet type for a chain family.
func privyChainType(family string) (privy.ChainType, error) {
	switch family {
	case familyEVM, familyHyperCore:
		return privy.ChainEthereum, nil
	case familySolana:
		return privy.ChainSolana, nil
	}
	return "", errChainNotForRole
}

// CreateWallet makes a till or gas wallet in Privy, locked by a policy that allows nothing, and stores it.
func (s *Service) CreateWallet(ctx context.Context, c Caller, key string, req CreateWalletRequest) (WalletView, bool, error) {
	chain, err := s.repo.chain(ctx, s.db, req.ChainID)
	if err != nil {
		return WalletView{}, false, err
	}
	if req.Role == roleGas && chain.Family == familyHyperCore {
		return WalletView{}, false, errHyperCoreGas
	}
	if req.Role == roleBuilder && chain.Family != familyHyperCore {
		return WalletView{}, false, errBuilderChain
	}
	chainType, err := privyChainType(chain.Family)
	if err != nil {
		return WalletView{}, false, err
	}
	extID, err := externalID(req.Role, key)
	if err != nil {
		return WalletView{}, false, err
	}
	var w model.PlatformWallet
	var created bool
	err = s.locked(ctx, "wallet:"+extID, func(ctx context.Context, tx bun.Tx) error {
		pw, err := s.privyWallet(ctx, chainType, extID, req.Label)
		if err != nil {
			return err
		}
		addr, err := normalAddress(chain.Family, pw.Address)
		if err != nil {
			return err
		}
		w = model.PlatformWallet{
			ID: store.NewID(), Role: req.Role, ChainID: chain.ID, Custody: custodyPrivy, Label: req.Label,
			Address: &addr, PrivyWalletID: &pw.ID, Status: statusProvisioning,
		}
		created, err = s.repo.insertWallet(ctx, tx, &w)
		if err != nil {
			return err
		}
		if !created {
			w, err = s.repo.walletByPrivyID(ctx, tx, pw.ID)
			return err
		}
		return record(ctx, tx, c, "platform_wallet.created", "platform_wallet", w.ID.String(), walletView(w))
	})
	return walletView(w), created, err
}

// privyWallet finds the Privy wallet with an external id, or records the intent and creates it locked.
func (s *Service) privyWallet(ctx context.Context, chainType privy.ChainType, extID, label string) (*privy.Wallet, error) {
	found, err := s.wallets.FindWalletByExternalID(ctx, chainType, extID)
	if err == nil {
		return found, nil
	}
	if !errors.Is(err, privy.ErrNotFound) {
		return nil, fmt.Errorf("privy find wallet: %w", err)
	}
	intentKey := "platform_wallet:" + extID
	err = s.intents.Begin(ctx, Intent{
		Provider: providerPrivy, Operation: "create_wallet", IdempotencyKey: intentKey,
		Request: map[string]string{"chain_type": string(chainType), "external_id": extID}, TargetType: "platform_wallet",
	})
	if err != nil {
		return nil, err
	}
	locked, err := s.wallets.CreatePolicy(ctx, "deny_"+extID, privy.PolicyInput{
		Version: privy.PolicyVersion, Name: label + " (locked)", ChainType: chainType, Rules: []privy.Rule{},
	})
	if err != nil {
		return nil, s.failIntent(ctx, intentKey, fmt.Errorf("privy locked policy: %w", err))
	}
	pw, err := s.wallets.CreateWallet(ctx, extID, privy.CreateWalletRequest{
		ChainType: chainType, DisplayName: label, ExternalID: extID, PolicyIDs: []string{locked.ID},
	})
	if err != nil {
		return nil, s.failIntent(ctx, intentKey, fmt.Errorf("privy create wallet: %w", err))
	}
	return pw, s.intents.MarkSucceeded(ctx, intentKey, pw.ID)
}

// failIntent marks an intent failed when Privy refused it for good, and returns the original error either way.
func (s *Service) failIntent(ctx context.Context, key string, cause error) error {
	var apiErr *privy.APIError
	if errors.As(cause, &apiErr) && !apiErr.Retryable() {
		if err := s.intents.MarkFailed(ctx, key, apiErr.Error()); err != nil {
			return errors.Join(cause, err)
		}
	}
	return cause
}

// privyPlatformWallet loads a till or gas wallet held in Privy.
func (s *Service) privyPlatformWallet(ctx context.Context, db bun.IDB, id uuid.UUID) (model.PlatformWallet, error) {
	w, err := s.repo.wallet(ctx, db, id, false)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (w.Custody != custodyPrivy || w.PrivyWalletID == nil)) {
		return model.PlatformWallet{}, errNotPrivyWallet
	}
	return w, err
}

// amountArg reads an optional amount of base units from a request.
func amountArg(raw *string, name string) (*big.Int, error) {
	if raw == nil {
		return nil, nil
	}
	a, err := model.ParseAmount(*raw)
	if err != nil || a.Sign() <= 0 {
		return nil, httperror.BadRequest(name + " must be a positive whole number of base units")
	}
	return a.BigInt(), nil
}

// allowlist builds a Privy allowlist from addresses or a condition set id.
func allowlist(family string, values []string, conditionSetID string) (privy.Allowlist, error) {
	if conditionSetID != "" {
		return privy.Allowlist{ConditionSetID: conditionSetID}, nil
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		addr, err := normalAddress(family, v)
		if err != nil {
			return privy.Allowlist{}, err
		}
		out = append(out, addr)
	}
	return privy.Allowlist{Values: out}, nil
}

// ApplyPolicy builds a wallet's real Privy policy, attaches it, and makes the wallet active.
func (s *Service) ApplyPolicy(ctx context.Context, c Caller, id uuid.UUID, key string, req PolicyRequest) (PolicyView, error) {
	w, err := s.privyPlatformWallet(ctx, s.db, id)
	if err != nil {
		return PolicyView{}, err
	}
	if w.Status == "retired" {
		return PolicyView{}, errWalletRetired
	}
	chain, err := s.repo.chain(ctx, s.db, w.ChainID)
	if err != nil {
		return PolicyView{}, err
	}
	built, err := s.buildPolicy(ctx, w, chain, key, req)
	if err != nil {
		return PolicyView{}, err
	}
	intentKey := "platform_policy:" + w.ID.String() + ":" + keyChars.ReplaceAllString(key, "-")
	var policy *privy.Policy
	err = s.locked(ctx, "policy:"+w.ID.String(), func(ctx context.Context, tx bun.Tx) error {
		if err := s.intents.Begin(ctx, Intent{
			Provider: providerPrivy, Operation: "apply_policy", IdempotencyKey: intentKey,
			Request: built.input, TargetType: "platform_wallet", TargetID: w.ID,
		}); err != nil {
			return err
		}
		policy, err = s.wallets.CreatePolicy(ctx, "policy_"+intentKey, built.input)
		if err != nil {
			return s.failIntent(ctx, intentKey, fmt.Errorf("privy create policy: %w", err))
		}
		w, err = s.repo.wallet(ctx, tx, w.ID, true)
		if err != nil {
			return err
		}
		current, err := s.wallets.GetWallet(ctx, *w.PrivyWalletID)
		if err != nil {
			return fmt.Errorf("privy get wallet: %w", err)
		}
		if slices.Equal(current.PolicyIDs, []string{policy.ID}) && w.Status != statusProvisioning {
			return s.intents.MarkSucceeded(ctx, intentKey, policy.ID)
		}
		ids := []string{policy.ID}
		if _, err := s.wallets.UpdateWallet(ctx, *w.PrivyWalletID, privy.UpdateWalletRequest{PolicyIDs: &ids}); err != nil {
			return s.failIntent(ctx, intentKey, fmt.Errorf("privy attach policy: %w", err))
		}
		if err := s.intents.MarkSucceeded(ctx, intentKey, policy.ID); err != nil {
			return err
		}
		if err := s.approveCCTP(ctx, tx, w, chain, req); err != nil {
			return err
		}
		if err := s.repo.activateWallet(ctx, tx, w.ID, store.Now()); err != nil {
			return err
		}
		w, err = s.repo.wallet(ctx, tx, w.ID, false)
		if err != nil {
			return err
		}
		after := map[string]any{"policy_id": policy.ID, "aggregation_id": built.aggregationID, "burn_aggregation_ids": built.burnAggregationIDs, "rules": len(built.input.Rules)}
		return record(ctx, tx, c, "platform_wallet.policy_applied", "platform_wallet", w.ID.String(), after)
	})
	if err != nil {
		return PolicyView{}, err
	}
	return PolicyView{Wallet: walletView(w), PolicyID: policy.ID, AggregationID: built.aggregationID}, nil
}

// approveCCTP gives an EVM till's USDC allowance to Circle's TokenMessenger when its policy lets it burn through CCTP.
func (s *Service) approveCCTP(ctx context.Context, tx bun.Tx, w model.PlatformWallet, chain model.Chain, req PolicyRequest) error {
	if w.Role != roleTill || chain.Family != familyEVM || len(req.CCTPDestinations) == 0 {
		return nil
	}
	if s.cfg.Approver == nil {
		return errNoApprover
	}
	usdc, err := store.USDC(ctx, tx, chain.ID)
	if err != nil || usdc.ContractAddress == nil {
		return errors.Join(httperror.Unprocessable("this chain has no USDC asset"), err)
	}
	if err := s.cfg.Approver.ApproveCCTP(ctx, tx, chain, w, *usdc.ContractAddress); err != nil {
		return fmt.Errorf("cctp approve: %w", err)
	}
	return nil
}

// builtPolicy is a policy ready to send and the daily-cap aggregation it refers to, if any.
type builtPolicy struct {
	input              privy.PolicyInput
	aggregationID      string
	burnAggregationIDs []string
}

// buildPolicy renders the policy for a wallet from its role, its chain and the request.
func (s *Service) buildPolicy(ctx context.Context, w model.PlatformWallet, chain model.Chain, key string, req PolicyRequest) (builtPolicy, error) {
	name := w.Label + " " + w.ID.String()
	if w.Role == roleGas {
		in, err := s.gasPolicy(ctx, name, chain, req)
		return builtPolicy{input: in}, err
	}
	if w.Role == roleBuilder {
		in, err := s.builderPolicy(ctx, name, req)
		return builtPolicy{input: in}, err
	}
	switch chain.Family {
	case familyEVM:
		return s.evmTillPolicy(ctx, w, chain, key, name, req)
	case familySolana:
		in, err := s.solanaTillPolicy(ctx, w, chain, name, req)
		return builtPolicy{input: in}, err
	case familyHyperCore:
		in, err := s.hyperCoreTillPolicy(ctx, chain, name, req)
		return builtPolicy{input: in}, err
	}
	return builtPolicy{}, errChainNotForRole
}

// maxPerTransfer returns the per-transfer cap from the request, or else from the till's USDC float rule.
func (s *Service) maxPerTransfer(ctx context.Context, w model.PlatformWallet, usdcID int, raw *string) (*big.Int, error) {
	capValue, err := amountArg(raw, "max_per_transfer")
	if err != nil || capValue != nil {
		return capValue, err
	}
	rule, err := s.repo.floatRule(ctx, s.db, w.ID, usdcID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && rule.MaxPerTransfer == nil) {
		return nil, errNeedsCap
	}
	if err != nil {
		return nil, err
	}
	return rule.MaxPerTransfer.BigInt(), nil
}

// evmTillPolicy renders an EVM till's policy: USDC to allowed recipients, CCTP burns, and its reserve pull.
func (s *Service) evmTillPolicy(ctx context.Context, w model.PlatformWallet, chain model.Chain, key, name string, req PolicyRequest) (builtPolicy, error) {
	usdc, err := store.USDC(ctx, s.db, chain.ID)
	if err != nil || usdc.ContractAddress == nil {
		return builtPolicy{}, errors.Join(httperror.Unprocessable("this chain has no USDC asset"), err)
	}
	maxTransfer, err := s.maxPerTransfer(ctx, w, usdc.ID, req.MaxPerTransfer)
	if err != nil {
		return builtPolicy{}, err
	}
	dailyCap, err := amountArg(req.DailyCap, "daily_cap")
	if err != nil {
		return builtPolicy{}, err
	}
	recipients, err := allowlist(chain.Family, req.Recipients, req.RecipientConditionSetID)
	if err != nil {
		return builtPolicy{}, err
	}
	pull, err := s.reservePullRule(ctx, w, chain, *usdc.ContractAddress)
	if err != nil {
		return builtPolicy{}, err
	}
	built := builtPolicy{}
	extra := []privy.Rule{pull}
	if len(req.CCTPDestinations) > 0 {
		if dailyCap == nil {
			return builtPolicy{}, errCCTPDailyCap
		}
		burns, ids, err := s.cctpRules(ctx, w, chain, key, name, *usdc.ContractAddress, req.CCTPDestinations, maxTransfer, dailyCap)
		if err != nil {
			return builtPolicy{}, err
		}
		extra, built.burnAggregationIDs = append(extra, burns...), ids
	}
	in := privy.TillEVMPolicyInput{
		Name: name, ChainID: *chain.EVMChainID, USDC: *usdc.ContractAddress, Recipients: recipients,
		MaxPerTransfer: maxTransfer, Till: *w.Address, ExtraRules: extra,
	}
	if addrs, ok := cctp.AddressesFor(cctp.Network(s.cfg.Network)); ok {
		in.MessageTransmitter = addrs.MessageTransmitterV2.Hex()
	}
	if dailyCap != nil {
		agg, err := s.wallets.CreateAggregation(ctx, aggregationKey("daily", w, key),
			privy.DailyUSDCCapAggregation(name+" daily", *usdc.ContractAddress, *chain.EVMChainID))
		if err != nil {
			return builtPolicy{}, fmt.Errorf("privy daily cap: %w", err)
		}
		in.DailyCapAggregationID, in.DailyCap, built.aggregationID = agg.ID, dailyCap, agg.ID
	}
	built.input, err = privy.TillEVMPolicy(in)
	if err != nil {
		return builtPolicy{}, httperror.BadRequest(err.Error())
	}
	return built, nil
}

// aggregationKey is the idempotency key of one of a wallet's Privy aggregations for one policy request.
func aggregationKey(kind string, w model.PlatformWallet, key string) string {
	return kind + "_" + w.ID.String() + "_" + keyChars.ReplaceAllString(key, "-")
}

// reservePullRule lets an EVM till pull USDC from its chain's Safe reserve only to itself, as its own delegate.
func (s *Service) reservePullRule(ctx context.Context, w model.PlatformWallet, chain model.Chain, usdc string) (privy.Rule, error) {
	reserve, err := s.repo.liveReserve(ctx, s.db, chain.ID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (reserve.Status != statusActive || reserve.Custody != custodySafe)) {
		return privy.Rule{}, errNeedsReserve
	}
	if err != nil {
		return privy.Rule{}, err
	}
	d, err := safeDeployment(chain)
	if err != nil {
		return privy.Rule{}, err
	}
	abi := []byte(allowanceModuleABI)
	till := *w.Address
	field := func(name, value string) privy.Condition {
		return privy.Condition{
			FieldSource: privy.SourceEthereumCalldata, Field: "executeAllowanceTransfer." + name,
			Operator: privy.OperatorEq, Value: value, ABI: abi,
		}
	}
	return privy.Rule{
		Name:   "Pull from the reserve only to this till",
		Method: privy.MethodEthSignTransaction,
		Action: privy.ActionAllow,
		Conditions: []privy.Condition{
			{FieldSource: privy.SourceEthereumTransaction, Field: "chain_id", Operator: privy.OperatorEq, Value: strconv.FormatInt(*chain.EVMChainID, 10)},
			{FieldSource: privy.SourceEthereumTransaction, Field: "to", Operator: privy.OperatorEq, Value: strings.ToLower(d.AllowanceModule.Hex())},
			field("safe", *reserve.Address),
			field("token", strings.ToLower(usdc)),
			field("to", till),
			field("delegate", till),
		},
	}, nil
}

// cctpRules lets an EVM till burn USDC only to our own tills on other chains, capped per burn and per day, and returns the rules and aggregation ids.
func (s *Service) cctpRules(ctx context.Context, w model.PlatformWallet, chain model.Chain, key, name, usdc string, dests []CCTPDestination, maxTransfer, dailyCap *big.Int) ([]privy.Rule, []string, error) {
	addrs, ok := cctp.AddressesFor(cctp.Network(s.cfg.Network))
	if !ok {
		return nil, nil, httperror.Unprocessable("no CCTP addresses for network " + s.cfg.Network)
	}
	routes := make([]privy.CCTPRoute, 0, len(dests))
	for _, d := range dests {
		r, err := s.cctpRoute(ctx, chain, addrs, d)
		if err != nil {
			return nil, nil, err
		}
		routes = append(routes, r)
	}
	messenger := strings.ToLower(addrs.TokenMessengerV2.Hex())
	aggs := map[string]string{}
	var ids []string
	for _, fn := range []string{privy.CCTPDepositForBurn, privy.CCTPDepositForBurnWithHook} {
		agg, err := s.wallets.CreateAggregation(ctx, aggregationKey(fn, w, key),
			privy.DailyCCTPBurnAggregation(name+" "+fn, fn, messenger, *chain.EVMChainID))
		if err != nil {
			return nil, nil, fmt.Errorf("privy %s daily cap: %w", fn, err)
		}
		aggs[fn], ids = agg.ID, append(ids, agg.ID)
	}
	rules, err := privy.CCTPBurnRules(privy.CCTPBurnInput{
		ChainID: *chain.EVMChainID, USDC: usdc, TokenMessenger: messenger, MaxPerTransfer: maxTransfer,
		Routes: routes, DailyCap: dailyCap, DailyAggregation: aggs,
	})
	if err != nil {
		return nil, nil, httperror.BadRequest(err.Error())
	}
	return rules, ids, nil
}

// cctpTill checks a CCTP destination is one of our own live tills on another chain Circle reaches and returns its chain and normal address.
func (s *Service) cctpTill(ctx context.Context, from model.Chain, d CCTPDestination) (model.Chain, string, cctp.Domain, error) {
	if d.ChainID == from.ID {
		return model.Chain{}, "", 0, errCCTPSameChain
	}
	domain, ok := cctp.DomainForChain(d.ChainID)
	if !ok {
		return model.Chain{}, "", 0, errCCTPNoDomain
	}
	to, err := s.repo.chain(ctx, s.db, d.ChainID)
	if errors.Is(err, store.ErrNotFound) {
		return model.Chain{}, "", 0, errCCTPNoDomain
	}
	if err != nil {
		return model.Chain{}, "", 0, err
	}
	addr, err := normalAddress(to.Family, d.Address)
	if err != nil {
		return model.Chain{}, "", 0, err
	}
	if _, err := s.repo.liveTill(ctx, s.db, to.ID, addr); errors.Is(err, store.ErrNotFound) {
		return model.Chain{}, "", 0, errCCTPNotTill
	} else if err != nil {
		return model.Chain{}, "", 0, err
	}
	return to, addr, domain, nil
}

// cctpRoute works out the domain, mint recipient, caller and hook a burn to one of our tills carries on EVM, Solana or HyperCore.
func (s *Service) cctpRoute(ctx context.Context, from model.Chain, addrs cctp.Addresses, d CCTPDestination) (privy.CCTPRoute, error) {
	to, addr, domain, err := s.cctpTill(ctx, from, d)
	if err != nil {
		return privy.CCTPRoute{}, err
	}
	mint, err := cctp.TillMintFor(addrs, to.Family, addr)
	if errors.Is(err, cctp.ErrNoTillMint) {
		return privy.CCTPRoute{}, errCCTPNoDomain
	}
	if err != nil {
		return privy.CCTPRoute{}, err
	}
	r := privy.CCTPRoute{
		Domain: uint32(domain), MintRecipient: hexutil.Encode(mint.MintRecipient[:]), DestinationCaller: hexutil.Encode(mint.DestinationCaller[:]),
	}
	if len(mint.HookData) > 0 {
		r.HookData = hexutil.Encode(mint.HookData)
	}
	return r, nil
}

// cctpWithdrawal works out the recipient and hook the HyperCore till's withdrawal to one of our EVM or Solana tills carries.
func (s *Service) cctpWithdrawal(ctx context.Context, from model.Chain, addrs cctp.Addresses, d CCTPDestination) (privy.HyperCoreCCTPRoute, error) {
	to, addr, domain, err := s.cctpTill(ctx, from, d)
	if err != nil {
		return privy.HyperCoreCCTPRoute{}, err
	}
	switch to.Family {
	case familyEVM:
		return privy.HyperCoreCCTPRoute{Domain: uint32(domain), Recipient: addr, Data: "0x"}, nil
	case familySolana:
		ata, err := solana.FindATA(addr, addrs.SolanaUSDC.String(), sol.TokenProgramID.String())
		if err != nil {
			return privy.HyperCoreCCTPRoute{}, err
		}
		hook := hexutil.Encode(cctp.SolanaCreateATAHookData(sol.MustPublicKeyFromBase58(addr)))
		return privy.HyperCoreCCTPRoute{Domain: uint32(domain), Recipient: ata, Data: hook}, nil
	}
	return privy.HyperCoreCCTPRoute{}, errCCTPNoDomain
}

// solanaTillPolicy renders the Solana till's policy: USDC to allowed token accounts, Squads to pull from the reserve, and the customer SOL float.
func (s *Service) solanaTillPolicy(ctx context.Context, w model.PlatformWallet, chain model.Chain, name string, req PolicyRequest) (privy.PolicyInput, error) {
	usdc, err := store.USDC(ctx, s.db, chain.ID)
	if err != nil || usdc.ContractAddress == nil {
		return privy.PolicyInput{}, errors.Join(httperror.Unprocessable("this chain has no USDC asset"), err)
	}
	maxTransfer, err := s.maxPerTransfer(ctx, w, usdc.ID, req.MaxPerTransfer)
	if err != nil {
		return privy.PolicyInput{}, err
	}
	recipients, err := allowlist(chain.Family, req.Recipients, req.RecipientConditionSetID)
	if err != nil {
		return privy.PolicyInput{}, err
	}
	reserve, err := s.repo.liveReserve(ctx, s.db, chain.ID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && reserve.Status != statusActive) {
		return privy.PolicyInput{}, errNeedsReserve
	}
	if err != nil {
		return privy.PolicyInput{}, err
	}
	addrs, ok := cctp.AddressesFor(cctp.Network(s.cfg.Network))
	if !ok {
		return privy.PolicyInput{}, httperror.Unprocessable("no CCTP addresses for network " + s.cfg.Network)
	}
	programs := append([]string{squads.ProgramID.String()}, req.ExtraPrograms...)
	in, err := privy.TillSolanaPolicy(privy.TillSolanaPolicyInput{
		Name: name, USDCMint: *usdc.ContractAddress, RecipientTokenAccounts: recipients,
		MaxPerTransfer: maxTransfer, ExtraPrograms: programs,
		CCTPBurnProgram: addrs.SolanaTokenMessenger.String(), AllowCCTPBurn: s.cfg.SolanaTillCCTPBurns,
		CustomerFloatLamports: s.cfg.SolanaCustomerFloat,
	})
	if err != nil {
		return privy.PolicyInput{}, httperror.BadRequest(err.Error())
	}
	return in, nil
}

// hyperCoreTillPolicy renders the HyperCore till's policy: usdSend and withdrawals to allowed addresses, and CCTP withdrawals only to our own tills.
func (s *Service) hyperCoreTillPolicy(ctx context.Context, chain model.Chain, name string, req PolicyRequest) (privy.PolicyInput, error) {
	recipients, err := allowlist(familyHyperCore, req.Recipients, req.RecipientConditionSetID)
	if err != nil {
		return privy.PolicyInput{}, err
	}
	in := privy.TillHyperCorePolicyInput{Name: name, HyperliquidChain: privy.HyperliquidTestnet, Recipients: recipients}
	if s.cfg.Network == string(cctp.Mainnet) {
		in.HyperliquidChain = privy.HyperliquidMainnet
	}
	if len(req.WithdrawDestinations) > 0 {
		in.WithdrawDestinations, err = allowlist(familyHyperCore, req.WithdrawDestinations, "")
		if err != nil {
			return privy.PolicyInput{}, err
		}
	}
	if len(req.CCTPWithdrawals) > 0 {
		addrs, ok := cctp.AddressesFor(cctp.Network(s.cfg.Network))
		if !ok {
			return privy.PolicyInput{}, httperror.Unprocessable("no CCTP addresses for network " + s.cfg.Network)
		}
		for _, d := range req.CCTPWithdrawals {
			r, err := s.cctpWithdrawal(ctx, chain, addrs, d)
			if err != nil {
				return privy.PolicyInput{}, err
			}
			in.CCTPWithdrawals = append(in.CCTPWithdrawals, r)
		}
	}
	policy, err := privy.TillHyperCorePolicy(in)
	if err != nil {
		return privy.PolicyInput{}, httperror.BadRequest(err.Error())
	}
	return policy, nil
}

// builderPolicy renders the builder wallet's policy: its fee claim, and usdSend only to our HyperCore tills, which it
// names itself; recipients in the request are refused, since staff sweeps may go nowhere else.
func (s *Service) builderPolicy(ctx context.Context, name string, req PolicyRequest) (privy.PolicyInput, error) {
	if len(req.Recipients) > 0 || req.RecipientConditionSetID != "" {
		return privy.PolicyInput{}, errBuilderRecipients
	}
	in := privy.BuilderHyperCorePolicyInput{Name: name, HyperliquidChain: privy.HyperliquidTestnet}
	if s.cfg.Network == string(cctp.Mainnet) {
		in.HyperliquidChain = privy.HyperliquidMainnet
	}
	var tills []string
	err := s.db.NewSelect().TableExpr("platform_wallet AS pw").ColumnExpr("pw.address").
		Join("JOIN chain AS c ON c.id = pw.chain_id").
		Where("pw.role = ?", roleTill).Where("c.family = ?", familyHyperCore).
		Where("pw.status <> 'retired'").Where("pw.address is not null").
		Order("pw.address").Scan(ctx, &tills)
	if err != nil {
		return privy.PolicyInput{}, fmt.Errorf("platformsetup: read HyperCore tills: %w", err)
	}
	in.Recipients = privy.Allowlist{Values: tills}
	policy, err := privy.BuilderHyperCorePolicy(in)
	if err != nil {
		return privy.PolicyInput{}, httperror.BadRequest(err.Error())
	}
	return policy, nil
}

// gasPolicy renders a gas wallet's policy for its chain; HyperCore has no gas wallet.
func (s *Service) gasPolicy(ctx context.Context, name string, chain model.Chain, req PolicyRequest) (privy.PolicyInput, error) {
	switch {
	case chain.Family == familyHyperCore:
		return privy.PolicyInput{}, errHyperCoreGas
	case chain.Family == familySolana:
		return s.solanaGasPolicy(ctx, name, chain)
	case chain.Family == familyEVM && chain.EVMChainID != nil:
		return evmGasPolicy(name, chain, req)
	}
	return privy.PolicyInput{}, errGasPolicy
}

// solanaGasPolicy renders the Solana gas wallet's policy: it may pay fees only for transactions of our own programs.
func (s *Service) solanaGasPolicy(ctx context.Context, name string, chain model.Chain) (privy.PolicyInput, error) {
	usdc, err := store.USDC(ctx, s.db, chain.ID)
	if err != nil || usdc.ContractAddress == nil {
		return privy.PolicyInput{}, errors.Join(httperror.Unprocessable("this chain has no USDC asset"), err)
	}
	addrs, ok := cctp.AddressesFor(cctp.Network(s.cfg.Network))
	if !ok {
		return privy.PolicyInput{}, httperror.Unprocessable("no CCTP addresses for network " + s.cfg.Network)
	}
	programs := []string{
		squads.ProgramID.String(), addrs.SolanaTokenMessenger.String(), addrs.SolanaMessageTransmitter.String(),
		sol.SPLAssociatedTokenAccountProgramID.String(), sol.ComputeBudget.String(),
	}
	in, err := privy.GasSolanaPolicy(privy.GasSolanaPolicyInput{Name: name, USDCMint: *usdc.ContractAddress, Programs: programs})
	if err != nil {
		return privy.PolicyInput{}, httperror.BadRequest(err.Error())
	}
	return in, nil
}

// evmGasPolicy renders an EVM gas wallet's policy: native coin only, to allowed recipients, under a per-transfer cap.
func evmGasPolicy(name string, chain model.Chain, req PolicyRequest) (privy.PolicyInput, error) {
	maxTransfer, err := amountArg(req.MaxPerTransfer, "max_per_transfer")
	if err != nil {
		return privy.PolicyInput{}, err
	}
	if maxTransfer == nil {
		return privy.PolicyInput{}, errNeedsCap
	}
	recipients, err := allowlist(chain.Family, req.Recipients, "")
	if err != nil {
		return privy.PolicyInput{}, err
	}
	if len(recipients.Values) == 0 || len(recipients.Values) > privy.MaxInOperatorValues {
		return privy.PolicyInput{}, httperror.BadRequest("a gas wallet needs between 1 and 100 recipients")
	}
	rule := privy.Rule{
		Name:   "Native coin to allowed recipients",
		Method: privy.MethodEthSignTransaction,
		Action: privy.ActionAllow,
		Conditions: []privy.Condition{
			{FieldSource: privy.SourceEthereumTransaction, Field: "chain_id", Operator: privy.OperatorEq, Value: strconv.FormatInt(*chain.EVMChainID, 10)},
			{FieldSource: privy.SourceEthereumTransaction, Field: "to", Operator: privy.OperatorIn, Value: recipients.Values},
			{FieldSource: privy.SourceEthereumTransaction, Field: "value", Operator: privy.OperatorLte, Value: maxTransfer.String()},
		},
	}
	return privy.PolicyInput{Version: privy.PolicyVersion, Name: name, ChainType: privy.ChainEthereum, Rules: []privy.Rule{rule}}, nil
}

// Wallet returns one platform wallet.
func (s *Service) Wallet(ctx context.Context, id uuid.UUID) (WalletView, error) {
	w, err := s.repo.wallet(ctx, s.db, id, false)
	return walletView(w), err
}

// Wallets returns one page of platform wallets, filtered by role and chain.
func (s *Service) Wallets(ctx context.Context, role, chainID string, page store.Page) ([]model.PlatformWallet, error) {
	return s.repo.listWallets(ctx, s.db, walletFilter{Role: role, ChainID: chainID}, page)
}

// Pause stops all signing for one platform wallet until it is resumed; pausing a paused wallet changes nothing.
func (s *Service) Pause(ctx context.Context, c Caller, id uuid.UUID, reason string) (WalletView, error) {
	return s.moveStatus(ctx, c, id, statusPaused, func(ctx context.Context, tx bun.Tx, now model.PlatformWallet) error {
		return s.repo.pauseWallet(ctx, tx, now.ID, reason, store.Now())
	})
}

// Resume lets a paused platform wallet sign again; resuming an active wallet changes nothing.
func (s *Service) Resume(ctx context.Context, c Caller, id uuid.UUID) (WalletView, error) {
	return s.moveStatus(ctx, c, id, statusActive, func(ctx context.Context, tx bun.Tx, now model.PlatformWallet) error {
		return s.repo.resumeWallet(ctx, tx, now.ID, store.Now())
	})
}

// moveStatus locks a wallet, applies a status move unless it is already in the target status, and audits it.
func (s *Service) moveStatus(ctx context.Context, c Caller, id uuid.UUID, target string, move func(context.Context, bun.Tx, model.PlatformWallet) error) (WalletView, error) {
	var w model.PlatformWallet
	err := store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		var err error
		w, err = s.repo.wallet(ctx, tx, id, true)
		if err != nil || w.Status == target {
			return err
		}
		if err := move(ctx, tx, w); errors.Is(err, store.ErrNotFound) {
			return errStatusMove
		} else if err != nil {
			return err
		}
		w, err = s.repo.wallet(ctx, tx, id, false)
		if err != nil {
			return err
		}
		return record(ctx, tx, c, "platform_wallet."+target, "platform_wallet", w.ID.String(), walletView(w))
	})
	return walletView(w), err
}
