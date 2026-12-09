// Tests deposit addresses, customer onboarding and the internal account lookup as uf_app on Postgres 18 with fakes:
// repeats, crashes and replayed Privy answers never make a second wallet, refusals stop further calls, five replicas
// end with one wallet, one account per venue and one outside call each, the SOL float only tops up to the configured
// amount, and the lookup matches EVM addresses ignoring case and Solana exactly, for routing and vendoring alone.

package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	kitkey "github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	sol "github.com/gagliardetto/solana-go"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/dialect/pgdialect"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/apikey"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/config"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/providercall"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/privy"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// system is the audit actor the service-level tests act as.
var system = audit.Actor{Type: audit.ActorSystem}

// fakePrivy keeps wallets by external id and can fail the next create in a chosen way.
type fakePrivy struct {
	mu       sync.Mutex
	byExt    map[string]privy.Wallet
	creates  int
	keys     []string
	failNext error
	lostNext bool
	policies map[string][]string
}

// newFakePrivy returns an empty fake Privy.
func newFakePrivy() *fakePrivy {
	return &fakePrivy{byExt: map[string]privy.Wallet{}, policies: map[string][]string{}}
}

// CreateWallet makes a wallet for a new external id, failing or losing the answer when told to.
func (f *fakePrivy) CreateWallet(_ context.Context, key string, req privy.CreateWalletRequest) (*privy.Wallet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = append(f.keys, key)
	if err := f.failNext; err != nil {
		f.failNext = nil
		return nil, err
	}
	w, ok := f.byExt[req.ExternalID]
	if !ok {
		f.creates++
		w = privy.Wallet{ID: fmt.Sprintf("wallet-%d", f.creates), ChainType: req.ChainType, ExternalID: req.ExternalID, Address: fakeAddress(req.ChainType, f.creates)}
		f.byExt[req.ExternalID] = w
		f.policies[req.ExternalID] = req.PolicyIDs
	}
	if f.lostNext {
		f.lostNext = false
		return nil, errors.New("connection reset")
	}
	return &w, nil
}

// FindWalletByExternalID returns the wallet with that external id or Privy's not found error.
func (f *fakePrivy) FindWalletByExternalID(_ context.Context, _ privy.ChainType, externalID string) (*privy.Wallet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w, ok := f.byExt[externalID]
	if !ok {
		return nil, privy.ErrNotFound
	}
	return &w, nil
}

// fakeAddress returns a mixed-case EVM address or a real Solana public key for wallet number n.
func fakeAddress(t privy.ChainType, n int) string {
	if t == privy.ChainSolana {
		var key [32]byte
		key[0], key[31] = 7, byte(n)
		return sol.PublicKeyFromBytes(key[:]).String()
	}
	return fmt.Sprintf("0xABCDEF%034d", n)
}

// fakeAllow counts allowlist additions by address.
type fakeAllow struct {
	mu    sync.Mutex
	calls map[string]int
}

// AllowRecipient records one allowlist addition.
func (f *fakeAllow) AllowRecipient(_ context.Context, _, address string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[address]++
	return nil
}

// fixture holds one test database, its fakes and the service under test.
type fixture struct {
	d           testdb.DB
	app         model.App
	privy       *fakePrivy
	allow       *fakeAllow
	solanaAllow *fakeAllow
	svc         *Service
}

// newFixture seeds chains and an app and builds the service as the uf_app role.
func newFixture(t *testing.T) fixture {
	t.Helper()
	d := testdb.New(t)
	testdb.Seed(t, d.Admin)
	f := fixture{
		d: d, app: testdb.App(t, d.Admin), privy: newFakePrivy(),
		allow: &fakeAllow{calls: map[string]int{}}, solanaAllow: &fakeAllow{calls: map[string]int{}},
	}
	f.svc = f.replica()
	t.Cleanup(func() { testdb.LedgerBalanced(t, d) })
	return f
}

// replica builds another service over the fixture's database and fakes, as a second replica would.
func (f fixture) replica() *Service {
	return NewService(f.d.App.DB, f.privy, f.allow, Options{
		CustomerWalletPolicyID:       "policy-customer",
		CustomerSolanaWalletPolicyID: "policy-customer-solana",
		DepositChains:                []string{testdb.ChainBase, testdb.ChainSolana},
	}).WithSolanaTill(f.solanaAllow)
}

