// Runs walletsmoke against a fake wallet service built with httptest: a full passing run, the mainnet and
// unknown-network refusals, the 24 hour destination wait, a failed movement and the flag checks.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeService answers the routes walletsmoke calls and records the writes.
type fakeService struct {
	mu             sync.Mutex
	network        string
	movementStatus string
	destActiveFrom time.Time
	treasury       string
	movementPolls  int
	writes         []string
}

// handler serves the fake routes.
func (f *fakeService) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(v))
	}
	staff := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer staff-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	business := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer api-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Method == http.MethodPost {
				f.mu.Lock()
				f.writes = append(f.writes, r.Header.Get("Idempotency-Key"))
				f.mu.Unlock()
			}
			next(w, r)
		}
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]string{"status": "ok", "network": f.network})
	})
	mux.HandleFunc("GET /admin/v1/platform/wallets", staff(func(w http.ResponseWriter, r *http.Request) {
		var items []walletView
		chains := tillChains
		if r.URL.Query().Get("role") == "reserve" {
			chains = reserveChains
		}
		for _, c := range chains {
			items = append(items, walletView{ID: r.URL.Query().Get("role") + "-" + c, Role: r.URL.Query().Get("role"), ChainID: c, Label: c, Status: "active"})
		}
		reply(w, list[walletView]{Items: items})
	}))
	mux.HandleFunc("GET /admin/v1/platform/spending-limits", staff(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, list[limitView]{Items: []limitView{{ID: "l1", ChainID: "base", Status: "active"}, {ID: "l2", ChainID: "solana", Status: "active"}}})
	}))
	mux.HandleFunc("GET /admin/v1/platform/wallets/{id}/float-rules", staff(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, list[floatRuleView]{Items: []floatRuleView{{AssetID: 1, LowWater: "100", Target: "200"}}})
	}))
	mux.HandleFunc("POST /v1/treasury/deposit-addresses", business(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, list[depositAddressView]{Items: []depositAddressView{{ChainID: "base", Address: "0xabc"}, {ChainID: "solana", Address: "So1"}}})
	}))
	mux.HandleFunc("GET /v1/treasury", business(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, treasuryReply{Balances: []treasuryView{{Unit: "USDC", Treasury: f.treasury}}})
	}))
	mux.HandleFunc("POST /v1/customers/{id}/allocations", business(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		reply(w, movementView{ID: "m-alloc", Kind: "fund_customer", Amount: "2000000", Status: "queued"})
	}))
	mux.HandleFunc("POST /v1/customers/{id}/deallocations", business(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		reply(w, movementView{ID: "m-dealloc", Kind: "customer_return", Amount: "2000000", Status: "queued"})
	}))
	mux.HandleFunc("GET /v1/movements/{id}", business(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.movementPolls++
		status := "in_progress"
		if f.movementPolls%2 == 0 {
			status = f.movementStatus
		}
		f.mu.Unlock()
		hash := "hl:0xtill:1"
		reply(w, movementView{ID: r.PathValue("id"), Status: status, Legs: []legView{{ChainID: "hypercore", Action: "hypercore_send", Status: "confirmed", TxHash: &hash}}})
	}))
	mux.HandleFunc("GET /v1/customers/{id}/balance", business(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, balanceView{Allocated: "2000000", Venue: "2000000"})
	}))
	mux.HandleFunc("POST /v1/payout-destinations", business(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, destinationView{ID: "d1", Status: "active", ActiveFrom: f.destActiveFrom})
	}))
	mux.HandleFunc("POST /v1/payouts", business(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, payoutView{ID: "p1", Amount: "1000000", Status: "requested"})
	}))
	mux.HandleFunc("GET /v1/payouts/{id}", business(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, payoutView{ID: "p1", Amount: "1000000", Status: "completed"})
	}))
	mux.HandleFunc("GET /v1/ledger/transactions", business(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, list[transactionView]{Items: []transactionView{{ID: "t1", Kind: "allocate"}}})
	}))
	mux.HandleFunc("POST /admin/v1/reconciliation/runs", staff(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, runView{ID: "r1", Status: "balanced"})
	}))
	mux.HandleFunc("GET /admin/v1/reconciliation/results", staff(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, list[resultView]{})
	}))
	return mux
}

// newFake returns a fake service that passes every step.
func newFake() *fakeService {
	return &fakeService{network: "testnet", movementStatus: "completed", destActiveFrom: time.Now().Add(-time.Hour), treasury: "5000000"}
}

