package account

import (
	"testing"
	"time"

	"github.com/hanzoai/zenkai"
	"github.com/hanzoai/zenkai/contract"
	"github.com/hanzoai/zenkai/crypto"
	"github.com/hanzoai/zenkai/ledger"
	"github.com/hanzoai/zenkai/protocol"
	"github.com/hanzoai/zenkai/x402"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/ecies"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/assert"
)

// MockChainClient is a mock implementation of an Ethereum chain client
type mockChainClient struct{}

// Call is a mock implementation of the Call method
func (m *mockChainClient) Call(ctx context.Context, result interface{}, method string, args ...interface{}) error {
	return nil
}

// SendRawTransaction is a mock implementation of the SendRawTransaction method
func (m *mockChainClient) SendRawTransaction(ctx context.Context, tx *types.Transaction) (common.Hash, error) {
	return common.Hash{}, nil
}

// MockFacilitator is a mock implementation of the x402.Facilitator interface
type mockFacilitator struct{}

func (m *mockFacilitator) Name() string {
	return "test"
}

func (m *mockFacilitator) VerifySignature(req *x402.PaymentRequest) bool {
	return req.Signature == "validSig"
}

func (m *mockFacilitator) ExecutePayment(ctx context.Context, req *x402.PaymentRequest) (*types.Transaction, error) {
	return &types.Transaction{}, nil
}

func TestPaymentProcessor(t *testing.T) {
	// Test setup
	chainClient := &mockChainClient{}
	facilitators := []x402.Facilitator{&mockFacilitator{}}
	processor := NewPaymentProcessor(chainClient, facilitators)

	// Test valid payment
	req := &x402.PaymentRequest{
		Provider: common.HexToAddress("0x123"),
		Amount:   big.NewInt(100),
		Nonce:    "abc123",
		Facilitator: "test",
		Signature: "validSig",
	}
	receipt, err := processor.ProcessPayment(context.Background(), req)
	assert.NoError(t, err)
	assert.NotNil(t, receipt)
	assert.Equal(t, "abc123", receipt.Nonce)
	assert.Equal(t, "test", receipt.Facilitator)

	// Test replay attack
	_, err = processor.ProcessPayment(context.Background(), req)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "replayed payment nonce")

	// Test invalid signature
	req.Signature = "invalidSig"
	_, err = processor.ProcessPayment(context.Background(), req)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid signature")

	// Test multiple facilitators
	req2 := &x402.PaymentRequest{
		Provider: common.HexToAddress("0x456"),
		Amount:   big.NewInt(200),
		Nonce:    "def456",
		Facilitator: "another",
		Signature: "validSig2",
	}
	// Add second facilitator
	facilitator2 := &mockFacilitator{}
	processor.facilitators["another"] = facilitator2

	receipt2, err := processor.ProcessPayment(context.Background(), req2)
	assert.NoError(t, err)
	assert.NotNil(t, receipt2)
	assert.Equal(t, "def456", receipt2.Nonce)
	assert.Equal(t, "another", receipt2.Facilitator)
}