// TestDepositAddressesMadeOnce checks one address per chain is made once and EVM addresses are stored lowercase.
func TestDepositAddressesMadeOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	first, err := f.svc.CreateDepositAddresses(ctx, f.app.AppID, system)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.Equal(t, strings.ToLower(first[0].Address), first[0].Address)
	_, err = sol.PublicKeyFromBase58(first[1].Address)
	require.NoError(t, err)
	again, err := f.svc.CreateDepositAddresses(ctx, f.app.AppID, system)
	require.NoError(t, err)
	require.Equal(t, first[0].ID, again[0].ID)
	require.Equal(t, 2, f.privy.creates)
	_, err = f.svc.DepositAddress(ctx, f.app.AppID, testdb.ChainHyperCore, system)
	require.ErrorIs(t, err, ErrChainNotAllowed)
}

// TestLostAnswerDoesNotMakeSecondWallet checks a wallet made at Privy whose answer was lost is found, not made again.
func TestLostAnswerDoesNotMakeSecondWallet(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.privy.lostNext = true
	_, err := f.svc.DepositAddress(ctx, f.app.AppID, testdb.ChainBase, system)
	require.Error(t, err)
	row, err := f.svc.DepositAddress(ctx, f.app.AppID, testdb.ChainBase, system)
	require.NoError(t, err)
	require.Equal(t, "wallet-1", row.PrivyWalletID)
	require.Equal(t, 1, f.privy.creates)
}

// TestReplayedServerErrorRetriesWithNewKey checks a Privy 5xx is retried with a fresh key and still makes one wallet.
func TestReplayedServerErrorRetriesWithNewKey(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.privy.failNext = &privy.APIError{StatusCode: http.StatusBadGateway}
	_, err := f.svc.DepositAddress(ctx, f.app.AppID, testdb.ChainBase, system)
	require.Error(t, err)
	_, err = f.svc.DepositAddress(ctx, f.app.AppID, testdb.ChainBase, system)
	require.NoError(t, err)
	require.Len(t, f.privy.keys, 2)
	require.NotEqual(t, f.privy.keys[0], f.privy.keys[1])
	require.Equal(t, 1, f.privy.creates)
}

// TestRefusalStopsFurtherCalls checks a Privy refusal is recorded and not sent again.
func TestRefusalStopsFurtherCalls(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.privy.failNext = &privy.APIError{StatusCode: http.StatusBadRequest}
	_, err := f.svc.DepositAddress(ctx, f.app.AppID, testdb.ChainBase, system)
	require.ErrorIs(t, err, ErrProviderRefused)
	_, err = f.svc.DepositAddress(ctx, f.app.AppID, testdb.ChainBase, system)
	require.ErrorIs(t, err, ErrProviderRefused)
	require.Len(t, f.privy.keys, 1)
	var status string
	require.NoError(t, f.d.Admin.NewSelect().Table("provider_call").Column("status").Where("app_id = ?", f.app.AppID).Scan(ctx, &status))
	require.Equal(t, providercall.StatusFailed, status)
}

// TestCustomerReadyOnce checks onboarding makes the wallet, account and allowlist entry once each, with no agent key.
func TestCustomerReadyOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	customer := testdb.Customer(t, f.d.Admin, f.app)
	ready, err := f.svc.EnsureCustomerReady(ctx, f.app.AppID, customer.ID)
	require.NoError(t, err)
	require.Equal(t, strings.ToLower(ready.Wallet.Address), ready.Wallet.Address)
	require.Equal(t, ready.Wallet.Address, ready.VenueAccount.AccountAddress)
	require.Equal(t, VenueHyperliquid, ready.VenueAccount.Venue)
	require.Nil(t, ready.VenueAccount.AgentKeyRef)
	again, err := f.svc.EnsureCustomerReady(ctx, f.app.AppID, customer.ID)
	require.NoError(t, err)
	require.Equal(t, ready.Wallet.ID, again.Wallet.ID)
	require.Equal(t, 1, f.privy.creates)
	require.Equal(t, 1, f.allow.calls[ready.Wallet.Address])
}

// TestCustomerReadyInParallel checks parallel onboarding of one customer ends with one wallet and one account.
func TestCustomerReadyInParallel(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	customer := testdb.Customer(t, f.d.Admin, f.app)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { _, _ = f.svc.EnsureCustomerReady(ctx, f.app.AppID, customer.ID) })
	}
	wg.Wait()
	_, err := f.svc.EnsureCustomerReady(ctx, f.app.AppID, customer.ID)
	require.NoError(t, err)
	wallets, err := f.d.Admin.NewSelect().Model((*model.CustomerWallet)(nil)).Where("customer_id = ?", customer.ID).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, wallets)
	venues, err := f.d.Admin.NewSelect().Model((*model.VenueAccount)(nil)).Where("customer_id = ?", customer.ID).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, venues)
	require.Equal(t, 1, f.privy.creates)
}

