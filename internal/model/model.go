// Package model has one Go struct per wallet and ledger table, tagged for bun with the table, columns and keys, plus
// read-only structs for the vendoring tables the wallet reads. Nullable columns are pointers, columns with a database
// default are left out of inserts when zero, money is Amount and JSON columns are raw JSON. The structs hold data only.
package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"
)

// App is the read-only view of one row of 001's app table: the tenant.
type App struct {
	bun.BaseModel `bun:"table:app,alias:app"`

	AppID                  int        `bun:"app_id,pk,autoincrement"`
	OrganizationID         int        `bun:"organization_id"`
	PublicID               uuid.UUID  `bun:"public_id,nullzero,default:uuidv7()"`
	Name                   string     `bun:"name"`
	Slug                   string     `bun:"slug"`
	Status                 string     `bun:"status,nullzero,default:'draft'"`
	PrivyOrganizationID    *string    `bun:"privy_organization_id"`
	SigningPausedAt        *time.Time `bun:"signing_paused_at"`
	SigningPausedActorType *string    `bun:"signing_paused_actor_type"`
	SigningPausedActorID   *uuid.UUID `bun:"signing_paused_actor_id"`
	SigningPausedReason    *string    `bun:"signing_paused_reason"`
	LiveAt                 *time.Time `bun:"live_at"`
	AllowedIPs             []string   `bun:"allowed_ips,array,type:cidr[]"`
	AllowedOrigins         []string   `bun:"allowed_origins,array"`
	CreatedAt              time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt              time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// AppStatus returns the app's status, so the kit's API key check can load an App.
func (a *App) AppStatus() string {
	return a.Status
}

// Customer is the read-only view of one row of 001's customer table: an end customer of a business.
type Customer struct {
	bun.BaseModel `bun:"table:customer,alias:customer"`

	AppID            int        `bun:"app_id,pk"`
	ID               uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	RefHMAC          []byte     `bun:"ref_hmac"`
	HMACKeyVersion   int16      `bun:"hmac_key_version,nullzero,default:1"`
	ShreddedAt       *time.Time `bun:"shredded_at"`
	Status           string     `bun:"status,nullzero,default:'active'"`
	RiskState        string     `bun:"risk_state,nullzero,default:'clear'"`
	Tier             int16      `bun:"tier"`
	FirstSeenAt      time.Time  `bun:"first_seen_at,nullzero,default:now()"`
	FrozenAt         *time.Time `bun:"frozen_at"`
	FrozenReasonCode *string    `bun:"frozen_reason_code"`
	ClosedAt         *time.Time `bun:"closed_at"`
	Country          *string    `bun:"country"`
	CreatedAt        time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt        time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// ConsoleUser is the read-only view of one row of 001's console_user table: a business's console login.
type ConsoleUser struct {
	bun.BaseModel `bun:"table:console_user,alias:console_user"`

	ID              uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	Email           string     `bun:"email"`
	FullName        string     `bun:"full_name"`
	Status          string     `bun:"status,nullzero,default:'active'"`
	LastLoginAt     *time.Time `bun:"last_login_at"`
	EmailVerifiedAt *time.Time `bun:"email_verified_at"`
	CreatedAt       time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt       time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// PlatformUser is the read-only view of one row of 001's platform_user table: an UltraFinance staff member.
type PlatformUser struct {
	bun.BaseModel `bun:"table:platform_user,alias:platform_user"`

	ID          uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	Subject     string     `bun:"subject"`
	Email       string     `bun:"email"`
	FullName    string     `bun:"full_name"`
	Role        string     `bun:"role"`
	Status      string     `bun:"status,nullzero,default:'active'"`
	LastLoginAt *time.Time `bun:"last_login_at"`
	CreatedAt   time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt   time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// ProviderCall is one intent written before calling an outside provider: a row of 001's provider_call, or of platform_provider_call when Platform is set.
type ProviderCall struct {
	bun.BaseModel `bun:"table:provider_call,alias:provider_call"`

	AppID          int        `bun:"app_id,pk"`
	ID             uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	Platform       bool       `bun:"-"`
	Provider       string     `bun:"provider"`
	Operation      string     `bun:"operation"`
	IdempotencyKey string     `bun:"idempotency_key"`
	RequestHash    []byte     `bun:"request_hash"`
	TargetType     *string    `bun:"target_type"`
	TargetID       *uuid.UUID `bun:"target_id"`
	Status         string     `bun:"status,nullzero,default:'pending'"`
	ProviderRef    *string    `bun:"provider_ref"`
	Attempts       int        `bun:"attempts"`
	LastError      *string    `bun:"last_error"`
	CreatedAt      time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt      time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// InboundEvent is one row of 001's inbound_event table: a received webhook, by the sender's own event id.
type InboundEvent struct {
	bun.BaseModel `bun:"table:inbound_event,alias:inbound_event"`

	Provider   string    `bun:"provider,pk"`
	EventID    string    `bun:"event_id,pk"`
	AppID      *int      `bun:"app_id"`
	ReceivedAt time.Time `bun:"received_at,nullzero,default:now()"`
}

// CustomerWallet is one row of the customer_wallet table: an end customer's Privy wallet.
type CustomerWallet struct {
	bun.BaseModel `bun:"table:customer_wallet,alias:customer_wallet"`

	AppID         int        `bun:"app_id,pk"`
	ID            uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	CustomerID    uuid.UUID  `bun:"customer_id"`
	PrivyWalletID string     `bun:"privy_wallet_id"`
	ChainFamily   string     `bun:"chain_family"`
	Address       string     `bun:"address"`
	Status        string     `bun:"status,nullzero,default:'active'"`
	ArchivedAt    *time.Time `bun:"archived_at"`
	CreatedAt     time.Time  `bun:"created_at,nullzero,default:now()"`
}

// VenueAccount is one row of the venue_account table: the customer's own account on a venue.
type VenueAccount struct {
	bun.BaseModel `bun:"table:venue_account,alias:venue_account"`

	AppID             int        `bun:"app_id,pk"`
	ID                uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	CustomerID        uuid.UUID  `bun:"customer_id"`
	Venue             string     `bun:"venue"`
	AccountAddress    string     `bun:"account_address"`
	AgentAddress      *string    `bun:"agent_address"`
	AgentKeyRef       *string    `bun:"agent_key_ref"`
	AgentKeyExpiresAt *time.Time `bun:"agent_key_expires_at"`
	AgentKeyRevokedAt *time.Time `bun:"agent_key_revoked_at"`
	ActivatedAt       *time.Time `bun:"activated_at"`
	CreatedAt         time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt         time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// VenueSettlementCursor is how far one stream of a venue account's history has been posted, in venue milliseconds, and the event that stopped it, if any.
type VenueSettlementCursor struct {
	bun.BaseModel `bun:"table:venue_settlement_cursor,alias:venue_settlement_cursor"`

	AppID          int        `bun:"app_id,pk"`
	VenueAccountID uuid.UUID  `bun:"venue_account_id,pk"`
	Stream         string     `bun:"stream,pk"`
	SyncedToMS     int64      `bun:"synced_to_ms"`
	StalledRef     *string    `bun:"stalled_ref"`
	StalledError   *string    `bun:"stalled_error"`
	StalledAt      *time.Time `bun:"stalled_at"`
	UpdatedAt      time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// Chain is one row of the chain table: a chain we touch.
type Chain struct {
	bun.BaseModel `bun:"table:chain,alias:chain"`

	ID                    string    `bun:"id,pk"`
	Family                string    `bun:"family"`
	Network               string    `bun:"network"`
	EVMChainID            *int64    `bun:"evm_chain_id"`
	CCTPDomain            *int      `bun:"cctp_domain"`
	ConfirmationsRequired int       `bun:"confirmations_required"`
	Status                string    `bun:"status,nullzero,default:'active'"`
	CreatedAt             time.Time `bun:"created_at,nullzero,default:now()"`
	UpdatedAt             time.Time `bun:"updated_at,nullzero,default:now()"`
}

// Asset is one row of the asset table: a token or native coin on one chain.
type Asset struct {
	bun.BaseModel `bun:"table:asset,alias:asset"`

	ID              int       `bun:"id,pk,autoincrement"`
	ChainID         string    `bun:"chain_id"`
	Symbol          string    `bun:"symbol"`
	Unit            string    `bun:"unit"`
	ContractAddress *string   `bun:"contract_address"`
	Decimals        int16     `bun:"decimals"`
	IsNative        bool      `bun:"is_native"`
	Status          string    `bun:"status,nullzero,default:'active'"`
	CreatedAt       time.Time `bun:"created_at,nullzero,default:now()"`
	UpdatedAt       time.Time `bun:"updated_at,nullzero,default:now()"`
}

// PlatformWallet is one row of the platform_wallet table: a reserve, till or gas wallet of ours.
type PlatformWallet struct {
	bun.BaseModel `bun:"table:platform_wallet,alias:platform_wallet"`

	ID            uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	Role          string     `bun:"role"`
	ChainID       string     `bun:"chain_id"`
	Custody       string     `bun:"custody"`
	Label         string     `bun:"label"`
	Address       *string    `bun:"address"`
	PrivyWalletID *string    `bun:"privy_wallet_id"`
	Threshold     *int16     `bun:"threshold"`
	DeploySalt    *string    `bun:"deploy_salt"`
	Status        string     `bun:"status,nullzero,default:'provisioning'"`
	PausedReason  *string    `bun:"paused_reason"`
	ActivatedAt   *time.Time `bun:"activated_at"`
	RetiredAt     *time.Time `bun:"retired_at"`
	CreatedAt     time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt     time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// PlatformWalletSigner is one row of the platform_wallet_signer table: one person who signs for a reserve.
type PlatformWalletSigner struct {
	bun.BaseModel `bun:"table:platform_wallet_signer,alias:platform_wallet_signer"`

	ID               uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	PlatformWalletID uuid.UUID  `bun:"platform_wallet_id"`
	Label            string     `bun:"label"`
	SignerAddress    string     `bun:"signer_address"`
	Device           string     `bun:"device"`
	Status           string     `bun:"status,nullzero,default:'proposed'"`
	AddedAt          *time.Time `bun:"added_at"`
	RemovedAt        *time.Time `bun:"removed_at"`
	ChangedBy        uuid.UUID  `bun:"changed_by"`
	CreatedAt        time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt        time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// ReserveSpendingLimit is one row of the reserve_spending_limit table: a till's standing pull on its reserve.
type ReserveSpendingLimit struct {
	bun.BaseModel `bun:"table:reserve_spending_limit,alias:reserve_spending_limit"`

	ID              uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	ChainID         string     `bun:"chain_id"`
	ReserveWalletID uuid.UUID  `bun:"reserve_wallet_id"`
	ReserveRole     string     `bun:"reserve_role,nullzero,default:'reserve'"`
	TillWalletID    uuid.UUID  `bun:"till_wallet_id"`
	TillRole        string     `bun:"till_role,nullzero,default:'till'"`
	AssetID         int        `bun:"asset_id"`
	Amount          Amount     `bun:"amount,type:numeric"`
	PeriodSeconds   int        `bun:"period_seconds"`
	OnchainRef      *string    `bun:"onchain_ref"`
	Status          string     `bun:"status,nullzero,default:'proposed'"`
	SyncedAt        *time.Time `bun:"synced_at"`
	DriftDetectedAt *time.Time `bun:"drift_detected_at"`
	RevokedAt       *time.Time `bun:"revoked_at"`
	CreatedAt       time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt       time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// TillFloatRule is one row of the till_float_rule table: how much a till holds and where it refills from.
type TillFloatRule struct {
	bun.BaseModel `bun:"table:till_float_rule,alias:till_float_rule"`

	TillWalletID   uuid.UUID `bun:"till_wallet_id,pk"`
	TillRole       string    `bun:"till_role,nullzero,default:'till'"`
	ChainID        string    `bun:"chain_id"`
	AssetID        int       `bun:"asset_id,pk"`
	SourceWalletID uuid.UUID `bun:"source_wallet_id"`
	LowWater       Amount    `bun:"low_water,type:numeric"`
	Target         Amount    `bun:"target,type:numeric"`
	HighWater      *Amount   `bun:"high_water,type:numeric"`
	MaxPerTransfer *Amount   `bun:"max_per_transfer,type:numeric"`
	MaxPerDay      *Amount   `bun:"max_per_day,type:numeric"`
	ChangedBy      uuid.UUID `bun:"changed_by"`
	CreatedAt      time.Time `bun:"created_at,nullzero,default:now()"`
	UpdatedAt      time.Time `bun:"updated_at,nullzero,default:now()"`
}

// WalletNonce is one row of the wallet_nonce table: the next transaction number of one EVM sender.
type WalletNonce struct {
	bun.BaseModel `bun:"table:wallet_nonce,alias:wallet_nonce"`

	ChainID   string    `bun:"chain_id,pk"`
	Address   string    `bun:"address,pk"`
	NextNonce int64     `bun:"next_nonce"`
	UpdatedAt time.Time `bun:"updated_at,nullzero,default:now()"`
}

// BusinessDepositAddress is one row of the business_deposit_address table: where a business sends USDC to us.
type BusinessDepositAddress struct {
	bun.BaseModel `bun:"table:business_deposit_address,alias:business_deposit_address"`

	AppID         int        `bun:"app_id,pk"`
	ID            uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	ChainID       string     `bun:"chain_id"`
	Address       string     `bun:"address"`
	PrivyWalletID string     `bun:"privy_wallet_id"`
	Status        string     `bun:"status,nullzero,default:'active'"`
	RetiredAt     *time.Time `bun:"retired_at"`
	CreatedAt     time.Time  `bun:"created_at,nullzero,default:now()"`
}

// PayoutDestination is one row of the payout_destination table: a bank account or USDC address a business is paid to.
type PayoutDestination struct {
	bun.BaseModel `bun:"table:payout_destination,alias:payout_destination"`

	AppID              int        `bun:"app_id,pk"`
	ID                 uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	Kind               string     `bun:"kind"`
	Label              string     `bun:"label"`
	ChainID            *string    `bun:"chain_id"`
	Address            *string    `bun:"address"`
	Provider           *string    `bun:"provider"`
	ProviderAccountRef *string    `bun:"provider_account_ref"`
	Status             string     `bun:"status,nullzero,default:'pending'"`
	RequestedBy        uuid.UUID  `bun:"requested_by"`
	ActiveFrom         time.Time  `bun:"active_from,nullzero,default:now() + interval '24 hours'"`
	RemovedAt          *time.Time `bun:"removed_at"`
	CreatedAt          time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt          time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// FiatTransfer is one row of the fiat_transfer table: money crossing between a bank and USDC.
type FiatTransfer struct {
	bun.BaseModel `bun:"table:fiat_transfer,alias:fiat_transfer"`

	AppID               int              `bun:"app_id,pk"`
	ID                  uuid.UUID        `bun:"id,pk,nullzero,default:uuidv7()"`
	Direction           string           `bun:"direction"`
	Provider            string           `bun:"provider"`
	ProviderRef         string           `bun:"provider_ref"`
	Currency            string           `bun:"currency"`
	FiatAmountMinor     int64            `bun:"fiat_amount_minor"`
	AssetID             *int             `bun:"asset_id"`
	USDCAmount          *Amount          `bun:"usdc_amount,type:numeric"`
	Rate                *decimal.Decimal `bun:"rate,type:numeric"`
	PayoutDestinationID *uuid.UUID       `bun:"payout_destination_id"`
	Status              string           `bun:"status,nullzero,default:'pending'"`
	FailureCode         *string          `bun:"failure_code"`
	CompletedAt         *time.Time       `bun:"completed_at"`
	CreatedAt           time.Time        `bun:"created_at,nullzero,default:now()"`
	UpdatedAt           time.Time        `bun:"updated_at,nullzero,default:now()"`
}

// Payout is one row of the payout table: a business asking for its money back.
type Payout struct {
	bun.BaseModel `bun:"table:payout,alias:payout"`

	AppID               int        `bun:"app_id,pk"`
	ID                  uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	PayoutDestinationID uuid.UUID  `bun:"payout_destination_id"`
	Source              string     `bun:"source"`
	AssetID             int        `bun:"asset_id"`
	Amount              Amount     `bun:"amount,type:numeric"`
	Status              string     `bun:"status,nullzero,default:'requested'"`
	IdempotencyKey      string     `bun:"idempotency_key"`
	RequestedBy         uuid.UUID  `bun:"requested_by"`
	ApprovalsRequired   int16      `bun:"approvals_required"`
	ApprovedAt          *time.Time `bun:"approved_at"`
	FiatTransferID      *uuid.UUID `bun:"fiat_transfer_id"`
	FailureCode         *string    `bun:"failure_code"`
	CompletedAt         *time.Time `bun:"completed_at"`
	ClosedAt            *time.Time `bun:"closed_at"`
	CreatedAt           time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt           time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// PayoutApprovalPolicy is one row of the payout_approval_policy table: when a business's payouts need its own people's approval.
type PayoutApprovalPolicy struct {
	bun.BaseModel `bun:"table:payout_approval_policy,alias:payout_approval_policy"`

	AppID             int             `bun:"app_id,pk"`
	ThresholdUSD      decimal.Decimal `bun:"threshold_usd,type:numeric"`
	ApprovalsRequired int16           `bun:"approvals_required"`
	AdminsMayApprove  bool            `bun:"admins_may_approve"`
	UpdatedBy         uuid.UUID       `bun:"updated_by"`
	CreatedAt         time.Time       `bun:"created_at,nullzero,default:now()"`
	UpdatedAt         time.Time       `bun:"updated_at,nullzero,default:now()"`
}

// PayoutDecision is one row of the payout_decision table: one person's approval or rejection of a payout.
type PayoutDecision struct {
	bun.BaseModel `bun:"table:payout_decision,alias:payout_decision"`

	AppID         int       `bun:"app_id,pk"`
	PayoutID      uuid.UUID `bun:"payout_id,pk"`
	ConsoleUserID uuid.UUID `bun:"console_user_id,pk"`
	Decision      string    `bun:"decision"`
	Reason        *string   `bun:"reason"`
	CreatedAt     time.Time `bun:"created_at,nullzero,default:now()"`
}

// Movement is one row of the movement table: one instruction to move coins from one place to one place.
type Movement struct {
	bun.BaseModel `bun:"table:movement,alias:movement"`

	ID                      uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	AppID                   *int       `bun:"app_id"`
	CustomerID              *uuid.UUID `bun:"customer_id"`
	Kind                    string     `bun:"kind"`
	AssetID                 int        `bun:"asset_id"`
	Amount                  Amount     `bun:"amount,type:numeric"`
	Route                   string     `bun:"route"`
	FromPlatformWalletID    *uuid.UUID `bun:"from_platform_wallet_id"`
	FromCustomerWalletID    *uuid.UUID `bun:"from_customer_wallet_id"`
	FromVenueAccountID      *uuid.UUID `bun:"from_venue_account_id"`
	FromDepositAddressID    *uuid.UUID `bun:"from_deposit_address_id"`
	ToPlatformWalletID      *uuid.UUID `bun:"to_platform_wallet_id"`
	ToCustomerWalletID      *uuid.UUID `bun:"to_customer_wallet_id"`
	ToVenueAccountID        *uuid.UUID `bun:"to_venue_account_id"`
	ToPayoutDestinationID   *uuid.UUID `bun:"to_payout_destination_id"`
	ToExternalAddress       *string    `bun:"to_external_address"`
	DestinationChainID      *string    `bun:"destination_chain_id"`
	ReturnOnchainTransferID *uuid.UUID `bun:"return_onchain_transfer_id"`
	Status                  string     `bun:"status,nullzero,default:'requested'"`
	IdempotencyKey          string     `bun:"idempotency_key"`
	PayoutID                *uuid.UUID `bun:"payout_id"`
	OnchainTransferID       *uuid.UUID `bun:"onchain_transfer_id"`
	FailureCode             *string    `bun:"failure_code"`
	CompletedAt             *time.Time `bun:"completed_at"`
	CreatedAt               time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt               time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// MovementLeg is one row of the movement_leg table: one attempt at one step of a movement.
type MovementLeg struct {
	bun.BaseModel `bun:"table:movement_leg,alias:movement_leg"`

	ID                uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	MovementID        uuid.UUID  `bun:"movement_id"`
	Seq               int16      `bun:"seq"`
	Attempt           int16      `bun:"attempt,nullzero,default:1"`
	ChainID           string     `bun:"chain_id"`
	Action            string     `bun:"action"`
	SignerAddress     string     `bun:"signer_address"`
	Nonce             *int64     `bun:"nonce"`
	TxHash            *string    `bun:"tx_hash"`
	CCTPMessageHash   *string    `bun:"cctp_message_hash"`
	AttestationStatus *string    `bun:"attestation_status"`
	Status            string     `bun:"status,nullzero,default:'pending'"`
	FeeAssetID        *int       `bun:"fee_asset_id"`
	FeeAmount         *Amount    `bun:"fee_amount,type:numeric"`
	Error             *string    `bun:"error"`
	BroadcastAt       *time.Time `bun:"broadcast_at"`
	ConfirmedAt       *time.Time `bun:"confirmed_at"`
	CreatedAt         time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt         time.Time  `bun:"updated_at,nullzero,default:now()"`

	SolanaEventAccount     *string    `bun:"solana_event_account"`
	SolanaEventReclaimTx   *string    `bun:"solana_event_reclaim_tx"`
	SolanaEventReclaimedAt *time.Time `bun:"solana_event_reclaimed_at"`

	PrepareFailures int16 `bun:"prepare_failures,nullzero,default:0"`
}

// ChainCursor is one row of the chain_cursor table: how far the chain reader has read on one chain.
type ChainCursor struct {
	bun.BaseModel `bun:"table:chain_cursor,alias:chain_cursor"`

	ChainID       string    `bun:"chain_id,pk"`
	LastBlock     int64     `bun:"last_block"`
	LastBlockHash string    `bun:"last_block_hash"`
	UpdatedAt     time.Time `bun:"updated_at,nullzero,default:now()"`
}

// OnchainTransfer is one row of the onchain_transfer table: one token transfer touching one of our addresses.
type OnchainTransfer struct {
	bun.BaseModel `bun:"table:onchain_transfer,alias:onchain_transfer"`

	ID               uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	ChainID          string     `bun:"chain_id"`
	TxHash           string     `bun:"tx_hash"`
	EventIndex       int        `bun:"event_index"`
	BlockNumber      int64      `bun:"block_number"`
	BlockHash        string     `bun:"block_hash"`
	TokenAddress     *string    `bun:"token_address"`
	AssetID          *int       `bun:"asset_id"`
	Amount           Amount     `bun:"amount,type:numeric"`
	FromAddress      string     `bun:"from_address"`
	ToAddress        string     `bun:"to_address"`
	AppID            *int       `bun:"app_id"`
	PlatformWalletID *uuid.UUID `bun:"platform_wallet_id"`
	CustomerWalletID *uuid.UUID `bun:"customer_wallet_id"`
	DepositAddressID *uuid.UUID `bun:"deposit_address_id"`
	MovementLegID    *uuid.UUID `bun:"movement_leg_id"`
	Attribution      string     `bun:"attribution,nullzero,default:'pending'"`
	Status           string     `bun:"status,nullzero,default:'seen'"`
	SeenAt           time.Time  `bun:"seen_at,nullzero,default:now()"`
	ConfirmedAt      *time.Time `bun:"confirmed_at"`
	UpdatedAt        time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// ReconciliationRun is one row of the reconciliation_run table: one pass comparing ledger and chain.
type ReconciliationRun struct {
	bun.BaseModel `bun:"table:reconciliation_run,alias:reconciliation_run"`

	ID             uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	Scope          string     `bun:"scope"`
	ScopeRef       *string    `bun:"scope_ref"`
	Status         string     `bun:"status,nullzero,default:'running'"`
	StartedAt      time.Time  `bun:"started_at,nullzero,default:now()"`
	FinishedAt     *time.Time `bun:"finished_at"`
	IdempotencyKey *string    `bun:"idempotency_key"`
}

// ReconciliationResult is one row of the reconciliation_result table: one wallet, asset and block compared.
type ReconciliationResult struct {
	bun.BaseModel `bun:"table:reconciliation_result,alias:reconciliation_result"`

	ID                      uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	ReconciliationRunID     uuid.UUID  `bun:"reconciliation_run_id"`
	LedgerAccountID         uuid.UUID  `bun:"ledger_account_id"`
	ChainID                 string     `bun:"chain_id"`
	Address                 string     `bun:"address"`
	AssetID                 int        `bun:"asset_id"`
	BlockNumber             int64      `bun:"block_number"`
	LedgerBalance           Amount     `bun:"ledger_balance,type:numeric"`
	LedgerEntrySeq          int64      `bun:"ledger_entry_seq"`
	OnchainBalance          Amount     `bun:"onchain_balance,type:numeric"`
	Difference              Amount     `bun:"difference,type:numeric,scanonly"`
	Status                  string     `bun:"status"`
	ResolvedBy              *uuid.UUID `bun:"resolved_by"`
	ResolutionTransactionID *uuid.UUID `bun:"resolution_transaction_id"`
	Note                    *string    `bun:"note"`
	CreatedAt               time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt               time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// ReconciliationSkip is one row of the reconciliation_skip table: a holding a run left for the next one, and why.
type ReconciliationSkip struct {
	bun.BaseModel `bun:"table:reconciliation_skip,alias:reconciliation_skip"`

	ID                  uuid.UUID `bun:"id,pk,nullzero,default:uuidv7()"`
	ReconciliationRunID uuid.UUID `bun:"reconciliation_run_id"`
	LedgerAccountID     uuid.UUID `bun:"ledger_account_id"`
	Reason              string    `bun:"reason"`
	CreatedAt           time.Time `bun:"created_at,nullzero,default:now()"`
}

// LedgerAccount is one row of the ledger_account table: a bucket of one unit of money for one purpose.
type LedgerAccount struct {
	bun.BaseModel `bun:"table:ledger_account,alias:ledger_account"`

	ID               uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	Kind             string     `bun:"kind"`
	Unit             string     `bun:"unit"`
	AssetID          *int       `bun:"asset_id"`
	AppID            *int       `bun:"app_id"`
	CustomerID       *uuid.UUID `bun:"customer_id"`
	PlatformWalletID *uuid.UUID `bun:"platform_wallet_id"`
	CustomerWalletID *uuid.UUID `bun:"customer_wallet_id"`
	DepositAddressID *uuid.UUID `bun:"deposit_address_id"`
	VenueAccountID   *uuid.UUID `bun:"venue_account_id"`
	TransitRoute     *string    `bun:"transit_route"`
	HoldSource       *string    `bun:"hold_source"`
	NormalSide       string     `bun:"normal_side"`
	Floor            *Amount    `bun:"floor,type:numeric"`
	Status           string     `bun:"status,nullzero,default:'open'"`
	CreatedAt        time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt        time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// LedgerTransaction is one row of the ledger_transaction table: one business event, posted once.
type LedgerTransaction struct {
	bun.BaseModel `bun:"table:ledger_transaction,alias:ledger_transaction"`

	ID                    uuid.UUID        `bun:"id,pk"`
	Seq                   int64            `bun:"seq"`
	Kind                  string           `bun:"kind"`
	AppID                 *int             `bun:"app_id"`
	CustomerID            *uuid.UUID       `bun:"customer_id"`
	IdempotencyKey        string           `bun:"idempotency_key"`
	RequestHash           []byte           `bun:"request_hash"`
	MovementID            *uuid.UUID       `bun:"movement_id"`
	PayoutID              *uuid.UUID       `bun:"payout_id"`
	FiatTransferID        *uuid.UUID       `bun:"fiat_transfer_id"`
	OnchainTransferID     *uuid.UUID       `bun:"onchain_transfer_id"`
	ReversesTransactionID *uuid.UUID       `bun:"reverses_transaction_id"`
	ActorType             string           `bun:"actor_type"`
	ActorID               *string          `bun:"actor_id"`
	ReasonCode            *string          `bun:"reason_code"`
	ExternalRef           *string          `bun:"external_ref"`
	Rate                  *decimal.Decimal `bun:"rate,type:numeric"`
	RateSource            *string          `bun:"rate_source"`
	EffectiveAt           time.Time        `bun:"effective_at"`
	CreatedAt             time.Time        `bun:"created_at"`
}

// LedgerEntry is one row of the ledger_entry table: one side of a ledger transaction.
type LedgerEntry struct {
	bun.BaseModel `bun:"table:ledger_entry,alias:ledger_entry"`

	Seq                 int64      `bun:"seq,pk"`
	LedgerTransactionID uuid.UUID  `bun:"ledger_transaction_id"`
	LedgerAccountID     uuid.UUID  `bun:"ledger_account_id"`
	Unit                string     `bun:"unit"`
	Direction           string     `bun:"direction"`
	Amount              Amount     `bun:"amount,type:numeric"`
	MovementID          *uuid.UUID `bun:"movement_id"`
	EffectiveAt         time.Time  `bun:"effective_at"`
	BalanceAfter        Amount     `bun:"balance_after,type:numeric"`
	CreatedAt           time.Time  `bun:"created_at"`
}

// AccountBalance is one row of the account_balance table: the running balance of one ledger account.
type AccountBalance struct {
	bun.BaseModel `bun:"table:account_balance,alias:account_balance"`

	LedgerAccountID uuid.UUID `bun:"ledger_account_id,pk"`
	Unit            string    `bun:"unit"`
	Balance         Amount    `bun:"balance,type:numeric"`
	Floor           *Amount   `bun:"floor,type:numeric"`
	LastEntrySeq    int64     `bun:"last_entry_seq"`
	Version         int64     `bun:"version"`
	UpdatedAt       time.Time `bun:"updated_at"`
}

// LedgerCheckpoint is one row of the ledger_checkpoint table: a chained digest over a range of entries.
type LedgerCheckpoint struct {
	bun.BaseModel `bun:"table:ledger_checkpoint,alias:ledger_checkpoint"`

	ID         int64      `bun:"id,pk,autoincrement"`
	FromSeq    int64      `bun:"from_seq"`
	ToSeq      int64      `bun:"to_seq"`
	EntryCount int64      `bun:"entry_count"`
	Digest     []byte     `bun:"digest"`
	PrevDigest []byte     `bun:"prev_digest"`
	AnchoredAt *time.Time `bun:"anchored_at"`
	AnchorRef  *string    `bun:"anchor_ref"`
	CreatedAt  time.Time  `bun:"created_at,nullzero,default:now()"`
}

// SignatureRecord is one row of the append-only signature_record table: one signature attempt, outcome, refusal or reserve proposal.
type SignatureRecord struct {
	bun.BaseModel `bun:"table:signature_record,alias:signature_record"`

	Seq            int64           `bun:"seq,pk,autoincrement"`
	ID             uuid.UUID       `bun:"id,nullzero,default:uuidv7()"`
	AttemptID      uuid.UUID       `bun:"attempt_id"`
	OccurredAt     time.Time       `bun:"occurred_at,nullzero,default:now()"`
	AppID          *int            `bun:"app_id"`
	ChainID        *string         `bun:"chain_id"`
	WalletAddress  *string         `bun:"wallet_address"`
	WalletKind     string          `bun:"wallet_kind"`
	Purpose        string          `bun:"purpose"`
	Outcome        string          `bun:"outcome"`
	ReasonCode     *string         `bun:"reason_code"`
	Reason         *string         `bun:"reason"`
	MovementID     *uuid.UUID      `bun:"movement_id"`
	LegID          *uuid.UUID      `bun:"leg_id"`
	CustomerID     *uuid.UUID      `bun:"customer_id"`
	ProviderCallID *uuid.UUID      `bun:"provider_call_id"`
	RequestHash    []byte          `bun:"request_hash"`
	Summary        json.RawMessage `bun:"summary,type:jsonb,nullzero,default:'{}'"`
	Signature      *string         `bun:"signature"`
	Caller         string          `bun:"caller"`
	RequestID      *string         `bun:"request_id"`
	RefusalWindow  *time.Time      `bun:"refusal_window"`
}

// AccountingPeriod is one row of the accounting_period table: a stretch of time the books are closed for.
type AccountingPeriod struct {
	bun.BaseModel `bun:"table:accounting_period,alias:accounting_period"`

	ID        int        `bun:"id,pk,autoincrement"`
	StartsAt  time.Time  `bun:"starts_at"`
	EndsAt    time.Time  `bun:"ends_at"`
	Status    string     `bun:"status,nullzero,default:'open'"`
	ClosedBy  *uuid.UUID `bun:"closed_by"`
	ClosedAt  *time.Time `bun:"closed_at"`
	CreatedAt time.Time  `bun:"created_at,nullzero,default:now()"`
}

// AccountBalanceSnapshot is one row of the account_balance_snapshot table: an account's balance at a period close.
type AccountBalanceSnapshot struct {
	bun.BaseModel `bun:"table:account_balance_snapshot,alias:account_balance_snapshot"`

	AccountingPeriodID int       `bun:"accounting_period_id,pk"`
	LedgerAccountID    uuid.UUID `bun:"ledger_account_id,pk"`
	Balance            Amount    `bun:"balance,type:numeric"`
	LastEntrySeq       int64     `bun:"last_entry_seq"`
	CreatedAt          time.Time `bun:"created_at,nullzero,default:now()"`
}

// LedgerAccountStatusChange is one row of the ledger_account_status_change table: who froze, unfroze or closed an account.
type LedgerAccountStatusChange struct {
	bun.BaseModel `bun:"table:ledger_account_status_change,alias:ledger_account_status_change"`

	ID              uuid.UUID `bun:"id,pk"`
	LedgerAccountID uuid.UUID `bun:"ledger_account_id"`
	FromStatus      string    `bun:"from_status"`
	ToStatus        string    `bun:"to_status"`
	Reason          string    `bun:"reason"`
	ChangedBy       string    `bun:"changed_by"`
	CreatedAt       time.Time `bun:"created_at"`
}

// ReserveProposal is one row of the reserve_proposal table: one reserve transaction the signers must approve, a payout or a change we built.
type ReserveProposal struct {
	bun.BaseModel `bun:"table:reserve_proposal,alias:reserve_proposal"`

	ID               uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	MovementID       uuid.UUID  `bun:"movement_id,nullzero"`
	PlatformWalletID uuid.UUID  `bun:"platform_wallet_id"`
	ChainID          string     `bun:"chain_id"`
	Status           string     `bun:"status,nullzero,default:'pending'"`
	Purpose          string     `bun:"purpose,nullzero,default:'payout'"`
	ReferenceID      *uuid.UUID `bun:"reference_id"`
	SafeNonce        *Amount    `bun:"safe_nonce,type:numeric"`
	SafeTxHash       *string    `bun:"safe_tx_hash"`
	SquadsIndex      *int64     `bun:"squads_index"`
	VaultMessage     []byte     `bun:"vault_message"`
	ExecutionTxHash  *string    `bun:"execution_tx_hash"`
	PreparedBy       *uuid.UUID `bun:"prepared_by"`
	FailureReason    *string    `bun:"failure_reason"`
	CreatedAt        time.Time  `bun:"created_at,nullzero,default:now()"`
	UpdatedAt        time.Time  `bun:"updated_at,nullzero,default:now()"`
}

// ReserveProposalSignature is one row of the reserve_proposal_signature table: one signer's approval of a proposal.
type ReserveProposalSignature struct {
	bun.BaseModel `bun:"table:reserve_proposal_signature,alias:reserve_proposal_signature"`

	ReserveProposalID uuid.UUID `bun:"reserve_proposal_id,pk"`
	SignerAddress     string    `bun:"signer_address,pk"`
	Signature         []byte    `bun:"signature"`
	CreatedAt         time.Time `bun:"created_at,nullzero,default:now()"`
}

// GasChargePending is one row of the gas_charge_pending table: a business leg's gas that waits for a price before it is charged.
type GasChargePending struct {
	bun.BaseModel `bun:"table:gas_charge_pending,alias:gas_charge_pending"`

	MovementLegID uuid.UUID  `bun:"movement_leg_id,pk"`
	AppID         int        `bun:"app_id"`
	FeeAssetID    int        `bun:"fee_asset_id"`
	FeeAmount     Amount     `bun:"fee_amount,type:numeric"`
	CreatedAt     time.Time  `bun:"created_at,nullzero,default:now()"`
	ChargedAt     *time.Time `bun:"charged_at"`
}
