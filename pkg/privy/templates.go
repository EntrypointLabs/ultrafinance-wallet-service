// Policy templates for UltraFinance wallets. Each function turns plain inputs
// (USDC contract, allowed recipients, caps in base units) into the Privy rules
// for one kind of wallet: EVM till, Solana till, HyperCore till and customer
// HyperCore and Solana wallets. Anything without a matching ALLOW rule is refused by Privy.

package privy

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

// Hyperliquid typed data struct names for user-signed actions, and the Agent struct trading actions are signed as.
const (
	HyperliquidUsdSend           = "HyperliquidTransaction:UsdSend"
	HyperliquidWithdraw          = "HyperliquidTransaction:Withdraw"
	HyperliquidApproveAgent      = "HyperliquidTransaction:ApproveAgent"
	HyperliquidSpotSend          = "HyperliquidTransaction:SpotSend"
	HyperliquidSendAsset         = "HyperliquidTransaction:SendAsset"
	HyperliquidSendToEvm         = "HyperliquidTransaction:SendToEvmWithData"
	HyperliquidApproveBuilderFee = "HyperliquidTransaction:ApproveBuilderFee"
	HyperliquidAgent             = "Agent"
	HyperliquidMainnet           = "Mainnet"
	HyperliquidTestnet           = "Testnet"
)

// These are the fixed EIP-712 domain values Hyperliquid signs trading actions under, whatever the network.
const (
	hyperliquidAgentChainID  = "1337"
	hyperliquidAgentContract = "0x0000000000000000000000000000000000000000"
)

// hyperliquidAgentSource is the Agent message's source for each network: "a" on mainnet, "b" on testnet.
var hyperliquidAgentSource = map[string]string{HyperliquidMainnet: "a", HyperliquidTestnet: "b"}

// hyperliquidCustomerDenied are the user-signed actions a customer's wallet must never sign, each refused outright.
var hyperliquidCustomerDenied = []string{
	HyperliquidWithdraw, HyperliquidApproveAgent, HyperliquidSpotSend, HyperliquidSendAsset, HyperliquidSendToEvm,
}

// Solana program ids: the token and system programs must never be allowed wholesale on a till; the associated token
// and compute budget programs move no money themselves.
const (
	solanaTokenProgram           = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	solanaToken2022Program       = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"
	solanaSystemProgram          = "11111111111111111111111111111111"
	solanaAssociatedTokenProgram = "ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL"
	solanaComputeBudgetProgram   = "ComputeBudget111111111111111111111111111111"
)

// erc20ABI decodes USDC transfer and approve calls.
var erc20ABI = json.RawMessage(`[{"type":"function","name":"transfer","stateMutability":"nonpayable","inputs":[{"name":"to","type":"address"},{"name":"value","type":"uint256"}],"outputs":[{"name":"","type":"bool"}]},{"type":"function","name":"approve","stateMutability":"nonpayable","inputs":[{"name":"spender","type":"address"},{"name":"value","type":"uint256"}],"outputs":[{"name":"","type":"bool"}]}]`)

// cctpTokenMessengerABI decodes Circle CCTP v2 burns, with and without a hook.
var cctpTokenMessengerABI = json.RawMessage(`[{"type":"function","name":"depositForBurn","stateMutability":"nonpayable","inputs":[{"name":"amount","type":"uint256"},{"name":"destinationDomain","type":"uint32"},{"name":"mintRecipient","type":"bytes32"},{"name":"burnToken","type":"address"},{"name":"destinationCaller","type":"bytes32"},{"name":"maxFee","type":"uint256"},{"name":"minFinalityThreshold","type":"uint32"}],"outputs":[]},{"type":"function","name":"depositForBurnWithHook","stateMutability":"nonpayable","inputs":[{"name":"amount","type":"uint256"},{"name":"destinationDomain","type":"uint32"},{"name":"mintRecipient","type":"bytes32"},{"name":"burnToken","type":"address"},{"name":"destinationCaller","type":"bytes32"},{"name":"maxFee","type":"uint256"},{"name":"minFinalityThreshold","type":"uint32"},{"name":"hookData","type":"bytes"}],"outputs":[]}]`)

var (
	ErrEmptyAllowlist      = errors.New("privy: allowlist has no values and no condition set")
	ErrAllowlistTooLong    = errors.New("privy: allowlist has more than 100 values; use a condition set")
	ErrInvalidAmount       = errors.New("privy: amount must be a positive whole number of base units")
	ErrTokenProgramListed  = errors.New("privy: the token program cannot be allowed wholesale")
	ErrSystemProgramListed = errors.New("privy: a wallet cannot be allowed the whole system program, which would let it send any SOL")
	ErrNoGasPrograms       = errors.New("privy: a gas wallet needs at least one program it pays fees for")
	ErrNoVenuePrograms     = errors.New("privy: a customer's Solana wallet needs at least one venue program")
	ErrDenyNeedsValues     = errors.New("privy: the customer Solana deny rules need the till token accounts listed inline, not as a condition set")
)

