package eventsample_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/allocation"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/deposit"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/eventsample"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/payout"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/referral"
)

// TestEverySentEventHasASample checks each webhook topic this service sends has a sample that encodes to a JSON object.
func TestEverySentEventHasASample(t *testing.T) {
	all := eventsample.All()
	topics := []string{
		deposit.TopicCredited, deposit.TopicUnattributed,
		allocation.TopicAllocationCompleted, allocation.TopicAllocationFailed,
		allocation.TopicDeallocationCompleted, allocation.TopicDeallocationFailed,
		payout.TopicCompleted, payout.TopicFailed, payout.TopicApprovalRequested, payout.TopicApproved, payout.TopicRejected,
		referral.TopicDue, referral.TopicPaid, referral.TopicCancelled, referral.TopicUnfunded,
	}
	require.Len(t, all, len(topics))
	for _, topic := range topics {
		body, err := json.Marshal(all[topic])
		require.NoError(t, err, topic)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(body, &fields), topic)
		require.NotEmpty(t, fields, topic)
	}
	var credited map[string]any
	body, err := json.Marshal(all[deposit.TopicCredited])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &credited))
	require.Equal(t, "250000000", credited["amount"])
	require.Equal(t, "USDC", credited["unit"])
}
