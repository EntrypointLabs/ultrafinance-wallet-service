// Policy calls and the shapes behind them: policies made of rules made of
// conditions, aggregations that sum a field over a rolling window for daily
// caps, and condition sets that hold long allowlists. Changing a resource that
// has an owner is signed by our keys.

package privy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
)

// PolicyVersion is the only policy version Privy accepts today.
const PolicyVersion = "1.0"

// Rule actions.
const (
	ActionAllow = "ALLOW"
	ActionDeny  = "DENY"
)

// Condition field sources this package uses.
const (
	SourceEthereumTransaction  = "ethereum_transaction"
	SourceEthereumCalldata     = "ethereum_calldata"
	SourceTypedDataDomain      = "ethereum_typed_data_domain"
	SourceTypedDataMessage     = "ethereum_typed_data_message"
	SourceSolanaProgram        = "solana_program_instruction"
	SourceSolanaSystemProgram  = "solana_system_program_instruction"
	SourceSolanaTokenProgram   = "solana_token_program_instruction"
	SourceReference            = "reference"
	SourceSystem               = "system"
	OperatorEq                 = "eq"
	OperatorNeq                = "neq"
	OperatorLte                = "lte"
	OperatorIn                 = "in"
	OperatorInConditionSet     = "in_condition_set"
	MaxInOperatorValues        = 100
	MinAggregationWindowSecond = 3600
	MaxAggregationWindowSecond = 259200
)

// TypedDataSchema tells Privy how to decode a typed data message for a condition.
type TypedDataSchema struct {
	Types       map[string][]TypedDataField `json:"types"`
	PrimaryType string                      `json:"primary_type"`
}

// Condition is one true-or-false test Privy runs on a request.
type Condition struct {
	FieldSource string           `json:"field_source"`
	Field       string           `json:"field"`
	Operator    string           `json:"operator"`
	Value       any              `json:"value"`
	ABI         json.RawMessage  `json:"abi,omitempty"`
	TypedData   *TypedDataSchema `json:"typed_data,omitempty"`
}

// Rule allows or denies one method when all its conditions hold.
type Rule struct {
	ID         string      `json:"id,omitempty"`
	Name       string      `json:"name"`
	Method     string      `json:"method"`
	Conditions []Condition `json:"conditions"`
	Action     string      `json:"action"`
}

// PolicyInput is the body of a policy create call.
type PolicyInput struct {
	Version   string    `json:"version"`
	Name      string    `json:"name"`
	ChainType ChainType `json:"chain_type"`
	Rules     []Rule    `json:"rules"`
	Owner     *Owner    `json:"owner,omitempty"`
	OwnerID   string    `json:"owner_id,omitempty"`
}

// Policy is a policy as Privy returns it.
type Policy struct {
	ID        string    `json:"id"`
	Version   string    `json:"version"`
	Name      string    `json:"name"`
	ChainType ChainType `json:"chain_type"`
	Rules     []Rule    `json:"rules"`
	OwnerID   *string   `json:"owner_id"`
	CreatedAt int64     `json:"created_at"`
}

// UpdatePolicyRequest is the body of a policy update; nil fields are left unchanged.
type UpdatePolicyRequest struct {
	Name    *string `json:"name,omitempty"`
	Rules   *[]Rule `json:"rules,omitempty"`
	OwnerID *string `json:"owner_id,omitempty"`
}

// AggregationMetric says which field to sum on each request.
type AggregationMetric struct {
	Field       string          `json:"field"`
	FieldSource string          `json:"field_source"`
	Function    string          `json:"function"`
	ABI         json.RawMessage `json:"abi,omitempty"`
}

// AggregationWindow is the rolling time window a sum covers.
type AggregationWindow struct {
	Type    string `json:"type"`
	Seconds int    `json:"seconds"`
}

// AggregationGroupBy splits a sum into one bucket per value of a field.
type AggregationGroupBy struct {
	Field       string `json:"field"`
	FieldSource string `json:"field_source"`
}

// AggregationInput is the body of an aggregation create call.
type AggregationInput struct {
	Name       string               `json:"name"`
	Method     string               `json:"method"`
	Metric     AggregationMetric    `json:"metric"`
	Window     AggregationWindow    `json:"window"`
	Conditions []Condition          `json:"conditions,omitempty"`
	GroupBy    []AggregationGroupBy `json:"group_by,omitempty"`
}

// Aggregation is an aggregation as Privy returns it.
type Aggregation struct {
	ID string `json:"id"`
	AggregationInput
}

// ConditionSetInput is the body of a condition set create call.
type ConditionSetInput struct {
	Name    string `json:"name"`
	Owner   *Owner `json:"owner,omitempty"`
	OwnerID string `json:"owner_id,omitempty"`
}