// Allowlist is a set of allowed values, held inline or in a Privy condition set.
type Allowlist struct {
	Values         []string
	ConditionSetID string
}

// condition returns the membership test for the allowlist on one field.
func (a Allowlist) condition(source, field string, abi json.RawMessage, td *TypedDataSchema) (Condition, error) {
	c := Condition{FieldSource: source, Field: field, ABI: abi, TypedData: td}
	switch {
	case a.ConditionSetID != "":
		c.Operator, c.Value = OperatorInConditionSet, a.ConditionSetID
	case len(a.Values) == 0:
		return c, ErrEmptyAllowlist
	case len(a.Values) > MaxInOperatorValues:
		return c, ErrAllowlistTooLong
	default:
		c.Operator, c.Value = OperatorIn, a.Values
	}
	return c, nil
}

// amountValue checks a cap and returns it as the decimal string Privy compares.
func amountValue(n *big.Int) (string, error) {
	if n == nil || n.Sign() <= 0 {
		return "", ErrInvalidAmount
	}
	return n.String(), nil
}

// HyperliquidTypes returns the typed data schema Privy needs to read a Hyperliquid user-signed action.
func HyperliquidTypes(primaryType string) *TypedDataSchema {
	domain := []TypedDataField{
		{Name: "name", Type: "string"},
		{Name: "version", Type: "string"},
		{Name: "chainId", Type: "uint256"},
		{Name: "verifyingContract", Type: "address"},
	}
	var fields []TypedDataField
	switch primaryType {
	case HyperliquidAgent:
		fields = []TypedDataField{{Name: "source", Type: "string"}, {Name: "connectionId", Type: "bytes32"}}
	case HyperliquidApproveAgent:
		fields = []TypedDataField{
			{Name: "hyperliquidChain", Type: "string"},
			{Name: "agentAddress", Type: "address"},
			{Name: "agentName", Type: "string"},
			{Name: "nonce", Type: "uint64"},
		}
	case HyperliquidSpotSend:
		fields = []TypedDataField{
			{Name: "hyperliquidChain", Type: "string"},
			{Name: "destination", Type: "string"},
			{Name: "token", Type: "string"},
			{Name: "amount", Type: "string"},
			{Name: "time", Type: "uint64"},
		}
	case HyperliquidSendAsset:
		fields = []TypedDataField{
			{Name: "hyperliquidChain", Type: "string"},
			{Name: "destination", Type: "string"},
			{Name: "sourceDex", Type: "string"},
			{Name: "destinationDex", Type: "string"},
			{Name: "token", Type: "string"},
			{Name: "amount", Type: "string"},
			{Name: "fromSubAccount", Type: "string"},
			{Name: "nonce", Type: "uint64"},
		}
	case HyperliquidApproveBuilderFee:
		fields = []TypedDataField{
			{Name: "hyperliquidChain", Type: "string"},
			{Name: "maxFeeRate", Type: "string"},
			{Name: "builder", Type: "address"},
			{Name: "nonce", Type: "uint64"},
		}
	case HyperliquidSendToEvm:
		fields = []TypedDataField{
			{Name: "hyperliquidChain", Type: "string"},
			{Name: "token", Type: "string"},
			{Name: "amount", Type: "string"},
			{Name: "sourceDex", Type: "string"},
			{Name: "destinationRecipient", Type: "string"},
			{Name: "addressEncoding", Type: "string"},
			{Name: "destinationChainId", Type: "uint32"},
			{Name: "gasLimit", Type: "uint64"},
			{Name: "data", Type: "bytes"},
			{Name: "nonce", Type: "uint64"},
		}
	default:
		fields = []TypedDataField{
			{Name: "hyperliquidChain", Type: "string"},
			{Name: "destination", Type: "string"},
			{Name: "amount", Type: "string"},
			{Name: "time", Type: "uint64"},
		}
	}
	return &TypedDataSchema{Types: map[string][]TypedDataField{"EIP712Domain": domain, primaryType: fields}, PrimaryType: primaryType}
}

// TillEVMPolicyInput describes the limits on an EVM till such as the Base till.
type TillEVMPolicyInput struct {
	Name                  string
	ChainID               int64
	USDC                  string
	Recipients            Allowlist
	MaxPerTransfer        *big.Int
	DailyCapAggregationID string
	DailyCap              *big.Int
	Till                  string
	MessageTransmitter    string
	ExtraRules            []Rule
}

