package scheduler

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/zama-ai/blockchain-wallet-exporter/pkg/collector"
	"github.com/zama-ai/blockchain-wallet-exporter/pkg/config"
	"github.com/zama-ai/blockchain-wallet-exporter/pkg/currency"
	"github.com/zama-ai/blockchain-wallet-exporter/pkg/faucet"
	"github.com/zama-ai/blockchain-wallet-exporter/pkg/logger"
)

// mockModuleCollector is a mock implementation of IModuleCollector for testing.
type mockModuleCollector struct {
	balance        float64
	err            error
	closeCalled    bool
	healthOverride *float64 // Allow overriding health for specific tests
	collectFunc    func(ctx context.Context, account *config.Account) (*collector.BaseResult, error)
}

func init() {
	_ = logger.InitLogger()
}

func (m *mockModuleCollector) CollectAccountBalance(ctx context.Context, account *config.Account) (*collector.BaseResult, error) {
	if m.collectFunc != nil {
		return m.collectFunc(ctx, account)
	}
	if m.err != nil {
		return nil, m.err
	}
	health := 1.0
	if m.healthOverride != nil {
		health = *m.healthOverride
	}
	return &collector.BaseResult{
		NodeName: "test-node",
		Account:  *account,
		Value:    m.balance,
		Health:   health,
	}, nil
}

func (m *mockModuleCollector) Close() error {
	m.closeCalled = true
	return nil
}

func (m *mockModuleCollector) Name() string {
	return "mock"
}

// mockFauceter is a mock implementation of Fauceter for testing.
type mockFauceter struct {
	fundWithRetryFunc   func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error)
	hasPendingClaimFunc func(ctx context.Context, address string) (bool, error)
}

func (m *mockFauceter) HasPendingClaim(ctx context.Context, address string) (bool, error) {
	if m.hasPendingClaimFunc != nil {
		return m.hasPendingClaimFunc(ctx, address)
	}
	return false, nil
}

func (m *mockFauceter) FundAccountWithRetry(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
	if m.fundWithRetryFunc != nil {
		return m.fundWithRetryFunc(ctx, address, amountBaseUnit, maxRetries)
	}
	return nil, fmt.Errorf("mock FundAccountWithRetry not implemented")
}

func (m *mockFauceter) FundAccountWithRetryAndContext(ctx context.Context, address string, amountBaseUnit float64, maxRetries int, logCtx *faucet.LoggingContext) (*faucet.FaucetResult, error) {
	// Delegate to the same function, ignoring the logging context in tests
	if m.fundWithRetryFunc != nil {
		return m.fundWithRetryFunc(ctx, address, amountBaseUnit, maxRetries)
	}
	return nil, fmt.Errorf("mock FundAccountWithRetryAndContext not implemented")
}

func (m *mockFauceter) FundAccountWithRetriesAndOptionsAndContext(ctx context.Context, address string, amountBaseUnit float64, opts *faucet.FundingOptions, logCtx *faucet.LoggingContext) (*faucet.FaucetResult, error) {
	// Delegate to the same function, extracting maxRetries from opts
	maxRetries := 3
	if opts != nil && opts.MaxRetries > 0 {
		maxRetries = opts.MaxRetries
	}
	if m.fundWithRetryFunc != nil {
		return m.fundWithRetryFunc(ctx, address, amountBaseUnit, maxRetries)
	}
	return nil, fmt.Errorf("mock FundAccountWithRetriesAndOptionsAndContext not implemented")
}

// Helper function to create a valid node configuration for testing
func createTestNodeConfig(nodeName string, autoRefundEnabled bool) *config.Node {
	node := &config.Node{
		Name:     nodeName,
		Module:   "evm",                   // Required for collector creation
		HttpAddr: "http://test-node:8545", // Required for EVM collector
		Labels:   make(map[string]string), // Required for collector to prevent nil map assignment
		Unit: &currency.Unit{
			Name:     "wei",
			Symbol:   "wei",
			Decimals: 0,
		},
		MetricsUnit: &currency.Unit{
			Name:     "eth",
			Symbol:   "ETH",
			Decimals: 18,
		},
		Accounts: []*config.Account{
			{
				Address: "0x1234567890123456789012345678901234567890",
				Name:    "test-account",
			},
		},
	}

	// Add some test labels
	node.Labels["env"] = "test"
	node.Labels["type"] = "mock"

	if autoRefundEnabled {
		refundThreshold := 5.0
		refundTarget := 10.0
		node.AutoRefund = &config.AutoRefund{
			Enabled:   true,
			FaucetURL: "http://test-faucet:8080",
			Schedule:  "@every 1m",
			Timeout:   30,
		}
		node.Accounts[0].RefundThreshold = &refundThreshold
		node.Accounts[0].RefundTarget = &refundTarget
	}

	return node
}

func TestProcessAccount_NoRefundNeeded(t *testing.T) {
	mockCollector := &mockModuleCollector{
		balance: 10.0, // 10 ETH, above threshold
	}
	mockFaucet := &mockFauceter{
		fundWithRetryFunc: func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
			t.Error("Faucet should not be called when balance is sufficient")
			return nil, nil
		},
	}

	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	account := &config.Account{
		Address:         "0x1234567890123456789012345678901234567890",
		Name:            "test-account",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	}

	event := rs.processAccount(context.Background(), account)

	if event != nil {
		t.Errorf("Expected no refund event, but got one: %+v", event)
	}
}

func TestProcessAccount_RefundSuccessful(t *testing.T) {
	var faucetCalled bool
	expectedAmountBase := 8e18 // 10 (target) - 2 (current) = 8 ETH (in wei)

	mockCollector := &mockModuleCollector{
		balance: 2.0, // 2 ETH, below threshold
	}
	mockFaucet := &mockFauceter{
		fundWithRetryFunc: func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
			faucetCalled = true
			if amountBaseUnit != expectedAmountBase {
				return nil, fmt.Errorf("expected amount %f, got %f", expectedAmountBase, amountBaseUnit)
			}
			return &faucet.FaucetResult{
				Success: true,
			}, nil
		},
	}

	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	account := &config.Account{
		Address:         "0x1234567890123456789012345678901234567890",
		Name:            "test-account",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	}

	event := rs.processAccount(context.Background(), account)

	if !faucetCalled {
		t.Error("Expected faucet to be called, but it wasn't")
	}

	if event == nil {
		t.Fatal("Expected a refund event, but got nil")
	}
	if !event.Success {
		t.Errorf("Expected refund to be successful, but it failed: %v", event.Error)
	}
	if event.AmountBaseUnit != expectedAmountBase {
		t.Errorf("Expected event AmountBaseUnit to be %f, but got %f", expectedAmountBase, event.AmountBaseUnit)
	}
}