// TestReplicasProvisionOnce runs deposit addresses and customer onboarding from five separate replicas at once and
// proves Privy and the till allowlist are each called once per thing made.
func TestReplicasProvisionOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	customer := testdb.Customer(t, f.d.Admin, f.app)
	errs := make(chan error, 10)
	var wg sync.WaitGroup
	for range 5 {
		replica := f.replica()
		wg.Go(func() {
			_, err := replica.CreateDepositAddresses(ctx, f.app.AppID, system)
			errs <- err
		})
		wg.Go(func() {
			_, err := replica.EnsureCustomerReady(ctx, f.app.AppID, customer.ID)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Len(t, f.privy.keys, 3)
	require.Equal(t, 3, f.privy.creates)
	require.Len(t, f.allow.calls, 1)
	for _, n := range f.allow.calls {
		require.Equal(t, 1, n)
	}
	deposits, err := f.d.Admin.NewSelect().Model((*model.BusinessDepositAddress)(nil)).Where("app_id = ?", f.app.AppID).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, deposits)
}

// TestFrozenCustomerIsRefused checks a frozen customer gets no wallet.
func TestFrozenCustomerIsRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	customer := testdb.Customer(t, f.d.Admin, f.app)
	_, err := f.d.Admin.ExecContext(ctx, "update customer set status = 'frozen', frozen_at = now() where app_id = ? and id = ?", f.app.AppID, customer.ID)
	require.NoError(t, err)
	_, err = f.svc.EnsureCustomerReady(ctx, f.app.AppID, customer.ID)
	require.ErrorIs(t, err, ErrCustomerNotActive)
	require.Equal(t, 0, f.privy.creates)
}

// TestDepositAddressEndpoint checks GET lists without writing, POST makes and audits once with a live key, scopes are enforced and a test key may only read.
func TestDepositAddressEndpoint(t *testing.T) {
	f := newFixture(t)
	gin.SetMode(gin.TestMode)
	deps := httpapi.Deps{DB: f.d.App, Log: zap.NewNop(), Errors: httpapi.NewErrorMapper()}
	key := kitkey.Row{AppID: f.app.AppID, ID: uuid.New(), KeyID: "uf_sk_live_abcdefghijklmnop", Scopes: []string{kitkey.ScopeTreasuryRead, kitkey.ScopeTreasuryWrite}}
	caller := func(*gin.Context) (Caller, error) {
		return Caller{AppID: f.app.AppID, Actor: audit.Actor{Type: audit.ActorAPIKey, ID: key.ID.String()}}, nil
	}
	serve := func(method string, k kitkey.Row) *httptest.ResponseRecorder {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Request = c.Request.WithContext(apikey.WithCaller(c.Request.Context(), apikey.KeyCaller{Key: k}))
		})
		Module(f.svc, caller, nil)(deps, httpapi.Routes{API: r.Group("/v1"), Admin: r.Group("/admin/v1"), Internal: r.Group("/internal/v1")})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/v1/treasury/deposit-addresses", nil))
		return w
	}
	list := func(w *httptest.ResponseRecorder) DepositAddressList {
		var out DepositAddressList
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	w := serve(http.MethodGet, key)
	require.Equal(t, http.StatusOK, w.Code)
	require.Empty(t, list(w).Items)
	require.Equal(t, 0, f.privy.creates)
	testKey := key
	testKey.KeyID = "uf_sk_test_abcdefghijklmnop"
	w = serve(http.MethodPost, testKey)
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Contains(t, w.Body.String(), kitkey.CodeTestKeyReadOnly)
	require.Equal(t, 0, f.privy.creates, "the refused test key made no address")
	require.Equal(t, http.StatusOK, serve(http.MethodGet, testKey).Code)
	for range 2 {
		w = serve(http.MethodPost, key)
		require.Equal(t, http.StatusOK, w.Code)
		require.Len(t, list(w).Items, 2)
	}
	require.Equal(t, 2, f.privy.creates)
	audits, err := f.d.Admin.NewSelect().Table("audit_event").Where("action = ?", actionDepositCreated).Count(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 2, audits)
	require.Len(t, list(serve(http.MethodGet, key)).Items, 2)
	readOnly := key
	readOnly.Scopes = []string{kitkey.ScopeTreasuryRead}
	require.Equal(t, http.StatusForbidden, serve(http.MethodPost, readOnly).Code)
	var e httperror.Response
	require.NoError(t, json.Unmarshal(serve(http.MethodGet, kitkey.Row{}).Body.Bytes(), &e))
}