// runAgainst runs the tool against the fake service with extra flags.
func runAgainst(t *testing.T, f *fakeService, extra ...string) (int, string) {
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	env := map[string]string{"WALLETSMOKE_API_KEY": "api-key", "WALLETSMOKE_STAFF_TOKEN": "staff-token"}
	args := append([]string{"--url", srv.URL, "--run-id", "r1", "--customer-id", "c1", "--poll", "1ms", "--payout-address", "0xdef", "--payout-asset-id", "1"}, extra...)
	var out, errOut bytes.Buffer
	code := run(context.Background(), args, func(k string) string { return env[k] }, &out, &errOut)
	return code, out.String() + errOut.String()
}

// TestFullRunPasses walks every step and checks each write carried its run key.
func TestFullRunPasses(t *testing.T) {
	f := newFake()
	code, out := runAgainst(t, f)
	require.Equal(t, 0, code, out)
	require.Contains(t, out, "all steps passed")
	require.Contains(t, out, "send test USDC on base to 0xabc")
	require.ElementsMatch(t, []string{"smoke-r1-deposit-addresses", "smoke-r1-allocate", "smoke-r1-deallocate", "smoke-r1-destination", "smoke-r1-payout"}, f.writes)
}

// TestRefusesMainnet stops before any write when the service reports mainnet.
func TestRefusesMainnet(t *testing.T) {
	f := newFake()
	f.network = "mainnet"
	code, out := runAgainst(t, f)
	require.Equal(t, 1, code)
	require.Contains(t, out, "--i-know-this-is-mainnet")
	require.Empty(t, f.writes)
	code, _ = runAgainst(t, f, "--i-know-this-is-mainnet")
	require.Equal(t, 0, code)
}

// TestUnknownNetworkNeedsConfirmation requires --network testnet when the service does not report one.
func TestUnknownNetworkNeedsConfirmation(t *testing.T) {
	f := newFake()
	f.network = ""
	code, out := runAgainst(t, f)
	require.Equal(t, 1, code)
	require.Contains(t, out, "--network testnet")
	code, _ = runAgainst(t, f, "--network", "testnet")
	require.Equal(t, 0, code)
}

// TestDestinationWait fails during the 24 hour wait unless --skip-wait, and never sends the payout.
func TestDestinationWait(t *testing.T) {
	f := newFake()
	f.destActiveFrom = time.Now().Add(23 * time.Hour)
	code, out := runAgainst(t, f)
	require.Equal(t, 1, code)
	require.Contains(t, out, "usable from")
	require.NotContains(t, f.writes, "smoke-r1-payout")
	f2 := newFake()
	f2.destActiveFrom = time.Now().Add(23 * time.Hour)
	code, out = runAgainst(t, f2, "--skip-wait")
	require.Equal(t, 0, code, out)
	require.NotContains(t, f2.writes, "smoke-r1-payout")
}

// TestFailedMovementStops stops the run when a movement fails.
func TestFailedMovementStops(t *testing.T) {
	f := newFake()
	f.movementStatus = "failed"
	code, out := runAgainst(t, f)
	require.Equal(t, 1, code)
	require.Contains(t, out, "allocate to customer")
	require.NotContains(t, f.writes, "smoke-r1-deallocate")
}

// TestUnfundedTreasuryTimesOut fails when the treasury never reaches what the run needs.
func TestUnfundedTreasuryTimesOut(t *testing.T) {
	f := newFake()
	f.treasury = "10"
	code, out := runAgainst(t, f, "--deposit-timeout", "5ms")
	require.Equal(t, 1, code)
	require.Contains(t, out, "deposit more test USDC")
	require.Equal(t, []string{"smoke-r1-deposit-addresses"}, f.writes)
}

// TestFlagChecks refuses missing secrets, a bad run id and a payout without its asset id.
func TestFlagChecks(t *testing.T) {
	cases := map[string]struct {
		env  map[string]string
		args []string
		want string
	}{
		"no api key":   {map[string]string{"WALLETSMOKE_STAFF_TOKEN": "s"}, []string{"--run-id", "r", "--customer-id", "c"}, "WALLETSMOKE_API_KEY"},
		"bad run id":   {map[string]string{"WALLETSMOKE_API_KEY": "k", "WALLETSMOKE_STAFF_TOKEN": "s"}, []string{"--run-id", "a b", "--customer-id", "c"}, "--run-id"},
		"payout asset": {map[string]string{"WALLETSMOKE_API_KEY": "k", "WALLETSMOKE_STAFF_TOKEN": "s"}, []string{"--run-id", "r", "--customer-id", "c", "--payout-address", "0x1"}, "--payout-asset-id"},
		"bad amount":   {map[string]string{"WALLETSMOKE_API_KEY": "k", "WALLETSMOKE_STAFF_TOKEN": "s"}, []string{"--run-id", "r", "--customer-id", "c", "--amount", "1.5"}, "--amount"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			code := run(context.Background(), tc.args, func(k string) string { return tc.env[k] }, &out, &out)
			require.Equal(t, 2, code)
			require.True(t, strings.Contains(out.String(), tc.want), out.String())
		})
	}
}
