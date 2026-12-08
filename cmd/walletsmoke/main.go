// Package main reads the flags, checks them, and runs every smoke step against the wallet service. It exits 0 when
// every step passed, 1 when a step failed and 2 when the flags were wrong.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

// runIDPattern keeps the run id to characters every Idempotency-Key accepts.
var runIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// config is everything one run needs.
type config struct {
	BaseURL        string
	APIKey         string
	StaffToken     string
	RunID          string
	CustomerID     string
	Amount         string
	DepositChain   string
	PayoutChain    string
	PayoutAddress  string
	PayoutAmount   string
	PayoutAssetID  int
	Network        string
	AllowMainnet   bool
	SkipWait       bool
	PollEvery      time.Duration
	MoveTimeout    time.Duration
	DepositTimeout time.Duration
}

// needed is the treasury balance the run needs: the allocation plus any payout.
func (c config) needed() *big.Int {
	total, _ := new(big.Int).SetString(c.Amount, 10)
	if c.PayoutAddress != "" {
		if p, ok := new(big.Int).SetString(c.PayoutAmount, 10); ok {
			total.Add(total, p)
		}
	}
	return total
}

// main runs the tool and exits with its status.
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run parses the flags and walks the steps, returning the exit status.
func run(ctx context.Context, args []string, getenv func(string) string, out, errOut io.Writer) int {
	cfg, err := parseFlags(args, getenv, errOut)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(errOut, err)
		}
		return 2
	}
	r := &runner{
		cfg:   cfg,
		api:   &client{base: cfg.BaseURL, apiKey: cfg.APIKey, staffToken: cfg.StaffToken, http: pqtls.Client(30 * time.Second)},
		out:   out,
		now:   time.Now,
		sleep: sleepCtx,
	}
	if err := r.run(ctx); err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return 1
	}
	return 0
}

// parseFlags reads and checks the flags; secrets come from the environment so they stay out of shell history.
func parseFlags(args []string, getenv func(string) string, errOut io.Writer) (config, error) {
	fs := flag.NewFlagSet("walletsmoke", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var c config
	fs.StringVar(&c.BaseURL, "url", "http://localhost:8080", "wallet service base URL")
	fs.StringVar(&c.RunID, "run-id", "", "names this run; reuse it to resume without repeating writes")
	fs.StringVar(&c.CustomerID, "customer-id", "", "an active customer of the API key's app, created in the vendoring service")
	fs.StringVar(&c.Amount, "amount", "2000000", "allocation in USDC base units; the first funding must be above 1 USDC")
	fs.StringVar(&c.DepositChain, "deposit-chain", "base", "chain whose deposit address is printed for funding")
	fs.StringVar(&c.PayoutChain, "payout-chain", "base", "chain of the payout address")
	fs.StringVar(&c.PayoutAddress, "payout-address", "", "USDC address to pay out to; empty skips the payout")
	fs.StringVar(&c.PayoutAmount, "payout-amount", "1000000", "payout in USDC base units")
	fs.IntVar(&c.PayoutAssetID, "payout-asset-id", 0, "asset id of USDC on the payout chain")
	fs.StringVar(&c.Network, "network", "", "set to testnet to confirm the network when the service does not report it")
	fs.BoolVar(&c.AllowMainnet, "i-know-this-is-mainnet", false, "allow running against a mainnet deployment")
	fs.BoolVar(&c.SkipWait, "skip-wait", false, "skip the payout while the new destination is in its 24 hour wait")
	fs.DurationVar(&c.PollEvery, "poll", 5*time.Second, "how often to poll while waiting")
	fs.DurationVar(&c.MoveTimeout, "move-timeout", 10*time.Minute, "how long to wait for a movement or payout")
	fs.DurationVar(&c.DepositTimeout, "deposit-timeout", 30*time.Minute, "how long to wait for the treasury to be funded")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	c.APIKey = getenv("WALLETSMOKE_API_KEY")
	c.StaffToken = getenv("WALLETSMOKE_STAFF_TOKEN")
	return c, c.validate()
}

// validate refuses flags the run cannot work with.
func (c config) validate() error {
	switch {
	case c.APIKey == "":
		return errors.New("WALLETSMOKE_API_KEY must hold a secret API key with treasury, allocation, movement, payout and ledger scopes")
	case c.StaffToken == "":
		return errors.New("WALLETSMOKE_STAFF_TOKEN must hold a staff token for /admin/v1")
	case !runIDPattern.MatchString(c.RunID):
		return errors.New("--run-id is required: 1-64 letters, digits, _ or -")
	case c.CustomerID == "":
		return errors.New("--customer-id is required")
	case c.Network != "" && c.Network != "testnet" && c.Network != "mainnet":
		return errors.New("--network must be testnet or mainnet")
	case c.PayoutAddress != "" && c.PayoutAssetID <= 0:
		return errors.New("--payout-asset-id is required with --payout-address")
	case c.PollEvery <= 0 || c.MoveTimeout <= 0 || c.DepositTimeout <= 0:
		return errors.New("--poll and the timeouts must be positive")
	}
	for name, v := range map[string]string{"--amount": c.Amount, "--payout-amount": c.PayoutAmount} {
		n, ok := new(big.Int).SetString(v, 10)
		if !ok || n.Sign() <= 0 {
			return fmt.Errorf("%s must be a positive whole number of base units", name)
		}
	}
	return nil
}

// sleepCtx waits for d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