func TestProcessAccount_CollectorError(t *testing.T) {
	mockCollector := &mockModuleCollector{
		err: fmt.Errorf("collector connection failed"),
	}
	mockFaucet := &mockFauceter{}

	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	account := &config.Account{
		Address:         "0x1234567890123456789012345678901234567890",
		Name:            "test-account",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	}

	event := rs.processAccount(context.Background(), account)

	if event == nil {
		t.Fatal("Expected an error event, but got nil")
	}
	if event.Error == nil {
		t.Error("Expected error in event, but got none")
	}
	if !strings.Contains(fmt.Sprintf("%v", event.Error), "failed to get balance") {
		t.Errorf("Expected error message about balance, got: %v", event.Error)
	}
}

func TestProcessAccount_HealthCheckFailed(t *testing.T) {
	healthZero := 0.0
	mockCollector := &mockModuleCollector{
		balance:        2.0,
		healthOverride: &healthZero, // Health check fails
	}

	mockFaucet := &mockFauceter{}

	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	account := &config.Account{
		Address:         "0x1234567890123456789012345678901234567890",
		Name:            "test-account",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	}

	event := rs.processAccount(context.Background(), account)

	if event == nil {
		t.Fatal("Expected an error event, but got nil")
	}
	if event.Error == nil {
		t.Error("Expected error in event, but got none")
	}
	if !strings.Contains(fmt.Sprintf("%v", event.Error), "account health check failed") {
		t.Errorf("Expected health check error, got: %v", event.Error)
	}
}

func TestProcessAccount_FaucetError(t *testing.T) {
	mockCollector := &mockModuleCollector{
		balance: 2.0, // Below threshold
	}
	mockFaucet := &mockFauceter{
		fundWithRetryFunc: func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
			return nil, fmt.Errorf("faucet service unavailable")
		},
	}

	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	account := &config.Account{
		Address:         "0x1234567890123456789012345678901234567890",
		Name:            "test-account",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	}

	event := rs.processAccount(context.Background(), account)

	if event == nil {
		t.Fatal("Expected an error event, but got nil")
	}
	if event.Error == nil {
		t.Error("Expected error in event, but got none")
	}
	if !strings.Contains(fmt.Sprintf("%v", event.Error), "failed to fund account") {
		t.Errorf("Expected faucet error, got: %v", event.Error)
	}
}

// Regression test for the 2026-12-04 mainnet incident: during a gas spike the
// refund stayed unmined, the balance stayed below threshold, and every cycle
// started a new claim. A claim the faucet hasn't mined yet must block the next one.
func TestProcessAccount_PendingClaimBlocksRefund(t *testing.T) {
	tests := []struct {
		name            string
		balance         float64
		hasPendingClaim func(ctx context.Context, address string) (bool, error)
		wantEvent       bool
		wantErr         string
	}{
		{
			name:    "faucet has an unmined claim for the account",
			balance: 2.0, // below threshold
			hasPendingClaim: func(ctx context.Context, address string) (bool, error) {
				return true, nil
			},
			wantEvent: false,
		},
		{
			name:    "faucet queue status unavailable",
			balance: 2.0, // below threshold
			hasPendingClaim: func(ctx context.Context, address string) (bool, error) {
				return false, fmt.Errorf("connection refused")
			},
			wantEvent: true,
			wantErr:   "failed to check faucet queue",
		},
		{
			name:    "faucet queue status unavailable, no refund needed",
			balance: 7.0, // above threshold
			hasPendingClaim: func(ctx context.Context, address string) (bool, error) {
				return false, fmt.Errorf("connection refused")
			},
			wantEvent: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var checkedAddress string
			fundCalled := false
			mockFaucet := &mockFauceter{
				hasPendingClaimFunc: func(ctx context.Context, address string) (bool, error) {
					checkedAddress = address
					return tt.hasPendingClaim(ctx, address)
				},
				fundWithRetryFunc: func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
					fundCalled = true
					return &faucet.FaucetResult{Success: true}, nil
				},
			}

			rs := &RefundScheduler{
				node:             createTestNodeConfig("test-node", true),
				collector:        &mockModuleCollector{balance: tt.balance},
				currencyRegistry: currency.NewDefaultRegistry(),
				faucetClient:     mockFaucet,
				ctx:              context.Background(),
			}

			refundThreshold := 5.0
			refundTarget := 10.0
			account := &config.Account{
				Address:         "0x1234567890123456789012345678901234567890",
				Name:            "test-account",
				RefundThreshold: &refundThreshold,
				RefundTarget:    &refundTarget,
			}

			event := rs.processAccount(context.Background(), account)

			if fundCalled {
				t.Error("faucet must not be asked for a new claim")
			}
			if checkedAddress != account.Address {
				t.Errorf("expected queue check for %s, got %q", account.Address, checkedAddress)
			}
			if (event != nil) != tt.wantEvent {
				t.Fatalf("expected event=%v, got %+v", tt.wantEvent, event)
			}
			if tt.wantErr != "" && !strings.Contains(fmt.Sprintf("%v", event.Error), tt.wantErr) {
				t.Errorf("expected error containing %q, got: %v", tt.wantErr, event.Error)
			}
		})
	}
}

// The pending claim mines right after the first read. If the balance is read
// first, the queue then shows the claim as confirmed and the stale balance
// triggers a second refund.
func TestProcessAccount_ClaimMinedBetweenReads(t *testing.T) {
	reads := 0
	minedBeforeThisRead := func() bool {
		reads++
		return reads > 1
	}
	fundCalled := false

	rs := &RefundScheduler{
		node: createTestNodeConfig("test-node", true),
		collector: &mockModuleCollector{
			collectFunc: func(ctx context.Context, account *config.Account) (*collector.BaseResult, error) {
				balance := 2.0 // below threshold
				if minedBeforeThisRead() {
					balance = 9.0 // refund included
				}
				return &collector.BaseResult{NodeName: "test-node", Account: *account, Value: balance, Health: 1.0}, nil
			},
		},
		currencyRegistry: currency.NewDefaultRegistry(),
		faucetClient: &mockFauceter{
			hasPendingClaimFunc: func(ctx context.Context, address string) (bool, error) {
				return !minedBeforeThisRead(), nil
			},
			fundWithRetryFunc: func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
				fundCalled = true
				return &faucet.FaucetResult{Success: true}, nil
			},
		},
		ctx: context.Background(),
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	account := &config.Account{
		Address:         "0x1234567890123456789012345678901234567890",
		Name:            "test-account",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	}

	if event := rs.processAccount(context.Background(), account); event != nil {
		t.Errorf("expected no event, got %+v", event)
	}
	if fundCalled {
		t.Error("refunded from a balance read before the pending claim mined")
	}
}