// DailyUSDCCapAggregation returns the aggregation that sums USDC sent by a wallet over a rolling 24 hours.
func DailyUSDCCapAggregation(name, usdc string, chainID int64) AggregationInput {
	return AggregationInput{
		Name:   name,
		Method: MethodEthSignTransaction,
		Metric: AggregationMetric{Field: "transfer.value", FieldSource: SourceEthereumCalldata, Function: "sum", ABI: erc20ABI},
		Window: AggregationWindow{Type: "rolling", Seconds: 86400},
		Conditions: []Condition{
			{FieldSource: SourceEthereumTransaction, Field: "to", Operator: OperatorEq, Value: strings.ToLower(usdc)},
			{FieldSource: SourceEthereumTransaction, Field: "chain_id", Operator: OperatorEq, Value: strconv.FormatInt(chainID, 10)},
		},
	}
}

// TillEVMPolicy renders a till policy: USDC transfers to allowed recipients under the caps, a 0 ETH send to itself to fill a stuck nonce, and receiving CCTP mints.
func TillEVMPolicy(in TillEVMPolicyInput) (PolicyInput, error) {
	maxAmount, err := amountValue(in.MaxPerTransfer)
	if err != nil {
		return PolicyInput{}, err
	}
	recipient, err := in.Recipients.condition(SourceEthereumCalldata, "transfer.to", erc20ABI, nil)
	if err != nil {
		return PolicyInput{}, err
	}
	conds := []Condition{
		{FieldSource: SourceEthereumTransaction, Field: "chain_id", Operator: OperatorEq, Value: strconv.FormatInt(in.ChainID, 10)},
		{FieldSource: SourceEthereumTransaction, Field: "to", Operator: OperatorEq, Value: strings.ToLower(in.USDC)},
		recipient,
		{FieldSource: SourceEthereumCalldata, Field: "transfer.value", Operator: OperatorLte, Value: maxAmount, ABI: erc20ABI},
	}
	if in.DailyCapAggregationID != "" {
		daily, err := amountValue(in.DailyCap)
		if err != nil {
			return PolicyInput{}, err
		}
		conds = append(conds, Condition{FieldSource: SourceReference, Field: "aggregation." + in.DailyCapAggregationID, Operator: OperatorLte, Value: daily})
	}
	rules := []Rule{{Name: "USDC to allowed recipients", Method: MethodEthSignTransaction, Conditions: conds, Action: ActionAllow}}
	chain := Condition{FieldSource: SourceEthereumTransaction, Field: "chain_id", Operator: OperatorEq, Value: strconv.FormatInt(in.ChainID, 10)}
	if in.Till != "" {
		rules = append(rules, Rule{Name: "0 ETH to itself to fill a stuck nonce", Method: MethodEthSignTransaction, Action: ActionAllow, Conditions: []Condition{
			chain,
			{FieldSource: SourceEthereumTransaction, Field: "to", Operator: OperatorEq, Value: strings.ToLower(in.Till)},
			{FieldSource: SourceEthereumTransaction, Field: "value", Operator: OperatorEq, Value: "0"},
		}})
	}
	if in.MessageTransmitter != "" {
		rules = append(rules, Rule{Name: "Receive CCTP mints", Method: MethodEthSignTransaction, Action: ActionAllow, Conditions: []Condition{
			chain,
			{FieldSource: SourceEthereumTransaction, Field: "to", Operator: OperatorEq, Value: strings.ToLower(in.MessageTransmitter)},
			{FieldSource: SourceEthereumTransaction, Field: "value", Operator: OperatorEq, Value: "0"},
		}})
	}
	rules = append(rules, in.ExtraRules...)
	return PolicyInput{Version: PolicyVersion, Name: in.Name, ChainType: ChainEthereum, Rules: rules}, nil
}

// MaxUint256 is the one approval amount a till may give Circle's TokenMessenger: it approves once when activated,
// and every burn stays capped by the burn rules below.
var MaxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// These are the two TokenMessenger functions a till may burn through: a plain burn, and a burn with hook data.
const (
	CCTPDepositForBurn         = "depositForBurn"
	CCTPDepositForBurnWithHook = "depositForBurnWithHook"
)

var (
	ErrNoCCTPRoutes       = errors.New("privy: a till that burns through CCTP needs at least one route")
	ErrBadCCTPRoute       = errors.New("privy: a CCTP route needs a 32-byte mint recipient and destination caller")
	ErrCCTPNeedsDailyCaps = errors.New("privy: a till that burns through CCTP needs a daily cap on each burn function")
	ErrCCTPProgramListed  = errors.New("privy: the Solana till may not call Circle's TokenMessengerMinter unless burns are explicitly enabled")
)

// CCTPRoute is one place a till may burn USDC to: the Circle domain, mint recipient and minting caller as 32-byte hex, and the exact hook data if any.
type CCTPRoute struct {
	Domain            uint32
	MintRecipient     string
	DestinationCaller string
	HookData          string
}

