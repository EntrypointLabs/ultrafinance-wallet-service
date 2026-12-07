// The reply shapes the tool reads, copied from the wallet service's own views. Only the fields the checks
// use are listed; amounts stay strings of whole base units, as the service sends them.

package main

import "time"

// list is the service's paged list reply.
type list[T any] struct {
	Items []T    `json:"items"`
	Next  string `json:"next,omitempty"`
}

// healthReply is the health check answer; network is read when the service sends it.
type healthReply struct {
	Status  string `json:"status"`
	Network string `json:"network"`
}

// walletView is a platform wallet as staff see it.
type walletView struct {
	ID      string  `json:"id"`
	Role    string  `json:"role"`
	ChainID string  `json:"chain_id"`
	Label   string  `json:"label"`
	Address *string `json:"address"`
	Status  string  `json:"status"`
}

// limitView is a reserve spending limit.
type limitView struct {
	ID              string     `json:"id"`
	ChainID         string     `json:"chain_id"`
	TillWalletID    string     `json:"till_wallet_id"`
	Amount          string     `json:"amount"`
	Status          string     `json:"status"`
	DriftDetectedAt *time.Time `json:"drift_detected_at,omitempty"`
}

// floatRuleView is how much a till holds.
type floatRuleView struct {
	AssetID  int    `json:"asset_id"`
	LowWater string `json:"low_water"`
	Target   string `json:"target"`
}

// depositAddressView is one business deposit address.
type depositAddressView struct {
	ChainID string `json:"chain_id"`
	Address string `json:"address"`
}

// treasuryView is one unit's business balances.
type treasuryView struct {
	Unit           string `json:"unit"`
	Treasury       string `json:"treasury"`
	FeeRevenue     string `json:"fee_revenue"`
	HeldForPayouts string `json:"held_for_payouts"`
}

// treasuryReply is the GET /v1/treasury answer.
type treasuryReply struct {
	Balances []treasuryView `json:"balances"`
}

// legView is one step of a movement.
type legView struct {
	ChainID string  `json:"chain_id"`
	Action  string  `json:"action"`
	Status  string  `json:"status"`
	TxHash  *string `json:"tx_hash,omitempty"`
	Error   *string `json:"error,omitempty"`
}

// movementView is a movement and its steps.
type movementView struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Amount      string    `json:"amount"`
	Status      string    `json:"status"`
	FailureCode *string   `json:"failure_code,omitempty"`
	Legs        []legView `json:"legs,omitempty"`
}

// balanceView is a customer's allocated and venue balance.
type balanceView struct {
	Allocated string `json:"allocated"`
	Venue     string `json:"venue"`
}

// destinationView is a saved payout destination.
type destinationView struct {
	ID         string    `json:"id"`
	Status     string    `json:"status"`
	ActiveFrom time.Time `json:"active_from"`
}

// payoutView is a payout and its state.
type payoutView struct {
	ID          string  `json:"id"`
	Amount      string  `json:"amount"`
	Status      string  `json:"status"`
	FailureCode *string `json:"failure_code,omitempty"`
}

// transactionView is one ledger transaction header.
type transactionView struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// runView is a reconciliation run.
type runView struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// resultView is one reconciliation comparison.
type resultView struct {
	ChainID        string `json:"chain_id"`
	Address        string `json:"address"`
	LedgerBalance  string `json:"ledger_balance"`
	OnchainBalance string `json:"onchain_balance"`
	Status         string `json:"status"`
}