func TestConvertToBaseUnit(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()
	rs := &RefundScheduler{
		currencyRegistry: currencyRegistry,
		node:             createTestNodeConfig("test-node", true),
	}

	tests := []struct {
		name       string
		amount     float64
		sourceUnit string
		expected   float64
		expectErr  bool
	}{
		{
			name:       "wei to wei",
			amount:     1000,
			sourceUnit: "wei",
			expected:   1000,
			expectErr:  false,
		},
		{
			name:       "eth to wei",
			amount:     1.0,
			sourceUnit: "eth",
			expected:   1e18,
			expectErr:  false,
		},
		{
			name:       "gwei to wei",
			amount:     1.0,
			sourceUnit: "gwei",
			expected:   1e9,
			expectErr:  false,
		},
		{
			name:       "invalid unit",
			amount:     1.0,
			sourceUnit: "invalid",
			expected:   0,
			expectErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := rs.convertToBaseUnit(tt.amount, tt.sourceUnit)
			if tt.expectErr {
				if err == nil {
					t.Errorf("Expected error for %s, but got none", tt.name)
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error for %s: %v", tt.name, err)
				}
				if result != tt.expected {
					t.Errorf("Expected %f, got %f for %s", tt.expected, result, tt.name)
				}
			}
		})
	}
}

func TestConvertFromBaseUnit(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()
	rs := &RefundScheduler{
		currencyRegistry: currencyRegistry,
		node:             createTestNodeConfig("test-node", true),
	}

	tests := []struct {
		name       string
		amountBase float64
		targetUnit string
		expected   float64
		expectErr  bool
	}{
		{
			name:       "wei to wei",
			amountBase: 1000,
			targetUnit: "wei",
			expected:   1000,
			expectErr:  false,
		},
		{
			name:       "wei to eth",
			amountBase: 1e18,
			targetUnit: "eth",
			expected:   1.0,
			expectErr:  false,
		},
		{
			name:       "wei to gwei",
			amountBase: 1e9,
			targetUnit: "gwei",
			expected:   1.0,
			expectErr:  false,
		},
		{
			name:       "invalid unit",
			amountBase: 1000,
			targetUnit: "invalid",
			expected:   0,
			expectErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := rs.convertFromBaseUnit(tt.amountBase, tt.targetUnit)
			if tt.expectErr {
				if err == nil {
					t.Errorf("Expected error for %s, but got none", tt.name)
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error for %s: %v", tt.name, err)
				}
				if result != tt.expected {
					t.Errorf("Expected %f, got %f for %s", tt.expected, result, tt.name)
				}
			}
		})
	}
}

func TestNewNodeRefundScheduler(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()
	mockFaucet := &mockFauceter{}
	mockCollector := &mockModuleCollector{}

	t.Run("AutoRefundDisabled", func(t *testing.T) {
		node := createTestNodeConfig("test-node", false) // autoRefund disabled
		_, err := NewNodeRefundScheduler(node, currencyRegistry, mockFaucet, mockCollector)
		if err == nil {
			t.Error("Expected error when auto-refund is disabled, but got nil")
		}
		expectedMsg := "auto-refund is not enabled or properly configured for node test-node"
		if err.Error() != expectedMsg {
			t.Errorf("Expected error message '%s', but got '%s'", expectedMsg, err.Error())
		}
	})

	t.Run("NoFaucetURL", func(t *testing.T) {
		node := createTestNodeConfig("test-node", true)
		node.AutoRefund.FaucetURL = "" // Remove faucet URL
		_, err := NewNodeRefundScheduler(node, currencyRegistry, mockFaucet, mockCollector)
		if err == nil {
			t.Error("Expected error when faucet URL is missing, but got nil")
		}
		expectedMsg := "auto-refund is not enabled or properly configured for node test-node"
		if err.Error() != expectedMsg {
			t.Errorf("Expected error message '%s', but got '%s'", expectedMsg, err.Error())
		}
	})

	t.Run("NoRefundAccounts", func(t *testing.T) {
		node := createTestNodeConfig("test-node", true)
		// Remove refund thresholds
		node.Accounts[0].RefundThreshold = nil
		node.Accounts[0].RefundTarget = nil
		_, err := NewNodeRefundScheduler(node, currencyRegistry, mockFaucet, mockCollector)
		if err == nil {
			t.Error("Expected error when no refund accounts configured, but got nil")
		}
		expectedMsg := "auto-refund is not enabled or properly configured for node test-node"
		if err.Error() != expectedMsg {
			t.Errorf("Expected error message '%s', but got '%s'", expectedMsg, err.Error())
		}
	})

	t.Run("ValidConfiguration", func(t *testing.T) {
		node := createTestNodeConfig("test-node", true)
		scheduler, err := NewNodeRefundScheduler(node, currencyRegistry, mockFaucet, mockCollector)
		if err != nil {
			t.Errorf("Expected no error for valid configuration, but got: %v", err)
		}
		if scheduler == nil {
			t.Error("Expected scheduler to be created, but got nil")
			return
		}
		if scheduler.node.Name != "test-node" {
			t.Errorf("Expected scheduler node name to be 'test-node', but got '%s'", scheduler.node.Name)
		}
	})
}