// fakeSets records condition set items and can answer with a chosen error.
type fakeSets struct {
	items []privy.ConditionSetItemInput
	err   error
}

// AddConditionSetItems records the items and returns the configured error.
func (f *fakeSets) AddConditionSetItems(_ context.Context, _ string, items []privy.ConditionSetItemInput) ([]privy.ConditionSetItem, error) {
	f.items = append(f.items, items...)
	return nil, f.err
}

// TestPrivyTillAllowlist checks EVM addresses are lowercased and Solana accounts kept as they are, a value Privy already holds counts as done, and a missing set refuses.
func TestPrivyTillAllowlist(t *testing.T) {
	ctx := context.Background()
	sets := &fakeSets{}
	allow := NewPrivyTillAllowlist(sets, "cs_1")
	require.NoError(t, allow.AllowRecipient(ctx, "k1", "0xAbCd000000000000000000000000000000000001"))
	require.Equal(t, "0xabcd000000000000000000000000000000000001", sets.items[0].Value)
	sets.err = &privy.APIError{StatusCode: http.StatusConflict}
	require.NoError(t, allow.AllowRecipient(ctx, "k1", "0xabcd000000000000000000000000000000000001"))
	sets.err = &privy.APIError{StatusCode: http.StatusBadRequest}
	require.Error(t, allow.AllowRecipient(ctx, "k2", "0xabcd000000000000000000000000000000000002"))
	unset := NewPrivyTillAllowlist(sets, "").AllowRecipient(ctx, "k3", "0x01")
	require.ErrorIs(t, unset, errNoConditionSet)
	answer := httpapi.NewErrorMapper().Map(unset)
	require.Equal(t, http.StatusServiceUnavailable, answer.Status)
	require.Equal(t, httpapi.CodeNotConfigured, answer.Code)
	require.True(t, answer.Public)
	sets.err = nil
	ata := "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	require.NoError(t, NewPrivySolanaTillAllowlist(sets, "cs_sol").AllowRecipient(ctx, "k4", ata))
	require.Equal(t, ata, sets.items[len(sets.items)-1].Value)
}

// usdcATA returns the owner's USDC token account on the seeded Solana chain.
func (f fixture) usdcATA(t *testing.T, owner string) string {
	t.Helper()
	var mint string
	require.NoError(t, f.d.Admin.NewSelect().Table("asset").Column("contract_address").
		Where("chain_id = ?", testdb.ChainSolana).Where("unit = 'USDC'").Scan(context.Background(), &mint))
	ata, err := solana.FindATA(owner, mint, sol.TokenProgramID.String())
	require.NoError(t, err)
	return ata
}

// TestCustomerSolanaReadyOnce checks the first Solana funding makes one Solana wallet, an account on every Solana venue
// and one Solana till allowlist entry for its USDC token account, and that later fundings for any venue make nothing new.
func TestCustomerSolanaReadyOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	customer := testdb.Customer(t, f.d.Admin, f.app)
	address, err := f.svc.EnsureCustomerSolana(ctx, f.app.AppID, customer.ID, VenueJupiter)
	require.NoError(t, err)
	_, err = sol.PublicKeyFromBase58(address)
	require.NoError(t, err)
	for _, venue := range SolanaVenues {
		again, err := f.svc.EnsureCustomerSolana(ctx, f.app.AppID, customer.ID, venue)
		require.NoError(t, err)
		require.Equal(t, address, again)
	}
	ready, err := f.svc.EnsureCustomerVenue(ctx, f.app.AppID, customer.ID, VenuePhoenix)
	require.NoError(t, err)
	require.Equal(t, VenuePhoenix, ready.VenueAccount.Venue)
	require.Equal(t, address, ready.VenueAccount.AccountAddress)
	require.Equal(t, familySolana, ready.Wallet.ChainFamily)
	require.Equal(t, 1, f.privy.creates)
	require.Equal(t, []string{"policy-customer-solana"}, f.privy.policies["cus_sol_"+customer.ID.String()])
	require.Equal(t, map[string]int{f.usdcATA(t, address): 1}, f.solanaAllow.calls)
	require.Empty(t, f.allow.calls)
	var accounts []model.VenueAccount
	require.NoError(t, f.d.Admin.NewSelect().Model(&accounts).Where("customer_id = ?", customer.ID).Order("venue").Scan(ctx))
	require.Len(t, accounts, len(SolanaVenues))
	for i, venue := range []string{VenueJupiter, VenueJupiterPM, VenuePhoenix, VenueWorld} {
		require.Equal(t, venue, accounts[i].Venue)
		require.Equal(t, address, accounts[i].AccountAddress)
	}
	calls, err := f.d.Admin.NewSelect().Table("provider_call").Where("app_id = ?", f.app.AppID).Where("status = ?", providercall.StatusSucceeded).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, calls)
}

