// The checks walletsmoke runs, in order. Each step prints what it saw and returns an error to stop the run;
// steps that wait poll the service until the expected state or the timeout. Writes use keys built from the
// run id, so a rerun gets back what the first run made instead of making it again.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"time"
)

// errSkipped marks a step that chose not to run; the run carries on.
var errSkipped = errors.New("skipped")

// Chains every platform setup must cover.
var (
	reserveChains = []string{"base", "solana"}
	tillChains    = []string{"base", "solana", "hypercore"}
)

// runner holds what the steps share during one run.
type runner struct {
	cfg        config
	api        *client
	out        io.Writer
	now        func() time.Time
	sleep      func(context.Context, time.Duration) error
	allocation string
}

// step is one named check.
type step struct {
	name string
	run  func(context.Context) error
}

// steps lists every check in the order it runs.
func (r *runner) steps() []step {
	return []step{
		{"health and network", r.checkHealth},
		{"platform setup", r.checkPlatform},
		{"deposit addresses", r.checkDepositAddresses},
		{"treasury funded", r.waitForTreasury},
		{"allocate to customer", r.allocate},
		{"customer balance", r.checkBalance},
		{"deallocate from customer", r.deallocate},
		{"payout", r.payout},
		{"ledger transactions", r.checkLedger},
		{"reconciliation", r.reconcile},
	}
}

// run walks every step and stops at the first failure.
func (r *runner) run(ctx context.Context) error {
	for i, s := range r.steps() {
		r.printf("[%d] %s\n", i+1, s.name)
		err := s.run(ctx)
		switch {
		case errors.Is(err, errSkipped):
			r.printf("    skipped\n")
		case err != nil:
			r.printf("    FAIL: %v\n", err)
			return fmt.Errorf("step %d (%s): %w", i+1, s.name, err)
		default:
			r.printf("    ok\n")
		}
	}
	r.printf("all steps passed for run %s\n", r.cfg.RunID)
	return nil
}

// printf writes one line of progress.
func (r *runner) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(r.out, format, args...)
}

// key builds the Idempotency-Key for one write of this run.
func (r *runner) key(name string) string {
	return "smoke-" + r.cfg.RunID + "-" + name
}

// checkHealth confirms the service is up and refuses mainnet unless told otherwise.
func (r *runner) checkHealth(ctx context.Context) error {
	var h healthReply
	if err := r.api.do(ctx, asBusiness, "GET", "/healthz", "", nil, &h); err != nil {
		return err
	}
	if h.Status != "ok" {
		return fmt.Errorf("health status is %q", h.Status)
	}
	network := h.Network
	if network == "" {
		if r.cfg.Network == "" {
			return errors.New("the service does not report its network; pass --network testnet to confirm it is a test deployment")
		}
		network = r.cfg.Network
		r.printf("    service does not report its network; using --network %s\n", network)
	}
	if network == "mainnet" && !r.cfg.AllowMainnet {
		return errors.New("the service is on mainnet; pass --i-know-this-is-mainnet to run against real money")
	}
	r.printf("    status ok, network %s\n", network)
	return nil
}

// checkPlatform confirms reserves, tills, spending limits and float rules are all in place and active.
func (r *runner) checkPlatform(ctx context.Context) error {
	reserves, err := r.wallets(ctx, "reserve")
	if err != nil {
		return err
	}
	if err := requireActive("reserve", reserveChains, reserves); err != nil {
		return err
	}
	tills, err := r.wallets(ctx, "till")
	if err != nil {
		return err
	}
	if err := requireActive("till", tillChains, tills); err != nil {
		return err
	}
	var limits list[limitView]
	if err := r.api.do(ctx, asStaff, "GET", "/admin/v1/platform/spending-limits", "", nil, &limits); err != nil {
		return err
	}
	for _, chain := range reserveChains {
		if !hasActiveLimit(limits.Items, chain) {
			return fmt.Errorf("no active spending limit on %s", chain)
		}
	}
	for _, l := range limits.Items {
		if l.DriftDetectedAt != nil {
			return fmt.Errorf("spending limit %s on %s has drifted from the chain", l.ID, l.ChainID)
		}
	}
	for _, t := range tills {
		if t.Status != "active" {
			continue
		}
		var rules list[floatRuleView]
		if err := r.api.do(ctx, asStaff, "GET", "/admin/v1/platform/wallets/"+t.ID+"/float-rules", "", nil, &rules); err != nil {
			return err
		}
		if len(rules.Items) == 0 {
			return fmt.Errorf("till %s on %s has no float rule", t.Label, t.ChainID)
		}
		r.printf("    till %s on %s: low water %s, target %s\n", t.Label, t.ChainID, rules.Items[0].LowWater, rules.Items[0].Target)
	}
	return nil
}