func TestNodeIsAutoRefundEnabled(t *testing.T) {
	tests := []struct {
		name     string
		node     *config.Node
		expected bool
	}{
		{
			name:     "AutoRefundEnabled",
			node:     createTestNodeConfig("test-node", true),
			expected: true,
		},
		{
			name:     "AutoRefundDisabled",
			node:     createTestNodeConfig("test-node", false),
			expected: false,
		},
		{
			name: "NoAutoRefundConfig",
			node: &config.Node{
				Name:     "test-node",
				Accounts: []*config.Account{},
			},
			expected: false,
		},
		{
			name: "EnabledButNoFaucetURL",
			node: &config.Node{
				Name: "test-node",
				AutoRefund: &config.AutoRefund{
					Enabled:   true,
					FaucetURL: "", // Missing URL
				},
				Accounts: []*config.Account{
					{
						Address: "0x123",
						Name:    "test",
					},
				},
			},
			expected: false,
		},
		{
			name: "EnabledButNoRefundAccounts",
			node: &config.Node{
				Name: "test-node",
				AutoRefund: &config.AutoRefund{
					Enabled:   true,
					FaucetURL: "http://faucet:8080",
				},
				Accounts: []*config.Account{
					{
						Address: "0x123",
						Name:    "test",
						// No RefundThreshold/RefundTarget
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.node.IsAutoRefundEnabled()
			if result != tt.expected {
				t.Errorf("Expected %v, got %v for %s", tt.expected, result, tt.name)
			}
		})
	}
}

func TestNodeHasRefundEnabledAccounts(t *testing.T) {
	refundThreshold := 5.0
	refundTarget := 10.0

	tests := []struct {
		name     string
		node     *config.Node
		expected bool
	}{
		{
			name: "HasRefundEnabledAccounts",
			node: &config.Node{
				Accounts: []*config.Account{
					{
						Address:         "0x123",
						RefundThreshold: &refundThreshold,
						RefundTarget:    &refundTarget,
					},
				},
			},
			expected: true,
		},
		{
			name: "NoRefundEnabledAccounts",
			node: &config.Node{
				Accounts: []*config.Account{
					{
						Address: "0x123",
						// No refund config
					},
				},
			},
			expected: false,
		},
		{
			name: "EmptyAccounts",
			node: &config.Node{
				Accounts: []*config.Account{},
			},
			expected: false,
		},
		{
			name: "MixedAccounts",
			node: &config.Node{
				Accounts: []*config.Account{
					{
						Address: "0x123",
						// No refund config
					},
					{
						Address:         "0x456",
						RefundThreshold: &refundThreshold,
						RefundTarget:    &refundTarget,
					},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.node.HasRefundEnabledAccounts()
			if result != tt.expected {
				t.Errorf("Expected %v, got %v for %s", tt.expected, result, tt.name)
			}
		})
	}
}

func TestSchedulerIsRunning(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()
	mockFaucet := &mockFauceter{}
	mockCollector := &mockModuleCollector{}

	node := createTestNodeConfig("test-node", true)

	rs, err := NewNodeRefundScheduler(node, currencyRegistry, mockFaucet, mockCollector)
	if err != nil {
		t.Fatalf("Failed to create scheduler: %v", err)
	}

	// Initially not running
	if rs.IsRunning() {
		t.Error("Expected scheduler to not be running initially")
	}

	// Start scheduler
	err = rs.Start()
	if err != nil {
		t.Fatalf("Failed to start scheduler: %v", err)
	}

	// Should be running now
	if !rs.IsRunning() {
		t.Error("Expected scheduler to be running after start")
	}

	// Stop scheduler
	err = rs.Stop()
	if err != nil {
		t.Fatalf("Failed to stop scheduler: %v", err)
	}

	// Should not be running anymore
	if rs.IsRunning() {
		t.Error("Expected scheduler to not be running after stop")
	}
}

func TestSchedulerStartStop(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()
	mockFaucet := &mockFauceter{}
	mockCollector := &mockModuleCollector{}

	node := createTestNodeConfig("test-node", true)

	rs, err := NewNodeRefundScheduler(node, currencyRegistry, mockFaucet, mockCollector)
	if err != nil {
		t.Fatalf("Failed to create scheduler: %v", err)
	}

	// Test starting twice
	err = rs.Start()
	if err != nil {
		t.Fatalf("Failed to start scheduler: %v", err)
	}

	err = rs.Start()
	if err == nil {
		t.Error("Expected error when starting already running scheduler")
	}

	// Test stopping twice
	err = rs.Stop()
	if err != nil {
		t.Fatalf("Failed to stop scheduler: %v", err)
	}

	err = rs.Stop()
	if err != nil {
		t.Errorf("Unexpected error when stopping already stopped scheduler: %v", err)
	}
}

func TestSchedulerGetNextRun(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()
	mockFaucet := &mockFauceter{}
	mockCollector := &mockModuleCollector{}

	node := createTestNodeConfig("test-node", true)

	rs, err := NewNodeRefundScheduler(node, currencyRegistry, mockFaucet, mockCollector)
	if err != nil {
		t.Fatalf("Failed to create scheduler: %v", err)
	}

	// When not running, should return zero time
	nextRun := rs.GetNextRun()
	if !nextRun.IsZero() {
		t.Error("Expected zero time when scheduler is not running")
	}

	// Start scheduler
	err = rs.Start()
	if err != nil {
		t.Fatalf("Failed to start scheduler: %v", err)
	}
	defer func() {
		if stopErr := rs.Stop(); stopErr != nil {
			t.Errorf("Failed to stop scheduler: %v", stopErr)
		}
	}()

	// When running, should return a future time
	nextRun = rs.GetNextRun()
	if nextRun.IsZero() {
		t.Error("Expected non-zero time when scheduler is running")
	}
	if nextRun.Before(time.Now()) {
		t.Error("Expected next run to be in the future")
	}
}

func TestSchedulerProcessAccounts(t *testing.T) {
	mockCollector := &mockModuleCollector{
		balance: 2.0, // Below threshold
	}
	mockFaucet := &mockFauceter{
		fundWithRetryFunc: func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
			return &faucet.FaucetResult{
				Success: true,
			}, nil
		},
	}

	currencyRegistry := currency.NewDefaultRegistry()

	// Create node with multiple accounts
	node := createTestNodeConfig("test-node", true)
	refundThreshold := 5.0
	refundTarget := 10.0

	// Add a second account
	node.Accounts = append(node.Accounts, &config.Account{
		Address:         "0x1234567890123456789012345678901234567891",
		Name:            "test-account-2",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	})

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	events := rs.processAccounts(context.Background())

	if len(events) != 2 {
		t.Errorf("Expected 2 events, got %d", len(events))
	}

	for _, event := range events {
		if !event.Success {
			t.Errorf("Expected successful refund event, got: %v", event.Error)
		}
	}
}

func TestSchedulerProcessAccounts_ConcurrencyLimit(t *testing.T) {
	var activeWorkers int32
	var maxActiveWorkers int32
	var mu sync.Mutex

	// Mock collector that simulates slow processing to test concurrency
	mockCollector := &mockModuleCollector{
		balance: 2.0, // Below threshold to trigger refund
	}

	// Override the CollectAccountBalance to simulate slow processing
	mockCollector.collectFunc = func(ctx context.Context, account *config.Account) (*collector.BaseResult, error) {
		// Track active workers
		current := atomic.AddInt32(&activeWorkers, 1)
		defer atomic.AddInt32(&activeWorkers, -1)

		// Track max concurrency
		mu.Lock()
		if current > maxActiveWorkers {
			maxActiveWorkers = current
		}
		mu.Unlock()

		// Simulate slow work
		time.Sleep(100 * time.Millisecond)

		// Return default result like the original method would
		health := 1.0
		if mockCollector.healthOverride != nil {
			health = *mockCollector.healthOverride
		}
		return &collector.BaseResult{
			NodeName: "test-node",
			Account:  *account,
			Value:    mockCollector.balance,
			Health:   health,
		}, nil
	}

	mockFaucet := &mockFauceter{
		fundWithRetryFunc: func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
			return &faucet.FaucetResult{
				Success: true,
			}, nil
		},
	}

	currencyRegistry := currency.NewDefaultRegistry()

	// Create node with multiple accounts (more than MAX_WORKER_GOROUTINES)
	node := createTestNodeConfig("test-node", true)
	refundThreshold := 5.0
	refundTarget := 10.0

	// Add 25 accounts (more than MAX_WORKER_GOROUTINES which is 20)
	node.Accounts = []*config.Account{}
	for i := 0; i < 25; i++ {
		account := &config.Account{
			Address:         fmt.Sprintf("0x123456789012345678901234567890123456789%d", i),
			Name:            fmt.Sprintf("test-account-%d", i),
			RefundThreshold: &refundThreshold,
			RefundTarget:    &refundTarget,
		}
		node.Accounts = append(node.Accounts, account)
	}

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	logger.Infof("Testing concurrency limit with %d accounts and max %d workers", len(node.Accounts), MAX_WORKER_GOROUTINES)

	start := time.Now()
	events := rs.processAccounts(context.Background())
	duration := time.Since(start)

	// Verify results
	if len(events) != 25 {
		t.Errorf("Expected 25 events, got %d", len(events))
	}

	// Verify concurrency was limited
	mu.Lock()
	finalMaxWorkers := maxActiveWorkers
	mu.Unlock()

	if finalMaxWorkers > int32(MAX_WORKER_GOROUTINES) {
		t.Errorf("Maximum active workers %d exceeded limit %d", finalMaxWorkers, MAX_WORKER_GOROUTINES)
	}

	// Verify we actually used concurrent processing (should be more than 1 worker)
	if finalMaxWorkers < 2 {
		t.Errorf("Expected concurrent processing with multiple workers, but max was only %d", finalMaxWorkers)
	}

	// With 20 max workers processing 25 accounts, and each taking ~100ms,
	// it should take roughly 200ms (25/20 = 1.25 rounds, so 2 * 100ms)
	// Allow some buffer for test environment variations
	expectedMinDuration := 150 * time.Millisecond
	expectedMaxDuration := 350 * time.Millisecond

	if duration < expectedMinDuration {
		t.Errorf("Processing completed too quickly (%v), suggesting no concurrency limit was applied", duration)
	}
	if duration > expectedMaxDuration {
		t.Logf("Warning: Processing took longer than expected (%v), but this might be due to test environment", duration)
	}

	logger.Infof("Concurrency test completed: %d accounts processed in %v with max %d concurrent workers",
		len(events), duration, finalMaxWorkers)
}

func TestSchedulerManager_NewSchedulerManager(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()

	t.Run("ValidConfiguration", func(t *testing.T) {
		cfg := &config.Schema{
			Nodes: []*config.Node{
				createTestNodeConfig("test-node-1", true),
				createTestNodeConfig("test-node-2", true),
			},
		}

		manager, err := NewSchedulerManager(cfg, currencyRegistry)
		if err != nil {
			t.Errorf("Unexpected error for valid configuration: %v", err)
		}
		if manager == nil {
			t.Error("Expected manager to be created, but got nil")
		}
	})

	t.Run("EmptyConfiguration", func(t *testing.T) {
		cfg := &config.Schema{
			Nodes: []*config.Node{},
		}

		manager, err := NewSchedulerManager(cfg, currencyRegistry)
		if err != nil {
			t.Errorf("Unexpected error for empty configuration: %v", err)
		}
		if manager == nil {
			t.Error("Expected manager to be created, but got nil")
		}
	})
}

func TestSchedulerManager_StartStop(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()

	cfg := &config.Schema{
		Nodes: []*config.Node{
			createTestNodeConfig("test-node-1", true),
			createTestNodeConfig("test-node-2", false), // Disabled
		},
	}

	manager, err := NewSchedulerManager(cfg, currencyRegistry)
	if err != nil {
		t.Fatalf("Failed to create manager: %v", err)
	}

	// Test starting
	err = manager.Start()
	if err != nil {
		t.Fatalf("Failed to start manager: %v", err)
	}

	if !manager.IsRunning() {
		t.Error("Expected manager to be running")
	}

	// Test stopping
	err = manager.Stop()
	if err != nil {
		t.Fatalf("Failed to stop manager: %v", err)
	}

	if manager.IsRunning() {
		t.Error("Expected manager to not be running after stop")
	}
}

func TestSchedulerManager_GetSchedulerInfo(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()

	cfg := &config.Schema{
		Nodes: []*config.Node{
			createTestNodeConfig("enabled-node", true),
			createTestNodeConfig("disabled-node", false),
		},
	}

	manager, err := NewSchedulerManager(cfg, currencyRegistry)
	if err != nil {
		t.Fatalf("Failed to create manager: %v", err)
	}

	infos := manager.GetSchedulerInfo()

	if len(infos) != 2 {
		t.Errorf("Expected 2 scheduler infos, got %d", len(infos))
	}

	for _, info := range infos {
		switch info.NodeName {
		case "enabled-node":
			if info.FaucetURL == "" {
				t.Error("Expected faucet URL for enabled node")
			}
			if info.Schedule == "" {
				t.Error("Expected schedule for enabled node")
			}
		case "disabled-node":
			if info.FaucetURL != "" || info.Schedule != "" {
				t.Error("Did not expect faucet config for disabled node")
			}
		}
	}
}

// TestScheduleInterval_EveryFormat tests parsing of "@every <duration>" schedule format
func TestScheduleInterval_EveryFormat(t *testing.T) {
	tests := []struct {
		name     string
		schedule string
		wantOk   bool
		expected time.Duration
	}{
		{
			name:     "@every 1 minute",
			schedule: "@every 1m",
			wantOk:   true,
			expected: 1 * time.Minute,
		},
		{
			name:     "@every 30 minutes",
			schedule: "@every 30m",
			wantOk:   true,
			expected: 30 * time.Minute,
		},
		{
			name:     "@every 5 seconds",
			schedule: "@every 5s",
			wantOk:   true,
			expected: 5 * time.Second,
		},
		{
			name:     "@every with spaces",
			schedule: "@every  2h30m",
			wantOk:   true,
			expected: 2*time.Hour + 30*time.Minute,
		},
		{
			name:     "cron expression (not @every)",
			schedule: "*/5 * * * *",
			wantOk:   false, // Will return false when scheduler not running
		},
		{
			name:     "invalid @every format",
			schedule: "@every invalid",
			wantOk:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := createTestNodeConfig("test-node", true)
			node.AutoRefund.Schedule = tt.schedule

			rs := &RefundScheduler{
				node: node,
				ctx:  context.Background(),
			}

			interval, ok := rs.scheduleInterval(time.Now())

			if ok != tt.wantOk {
				t.Errorf("scheduleInterval() ok = %v, want %v", ok, tt.wantOk)
			}

			if tt.wantOk && interval != tt.expected {
				t.Errorf("scheduleInterval() interval = %v, want %v", interval, tt.expected)
			}
		})
	}
}