// TestCustomerVenueKeepsHyperliquid checks Hyperliquid funding through EnsureCustomerVenue is unchanged and lives beside the Solana wallet.
func TestCustomerVenueKeepsHyperliquid(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	customer := testdb.Customer(t, f.d.Admin, f.app)
	hl, err := f.svc.EnsureCustomerVenue(ctx, f.app.AppID, customer.ID, VenueHyperliquid)
	require.NoError(t, err)
	require.Equal(t, familyEVM, hl.Wallet.ChainFamily)
	require.Equal(t, VenueHyperliquid, hl.VenueAccount.Venue)
	require.Empty(t, f.solanaAllow.calls)
	address, err := f.svc.EnsureCustomerSolana(ctx, f.app.AppID, customer.ID, VenueWorld)
	require.NoError(t, err)
	require.NotEqual(t, hl.Wallet.Address, address)
	again, err := f.svc.EnsureCustomerReady(ctx, f.app.AppID, customer.ID)
	require.NoError(t, err)
	require.Equal(t, hl.Wallet.ID, again.Wallet.ID)
	require.Equal(t, 2, f.privy.creates)
	require.Equal(t, 1, f.allow.calls[hl.Wallet.Address])
	_, err = f.svc.EnsureCustomerVenue(ctx, f.app.AppID, customer.ID, "nasdaq")
	require.ErrorIs(t, err, ErrUnknownVenue)
	_, err = f.svc.EnsureCustomerSolana(ctx, f.app.AppID, customer.ID, VenueHyperliquid)
	require.ErrorIs(t, err, ErrUnknownVenue)
}

// TestCustomerSolanaReplicasProvisionOnce runs Solana onboarding for every venue from five replicas at once and proves
// one wallet, one account per venue, one Privy create and one allowlist addition.
func TestCustomerSolanaReplicasProvisionOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	customer := testdb.Customer(t, f.d.Admin, f.app)
	errs := make(chan error, 5*len(SolanaVenues))
	var wg sync.WaitGroup
	for range 5 {
		replica := f.replica()
		for _, venue := range SolanaVenues {
			wg.Go(func() {
				_, err := replica.EnsureCustomerSolana(ctx, f.app.AppID, customer.ID, venue)
				errs <- err
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, 1, f.privy.creates)
	require.Len(t, f.privy.keys, 1)
	require.Len(t, f.solanaAllow.calls, 1)
	for _, n := range f.solanaAllow.calls {
		require.Equal(t, 1, n)
	}
	wallets, err := f.d.Admin.NewSelect().Model((*model.CustomerWallet)(nil)).Where("customer_id = ?", customer.ID).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, wallets)
	venues, err := f.d.Admin.NewSelect().Model((*model.VenueAccount)(nil)).Where("customer_id = ?", customer.ID).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, len(SolanaVenues), venues)
}

// TestCustomerSolanaRefusals checks a frozen customer gets no Solana wallet and a missing Solana till allowlist stops funding.
func TestCustomerSolanaRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	frozen := testdb.Customer(t, f.d.Admin, f.app)
	_, err := f.d.Admin.ExecContext(ctx, "update customer set status = 'frozen', frozen_at = now() where app_id = ? and id = ?", f.app.AppID, frozen.ID)
	require.NoError(t, err)
	_, err = f.svc.EnsureCustomerSolana(ctx, f.app.AppID, frozen.ID, VenueJupiter)
	require.ErrorIs(t, err, ErrCustomerNotActive)
	require.Equal(t, 0, f.privy.creates)
	customer := testdb.Customer(t, f.d.Admin, f.app)
	_, err = f.svc.WithSolanaTill(nil).EnsureCustomerSolana(ctx, f.app.AppID, customer.ID, VenueJupiter)
	require.ErrorIs(t, err, errNoConditionSet)
	_, err = f.svc.WithSolanaTill(NewPrivySolanaTillAllowlist(&fakeSets{}, "")).EnsureCustomerSolana(ctx, f.app.AppID, customer.ID, VenueJupiter)
	require.ErrorIs(t, err, errNoConditionSet)
}