// ConditionSet is a named list of values a condition can test membership in.
type ConditionSet struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	OwnerID   *string `json:"owner_id"`
	CreatedAt int64   `json:"created_at"`
}

// ConditionSetItemInput is one value to add to a condition set.
type ConditionSetItemInput struct {
	Value string `json:"value"`
	Name  string `json:"name,omitempty"`
}

// ConditionSetItem is one value stored in a condition set.
type ConditionSetItem struct {
	ID             string  `json:"id"`
	ConditionSetID string  `json:"condition_set_id"`
	Value          string  `json:"value"`
	Name           *string `json:"name"`
	CreatedAt      int64   `json:"created_at"`
}

// CreatePolicy creates a policy; the same idempotency key and body return the same policy.
func (c *Client) CreatePolicy(ctx context.Context, idempotencyKey string, in PolicyInput) (*Policy, error) {
	if err := requireKey(idempotencyKey); err != nil {
		return nil, err
	}
	if in.Version == "" {
		in.Version = PolicyVersion
	}
	var p Policy
	if err := c.do(ctx, request{method: http.MethodPost, path: "/v1/policies", body: in, idempotencyKey: idempotencyKey}, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// GetPolicy reads one policy with its rules.
func (c *Client) GetPolicy(ctx context.Context, policyID string) (*Policy, error) {
	var p Policy
	if err := c.do(ctx, request{method: http.MethodGet, path: "/v1/policies/" + url.PathEscape(policyID)}, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// UpdatePolicy replaces a policy's name, rules or owner, signed by our keys.
func (c *Client) UpdatePolicy(ctx context.Context, policyID string, req UpdatePolicyRequest) (*Policy, error) {
	var p Policy
	err := c.do(ctx, request{method: http.MethodPatch, path: "/v1/policies/" + url.PathEscape(policyID), body: req, signed: true}, &p)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// CreateAggregation creates a rolling sum that policies can cap.
func (c *Client) CreateAggregation(ctx context.Context, idempotencyKey string, in AggregationInput) (*Aggregation, error) {
	if err := requireKey(idempotencyKey); err != nil {
		return nil, err
	}
	var a Aggregation
	if err := c.do(ctx, request{method: http.MethodPost, path: "/v1/aggregations", body: in, idempotencyKey: idempotencyKey}, &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// CreateConditionSet creates an empty named list for allowlists too long for an "in" condition.
func (c *Client) CreateConditionSet(ctx context.Context, idempotencyKey string, in ConditionSetInput) (*ConditionSet, error) {
	if err := requireKey(idempotencyKey); err != nil {
		return nil, err
	}
	var s ConditionSet
	if err := c.do(ctx, request{method: http.MethodPost, path: "/v1/condition_sets", body: in, idempotencyKey: idempotencyKey}, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// AddConditionSetItems adds up to 100 values to a condition set, signed by our keys.
func (c *Client) AddConditionSetItems(ctx context.Context, conditionSetID string, items []ConditionSetItemInput) ([]ConditionSetItem, error) {
	var out []ConditionSetItem
	path := "/v1/condition_sets/" + url.PathEscape(conditionSetID) + "/condition_set_items"
	if err := c.do(ctx, request{method: http.MethodPost, path: path, body: items, signed: true}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// conditionSetItemPage is one page of a condition set's items.
type conditionSetItemPage struct {
	Data       []ConditionSetItem `json:"data"`
	NextCursor *string            `json:"next_cursor"`
}

// FindConditionSetItem returns the item holding exactly value in a condition set, or ErrNotFound when none does.
func (c *Client) FindConditionSetItem(ctx context.Context, conditionSetID, value string) (ConditionSetItem, error) {
	path := "/v1/condition_sets/" + url.PathEscape(conditionSetID) + "/condition_set_items"
	q := url.Values{"query": {value}, "limit": {"100"}}
	for {
		var page conditionSetItemPage
		if err := c.do(ctx, request{method: http.MethodGet, path: path, query: q}, &page); err != nil {
			return ConditionSetItem{}, err
		}
		for _, item := range page.Data {
			if item.Value == value {
				return item, nil
			}
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return ConditionSetItem{}, ErrNotFound
		}
		q.Set("cursor", *page.NextCursor)
	}
}

// RemoveConditionSetItem deletes one value from a condition set, signed by our keys; an item already gone is not an error.
func (c *Client) RemoveConditionSetItem(ctx context.Context, conditionSetID, itemID string) error {
	path := "/v1/condition_sets/" + url.PathEscape(conditionSetID) + "/condition_set_items/" + url.PathEscape(itemID)
	err := c.do(ctx, request{method: http.MethodDelete, path: path, signed: true}, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