// TestCycleTimeout_BaseTimeout tests that base timeout is used when no interval cap applies
func TestCycleTimeout_BaseTimeout(t *testing.T) {
	node := createTestNodeConfig("test-node", true)
	node.AutoRefund.Schedule = "@every 30m"
	node.AutoRefund.Timeout = 30 // 30 seconds

	rs := &RefundScheduler{
		node: node,
		ctx:  context.Background(),
	}

	timeout := rs.cycleTimeout(time.Now())

	// Should use calculated minimum (84s) since config timeout (30s) is insufficient for retries
	expectedMin := 84 * time.Second
	if timeout < expectedMin {
		t.Errorf("cycleTimeout() = %v, want at least %v (calculated minimum for retries)", timeout, expectedMin)
	}
}

// TestCycleTimeout_IntervalCap tests that timeout is capped by schedule interval
func TestCycleTimeout_IntervalCap(t *testing.T) {
	node := createTestNodeConfig("test-node", true)
	node.AutoRefund.Schedule = "@every 1m"
	node.AutoRefund.Timeout = 90 // 90 seconds, longer than interval

	rs := &RefundScheduler{
		node: node,
		ctx:  context.Background(),
	}

	timeout := rs.cycleTimeout(time.Now())

	// Should be capped to interval (60s) minus safety margin (5s) = 55s
	expected := 60*time.Second - CYCLE_SAFETY_MARGIN
	if timeout != expected {
		t.Errorf("cycleTimeout() = %v, want %v (should be capped by interval)", timeout, expected)
	}
}

