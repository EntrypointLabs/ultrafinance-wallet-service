// Tests for the Privy client against a fake Privy server built with httptest.
// They check headers, paths, bodies, authorization signatures, error mapping,
// canonical JSON and the policy templates, without any network access.

package privy

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// captured holds what the fake server saw on its last request.
type captured struct {
	method  string
	path    string
	query   string
	header  http.Header
	body    []byte
	authOK  bool
	authUsr string
}

// fakePrivy starts a server that records the request and answers with the given status and body.
func fakePrivy(t *testing.T, status int, reply string) (*httptest.Server, *captured) {
	t.Helper()
	got := &captured{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.query, got.header = r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Clone()
		got.body, _ = io.ReadAll(r.Body)
		got.authUsr, _, got.authOK = r.BasicAuth()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

// newTestClient builds a client pointed at the fake server, with an optional signing key.
func newTestClient(t *testing.T, baseURL string, key *P256Key) *Client {
	t.Helper()
	cfg := Config{AppID: "app-1", AppSecret: "secret", BaseURL: baseURL, Now: func() time.Time { return time.UnixMilli(1_000_000) }}
	if key != nil {
		cfg.AuthorizationKeys = []Signer{key}
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return c
}

// verifySignature checks a base64 DER signature over the payload against a base64 DER public key.
func verifySignature(t *testing.T, pubB64 string, payload []byte, sigB64 string) bool {
	t.Helper()
	der, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil {
		t.Fatalf("decode public key: %v", err)
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		t.Fatalf("parse public key: %v", err)
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	digest := sha256.Sum256(payload)
	return ecdsa.VerifyASN1(pub.(*ecdsa.PublicKey), digest[:], sig)
}

// TestNewRequiresCredentials checks that a client without an app id or secret is refused.
func TestNewRequiresCredentials(t *testing.T) {
	if _, err := New(Config{AppID: "x"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("want ErrInvalidConfig, got %v", err)
	}
}

// TestCreateWalletSendsHeadersAndBody checks the path, auth, idempotency header and body of a wallet create.
func TestCreateWalletSendsHeadersAndBody(t *testing.T) {
	srv, got := fakePrivy(t, 200, `{"id":"w1","address":"0xabc","chain_type":"ethereum","policy_ids":["p1"],"owner_id":null,"additional_signers":[],"created_at":1,"exported_at":null,"imported_at":null}`)
	c := newTestClient(t, srv.URL, nil)
	w, err := c.CreateWallet(context.Background(), "idem-1", CreateWalletRequest{ChainType: ChainEthereum, ExternalID: "cust_42", PolicyIDs: []string{"p1"}, Owner: &Owner{PublicKey: "PUB"}})
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	if w.ID != "w1" || w.Address != "0xabc" {
		t.Fatalf("unexpected wallet %+v", w)
	}
	if got.method != http.MethodPost || got.path != "/v1/wallets" {
		t.Fatalf("unexpected request %s %s", got.method, got.path)
	}
	if !got.authOK || got.authUsr != "app-1" {
		t.Fatalf("basic auth missing")
	}
	if got.header.Get("privy-app-id") != "app-1" || got.header.Get("privy-idempotency-key") != "idem-1" {
		t.Fatalf("privy headers missing: %v", got.header)
	}
	if got.header.Get("privy-authorization-signature") != "" {
		t.Fatalf("create should not be signed")
	}
	var body map[string]any
	_ = json.Unmarshal(got.body, &body)
	if body["chain_type"] != "ethereum" || body["external_id"] != "cust_42" || body["owner"].(map[string]any)["public_key"] != "PUB" {
		t.Fatalf("unexpected body %s", got.body)
	}
}

// TestCreateWalletValidatesInput checks the client refuses a missing key and a bad external id before calling Privy.
func TestCreateWalletValidatesInput(t *testing.T) {
	c := newTestClient(t, "http://127.0.0.1:1", nil)
	if _, err := c.CreateWallet(context.Background(), "", CreateWalletRequest{ChainType: ChainEthereum}); !errors.Is(err, ErrMissingIdempotencyKey) {
		t.Fatalf("want ErrMissingIdempotencyKey, got %v", err)
	}
	if _, err := c.CreateWallet(context.Background(), "k", CreateWalletRequest{ChainType: ChainEthereum, ExternalID: "alloc:1"}); !errors.Is(err, ErrInvalidExternalID) {
		t.Fatalf("want ErrInvalidExternalID, got %v", err)
	}
}

// TestFindWalletByExternalID checks the list filters and the not-found answer for an empty page.
func TestFindWalletByExternalID(t *testing.T) {
	srv, got := fakePrivy(t, 200, `{"data":[],"next_cursor":null}`)
	c := newTestClient(t, srv.URL, nil)
	_, err := c.FindWalletByExternalID(context.Background(), ChainSolana, "dep_1")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if got.method != http.MethodGet || !strings.Contains(got.query, "external_id=dep_1") || !strings.Contains(got.query, "chain_type=solana") {
		t.Fatalf("unexpected query %q", got.query)
	}
}

// TestErrorMapping checks that Privy failures unwrap to the right sentinel errors.
func TestErrorMapping(t *testing.T) {
	cases := []struct {
		status  int
		body    string
		want    error
		newKey  bool
		retries bool
	}{
		{404, `{"error":"Wallet not found"}`, ErrNotFound, false, false},
		{400, `{"error":"Invalid use of idempotency key"}`, ErrIdempotencyKeyReused, false, false},
		{400, `{"code":"POLICY_VIOLATION","error":"denied"}`, ErrPolicyViolation, false, true},
		{401, `{"error":"bad auth"}`, ErrUnauthorized, false, false},
		{429, `{}`, ErrRateLimited, false, true},
		{503, `oops`, ErrServer, true, true},
	}
	for _, tc := range cases {
		srv, _ := fakePrivy(t, tc.status, tc.body)
		c := newTestClient(t, srv.URL, nil)
		_, err := c.GetWallet(context.Background(), "w1")
		if !errors.Is(err, tc.want) {
			t.Fatalf("status %d: want %v, got %v", tc.status, tc.want, err)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.NeedsNewKey() != tc.newKey || apiErr.Retryable() != tc.retries {
			t.Fatalf("status %d: unexpected flags on %v", tc.status, err)
		}
	}
}

// TestSignTypedDataIsSigned checks the RPC body and that the authorization signature verifies against our key.
func TestSignTypedDataIsSigned(t *testing.T) {
	key, priv, err := GenerateAuthorizationKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	parsed, err := ParseAuthorizationKey(priv)
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}
	srv, got := fakePrivy(t, 200, `{"method":"eth_signTypedData_v4","data":{"signature":"0xsig","encoding":"hex"}}`)
	c := newTestClient(t, srv.URL, parsed)
	td := TypedData{
		Types:       HyperliquidTypes(HyperliquidUsdSend).Types,
		PrimaryType: HyperliquidUsdSend,
		Domain:      map[string]any{"name": "HyperliquidSignTransaction", "version": "1", "chainId": 42161, "verifyingContract": "0x0000000000000000000000000000000000000000"},
		Message:     map[string]any{"hyperliquidChain": "Testnet", "destination": "0xabc", "amount": "1.5", "time": 1700000000000},
	}
	sig, err := c.EthSignTypedDataV4(context.Background(), "w9", "fund:1", td)
	if err != nil {
		t.Fatalf("sign typed data: %v", err)
	}
	if sig != "0xsig" || got.path != "/v1/wallets/w9/rpc" {
		t.Fatalf("unexpected result %q at %s", sig, got.path)
	}
	expiry := got.header.Get("privy-request-expiry")
	if expiry != "1300000" {
		t.Fatalf("unexpected expiry %q", expiry)
	}
	headers := map[string]string{"privy-app-id": "app-1", "privy-idempotency-key": "fund:1", "privy-request-expiry": expiry}
	payload, err := SignaturePayload(http.MethodPost, srv.URL+"/v1/wallets/w9/rpc", got.body, headers)
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	pub, _ := key.PublicKey()
	if !verifySignature(t, pub, payload, got.header.Get("privy-authorization-signature")) {
		t.Fatalf("signature does not verify")
	}
	var body map[string]any
	_ = json.Unmarshal(got.body, &body)
	if body["method"] != MethodEthSignTypedDataV4 || body["params"].(map[string]any)["typed_data"].(map[string]any)["primary_type"] != HyperliquidUsdSend {
		t.Fatalf("unexpected rpc body %s", got.body)
	}
}

// TestSolanaSignAndSend checks the CAIP-2 id, params and reference id of a Solana send.
func TestSolanaSignAndSend(t *testing.T) {
	srv, got := fakePrivy(t, 200, `{"method":"signAndSendTransaction","data":{"hash":"h1","caip2":"solana:EtWTRABZaYq6iMfeYKouRu166VU2xqa1"}}`)
	c := newTestClient(t, srv.URL, nil)
	res, err := c.SolanaSignAndSendTransaction(context.Background(), "s1", "k1", CAIP2SolanaDevnet, "AQID", "mv_1")
	if err != nil || res.Hash != "h1" {
		t.Fatalf("send: %v %+v", err, res)
	}
	var body map[string]any
	_ = json.Unmarshal(got.body, &body)
	params := body["params"].(map[string]any)
	if body["caip2"] != CAIP2SolanaDevnet || params["transaction"] != "AQID" || params["encoding"] != "base64" || body["reference_id"] != "mv_1" {
		t.Fatalf("unexpected body %s", got.body)
	}
}

// TestEthSignTransactionRequiresKey checks RPC calls refuse an empty idempotency key.
func TestEthSignTransactionRequiresKey(t *testing.T) {
	c := newTestClient(t, "http://127.0.0.1:1", nil)
	if _, err := c.EthSignTransaction(context.Background(), "w", " ", EthTransaction{}); !errors.Is(err, ErrMissingIdempotencyKey) {
		t.Fatalf("want ErrMissingIdempotencyKey, got %v", err)
	}
}

// TestCanonicalJSON checks key order, string escaping and number forms against RFC 8785.
func TestCanonicalJSON(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`{"b":1,"a":{"d":true,"c":null}}`, `{"a":{"c":null,"d":true},"b":1}`},
		{`{"s":"<a&b>\u2028\n\u0001"}`, "{\"s\":\"<a&b>\u2028\\n\\u0001\"}"},
		{`[1.0,1e21,1e-7,0.000001,-0,123456789012345680000]`, `[1,1e+21,1e-7,0.000001,0,123456789012345680000]`},
		{`{"\u20ac":1,"\ud83d\ude00":2,"\ufb33":3}`, "{\"\u20ac\":1,\"\U0001F600\":2,\"\ufb33\":3}"},
	}
	for _, tc := range cases {
		var v any
		dec := json.NewDecoder(strings.NewReader(tc.in))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("decode %s: %v", tc.in, err)
		}
		out, err := CanonicalJSON(v)
		if err != nil {
			t.Fatalf("canonical %s: %v", tc.in, err)
		}
		if string(out) != tc.want {
			t.Fatalf("canonical %s:\n got %s\nwant %s", tc.in, out, tc.want)
		}
	}
}

// TestSignaturePayloadShape checks the payload carries version, method, url without trailing slash, headers and body.
func TestSignaturePayloadShape(t *testing.T) {
	p, err := SignaturePayload("patch", "https://api.privy.io/v1/policies/p1/", []byte(`{"name":"x"}`), map[string]string{"privy-app-id": "a"})
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	want := `{"body":{"name":"x"},"headers":{"privy-app-id":"a"},"method":"PATCH","url":"https://api.privy.io/v1/policies/p1","version":1}`
	if string(p) != want {
		t.Fatalf("got %s", p)
	}
}

// TestUpdatePolicyIsSigned checks that policy updates carry an authorization signature.
func TestUpdatePolicyIsSigned(t *testing.T) {
	key, _, _ := GenerateAuthorizationKey()
	srv, got := fakePrivy(t, 200, `{"id":"p1","version":"1.0","name":"n","chain_type":"ethereum","rules":[],"owner_id":null,"created_at":1}`)
	c := newTestClient(t, srv.URL, key)
	name := "renamed"
	if _, err := c.UpdatePolicy(context.Background(), "p1", UpdatePolicyRequest{Name: &name}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got.method != http.MethodPatch || got.header.Get("privy-authorization-signature") == "" {
		t.Fatalf("update not signed: %s %v", got.method, got.header)
	}
}

// TestTillEVMPolicy checks the Base till policy allows only capped USDC transfers to allowed recipients.
func TestTillEVMPolicy(t *testing.T) {
	p, err := TillEVMPolicy(TillEVMPolicyInput{
		Name: "base till", ChainID: 8453, USDC: "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913",
		Recipients: Allowlist{Values: []string{"0xreserve"}}, MaxPerTransfer: big.NewInt(5_000_000_000),
		DailyCapAggregationID: "agg1", DailyCap: big.NewInt(50_000_000_000),
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if p.ChainType != ChainEthereum || len(p.Rules) != 1 || p.Rules[0].Method != MethodEthSignTransaction || p.Rules[0].Action != ActionAllow {
		t.Fatalf("unexpected policy %+v", p)
	}
	conds := p.Rules[0].Conditions
	if conds[1].Value != "0x833589fcd6edb6e08f4c7c32d4f71b54bda02913" || conds[3].Value != "5000000000" || conds[4].Field != "aggregation.agg1" || conds[4].Value != "50000000000" {
		t.Fatalf("unexpected conditions %+v", conds)
	}
	full, err := TillEVMPolicy(TillEVMPolicyInput{
		Name: "base till", ChainID: 8453, USDC: "0xUSDC", Recipients: Allowlist{Values: []string{"0xreserve"}}, MaxPerTransfer: big.NewInt(1),
		Till: "0xTILL", MessageTransmitter: "0xTRANSMITTER",
	})
	if err != nil || len(full.Rules) != 3 {
		t.Fatalf("want the transfer, self-send and mint rules, got %+v, %v", full.Rules, err)
	}
	self, mint := ruleValues(full.Rules[1]), ruleValues(full.Rules[2])
	if self["to"] != "0xtill" || self["value"] != "0" || self["chain_id"] != "8453" || len(full.Rules[1].Conditions) != 3 {
		t.Fatalf("the nonce filler must be pinned to 0 ETH to the till itself on its chain, got %+v", full.Rules[1])
	}
	if mint["to"] != "0xtransmitter" || mint["value"] != "0" || mint["chain_id"] != "8453" {
		t.Fatalf("mints must be pinned to the MessageTransmitter, got %+v", full.Rules[2])
	}
	if _, err := TillEVMPolicy(TillEVMPolicyInput{MaxPerTransfer: big.NewInt(1)}); !errors.Is(err, ErrEmptyAllowlist) {
		t.Fatalf("want ErrEmptyAllowlist, got %v", err)
	}
	if _, err := TillEVMPolicy(TillEVMPolicyInput{Recipients: Allowlist{Values: []string{"a"}}}); !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("want ErrInvalidAmount, got %v", err)
	}
}

// ruleValues maps each condition field of a rule to the value it is compared with.
func ruleValues(r Rule) map[string]any {
	out := map[string]any{}
	for _, c := range r.Conditions {
		out[c.Field] = c.Value
	}
	return out
}

// TestCCTPBurnRules checks every burn rule pins domain, recipient, caller, hook and both caps, and that a route without a daily cap or 32-byte recipient is refused.
func TestCCTPBurnRules(t *testing.T) {
	till := "0x000000000000000000000000" + strings.Repeat("ab", 20)
	forwarder := "0x000000000000000000000000" + strings.Repeat("cd", 20)
	in := CCTPBurnInput{
		ChainID: 8453, USDC: "0xUSDC", TokenMessenger: "0xMESSENGER", MaxPerTransfer: big.NewInt(10), DailyCap: big.NewInt(100),
		DailyAggregation: map[string]string{CCTPDepositForBurn: "agg_plain", CCTPDepositForBurnWithHook: "agg_hook"},
		Routes: []CCTPRoute{
			{Domain: 5, MintRecipient: till, DestinationCaller: till},
			{Domain: 19, MintRecipient: forwarder, DestinationCaller: forwarder, HookData: "0xABCD"},
		},
	}
	rules, err := CCTPBurnRules(in)
	if err != nil || len(rules) != 3 {
		t.Fatalf("render: %v %d", err, len(rules))
	}
	plain, hook := ruleValues(rules[1]), ruleValues(rules[2])
	if plain["depositForBurn.destinationDomain"] != "5" || plain["depositForBurn.mintRecipient"] != till ||
		plain["depositForBurn.destinationCaller"] != till || plain["aggregation.agg_plain"] != "100" || plain["depositForBurn.amount"] != "10" {
		t.Fatalf("plain burn rule not pinned: %+v", plain)
	}
	if _, ok := plain["depositForBurn.hookData"]; ok {
		t.Fatal("a plain burn has no hook data to pin")
	}
	if hook["depositForBurnWithHook.destinationDomain"] != "19" || hook["depositForBurnWithHook.hookData"] != "0xabcd" ||
		hook["depositForBurnWithHook.destinationCaller"] != forwarder || hook["aggregation.agg_hook"] != "100" {
		t.Fatalf("hook burn rule not pinned: %+v", hook)
	}
	for _, r := range rules[1:] {
		if r.Conditions[1].Value != "0xmessenger" {
			t.Fatalf("burn must go to the token messenger: %+v", r.Conditions[1])
		}
	}

	noCap := in
	noCap.DailyCap = nil
	if _, err := CCTPBurnRules(noCap); !errors.Is(err, ErrCCTPNeedsDailyCaps) {
		t.Fatalf("want ErrCCTPNeedsDailyCaps, got %v", err)
	}
	noAgg := in
	noAgg.DailyAggregation = map[string]string{CCTPDepositForBurn: "agg_plain"}
	if _, err := CCTPBurnRules(noAgg); !errors.Is(err, ErrCCTPNeedsDailyCaps) {
		t.Fatalf("want ErrCCTPNeedsDailyCaps for the hook burn, got %v", err)
	}
	short := in
	short.Routes = []CCTPRoute{{Domain: 5, MintRecipient: "0xabab", DestinationCaller: till}}
	if _, err := CCTPBurnRules(short); !errors.Is(err, ErrBadCCTPRoute) {
		t.Fatalf("want ErrBadCCTPRoute, got %v", err)
	}
	none := in
	none.Routes = nil
	if _, err := CCTPBurnRules(none); !errors.Is(err, ErrNoCCTPRoutes) {
		t.Fatalf("want ErrNoCCTPRoutes, got %v", err)
	}
	agg := DailyCCTPBurnAggregation("burns", CCTPDepositForBurnWithHook, "0xMESSENGER", 8453)
	if agg.Metric.Field != "depositForBurnWithHook.amount" || agg.Conditions[0].Value != "0xmessenger" {
		t.Fatalf("burn aggregation must sum the burn amount on the messenger: %+v", agg)
	}
}

// TestTillSolanaPolicy checks both Solana signing methods get the capped USDC rule and the token program is refused.
func TestTillSolanaPolicy(t *testing.T) {
	in := TillSolanaPolicyInput{Name: "sol till", USDCMint: "EPjF", RecipientTokenAccounts: Allowlist{Values: []string{"ata1"}}, MaxPerTransfer: big.NewInt(7), ExtraPrograms: []string{"ComputeBudget111111111111111111111111111111"}}
	p, err := TillSolanaPolicy(in)
	if err != nil || p.ChainType != ChainSolana || len(p.Rules) != 4 {
		t.Fatalf("render: %v %+v", err, p)
	}
	in.ExtraPrograms = []string{solanaTokenProgram}
	if _, err := TillSolanaPolicy(in); !errors.Is(err, ErrTokenProgramListed) {
		t.Fatalf("want ErrTokenProgramListed, got %v", err)
	}
	in.CCTPBurnProgram = "CCTPV2vPZJS2u2BBsUoscuikbYjnpFmbFsvVuJdgUMQe"
	in.ExtraPrograms = []string{in.CCTPBurnProgram}
	if _, err := TillSolanaPolicy(in); !errors.Is(err, ErrCCTPProgramListed) {
		t.Fatalf("want ErrCCTPProgramListed, got %v", err)
	}
	in.AllowCCTPBurn = true
	if _, err := TillSolanaPolicy(in); err != nil {
		t.Fatalf("burns explicitly enabled: %v", err)
	}
}

// TestSolanaFloatAndCustomerPolicies checks the Solana till's float and ATA rules and the customer Solana wallet policy as Privy receives them.
func TestSolanaFloatAndCustomerPolicies(t *testing.T) {
	till, err := TillSolanaPolicy(TillSolanaPolicyInput{
		Name: "sol till", USDCMint: "EPjF", RecipientTokenAccounts: Allowlist{Values: []string{"ata1"}}, MaxPerTransfer: big.NewInt(7), CustomerFloatLamports: 10_000_000,
	})
	if err != nil || len(till.Rules) != 6 {
		t.Fatalf("till: %v %+v", err, till)
	}
	raw, err := json.Marshal(till)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`{"field_source":"solana_system_program_instruction","field":"instructionName","operator":"eq","value":"Transfer"}`,
		`{"field_source":"solana_system_program_instruction","field":"Transfer.lamports","operator":"lte","value":"10000000"}`,
		`{"field_source":"solana_program_instruction","field":"programId","operator":"in","value":["ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL"]}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("till policy lacks %s:\n%s", want, raw)
		}
	}
	if _, err := TillSolanaPolicy(TillSolanaPolicyInput{
		Name: "sol till", USDCMint: "EPjF", RecipientTokenAccounts: Allowlist{Values: []string{"ata1"}}, MaxPerTransfer: big.NewInt(7), ExtraPrograms: []string{solanaSystemProgram},
	}); !errors.Is(err, ErrSystemProgramListed) {
		t.Fatalf("want ErrSystemProgramListed, got %v", err)
	}
	noFloat, err := TillSolanaPolicy(TillSolanaPolicyInput{Name: "sol till", USDCMint: "EPjF", RecipientTokenAccounts: Allowlist{Values: []string{"ata1"}}, MaxPerTransfer: big.NewInt(7)})
	if err != nil || strings.Contains(mustJSON(t, noFloat), "solana_system_program_instruction") {
		t.Fatalf("no float, no System rule: %v %+v", err, noFloat)
	}

	cust, err := CustomerSolanaWalletPolicy(CustomerSolanaWalletPolicyInput{
		Name: "cust sol", USDCMint: "EPjF", TillTokenAccounts: Allowlist{Values: []string{"tillata"}}, VenuePrograms: []string{"JUP6"},
	})
	if err != nil || cust.ChainType != ChainSolana || len(cust.Rules) != 6 {
		t.Fatalf("customer: %v %+v", err, cust)
	}
	got := mustJSON(t, cust)
	for _, want := range []string{
		`"value":["JUP6","ComputeBudget111111111111111111111111111111","ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL","TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA","TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"]`,
		`{"field_source":"solana_token_program_instruction","field":"TransferChecked.mint","operator":"eq","value":"EPjF"}`,
		`{"field_source":"solana_token_program_instruction","field":"TransferChecked.destination","operator":"in","value":["tillata"]}`,
		`"method":"signTransaction"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("customer policy lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "signAndSendTransaction") || strings.Contains(got, solanaSystemProgram) {
		t.Fatalf("a customer's Solana wallet only signs, and never through the whole system program:\n%s", got)
	}
	if _, err := CustomerSolanaWalletPolicy(CustomerSolanaWalletPolicyInput{TillTokenAccounts: Allowlist{Values: []string{"tillata"}}}); !errors.Is(err, ErrNoVenuePrograms) {
		t.Fatalf("want ErrNoVenuePrograms, got %v", err)
	}
	if _, err := CustomerSolanaWalletPolicy(CustomerSolanaWalletPolicyInput{TillTokenAccounts: Allowlist{Values: []string{"tillata"}}, VenuePrograms: []string{solanaSystemProgram}}); !errors.Is(err, ErrSystemProgramListed) {
		t.Fatalf("want ErrSystemProgramListed, got %v", err)
	}
	if _, err := CustomerSolanaWalletPolicy(CustomerSolanaWalletPolicyInput{VenuePrograms: []string{"JUP6"}}); !errors.Is(err, ErrEmptyAllowlist) {
		t.Fatalf("want ErrEmptyAllowlist, got %v", err)
	}
}

// mustJSON marshals a policy or rule to the JSON Privy receives.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestHyperCoreAndCustomerPolicies checks the typed data rules for the HyperCore till and customer wallets.
func TestHyperCoreAndCustomerPolicies(t *testing.T) {
	till, err := TillHyperCorePolicy(TillHyperCorePolicyInput{Name: "hc till", HyperliquidChain: HyperliquidTestnet, Recipients: Allowlist{ConditionSetID: "customers"}})
	if err != nil || len(till.Rules) != 1 || till.Rules[0].Method != MethodEthSignTypedDataV4 {
		t.Fatalf("till: %v %+v", err, till)
	}
	if till.Rules[0].Conditions[0].TypedData.PrimaryType != HyperliquidUsdSend {
		t.Fatalf("till rule reads the wrong struct")
	}
	cust, err := CustomerWalletPolicy(CustomerWalletPolicyInput{Name: "cust", HyperliquidChain: HyperliquidMainnet, TillAddresses: Allowlist{Values: []string{"0xtill"}}})
	if err != nil || len(cust.Rules) != 2+len(hyperliquidCustomerDenied) {
		t.Fatalf("customer: %v %+v", err, cust)
	}
	trade := cust.Rules[1]
	if trade.Action != ActionAllow || trade.Conditions[2].TypedData.PrimaryType != HyperliquidAgent || trade.Conditions[2].Value != "a" {
		t.Fatalf("customer trade rule: %+v", trade)
	}
	if trade.Conditions[0].Value != "1337" || trade.Conditions[1].Value != "0x0000000000000000000000000000000000000000" {
		t.Fatalf("customer trade rule domain: %+v", trade)
	}
	denied := map[string]bool{}
	for _, r := range cust.Rules[2:] {
		if r.Action != ActionDeny {
			t.Fatalf("want deny, got %+v", r)
		}
		denied[r.Conditions[0].TypedData.PrimaryType] = true
	}
	for _, primaryType := range []string{HyperliquidWithdraw, HyperliquidApproveAgent, HyperliquidSendAsset, HyperliquidSendToEvm, HyperliquidSpotSend} {
		if !denied[primaryType] {
			t.Fatalf("customer wallet does not deny %s", primaryType)
		}
	}
	for _, r := range cust.Rules {
		if r.Action == ActionAllow && r.Conditions[0].TypedData != nil && r.Conditions[0].TypedData.PrimaryType == HyperliquidApproveAgent {
			t.Fatalf("customer wallet may approve an agent: %+v", r)
		}
	}
	testnet, err := CustomerWalletPolicy(CustomerWalletPolicyInput{Name: "cust", HyperliquidChain: HyperliquidTestnet, TillAddresses: Allowlist{Values: []string{"0xtill"}}})
	if err != nil || testnet.Rules[1].Conditions[2].Value != "b" {
		t.Fatalf("testnet customer trade rule: %v %+v", err, testnet.Rules[1])
	}
	if _, err := CustomerWalletPolicy(CustomerWalletPolicyInput{HyperliquidChain: "mainnet"}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("want ErrBadRequest, got %v", err)
	}
	for _, r := range append(till.Rules, cust.Rules...) {
		if len(r.Name) > 50 {
			t.Fatalf("rule name too long for Privy: %q", r.Name)
		}
	}
}

// TestRemoveConditionSetItem checks the delete is signed, aimed at the item, and treats a missing item as done.
func TestRemoveConditionSetItem(t *testing.T) {
	key, _, _ := GenerateAuthorizationKey()
	srv, got := fakePrivy(t, 200, `{}`)
	c := newTestClient(t, srv.URL, key)
	if err := c.RemoveConditionSetItem(context.Background(), "set1", "item1"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if got.method != http.MethodDelete || got.path != "/v1/condition_sets/set1/condition_set_items/item1" || got.header.Get("privy-authorization-signature") == "" {
		t.Fatalf("unexpected request: %s %s %v", got.method, got.path, got.header)
	}
	gone, _ := fakePrivy(t, 404, `{"error":"not found"}`)
	if err := newTestClient(t, gone.URL, key).RemoveConditionSetItem(context.Background(), "set1", "item1"); err != nil {
		t.Fatalf("missing item should count as removed: %v", err)
	}
}

// TestFindConditionSetItem checks the lookup filters by value, follows the cursor and reports a missing value as not found.
func TestFindConditionSetItem(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("query") != "0xabc" {
			t.Errorf("query = %q", r.URL.Query().Get("query"))
		}
		if r.URL.Query().Get("cursor") == "" {
			_, _ = w.Write([]byte(`{"data":[{"id":"i0","condition_set_id":"set1","value":"0xabcd","created_at":1}],"next_cursor":"c1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"i1","condition_set_id":"set1","value":"0xabc","created_at":1}],"next_cursor":null}`))
	}))
	t.Cleanup(srv.Close)
	c := newTestClient(t, srv.URL, nil)
	item, err := c.FindConditionSetItem(context.Background(), "set1", "0xabc")
	if err != nil || item.ID != "i1" || calls != 2 {
		t.Fatalf("find: %+v %v after %d calls", item, err, calls)
	}
	empty, _ := fakePrivy(t, 200, `{"data":[],"next_cursor":null}`)
	if _, err := newTestClient(t, empty.URL, nil).FindConditionSetItem(context.Background(), "set1", "0xabc"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing value: %v", err)
	}
}

// TestHyperCoreTillCCTPWithdrawals checks the HyperCore till may send to EVM only along routes that pin domain, recipient and hook data.
func TestHyperCoreTillCCTPWithdrawals(t *testing.T) {
	in := TillHyperCorePolicyInput{
		Name: "hc till", HyperliquidChain: HyperliquidMainnet, Recipients: Allowlist{Values: []string{"0xcust"}},
		CCTPWithdrawals: []HyperCoreCCTPRoute{{Domain: 6, Recipient: "0xbasetill", Data: "0x"}, {Domain: 5, Recipient: "ata1", Data: "0xABCD"}},
	}
	p, err := TillHyperCorePolicy(in)
	if err != nil || len(p.Rules) != 3 {
		t.Fatalf("render: %v %+v", err, p)
	}
	base, sol := ruleValues(p.Rules[1]), ruleValues(p.Rules[2])
	if base["destinationChainId"] != "6" || base["destinationRecipient"] != "0xbasetill" || base["data"] != "0x" ||
		base["hyperliquidChain"] != HyperliquidMainnet || base["token"] != "USDC" {
		t.Fatalf("base withdrawal not pinned: %+v", base)
	}
	if sol["destinationChainId"] != "5" || sol["destinationRecipient"] != "ata1" || sol["data"] != "0xabcd" {
		t.Fatalf("solana withdrawal not pinned: %+v", sol)
	}
	if p.Rules[1].Conditions[0].TypedData.PrimaryType != HyperliquidSendToEvm || p.Rules[1].Method != MethodEthSignTypedDataV4 {
		t.Fatalf("withdrawal rule reads the wrong struct: %+v", p.Rules[1])
	}
	in.CCTPWithdrawals = []HyperCoreCCTPRoute{{Domain: 6, Recipient: "0xbasetill"}}
	if _, err := TillHyperCorePolicy(in); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("want ErrBadRequest for a route without data, got %v", err)
	}
}

// TestBuilderPolicies checks a customer wallet may approve only our builder at one rate, and the builder wallet signs only L1 actions and sends to the till.
func TestBuilderPolicies(t *testing.T) {
	in := CustomerWalletPolicyInput{
		Name: "cust", HyperliquidChain: HyperliquidMainnet, TillAddresses: Allowlist{Values: []string{"0xtill"}},
		Builder: "0xABC0000000000000000000000000000000000001", BuilderMaxFeeRate: "0.1%",
	}
	cust, err := CustomerWalletPolicy(in)
	if err != nil || len(cust.Rules) != 3+len(hyperliquidCustomerDenied) {
		t.Fatalf("customer: %v %+v", err, cust)
	}
	approve := cust.Rules[2]
	if approve.Action != ActionAllow || approve.Conditions[0].TypedData.PrimaryType != HyperliquidApproveBuilderFee {
		t.Fatalf("approve rule: %+v", approve)
	}
	want := map[string]any{"hyperliquidChain": HyperliquidMainnet, "builder": "0xabc0000000000000000000000000000000000001", "maxFeeRate": "0.1%"}
	for _, c := range approve.Conditions {
		if c.Value != want[c.Field] || c.Operator != OperatorEq {
			t.Fatalf("approve condition %s = %v, want %v", c.Field, c.Value, want[c.Field])
		}
	}
	in.BuilderMaxFeeRate = ""
	if _, err := CustomerWalletPolicy(in); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("a builder with no rate: want ErrBadRequest, got %v", err)
	}

	b, err := BuilderHyperCorePolicy(BuilderHyperCorePolicyInput{Name: "builder", HyperliquidChain: HyperliquidTestnet})
	if err != nil || len(b.Rules) != 2+len(hyperliquidCustomerDenied) {
		t.Fatalf("builder: %v %+v", err, b)
	}
	if b.Rules[0].Action != ActionAllow || b.Rules[0].Conditions[2].Value != "b" {
		t.Fatalf("builder L1 rule: %+v", b.Rules[0])
	}
	denied := map[string]bool{}
	for _, r := range b.Rules[1:] {
		if r.Action != ActionDeny {
			t.Fatalf("want deny, got %+v", r)
		}
		denied[r.Conditions[0].TypedData.PrimaryType] = true
	}
	if !denied[HyperliquidApproveBuilderFee] || !denied[HyperliquidWithdraw] {
		t.Fatalf("builder wallet denies %v", denied)
	}
	withTill, err := BuilderHyperCorePolicy(BuilderHyperCorePolicyInput{Name: "builder", HyperliquidChain: HyperliquidMainnet, Recipients: Allowlist{Values: []string{"0xtill"}}})
	if err != nil || len(withTill.Rules) != 3+len(hyperliquidCustomerDenied) || withTill.Rules[1].Conditions[0].TypedData.PrimaryType != HyperliquidUsdSend {
		t.Fatalf("builder with till: %v %+v", err, withTill)
	}
	if _, err := BuilderHyperCorePolicy(BuilderHyperCorePolicyInput{HyperliquidChain: "mainnet"}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("want ErrBadRequest, got %v", err)
	}
	for _, r := range append(cust.Rules, withTill.Rules...) {
		if len(r.Name) > 50 {
			t.Fatalf("rule name too long for Privy: %q", r.Name)
		}
	}
}

// TestCustomerSolanaDenyRules checks the customer Solana wallet policy renders DENY rules for a token Transfer or
// TransferChecked to anything but the till's accounts and for every Burn and CloseAccount, and refuses a till
// allowlist held in a condition set, which a DENY rule cannot exclude.
func TestCustomerSolanaDenyRules(t *testing.T) {
	cust, err := CustomerSolanaWalletPolicy(CustomerSolanaWalletPolicyInput{
		Name: "cust sol", USDCMint: "EPjF", TillTokenAccounts: Allowlist{Values: []string{"tillata1", "tillata2"}}, VenuePrograms: []string{"JUP6"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var denied []string
	for _, r := range cust.Rules {
		if r.Action == ActionDeny {
			denied = append(denied, mustJSON(t, r))
		}
	}
	want := []string{
		`{"name":"Deny token Transfer outside our Solana till","method":"signTransaction","conditions":[` +
			`{"field_source":"solana_token_program_instruction","field":"instructionName","operator":"eq","value":"Transfer"},` +
			`{"field_source":"solana_token_program_instruction","field":"Transfer.destination","operator":"neq","value":"tillata1"},` +
			`{"field_source":"solana_token_program_instruction","field":"Transfer.destination","operator":"neq","value":"tillata2"}],"action":"DENY"}`,
		`{"name":"Deny token TransferChecked outside our Solana till","method":"signTransaction","conditions":[` +
			`{"field_source":"solana_token_program_instruction","field":"instructionName","operator":"eq","value":"TransferChecked"},` +
			`{"field_source":"solana_token_program_instruction","field":"TransferChecked.destination","operator":"neq","value":"tillata1"},` +
			`{"field_source":"solana_token_program_instruction","field":"TransferChecked.destination","operator":"neq","value":"tillata2"}],"action":"DENY"}`,
		`{"name":"Deny token Burn","method":"signTransaction","conditions":[` +
			`{"field_source":"solana_token_program_instruction","field":"instructionName","operator":"eq","value":"Burn"}],"action":"DENY"}`,
		`{"name":"Deny token CloseAccount","method":"signTransaction","conditions":[` +
			`{"field_source":"solana_token_program_instruction","field":"instructionName","operator":"eq","value":"CloseAccount"}],"action":"DENY"}`,
	}
	if strings.Join(denied, "\n") != strings.Join(want, "\n") {
		t.Fatalf("deny rules:\n%s\nwant:\n%s", strings.Join(denied, "\n"), strings.Join(want, "\n"))
	}
	if _, err := CustomerSolanaWalletPolicy(CustomerSolanaWalletPolicyInput{
		USDCMint: "EPjF", TillTokenAccounts: Allowlist{ConditionSetID: "set-1"}, VenuePrograms: []string{"JUP6"},
	}); !errors.Is(err, ErrDenyNeedsValues) {
		t.Fatalf("want ErrDenyNeedsValues, got %v", err)
	}
}