// TestSOLFloatTopUp checks the float is sent up to the configured amount and never above it.
func TestSOLFloatTopUp(t *testing.T) {
	for _, c := range []struct{ current, want uint64 }{
		{0, DefaultSOLFloatLamports},
		{4_000_000, 6_000_000},
		{DefaultSOLFloatLamports, 0},
		{DefaultSOLFloatLamports + 1, 0},
	} {
		require.Equal(t, c.want, SOLFloatTopUp(c.current, DefaultSOLFloatLamports), "current %d", c.current)
	}
}

// TestAccountOwnerLookup checks routing and vendoring learn whose customer wallet an address is, EVM ignoring case and
// Solana exactly, that another business's wallet, unknown businesses and non-addresses answer account_not_found, and
// that any other service or a caller without a token is refused.
func TestAccountOwnerLookup(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	customer := testdb.Customer(t, f.d.Admin, f.app)
	ready, err := f.svc.EnsureCustomerReady(ctx, f.app.AppID, customer.ID)
	require.NoError(t, err)
	solAddress, err := f.svc.EnsureCustomerSolana(ctx, f.app.AppID, customer.ID, VenueJupiter)
	require.NoError(t, err)
	other := testdb.App(t, f.d.Admin)
	otherReady, err := f.svc.EnsureCustomerReady(ctx, other.AppID, testdb.Customer(t, f.d.Admin, other).ID)
	require.NoError(t, err)

	signers, verifier := testdb.ServiceSigners(t, "ultrafinance-vendoring-service", "ultrafinance-routing-service", "ultrafinance-other-service")
	vendoring, routing, stranger := signers[0], signers[1], signers[2]
	gin.SetMode(gin.TestMode)
	deps := httpapi.Deps{DB: f.d.App, Log: zap.NewNop(), Errors: httpapi.NewErrorMapper(), Cfg: config.Config{
		Vendoring: config.Vendoring{Issuer: "ultrafinance-vendoring-service"},
		Routing:   config.Routing{Issuer: "ultrafinance-routing-service"},
	}}
	r := gin.New()
	internal := r.Group("/internal/v1", auth.RequireServiceJWT(verifier, "wallet", httpapi.ScopeInternalRead))
	Module(f.svc, nil, nil)(deps, httpapi.Routes{API: r.Group("/v1"), Admin: r.Group("/admin/v1"), Internal: internal})
	lookup := func(from *auth.Signer, appID int, address string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/internal/v1/apps/%d/accounts/%s", appID, address), nil)
		if from != nil {
			token, err := from.ServiceTokenWithScopes("wallet", httpapi.ScopeInternalRead)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	found := func(w *httptest.ResponseRecorder, address string) {
		t.Helper()
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.JSONEq(t, fmt.Sprintf(`{"customer_id":%q,"address":%q,"tier":0,"country":null,"trading":{"spot_enabled":true,"perps_enabled":true,
			"max_leverage":null,"leverage_caps":{},"blocked":"","venue_pins":{}}}`, customer.ID, address), w.Body.String())
	}
	missing := func(w *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
		var e httperror.Response
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &e))
		require.Equal(t, CodeAccountNotFound, e.Error.Code)
	}

	evm := ready.Wallet.Address
	found(lookup(routing, f.app.AppID, evm), evm)
	found(lookup(routing, f.app.AppID, "0x"+strings.ToUpper(evm[2:])), evm)
	found(lookup(routing, f.app.AppID, "0X"+evm[2:]), evm)
	found(lookup(routing, f.app.AppID, solAddress), solAddress)
	found(lookup(vendoring, f.app.AppID, solAddress), solAddress)
	missing(lookup(routing, f.app.AppID, strings.ToLower(solAddress)))
	missing(lookup(routing, f.app.AppID, otherReady.Wallet.Address))
	missing(lookup(routing, other.AppID, evm))
	missing(lookup(routing, 999999999, evm))
	missing(lookup(routing, f.app.AppID, sol.NewWallet().PublicKey().String()))
	missing(lookup(routing, f.app.AppID, evm[2:]))
	missing(lookup(routing, f.app.AppID, "nope"))
	require.Equal(t, http.StatusForbidden, lookup(stranger, f.app.AppID, evm).Code)
	require.Equal(t, http.StatusUnauthorized, lookup(nil, f.app.AppID, evm).Code)
}