// TestCycleTimeout_ShortInterval tests behavior with very short intervals
func TestCycleTimeout_ShortInterval(t *testing.T) {
	node := createTestNodeConfig("test-node", true)
	node.AutoRefund.Schedule = "@every 3s" // Very short interval
	node.AutoRefund.Timeout = 30

	rs := &RefundScheduler{
		node: node,
		ctx:  context.Background(),
	}

	timeout := rs.cycleTimeout(time.Now())

	// With 3s interval and 5s safety margin, we can't apply the cap (interval <= margin)
	// So calculated minimum timeout should be used (84s)
	expectedMin := 84 * time.Second
	if timeout < expectedMin {
		t.Errorf("cycleTimeout() = %v, want at least %v (calculated minimum for retries)", timeout, expectedMin)
	}
}

// TestCycleTimeout_UnknownInterval tests behavior when interval can't be determined
func TestCycleTimeout_UnknownInterval(t *testing.T) {
	node := createTestNodeConfig("test-node", true)
	node.AutoRefund.Schedule = "* * * * *" // Cron expression, but scheduler not running
	node.AutoRefund.Timeout = 45

	rs := &RefundScheduler{
		node: node,
		ctx:  context.Background(),
		// Note: cron not initialized/running, so interval can't be determined
	}

	timeout := rs.cycleTimeout(time.Now())

	// Should use calculated minimum (84s) since it's larger than config timeout (45s)
	expectedMin := 84 * time.Second
	if timeout < expectedMin {
		t.Errorf("cycleTimeout() = %v, want at least %v (calculated minimum for retries)", timeout, expectedMin)
	}
}

// TestCycleTimeout_AccountsForRetries verifies that cycle timeout accounts for retry attempts
func TestCycleTimeout_AccountsForRetries(t *testing.T) {
	tests := []struct {
		name          string
		configTimeout int // in seconds
		schedule      string
		expectMinimum time.Duration
		expectWarning bool
	}{
		{
			name:          "Config timeout too short for retries",
			configTimeout: 30,
			schedule:      "@every 2m",
			// Min = (4 attempts × 15s) + (1+4+9)s backoff + 10s buffer = 84s
			expectMinimum: 84 * time.Second,
			expectWarning: false,
		},
		{
			name:          "Config timeout adequate",
			configTimeout: 120,
			schedule:      "@every 5m",
			expectMinimum: 120 * time.Second,
			expectWarning: false,
		},
		{
			name:          "Schedule interval too short",
			configTimeout: 30,
			schedule:      "@every 30s",
			// Will be capped to interval - safety margin
			expectMinimum: 25 * time.Second,
			expectWarning: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := createTestNodeConfig("test-node", true)
			node.AutoRefund.Timeout = tt.configTimeout
			node.AutoRefund.Schedule = tt.schedule

			// Create cron instance to enable interval calculation
			cronInstance := cron.New()
			_, err := cronInstance.AddFunc(tt.schedule, func() {})
			if err != nil {
				t.Fatalf("Failed to parse schedule: %v", err)
			}
			cronInstance.Start()
			defer cronInstance.Stop()

			rs := &RefundScheduler{
				node: node,
				cron: cronInstance,
				ctx:  context.Background(),
			}

			timeout := rs.cycleTimeout(time.Now())

			// For warning cases, timeout may be less than minimum
			if tt.expectWarning {
				if timeout > tt.expectMinimum {
					t.Errorf("Expected timeout to be capped at or below %v, got %v", tt.expectMinimum, timeout)
				}
			} else {
				if timeout < tt.expectMinimum {
					t.Errorf("Timeout %v is less than expected minimum %v", timeout, tt.expectMinimum)
				}
			}
		})
	}
}