// wallets reads every platform wallet with one role, following pages.
func (r *runner) wallets(ctx context.Context, role string) ([]walletView, error) {
	var all []walletView
	after := ""
	for {
		q := url.Values{"role": {role}, "limit": {"100"}}
		if after != "" {
			q.Set("after", after)
		}
		var page list[walletView]
		if err := r.api.do(ctx, asStaff, "GET", "/admin/v1/platform/wallets?"+q.Encode(), "", nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.Next == "" {
			return all, nil
		}
		after = page.Next
	}
}

// requireActive checks that every named chain has an active wallet of the role.
func requireActive(role string, chains []string, wallets []walletView) error {
	for _, chain := range chains {
		found := false
		for _, w := range wallets {
			if w.ChainID == chain && w.Status == "active" {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("no active %s on %s", role, chain)
		}
	}
	return nil
}

// hasActiveLimit reports whether a chain has an active spending limit.
func hasActiveLimit(limits []limitView, chain string) bool {
	for _, l := range limits {
		if l.ChainID == chain && l.Status == "active" {
			return true
		}
	}
	return false
}

// checkDepositAddresses prints the business's deposit addresses and needs one on the deposit chain.
func (r *runner) checkDepositAddresses(ctx context.Context) error {
	addr, err := r.depositAddress(ctx)
	if err != nil {
		return err
	}
	r.printf("    send test USDC on %s to %s\n", r.cfg.DepositChain, addr)
	return nil
}

// depositAddress makes any missing deposit addresses and returns the one on the configured chain.
func (r *runner) depositAddress(ctx context.Context) (string, error) {
	var addrs list[depositAddressView]
	if err := r.api.do(ctx, asBusiness, "POST", "/v1/treasury/deposit-addresses", r.key("deposit-addresses"), nil, &addrs); err != nil {
		return "", err
	}
	for _, a := range addrs.Items {
		r.printf("    %s: %s\n", a.ChainID, a.Address)
	}
	for _, a := range addrs.Items {
		if a.ChainID == r.cfg.DepositChain {
			return a.Address, nil
		}
	}
	return "", fmt.Errorf("no deposit address on %s", r.cfg.DepositChain)
}

// waitForTreasury polls the treasury until it holds at least the amount the run needs.
func (r *runner) waitForTreasury(ctx context.Context) error {
	need := r.cfg.needed()
	deadline := r.now().Add(r.cfg.DepositTimeout)
	for {
		have, err := r.treasury(ctx)
		if err != nil {
			return err
		}
		if have.Cmp(need) >= 0 {
			r.printf("    treasury holds %s USDC base units, run needs %s\n", have, need)
			return nil
		}
		if !r.now().Before(deadline) {
			return fmt.Errorf("treasury holds %s, run needs %s; deposit more test USDC and rerun", have, need)
		}
		r.printf("    treasury holds %s, waiting for %s\n", have, need)
		if err := r.sleep(ctx, r.cfg.PollEvery); err != nil {
			return err
		}
	}
}

// treasury reads the USDC treasury balance.
func (r *runner) treasury(ctx context.Context) (*big.Int, error) {
	var t treasuryReply
	if err := r.api.do(ctx, asBusiness, "GET", "/v1/treasury", "", nil, &t); err != nil {
		return nil, err
	}
	for _, b := range t.Balances {
		if b.Unit == "USDC" {
			return parseAmount(b.Treasury)
		}
	}
	return new(big.Int), nil
}

// allocate gives the test customer money and waits for the funding movement to complete.
func (r *runner) allocate(ctx context.Context) error {
	m, err := r.move(ctx, "allocations", r.key("allocate"))
	if err != nil {
		return err
	}
	r.allocation = m.ID
	return nil
}

// deallocate takes the money back from the test customer and waits for the return movement.
func (r *runner) deallocate(ctx context.Context) error {
	_, err := r.move(ctx, "deallocations", r.key("deallocate"))
	return err
}

// move posts an allocation or deallocation and waits for its movement to finish.
func (r *runner) move(ctx context.Context, kind, key string) (movementView, error) {
	var m movementView
	body := map[string]string{"amount": r.cfg.Amount}
	path := "/v1/customers/" + url.PathEscape(r.cfg.CustomerID) + "/" + kind
	if err := r.api.do(ctx, asBusiness, "POST", path, key, body, &m); err != nil {
		return m, err
	}
	r.printf("    movement %s (%s) for %s\n", m.ID, m.Kind, m.Amount)
	return r.waitForMovement(ctx, m.ID)
}

// waitForMovement polls a movement until it completes, fails or times out.
func (r *runner) waitForMovement(ctx context.Context, id string) (movementView, error) {
	deadline := r.now().Add(r.cfg.MoveTimeout)
	last := ""
	for {
		var m movementView
		if err := r.api.do(ctx, asBusiness, "GET", "/v1/movements/"+url.PathEscape(id), "", nil, &m); err != nil {
			return m, err
		}
		if m.Status != last {
			r.printf("    movement %s is %s\n", m.ID, m.Status)
			last = m.Status
		}
		switch m.Status {
		case "completed":
			for _, l := range m.Legs {
				r.printf("    leg %s on %s: %s %s\n", l.Action, l.ChainID, l.Status, deref(l.TxHash))
			}
			return m, nil
		case "failed", "cancelled":
			return m, fmt.Errorf("movement %s %s: %s", m.ID, m.Status, deref(m.FailureCode))
		}
		if !r.now().Before(deadline) {
			return m, fmt.Errorf("movement %s still %s after %s", m.ID, m.Status, r.cfg.MoveTimeout)
		}
		if err := r.sleep(ctx, r.cfg.PollEvery); err != nil {
			return m, err
		}
	}
}

// checkBalance prints the test customer's allocated and venue balances.
func (r *runner) checkBalance(ctx context.Context) error {
	var b balanceView
	path := "/v1/customers/" + url.PathEscape(r.cfg.CustomerID) + "/balance"
	if err := r.api.do(ctx, asBusiness, "GET", path, "", nil, &b); err != nil {
		return err
	}
	r.printf("    allocated %s, on venue %s\n", b.Allocated, b.Venue)
	allocated, err := parseAmount(b.Allocated)
	if err != nil {
		return err
	}
	want, err := parseAmount(r.cfg.Amount)
	if err != nil {
		return err
	}
	if allocated.Cmp(want) < 0 {
		return fmt.Errorf("customer has %s allocated, expected at least %s", allocated, want)
	}
	return nil
}

// payout saves the test destination and, once it is usable, pays out to it and waits for completion.
func (r *runner) payout(ctx context.Context) error {
	if r.cfg.PayoutAddress == "" {
		r.printf("    no --payout-address given\n")
		return errSkipped
	}
	var d destinationView
	body := map[string]string{"kind": "usdc", "label": "smoke " + r.cfg.RunID, "chain_id": r.cfg.PayoutChain, "address": r.cfg.PayoutAddress}
	if err := r.api.do(ctx, asBusiness, "POST", "/v1/payout-destinations", r.key("destination"), body, &d); err != nil {
		return err
	}
	if d.Status != "active" || r.now().Before(d.ActiveFrom) {
		msg := fmt.Sprintf("destination %s is %s and usable from %s", d.ID, d.Status, d.ActiveFrom.Format(time.RFC3339))
		if r.cfg.SkipWait {
			r.printf("    %s; rerun with --run-id %s after then to pay out\n", msg, r.cfg.RunID)
			return errSkipped
		}
		return fmt.Errorf("%s; rerun with --run-id %s after then, or pass --skip-wait", msg, r.cfg.RunID)
	}
	var p payoutView
	req := map[string]any{"destination_id": d.ID, "source": "treasury", "asset_id": r.cfg.PayoutAssetID, "amount": r.cfg.PayoutAmount}
	if err := r.api.do(ctx, asBusiness, "POST", "/v1/payouts", r.key("payout"), req, &p); err != nil {
		return err
	}
	return r.waitForPayout(ctx, p.ID)
}

// waitForPayout polls a payout until it completes, fails or times out.
func (r *runner) waitForPayout(ctx context.Context, id string) error {
	deadline := r.now().Add(r.cfg.MoveTimeout)
	last := ""
	for {
		var p payoutView
		if err := r.api.do(ctx, asBusiness, "GET", "/v1/payouts/"+url.PathEscape(id), "", nil, &p); err != nil {
			return err
		}
		if p.Status != last {
			r.printf("    payout %s is %s\n", p.ID, p.Status)
			if p.Status == "held" {
				r.printf("    over the till's limit: waiting for 2-of-3 reserve signers\n")
			}
			last = p.Status
		}
		switch p.Status {
		case "completed":
			return nil
		case "failed", "cancelled":
			return fmt.Errorf("payout %s %s: %s", p.ID, p.Status, deref(p.FailureCode))
		}
		if !r.now().Before(deadline) {
			return fmt.Errorf("payout %s still %s after %s", p.ID, p.Status, r.cfg.MoveTimeout)
		}
		if err := r.sleep(ctx, r.cfg.PollEvery); err != nil {
			return err
		}
	}
}

// checkLedger prints the most recent ledger transactions and needs at least one.
func (r *runner) checkLedger(ctx context.Context) error {
	var txs list[transactionView]
	if err := r.api.do(ctx, asBusiness, "GET", "/v1/ledger/transactions?limit=20", "", nil, &txs); err != nil {
		return err
	}
	if len(txs.Items) == 0 {
		return errors.New("no ledger transactions for this business")
	}
	for _, t := range txs.Items {
		r.printf("    %s %s\n", t.ID, t.Kind)
	}
	return nil
}

// reconcile starts a full reconciliation run and fails on any open mismatch.
func (r *runner) reconcile(ctx context.Context) error {
	var run runView
	body := map[string]string{"scope": "all"}
	if err := r.api.do(ctx, asStaff, "POST", "/admin/v1/reconciliation/runs", r.key("reconcile"), body, &run); err != nil {
		return err
	}
	r.printf("    run %s is %s\n", run.ID, run.Status)
	var open list[resultView]
	if err := r.api.do(ctx, asStaff, "GET", "/admin/v1/reconciliation/results?status=mismatch&limit=100", "", nil, &open); err != nil {
		return err
	}
	for _, m := range open.Items {
		r.printf("    mismatch %s %s: ledger %s, chain %s\n", m.ChainID, m.Address, m.LedgerBalance, m.OnchainBalance)
	}
	if len(open.Items) > 0 {
		return fmt.Errorf("%d open reconciliation mismatches", len(open.Items))
	}
	if run.Status != "balanced" {
		return fmt.Errorf("reconciliation run ended %s", run.Status)
	}
	return nil
}

// parseAmount reads a string of whole base units.
func parseAmount(s string) (*big.Int, error) {
	n, ok := new(big.Int).SetString(s, 10)
	if !ok || n.Sign() < 0 {
		return nil, fmt.Errorf("%q is not a whole amount", s)
	}
	return n, nil
}

// deref returns a string pointer's value, or an empty string.
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