// CCTPBurnInput describes what an EVM till may burn through Circle: where to, how much at once, and per day.
type CCTPBurnInput struct {
	ChainID          int64
	USDC             string
	TokenMessenger   string
	MaxPerTransfer   *big.Int
	Routes           []CCTPRoute
	DailyCap         *big.Int
	DailyAggregation map[string]string
}

// DailyCCTPBurnAggregation returns the aggregation that sums one burn function's amounts on the TokenMessenger over a rolling 24 hours.
func DailyCCTPBurnAggregation(name, fn, tokenMessenger string, chainID int64) AggregationInput {
	return AggregationInput{
		Name:   name,
		Method: MethodEthSignTransaction,
		Metric: AggregationMetric{Field: fn + ".amount", FieldSource: SourceEthereumCalldata, Function: "sum", ABI: cctpTokenMessengerABI},
		Window: AggregationWindow{Type: "rolling", Seconds: 86400},
		Conditions: []Condition{
			{FieldSource: SourceEthereumTransaction, Field: "to", Operator: OperatorEq, Value: strings.ToLower(tokenMessenger)},
			{FieldSource: SourceEthereumTransaction, Field: "chain_id", Operator: OperatorEq, Value: strconv.FormatInt(chainID, 10)},
		},
	}
}

// bytes32Hex checks a value is 32 bytes of 0x hex and returns it lowercased.
func bytes32Hex(v string) (string, bool) {
	v = strings.ToLower(v)
	if len(v) != 66 || !strings.HasPrefix(v, "0x") {
		return "", false
	}
	for _, c := range v[2:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return v, true
}

// CCTPBurnRules allows one unlimited TokenMessenger approval and burns only along the given routes, each pinned and capped per burn and per day.
func CCTPBurnRules(in CCTPBurnInput) ([]Rule, error) {
	maxAmount, err := amountValue(in.MaxPerTransfer)
	if err != nil {
		return nil, err
	}
	daily, err := amountValue(in.DailyCap)
	if err != nil {
		return nil, ErrCCTPNeedsDailyCaps
	}
	if len(in.Routes) == 0 {
		return nil, ErrNoCCTPRoutes
	}
	chain := Condition{FieldSource: SourceEthereumTransaction, Field: "chain_id", Operator: OperatorEq, Value: strconv.FormatInt(in.ChainID, 10)}
	messenger := strings.ToLower(in.TokenMessenger)
	rules := []Rule{{
		Name:   "Approve USDC to CCTP",
		Method: MethodEthSignTransaction,
		Action: ActionAllow,
		Conditions: []Condition{
			chain,
			{FieldSource: SourceEthereumTransaction, Field: "to", Operator: OperatorEq, Value: strings.ToLower(in.USDC)},
			{FieldSource: SourceEthereumCalldata, Field: "approve.spender", Operator: OperatorEq, Value: messenger, ABI: erc20ABI},
			{FieldSource: SourceEthereumCalldata, Field: "approve.value", Operator: OperatorEq, Value: MaxUint256.String(), ABI: erc20ABI},
		},
	}}
	for i, r := range in.Routes {
		recipient, okR := bytes32Hex(r.MintRecipient)
		caller, okC := bytes32Hex(r.DestinationCaller)
		if !okR || !okC {
			return nil, ErrBadCCTPRoute
		}
		fn := CCTPDepositForBurn
		if r.HookData != "" {
			fn = CCTPDepositForBurnWithHook
		}
		aggID := in.DailyAggregation[fn]
		if aggID == "" {
			return nil, ErrCCTPNeedsDailyCaps
		}
		field := func(name, op string, value any) Condition {
			return Condition{FieldSource: SourceEthereumCalldata, Field: fn + "." + name, Operator: op, Value: value, ABI: cctpTokenMessengerABI}
		}
		conds := []Condition{
			chain,
			{FieldSource: SourceEthereumTransaction, Field: "to", Operator: OperatorEq, Value: messenger},
			field("burnToken", OperatorEq, strings.ToLower(in.USDC)),
			field("destinationDomain", OperatorEq, strconv.FormatUint(uint64(r.Domain), 10)),
			field("mintRecipient", OperatorEq, recipient),
			field("destinationCaller", OperatorEq, caller),
			field("amount", OperatorLte, maxAmount),
			{FieldSource: SourceReference, Field: "aggregation." + aggID, Operator: OperatorLte, Value: daily},
		}
		if r.HookData != "" {
			conds = append(conds, field("hookData", OperatorEq, strings.ToLower(r.HookData)))
		}
		rules = append(rules, Rule{Name: fmt.Sprintf("CCTP %s route %d", fn, i+1), Method: MethodEthSignTransaction, Action: ActionAllow, Conditions: conds})
	}
	return rules, nil
}

// TillSolanaPolicyInput describes the limits on the Solana till; CustomerFloatLamports, when set, is the most SOL one
// transaction may send to top up a customer's wallet.
type TillSolanaPolicyInput struct {
	Name                   string
	USDCMint               string
	RecipientTokenAccounts Allowlist
	MaxPerTransfer         *big.Int
	ExtraPrograms          []string
	CCTPBurnProgram        string
	AllowCCTPBurn          bool
	CustomerFloatLamports  uint64
}

// TillSolanaPolicy renders the Solana till policy: USDC TransferChecked to allowed accounts under the cap, the
// associated token program to create a receiver's USDC account, a System transfer of at most the customer SOL float,
// and Circle's CCTP program only when AllowCCTPBurn accepts the risk.
func TillSolanaPolicy(in TillSolanaPolicyInput) (PolicyInput, error) {
	maxAmount, err := amountValue(in.MaxPerTransfer)
	if err != nil {
		return PolicyInput{}, err
	}
	dest, err := in.RecipientTokenAccounts.condition(SourceSolanaTokenProgram, "TransferChecked.destination", nil, nil)
	if err != nil {
		return PolicyInput{}, err
	}
	for _, p := range in.ExtraPrograms {
		if p == solanaTokenProgram || p == solanaToken2022Program {
			return PolicyInput{}, ErrTokenProgramListed
		}
		if p == solanaSystemProgram {
			return PolicyInput{}, ErrSystemProgramListed
		}
		if p == in.CCTPBurnProgram && !in.AllowCCTPBurn {
			return PolicyInput{}, ErrCCTPProgramListed
		}
	}
	helpers := in.ExtraPrograms
	if !slices.Contains(helpers, solanaAssociatedTokenProgram) {
		helpers = append(slices.Clone(helpers), solanaAssociatedTokenProgram)
	}
	var rules []Rule
	for _, method := range []string{MethodSolanaSignTransaction, MethodSolanaSignAndSendTransaction} {
		rules = append(rules, Rule{
			Name:   "USDC to allowed accounts " + method,
			Method: method,
			Action: ActionAllow,
			Conditions: []Condition{
				{FieldSource: SourceSolanaTokenProgram, Field: "TransferChecked.mint", Operator: OperatorEq, Value: in.USDCMint},
				dest,
				{FieldSource: SourceSolanaTokenProgram, Field: "TransferChecked.amount", Operator: OperatorLte, Value: maxAmount},
			},
		})
		rules = append(rules, Rule{
			Name:       "Helper programs " + method,
			Method:     method,
			Action:     ActionAllow,
			Conditions: []Condition{{FieldSource: SourceSolanaProgram, Field: "programId", Operator: OperatorIn, Value: helpers}},
		})
		if in.CustomerFloatLamports > 0 {
			rules = append(rules, Rule{
				Name:   "SOL float to a customer " + method,
				Method: method,
				Action: ActionAllow,
				Conditions: []Condition{
					{FieldSource: SourceSolanaSystemProgram, Field: "instructionName", Operator: OperatorEq, Value: "Transfer"},
					{FieldSource: SourceSolanaSystemProgram, Field: "Transfer.lamports", Operator: OperatorLte, Value: strconv.FormatUint(in.CustomerFloatLamports, 10)},
				},
			})
		}
	}
	return PolicyInput{Version: PolicyVersion, Name: in.Name, ChainType: ChainSolana, Rules: rules}, nil
}

// CustomerSolanaWalletPolicyInput describes the limits on every customer's Solana wallet: the venue programs it may
// trade through and the Solana till's USDC accounts it may return USDC to.
type CustomerSolanaWalletPolicyInput struct {
	Name              string
	USDCMint          string
	TillTokenAccounts Allowlist
	VenuePrograms     []string
}

// customerSolanaDenied are the SPL token instructions a customer's Solana wallet never signs at the top level, each
// denied outright. Privy decodes only Transfer, TransferChecked, Burn, MintTo, CloseAccount and InitializeAccount3, so
// BurnChecked, SetAuthority, Approve and ApproveChecked cannot be named in a rule and are left to the signer's check.
var customerSolanaDenied = []string{"Burn", "CloseAccount"}

// CustomerSolanaWalletPolicy renders the customer Solana wallet policy: the venue programs with the token, associated
// token and compute budget programs they need, a USDC TransferChecked only to the Solana till's USDC account, and
// DENY rules, which Privy applies before any ALLOW, for a token Transfer or TransferChecked to any other account and
// for every Burn and CloseAccount.
func CustomerSolanaWalletPolicy(in CustomerSolanaWalletPolicyInput) (PolicyInput, error) {
	if len(in.VenuePrograms) == 0 {
		return PolicyInput{}, ErrNoVenuePrograms
	}
	if slices.Contains(in.VenuePrograms, solanaSystemProgram) {
		return PolicyInput{}, ErrSystemProgramListed
	}
	dest, err := in.TillTokenAccounts.condition(SourceSolanaTokenProgram, "TransferChecked.destination", nil, nil)
	if err != nil {
		return PolicyInput{}, err
	}
	programs := append(slices.Clone(in.VenuePrograms), solanaComputeBudgetProgram, solanaAssociatedTokenProgram, solanaTokenProgram, solanaToken2022Program)
	rules := []Rule{
		{
			Name:       "Venue programs",
			Method:     MethodSolanaSignTransaction,
			Action:     ActionAllow,
			Conditions: []Condition{{FieldSource: SourceSolanaProgram, Field: "programId", Operator: OperatorIn, Value: programs}},
		},
		{
			Name:   "USDC back to our Solana till",
			Method: MethodSolanaSignTransaction,
			Action: ActionAllow,
			Conditions: []Condition{
				{FieldSource: SourceSolanaTokenProgram, Field: "TransferChecked.mint", Operator: OperatorEq, Value: in.USDCMint},
				dest,
			},
		},
	}
	if in.TillTokenAccounts.ConditionSetID != "" {
		return PolicyInput{}, ErrDenyNeedsValues
	}
	for _, name := range []string{"Transfer", "TransferChecked"} {
		conds := []Condition{{FieldSource: SourceSolanaTokenProgram, Field: "instructionName", Operator: OperatorEq, Value: name}}
		for _, account := range in.TillTokenAccounts.Values {
			conds = append(conds, Condition{FieldSource: SourceSolanaTokenProgram, Field: name + ".destination", Operator: OperatorNeq, Value: account})
		}
		rules = append(rules, Rule{Name: "Deny token " + name + " outside our Solana till", Method: MethodSolanaSignTransaction, Action: ActionDeny, Conditions: conds})
	}
	for _, name := range customerSolanaDenied {
		rules = append(rules, Rule{
			Name: "Deny token " + name, Method: MethodSolanaSignTransaction, Action: ActionDeny,
			Conditions: []Condition{{FieldSource: SourceSolanaTokenProgram, Field: "instructionName", Operator: OperatorEq, Value: name}},
		})
	}
	return PolicyInput{Version: PolicyVersion, Name: in.Name, ChainType: ChainSolana, Rules: rules}, nil
}

// GasSolanaPolicyInput describes what the Solana gas wallet may pay fees for.
type GasSolanaPolicyInput struct {
	Name     string
	USDCMint string
	Programs []string
}

// GasSolanaPolicy renders the Solana gas wallet policy: fee payer only for our programs' instructions and USDC TransferChecked, never the system program.
func GasSolanaPolicy(in GasSolanaPolicyInput) (PolicyInput, error) {
	if len(in.Programs) == 0 {
		return PolicyInput{}, ErrNoGasPrograms
	}
	for _, p := range in.Programs {
		switch p {
		case solanaTokenProgram, solanaToken2022Program:
			return PolicyInput{}, ErrTokenProgramListed
		case solanaSystemProgram:
			return PolicyInput{}, ErrSystemProgramListed
		}
	}
	var rules []Rule
	for _, method := range []string{MethodSolanaSignTransaction, MethodSolanaSignAndSendTransaction} {
		rules = append(rules,
			Rule{
				Name: "Our programs " + method, Method: method, Action: ActionAllow,
				Conditions: []Condition{{FieldSource: SourceSolanaProgram, Field: "programId", Operator: OperatorIn, Value: in.Programs}},
			},
			Rule{
				Name: "USDC TransferChecked " + method, Method: method, Action: ActionAllow,
				Conditions: []Condition{{FieldSource: SourceSolanaTokenProgram, Field: "TransferChecked.mint", Operator: OperatorEq, Value: in.USDCMint}},
			},
		)
	}
	return PolicyInput{Version: PolicyVersion, Name: in.Name, ChainType: ChainSolana, Rules: rules}, nil
}

// TillHyperCorePolicyInput describes the limits on the HyperCore till.
type TillHyperCorePolicyInput struct {
	Name                 string
	HyperliquidChain     string
	Recipients           Allowlist
	WithdrawDestinations Allowlist
	CCTPWithdrawals      []HyperCoreCCTPRoute
	ExtraRules           []Rule
}

// HyperCoreCCTPRoute is one place the HyperCore till may withdraw USDC to through Circle: the domain, the recipient as the action carries it, and the exact hook data.
type HyperCoreCCTPRoute struct {
	Domain    uint32
	Recipient string
	Data      string
}

// TillHyperCorePolicy renders the HyperCore till policy: usdSend and withdrawals only to allowed addresses, and CCTP withdrawals only along the pinned routes.
func TillHyperCorePolicy(in TillHyperCorePolicyInput) (PolicyInput, error) {
	if in.HyperliquidChain != HyperliquidMainnet && in.HyperliquidChain != HyperliquidTestnet {
		return PolicyInput{}, fmt.Errorf("%w: hyperliquid chain must be Mainnet or Testnet", ErrBadRequest)
	}
	send, err := hyperliquidDestinationRule("usdSend to allowed accounts", HyperliquidUsdSend, in.HyperliquidChain, in.Recipients)
	if err != nil {
		return PolicyInput{}, err
	}
	rules := []Rule{send}
	if len(in.WithdrawDestinations.Values) > 0 || in.WithdrawDestinations.ConditionSetID != "" {
		withdraw, err := hyperliquidDestinationRule("Withdraw to allowed addresses", HyperliquidWithdraw, in.HyperliquidChain, in.WithdrawDestinations)
		if err != nil {
			return PolicyInput{}, err
		}
		rules = append(rules, withdraw)
	}
	types := HyperliquidTypes(HyperliquidSendToEvm)
	for i, r := range in.CCTPWithdrawals {
		if r.Recipient == "" || r.Data == "" {
			return PolicyInput{}, fmt.Errorf("%w: a CCTP withdrawal route needs a recipient and data", ErrBadRequest)
		}
		field := func(name string, value any) Condition {
			return Condition{FieldSource: SourceTypedDataMessage, Field: name, Operator: OperatorEq, Value: value, TypedData: types}
		}
		rules = append(rules, Rule{
			Name:   fmt.Sprintf("CCTP withdrawal route %d", i+1),
			Method: MethodEthSignTypedDataV4,
			Action: ActionAllow,
			Conditions: []Condition{
				field("hyperliquidChain", in.HyperliquidChain),
				field("token", "USDC"),
				field("destinationChainId", strconv.FormatUint(uint64(r.Domain), 10)),
				field("destinationRecipient", r.Recipient),
				field("data", strings.ToLower(r.Data)),
			},
		})
	}
	rules = append(rules, in.ExtraRules...)
	return PolicyInput{Version: PolicyVersion, Name: in.Name, ChainType: ChainEthereum, Rules: rules}, nil
}

// CustomerWalletPolicyInput describes the limits on one end customer's wallet; Builder and BuilderMaxFeeRate, when
// set, also let it approve our builder at exactly that rate, written as approveBuilderFee carries it ("0.1%").
type CustomerWalletPolicyInput struct {
	Name              string
	HyperliquidChain  string
	TillAddresses     Allowlist
	Builder           string
	BuilderMaxFeeRate string
}

// CustomerWalletPolicy renders the customer wallet policy: Hyperliquid trading actions, usdSend back to our tills,
// approval of our builder at one rate when it is set, and nothing else.
func CustomerWalletPolicy(in CustomerWalletPolicyInput) (PolicyInput, error) {
	if in.HyperliquidChain != HyperliquidMainnet && in.HyperliquidChain != HyperliquidTestnet {
		return PolicyInput{}, fmt.Errorf("%w: hyperliquid chain must be Mainnet or Testnet", ErrBadRequest)
	}
	send, err := hyperliquidDestinationRule("usdSend back to our tills", HyperliquidUsdSend, in.HyperliquidChain, in.TillAddresses)
	if err != nil {
		return PolicyInput{}, err
	}
	agent := HyperliquidTypes(HyperliquidAgent)
	trade := Rule{
		Name:   "Hyperliquid trading actions",
		Method: MethodEthSignTypedDataV4,
		Action: ActionAllow,
		Conditions: []Condition{
			{FieldSource: SourceTypedDataDomain, Field: "chainId", Operator: OperatorEq, Value: hyperliquidAgentChainID},
			{FieldSource: SourceTypedDataDomain, Field: "verifyingContract", Operator: OperatorEq, Value: hyperliquidAgentContract},
			{FieldSource: SourceTypedDataMessage, Field: "source", Operator: OperatorEq, Value: hyperliquidAgentSource[in.HyperliquidChain], TypedData: agent},
		},
	}
	rules := []Rule{send, trade}
	if in.Builder != "" || in.BuilderMaxFeeRate != "" {
		if in.Builder == "" || in.BuilderMaxFeeRate == "" {
			return PolicyInput{}, fmt.Errorf("%w: builder approval needs both the builder and its rate", ErrBadRequest)
		}
		rules = append(rules, builderApprovalRule(in.HyperliquidChain, in.Builder, in.BuilderMaxFeeRate))
	}
	for _, primaryType := range hyperliquidCustomerDenied {
		rules = append(rules, Rule{
			Name:   "Deny " + strings.TrimPrefix(primaryType, "HyperliquidTransaction:"),
			Method: MethodEthSignTypedDataV4,
			Action: ActionDeny,
			Conditions: []Condition{{
				FieldSource: SourceTypedDataMessage, Field: "hyperliquidChain", Operator: OperatorIn,
				Value: []string{HyperliquidMainnet, HyperliquidTestnet}, TypedData: HyperliquidTypes(primaryType),
			}},
		})
	}
	return PolicyInput{Version: PolicyVersion, Name: in.Name, ChainType: ChainEthereum, Rules: rules}, nil
}

// builderApprovalRule allows approveBuilderFee only for builder at exactly rate, on one Hyperliquid chain.
func builderApprovalRule(chain, builder, rate string) Rule {
	types := HyperliquidTypes(HyperliquidApproveBuilderFee)
	field := func(name string, value any) Condition {
		return Condition{FieldSource: SourceTypedDataMessage, Field: name, Operator: OperatorEq, Value: value, TypedData: types}
	}
	return Rule{
		Name:       "Approve our builder",
		Method:     MethodEthSignTypedDataV4,
		Action:     ActionAllow,
		Conditions: []Condition{field("hyperliquidChain", chain), field("builder", strings.ToLower(builder)), field("maxFeeRate", rate)},
	}
}

// BuilderHyperCorePolicyInput describes the limits on the builder wallet that collects businesses' trading fees.
type BuilderHyperCorePolicyInput struct {
	Name             string
	HyperliquidChain string
	Recipients       Allowlist
}

// BuilderHyperCorePolicy renders the builder wallet policy: Hyperliquid L1 actions (its fee claim) and, when
// recipients are given, usdSend to them only (our HyperCore till); every other user-signed action is denied.
func BuilderHyperCorePolicy(in BuilderHyperCorePolicyInput) (PolicyInput, error) {
	if in.HyperliquidChain != HyperliquidMainnet && in.HyperliquidChain != HyperliquidTestnet {
		return PolicyInput{}, fmt.Errorf("%w: hyperliquid chain must be Mainnet or Testnet", ErrBadRequest)
	}
	agent := HyperliquidTypes(HyperliquidAgent)
	rules := []Rule{{
		Name:   "Hyperliquid L1 actions (fee claim)",
		Method: MethodEthSignTypedDataV4,
		Action: ActionAllow,
		Conditions: []Condition{
			{FieldSource: SourceTypedDataDomain, Field: "chainId", Operator: OperatorEq, Value: hyperliquidAgentChainID},
			{FieldSource: SourceTypedDataDomain, Field: "verifyingContract", Operator: OperatorEq, Value: hyperliquidAgentContract},
			{FieldSource: SourceTypedDataMessage, Field: "source", Operator: OperatorEq, Value: hyperliquidAgentSource[in.HyperliquidChain], TypedData: agent},
		},
	}}
	if len(in.Recipients.Values) > 0 || in.Recipients.ConditionSetID != "" {
		send, err := hyperliquidDestinationRule("usdSend to our HyperCore till", HyperliquidUsdSend, in.HyperliquidChain, in.Recipients)
		if err != nil {
			return PolicyInput{}, err
		}
		rules = append(rules, send)
	}
	for _, primaryType := range append([]string{HyperliquidApproveBuilderFee}, hyperliquidCustomerDenied...) {
		rules = append(rules, Rule{
			Name:   "Deny " + strings.TrimPrefix(primaryType, "HyperliquidTransaction:"),
			Method: MethodEthSignTypedDataV4,
			Action: ActionDeny,
			Conditions: []Condition{{
				FieldSource: SourceTypedDataMessage, Field: "hyperliquidChain", Operator: OperatorIn,
				Value: []string{HyperliquidMainnet, HyperliquidTestnet}, TypedData: HyperliquidTypes(primaryType),
			}},
		})
	}
	return PolicyInput{Version: PolicyVersion, Name: in.Name, ChainType: ChainEthereum, Rules: rules}, nil
}

// hyperliquidDestinationRule allows one Hyperliquid action on one chain only to allowed destinations.
func hyperliquidDestinationRule(name, primaryType, chain string, allowed Allowlist) (Rule, error) {
	types := HyperliquidTypes(primaryType)
	dest, err := allowed.condition(SourceTypedDataMessage, "destination", nil, types)
	if err != nil {
		return Rule{}, err
	}
	return Rule{
		Name:   name,
		Method: MethodEthSignTypedDataV4,
		Action: ActionAllow,
		Conditions: []Condition{
			{FieldSource: SourceTypedDataMessage, Field: "hyperliquidChain", Operator: OperatorEq, Value: chain, TypedData: types},
			dest,
		},
	}, nil
}