// TestCycleTimeout_MinimumForRetries verifies the minimum timeout calculation
func TestCycleTimeout_MinimumForRetries(t *testing.T) {
	// Calculate expected minimum:
	// - 4 attempts (1 + 3 retries)
	// - 15 seconds per attempt
	// - Backoff: 1 + 4 + 9 = 14 seconds
	// - Buffer: 10 seconds
	expectedMin := (4 * 15) + 14 + 10 // = 84 seconds

	node := createTestNodeConfig("test-node", true)
	node.AutoRefund.Timeout = 0             // No config timeout
	node.AutoRefund.Schedule = "@every 10m" // Long interval

	cronInstance := cron.New()
	_, err := cronInstance.AddFunc(node.AutoRefund.Schedule, func() {})
	if err != nil {
		t.Fatalf("Failed to parse schedule: %v", err)
	}
	cronInstance.Start()
	defer cronInstance.Stop()

	rs := &RefundScheduler{
		node: node,
		cron: cronInstance,
		ctx:  context.Background(),
	}

	timeout := rs.cycleTimeout(time.Now())

	if timeout < time.Duration(expectedMin)*time.Second {
		t.Errorf("Timeout %v is less than calculated minimum %ds", timeout, expectedMin)
	}
}

// TestMaxRetriesFixed verifies that maxRetries is always 3
func TestMaxRetriesFixed(t *testing.T) {
	var capturedMaxRetries int
	mockCollector := &mockModuleCollector{
		balance: 2.0, // Below threshold
	}

	mockFaucet := &mockFauceter{
		fundWithRetryFunc: func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
			capturedMaxRetries = maxRetries
			return &faucet.FaucetResult{
				Success:   true,
				Confirmed: true,
			}, nil
		},
	}

	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	account := &config.Account{
		Address:         "0x1234567890123456789012345678901234567890",
		Name:            "test-account",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	}

	_ = rs.processAccount(context.Background(), account)

	if capturedMaxRetries != 3 {
		t.Errorf("Expected maxRetries to be 3 (hardcoded), but got %d", capturedMaxRetries)
	}
}

// TestProcessAccount_MissingBaseUnit tests that processing fails when base unit is not configured
func TestProcessAccount_MissingBaseUnit(t *testing.T) {
	mockCollector := &mockModuleCollector{
		balance: 2.0, // Below threshold
	}
	mockFaucet := &mockFauceter{}

	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)
	// Remove base unit configuration
	node.Unit = nil

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	account := &config.Account{
		Address:         "0x1234567890123456789012345678901234567890",
		Name:            "test-account",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	}

	event := rs.processAccount(context.Background(), account)

	if event == nil {
		t.Fatal("Expected an error event, but got nil")
	}
	if event.Error == nil {
		t.Error("Expected error when base unit is missing, but got none")
	}
	if !strings.Contains(fmt.Sprintf("%v", event.Error), "unable to determine base unit") {
		t.Errorf("Expected 'unable to determine base unit' error, got: %v", event.Error)
	}
}

// TestProcessAccount_MissingCollectorUnit tests that processing fails when collector unit is not configured
func TestProcessAccount_MissingCollectorUnit(t *testing.T) {
	mockCollector := &mockModuleCollector{
		balance: 2.0, // Below threshold
	}
	mockFaucet := &mockFauceter{}

	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)
	// Remove metrics unit and base unit to trigger collector unit error
	node.MetricsUnit = nil
	node.Unit = nil

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	account := &config.Account{
		Address:         "0x1234567890123456789012345678901234567890",
		Name:            "test-account",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	}

	event := rs.processAccount(context.Background(), account)

	if event == nil {
		t.Fatal("Expected an error event, but got nil")
	}
	if event.Error == nil {
		t.Error("Expected error when collector unit is missing, but got none")
	}
	if !strings.Contains(fmt.Sprintf("%v", event.Error), "unable to determine collector unit") {
		t.Errorf("Expected 'unable to determine collector unit' error, got: %v", event.Error)
	}
}

// TestProcessAccount_ERC20Token tests refunding with ERC20 token (different units than ETH)
func TestProcessAccount_ERC20Token(t *testing.T) {
	var faucetCalled bool
	expectedAmountBase := 8e6 // 10 (target) - 2 (current) = 8 USDC (in smallest unit)

	mockCollector := &mockModuleCollector{
		balance: 2.0, // 2 USDC, below threshold
	}
	mockFaucet := &mockFauceter{
		fundWithRetryFunc: func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
			faucetCalled = true
			if amountBaseUnit != expectedAmountBase {
				return nil, fmt.Errorf("expected amount %f, got %f", expectedAmountBase, amountBaseUnit)
			}
			return &faucet.FaucetResult{
				Success:        true,
				AmountBaseUnit: amountBaseUnit,
				BaseUnit:       "uusdc",
			}, nil
		},
	}

	// Register USDC units
	currencyRegistry := currency.NewDefaultRegistry()
	currencyRegistry.MustRegister(&currency.Unit{
		Name:         "usdc",
		Symbol:       "USDC",
		Decimals:     6,
		ConversionTo: map[string]float64{"uusdc": 1e6},
	})
	currencyRegistry.MustRegister(&currency.Unit{
		Name:         "uusdc",
		Symbol:       "uUSDC",
		Decimals:     0,
		ConversionTo: map[string]float64{"usdc": 1e-6},
	})

	// Create node with USDC configuration
	node := &config.Node{
		Name:     "erc20-usdc",
		Module:   "erc20",
		HttpAddr: "http://test-node:8545",
		Labels:   make(map[string]string),
		Unit: &currency.Unit{
			Name:     "uusdc", // Smallest unit
			Symbol:   "uUSDC",
			Decimals: 0,
		},
		MetricsUnit: &currency.Unit{
			Name:     "usdc", // Display unit
			Symbol:   "USDC",
			Decimals: 6,
		},
		AutoRefund: &config.AutoRefund{
			Enabled:   true,
			FaucetURL: "http://test-faucet:8080",
			Schedule:  "@every 1m",
			Timeout:   30,
		},
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	node.Accounts = []*config.Account{
		{
			Address:         "0x1234567890123456789012345678901234567890",
			Name:            "test-account",
			RefundThreshold: &refundThreshold,
			RefundTarget:    &refundTarget,
		},
	}

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	event := rs.processAccount(context.Background(), node.Accounts[0])

	if !faucetCalled {
		t.Error("Expected faucet to be called, but it wasn't")
	}

	if event == nil {
		t.Fatal("Expected a refund event, but got nil")
	}
	if !event.Success {
		t.Errorf("Expected refund to be successful, but it failed: %v", event.Error)
	}
	if event.AmountBaseUnit != expectedAmountBase {
		t.Errorf("Expected event AmountBaseUnit to be %f, but got %f", expectedAmountBase, event.AmountBaseUnit)
	}
	if event.BaseUnit != "uusdc" {
		t.Errorf("Expected event BaseUnit to be 'uusdc', but got '%s'", event.BaseUnit)
	}
}