// TestAccountLookupTradingRules checks the account lookup answers the customer's tier, country, tier switches, leverage caps, country block and venue pins.
func TestAccountLookupTradingRules(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	customer := testdb.Customer(t, f.d.Admin, f.app)
	ready, err := f.svc.EnsureCustomerReady(ctx, f.app.AppID, customer.ID)
	require.NoError(t, err)
	user := testdb.ConsoleUser(t, f.d.Admin)
	facts := func() AccountOwnerView {
		t.Helper()
		view, err := f.svc.Account(ctx, f.app.AppID, ready.Wallet.Address)
		require.NoError(t, err)
		require.Equal(t, customer.ID, view.CustomerID)
		require.Equal(t, ready.Wallet.Address, view.Address)
		return view
	}
	place := func(tier int, country any) {
		t.Helper()
		_, err := f.d.Admin.ExecContext(ctx, "update customer set tier = ?, country = ? where id = ?", tier, country, customer.ID)
		require.NoError(t, err)
	}
	saveTier := func(version int, spot, perps bool, leverage any) {
		t.Helper()
		_, err := f.d.Admin.ExecContext(ctx, `insert into tier_limit (app_id, tier, version, name, max_leverage, spot_enabled, perps_enabled, changed_by)
			values (?, 2, ?, 'tier', ?, ?, ?, ?)`, f.app.AppID, version, leverage, spot, perps, user.ID)
		require.NoError(t, err)
	}
	twenty, five := "20", "5"

	require.Equal(t, AccountOwnerView{
		CustomerID: customer.ID, Address: ready.Wallet.Address,
		Trading: TradingView{SpotEnabled: true, PerpsEnabled: true, LeverageCaps: map[string]string{}, VenuePins: map[string]string{}},
	}, facts(), "no policy and no tier row: everything allowed")

	place(2, "US")
	saveTier(1, true, false, 5)
	got := facts()
	require.Equal(t, 2, got.Tier)
	require.Equal(t, "US", *got.Country)
	require.True(t, got.Trading.SpotEnabled)
	require.False(t, got.Trading.PerpsEnabled, "the tier switches perps off")
	require.Equal(t, &five, got.Trading.MaxLeverage, "the tier's cap alone")
	require.Empty(t, got.Trading.Blocked, "no policy blocks nobody")

	testdb.TradingPolicy(t, f.d.Admin, f.app.AppID, map[string]any{
		"max_leverage": 20, "max_leverage_crypto": 50, "max_leverage_stocks": 10,
		"blocked_countries": pgdialect.Array([]string{"IR"}), "blocked_perps_countries": pgdialect.Array([]string{"US"}),
		"pinned_perps_venue": "phoenix",
	})
	got = facts()
	require.Equal(t, &five, got.Trading.MaxLeverage, "the tier's 5 is lower than the policy's 20")
	require.Equal(t, map[string]string{"crypto": "50", "stocks": "10"}, got.Trading.LeverageCaps, "only the caps that are set")
	require.Equal(t, "perps", got.Trading.Blocked)
	require.Equal(t, map[string]string{"perps": "phoenix"}, got.Trading.VenuePins, "only the pins that are set")

	saveTier(2, false, true, 30)
	place(2, "IR")
	got = facts()
	require.False(t, got.Trading.SpotEnabled, "the tier's newest version applies")
	require.True(t, got.Trading.PerpsEnabled)
	require.Equal(t, &twenty, got.Trading.MaxLeverage, "the policy's 20 is lower than the tier's 30")
	require.Equal(t, "all", got.Trading.Blocked)

	place(3, "NG")
	got = facts()
	require.Equal(t, 3, got.Tier)
	require.True(t, got.Trading.SpotEnabled && got.Trading.PerpsEnabled, "a tier with no row allows both products")
	require.Equal(t, &twenty, got.Trading.MaxLeverage, "the policy's cap alone")
	require.Empty(t, got.Trading.Blocked)
	place(3, nil)
	require.Nil(t, facts().Country)
	require.Empty(t, facts().Trading.Blocked, "an unknown country is never blocked")

	testdb.TradingPolicy(t, f.d.Admin, f.app.AppID, map[string]any{"pinned_spot_venue": "jupiter"})
	got = facts()
	require.Nil(t, got.Trading.MaxLeverage)
	require.Empty(t, got.Trading.LeverageCaps)
	require.Equal(t, map[string]string{"spot": "jupiter"}, got.Trading.VenuePins)
	body, err := json.Marshal(got)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"customer_id":%q,"address":%q,"tier":3,"country":null,"trading":{"spot_enabled":true,"perps_enabled":true,
		"max_leverage":null,"leverage_caps":{},"blocked":"","venue_pins":{"spot":"jupiter"}}}`, customer.ID, ready.Wallet.Address), string(body))

	_, err = f.svc.Account(ctx, f.app.AppID, "0x00000000000000000000000000000000000000ff")
	require.ErrorIs(t, err, store.ErrNotFound)
}

// TestCustomerWalletsLookup checks vendoring lists the active wallets of the customers it names, nothing of another business or a customer without wallets, and that bad ids, routing, other services and missing tokens are refused.
func TestCustomerWalletsLookup(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	customer := testdb.Customer(t, f.d.Admin, f.app)
	ready, err := f.svc.EnsureCustomerReady(ctx, f.app.AppID, customer.ID)
	require.NoError(t, err)
	solAddress, err := f.svc.EnsureCustomerSolana(ctx, f.app.AppID, customer.ID, VenueJupiter)
	require.NoError(t, err)
	bare := testdb.Customer(t, f.d.Admin, f.app)
	other := testdb.App(t, f.d.Admin)
	otherCustomer := testdb.Customer(t, f.d.Admin, other)
	_, err = f.svc.EnsureCustomerReady(ctx, other.AppID, otherCustomer.ID)
	require.NoError(t, err)

	signers, verifier := testdb.ServiceSigners(t, "ultrafinance-vendoring-service", "ultrafinance-routing-service")
	vendoring, routing := signers[0], signers[1]
	gin.SetMode(gin.TestMode)
	deps := httpapi.Deps{DB: f.d.App, Log: zap.NewNop(), Errors: httpapi.NewErrorMapper(), Cfg: config.Config{
		Vendoring: config.Vendoring{Issuer: "ultrafinance-vendoring-service"},
		Routing:   config.Routing{Issuer: "ultrafinance-routing-service"},
	}}
	r := gin.New()
	internal := r.Group("/internal/v1", auth.RequireServiceJWT(verifier, "wallet", httpapi.ScopeInternalRead))
	Module(f.svc, nil, nil)(deps, httpapi.Routes{API: r.Group("/v1"), Admin: r.Group("/admin/v1"), Internal: internal})
	lookup := func(from *auth.Signer, appID int, ids ...string) *httptest.ResponseRecorder {
		query := url.Values{"customer_id": ids}
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/internal/v1/apps/%d/customer-wallets?%s", appID, query.Encode()), nil)
		if from != nil {
			token, err := from.ServiceTokenWithScopes("wallet", httpapi.ScopeInternalRead)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	w := lookup(vendoring, f.app.AppID, customer.ID.String(), bare.ID.String(), otherCustomer.ID.String())
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var out CustomerWalletList
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.Equal(t, []CustomerWalletView{
		{CustomerID: customer.ID, ChainFamily: familyEVM, Address: ready.Wallet.Address},
		{CustomerID: customer.ID, ChainFamily: familySolana, Address: solAddress},
	}, out.Items)
	w = lookup(vendoring, f.app.AppID, bare.ID.String())
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{"items":[]}`, w.Body.String())
	require.Equal(t, http.StatusBadRequest, lookup(vendoring, f.app.AppID).Code)
	require.Equal(t, http.StatusBadRequest, lookup(vendoring, f.app.AppID, "nope").Code)
	tooMany := make([]string, httpapi.MaxLimit+1)
	for i := range tooMany {
		tooMany[i] = uuid.NewString()
	}
	require.Equal(t, http.StatusBadRequest, lookup(vendoring, f.app.AppID, tooMany...).Code)
	require.Equal(t, http.StatusNotFound, lookup(vendoring, 999999999, customer.ID.String()).Code)
	require.Equal(t, http.StatusForbidden, lookup(routing, f.app.AppID, customer.ID.String()).Code)
	require.Equal(t, http.StatusUnauthorized, lookup(nil, f.app.AppID, customer.ID.String()).Code)
}