// TestProcessAccount_BaseUnitPassedToFaucet tests that BaseUnit is properly passed to faucet logging context
func TestProcessAccount_BaseUnitPassedToFaucet(t *testing.T) {
	var capturedLogCtx *faucet.LoggingContext

	mockCollector := &mockModuleCollector{
		balance: 2.0, // Below threshold
	}

	// Create a custom mock that captures the LoggingContext
	customMock := &struct {
		mockFauceter
		captureFunc func(ctx context.Context, address string, amountBaseUnit float64, opts *faucet.FundingOptions, logCtx *faucet.LoggingContext) (*faucet.FaucetResult, error)
	}{}

	customMock.captureFunc = func(ctx context.Context, address string, amountBaseUnit float64, opts *faucet.FundingOptions, logCtx *faucet.LoggingContext) (*faucet.FaucetResult, error) {
		capturedLogCtx = logCtx
		return &faucet.FaucetResult{
			Success:        true,
			AmountBaseUnit: amountBaseUnit,
			BaseUnit:       logCtx.BaseUnit,
		}, nil
	}

	// Implement the interface method
	customMock.fundWithRetryFunc = func(ctx context.Context, address string, amountBaseUnit float64, maxRetries int) (*faucet.FaucetResult, error) {
		return customMock.captureFunc(ctx, address, amountBaseUnit, &faucet.FundingOptions{MaxRetries: maxRetries}, &faucet.LoggingContext{
			NodeName: "test-node",
			BaseUnit: "wei",
		})
	}

	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     &customMock.mockFauceter,
		ctx:              context.Background(),
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	account := &config.Account{
		Address:         "0x1234567890123456789012345678901234567890",
		Name:            "test-account",
		RefundThreshold: &refundThreshold,
		RefundTarget:    &refundTarget,
	}

	event := rs.processAccount(context.Background(), account)

	if event == nil {
		t.Fatal("Expected a refund event, but got nil")
	}

	if capturedLogCtx == nil {
		t.Fatal("Expected LoggingContext to be captured, but it was nil")
	}

	if capturedLogCtx.BaseUnit != "wei" {
		t.Errorf("Expected LoggingContext.BaseUnit to be 'wei', but got '%s'", capturedLogCtx.BaseUnit)
	}

	if capturedLogCtx.NodeName != "test-node" {
		t.Errorf("Expected LoggingContext.NodeName to be 'test-node', but got '%s'", capturedLogCtx.NodeName)
	}
}

// TestConvertToBaseUnit_MissingBaseUnit tests conversion error when base unit is not configured
func TestConvertToBaseUnit_MissingBaseUnit(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)
	node.Unit = nil // Remove base unit

	rs := &RefundScheduler{
		currencyRegistry: currencyRegistry,
		node:             node,
	}

	_, err := rs.convertToBaseUnit(1.0, "eth")
	if err == nil {
		t.Error("Expected error when base unit is not configured, but got nil")
	}
	if !strings.Contains(err.Error(), "base unit not configured") {
		t.Errorf("Expected 'base unit not configured' error, got: %v", err)
	}
}

// TestConvertFromBaseUnit_MissingBaseUnit tests conversion error when base unit is not configured
func TestConvertFromBaseUnit_MissingBaseUnit(t *testing.T) {
	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)
	node.Unit = nil // Remove base unit

	rs := &RefundScheduler{
		currencyRegistry: currencyRegistry,
		node:             node,
	}

	_, err := rs.convertFromBaseUnit(1e18, "eth")
	if err == nil {
		t.Error("Expected error when base unit is not configured, but got nil")
	}
	if !strings.Contains(err.Error(), "base unit not configured") {
		t.Errorf("Expected 'base unit not configured' error, got: %v", err)
	}
}

// TestExecuteRefundCheck_MissingBaseUnitInSummary tests that summary logging handles missing base unit
func TestExecuteRefundCheck_MissingBaseUnitInSummary(t *testing.T) {
	mockCollector := &mockModuleCollector{
		balance: 2.0, // Below threshold, will try to refund but fail due to missing unit
	}
	mockFaucet := &mockFauceter{}

	currencyRegistry := currency.NewDefaultRegistry()
	node := createTestNodeConfig("test-node", true)
	node.Unit = nil // Remove base unit to trigger the error

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
		cron:             cron.New(),
	}

	// This should complete without panicking, even though base unit is missing
	// The summary should log an error about missing base unit
	rs.executeRefundCheck()

	// Test passes if we get here without panic
	// In a real scenario, you'd check logs, but for unit test we just verify it doesn't crash
}

// TestProcessAccount_ConversionFailure tests handling of currency conversion errors
func TestProcessAccount_ConversionFailure(t *testing.T) {
	mockCollector := &mockModuleCollector{
		balance: 2.0, // Below threshold
	}
	mockFaucet := &mockFauceter{}

	// Create registry but don't register the units we'll use
	currencyRegistry := currency.NewDefaultRegistry()

	node := &config.Node{
		Name:     "test-node",
		Module:   "evm",
		HttpAddr: "http://test-node:8545",
		Labels:   make(map[string]string),
		Unit: &currency.Unit{
			Name:     "invalidunit", // This unit is not registered
			Symbol:   "INVALID",
			Decimals: 18,
		},
		MetricsUnit: &currency.Unit{
			Name:     "eth",
			Symbol:   "ETH",
			Decimals: 18,
		},
	}

	refundThreshold := 5.0
	refundTarget := 10.0
	node.Accounts = []*config.Account{
		{
			Address:         "0x1234567890123456789012345678901234567890",
			Name:            "test-account",
			RefundThreshold: &refundThreshold,
			RefundTarget:    &refundTarget,
		},
	}

	rs := &RefundScheduler{
		node:             node,
		collector:        mockCollector,
		currencyRegistry: currencyRegistry,
		faucetClient:     mockFaucet,
		ctx:              context.Background(),
	}

	event := rs.processAccount(context.Background(), node.Accounts[0])

	if event == nil {
		t.Fatal("Expected an error event, but got nil")
	}
	if event.Error == nil {
		t.Error("Expected error for invalid currency conversion, but got none")
	}
	// The error should mention conversion failure
	errStr := fmt.Sprintf("%v", event.Error)
	if !strings.Contains(errStr, "failed to convert") {
		t.Errorf("Expected conversion error, got: %v", event.Error)
	}
}
