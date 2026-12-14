package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/stellar/go-stellar-sdk/amount"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/strkey"

	"github.com/latch/relayer/internal/gasless/keys"
)

// Gasless is the gasless sponsor's configuration (cmd/gasless).
//
// Key model: one executor (holds the FeeForwarder `executor` role and signs
// the relayer's authorization entry), one funder (pays every fee-bump; holds
// the XLM float), and N channel accounts derived from CHANNEL_SEED (powerless
// transaction sources, one in-flight transaction each).
type Gasless struct {
	Common

	FeeForwarderID string // C-address of the FeeForwarder contract

	Executor *keypair.Full
	Funder   *keypair.Full
	Channels []keys.Channel

	FunderMinStroops     int64 // below this, sponsorship is refused
	ChannelMinStroops    int64 // below this, a channel is taken out of rotation
	BalanceCheckInterval time.Duration

	InstanceID string // identifies this process in channel leases

	// SponsoredCalls is the raw SPONSORED_CALLS list: the only calls Latch
	// pays for (a new wallet's setup and the owner's rule changes),
	// "CONTRACT:function" or "wallet:function".
	SponsoredCalls string
	// Sponsorship caps.
	SponsorMaxTxPerWallet      int
	SponsorMaxStroopsPerWallet int64
	SponsorMaxStroopsPerDay    int64
	// SponsorMaxRuleChangesPerWalletPerDay caps sponsored rule changes per
	// wallet over a rolling 24h, separately from the lifetime setup cap.
	SponsorMaxRuleChangesPerWalletPerDay int
	// MaxInclusionFeeStroops caps the per-operation inclusion fee bid.
	MaxInclusionFeeStroops int64
	// SyncWait is how long POST /gasless/submit waits for a final outcome
	// before answering 202 and leaving the caller to poll.
	SyncWait time.Duration

	// Forward mode (user pays the fee in XLM or USDC through FeeForwarder).
	ForwardEnabled bool
	// USDCContractID is the USDC SAC users may pay fees in; empty means XLM
	// only. XLM's SAC is derived from the network passphrase.
	USDCContractID string
	// FeeMarginBps is added to the network cost before converting it into
	// the fee token (resource drift, price movement).
	FeeMarginBps int64
	// ExecutorAuthLedgers is how long the executor's forward() signature
	// stays valid.
	ExecutorAuthLedgers int
	// XLMUSDPrice, when set, is used instead of CoinGecko (testnet has no
	// market price).
	XLMUSDPrice float64
	// CoinGeckoPriceURL is where the XLM price is read; CoinGeckoAPIKey is an
	// optional demo key, so the relayer isn't on the shared keyless limit.
	CoinGeckoPriceURL string
	CoinGeckoAPIKey   string
	// XLMUSDMin/Max bound a plausible XLM price; outside them USDC fees are
	// refused instead of priced.
	XLMUSDMin, XLMUSDMax float64
	// PriceMaxStale is how long the last good XLM price stands in when the
	// source is unavailable or implausible, before USDC fees are refused.
	PriceMaxStale time.Duration
	// Forward exposure: a forward that fails on-chain isn't reimbursed.
	ForwardMaxFailuresPerWallet int           // failed forwards per wallet within ForwardFailureWindow
	ForwardFailureWindow        time.Duration // rolling window for the failure cap
	ForwardMaxInFlightPerWallet int           // pending/unconfirmed forwards per wallet at once
	// ForwardLossAlertStroops logs an error when unreimbursed losses across
	// all wallets pass it over 24h. An alert only: nothing is refused.
	ForwardLossAlertStroops int64
	// ForwarderSweepAlertUnits logs an alert when FeeForwarder holds more
	// than this many units (7 decimals) of a fee token: collected fees the
	// manager should sweep back to the funder. 0 disables the alert.
	ForwarderSweepAlertUnits int64
}

// forbiddenInGasless are deposit-bridge settings. The gasless process must
// never hold a pool key: a leaked pool key drains user deposits, so it stays
// in the deposit process only.
var forbiddenInGasless = []string{"POOL_ADDRESS_", "POOL_PRIVATE_KEY_", "RECOVERY_ADDRESS"}

// GaslessEnvFile is the gasless service's local env file — separate from the
// deposit bridge's .env so the two never share keys by accident. The name
// ends in ".env" so the existing *.env gitignore rule covers it.
const GaslessEnvFile = "gasless.env"

// LoadGasless reads the gasless service's settings from the environment (and
// an optional gasless.env file).
func LoadGasless() (*Gasless, error) {
	godotenv.Load(GaslessEnvFile)

	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		for _, prefix := range forbiddenInGasless {
			if strings.HasPrefix(name, prefix) {
				return nil, fmt.Errorf("%s is set: pool keys and deposit settings must not be present in the gasless service", name)
			}
		}
	}

	common, err := loadCommon("4001", "latch_gasless")
	if err != nil {
		return nil, err
	}
	cfg := &Gasless{Common: common, FeeForwarderID: os.Getenv("FEE_FORWARDER_CONTRACT_ID")}

	if !strkey.IsValidContractAddress(cfg.FeeForwarderID) {
		return nil, errors.New("FEE_FORWARDER_CONTRACT_ID is required and must be a C-address")
	}
	if cfg.Executor, err = loadKeypair("EXECUTOR"); err != nil {
		return nil, err
	}
	if cfg.Funder, err = loadKeypair("FUNDER"); err != nil {
		return nil, err
	}
	if cfg.Executor.Address() == cfg.Funder.Address() {
		return nil, errors.New("EXECUTOR and FUNDER must be different accounts")
	}

	seed, err := hex.DecodeString(os.Getenv("CHANNEL_SEED"))
	if err != nil || len(seed) < keys.MinSeedBytes {
		return nil, fmt.Errorf("CHANNEL_SEED is required: hex, at least %d bytes (generate with: openssl rand -hex 32)", keys.MinSeedBytes)
	}
	count, err := envInt("CHANNEL_COUNT", 0)
	if err != nil || count == 0 {
		return nil, errors.New("CHANNEL_COUNT is required and must be a positive integer")
	}
	if cfg.Channels, err = keys.DeriveChannels(seed, count); err != nil {
		return nil, err
	}
	for _, ch := range cfg.Channels {
		if a := ch.Address(); a == cfg.Executor.Address() || a == cfg.Funder.Address() {
			return nil, fmt.Errorf("channel %d derives to the executor or funder address; use a different CHANNEL_SEED", ch.Index)
		}
	}

	if cfg.FunderMinStroops, err = envXLM("FUNDER_MIN_XLM", "50"); err != nil {
		return nil, err
	}
	// Channels never pay fees (the funder does, via fee-bump); they only need
	// to exist, which takes the 2 × 0.5 XLM base reserve.
	if cfg.ChannelMinStroops, err = envXLM("CHANNEL_MIN_XLM", "1"); err != nil {
		return nil, err
	}
	if cfg.BalanceCheckInterval, err = envSeconds("BALANCE_CHECK_SECONDS", 60); err != nil {
		return nil, err
	}

	cfg.InstanceID = os.Getenv("INSTANCE_ID")
	if cfg.InstanceID == "" {
		host, _ := os.Hostname()
		cfg.InstanceID = fmt.Sprintf("%s-%d", host, os.Getpid())
	}

	// Sponsorship: what Latch pays for, and how much.
	cfg.SponsoredCalls = os.Getenv("SPONSORED_CALLS")
	if strings.TrimSpace(cfg.SponsoredCalls) == "" {
		return nil, errors.New("SPONSORED_CALLS is required: the calls Latch pays for, e.g. CFACTORY...:create_account,wallet:add_context_rule,wallet:add_signer")
	}
	if cfg.SponsorMaxTxPerWallet, err = envInt("SPONSOR_MAX_TX_PER_WALLET", 5); err != nil || cfg.SponsorMaxTxPerWallet <= 0 {
		return nil, errors.New("SPONSOR_MAX_TX_PER_WALLET must be a positive integer")
	}
	if cfg.SponsorMaxRuleChangesPerWalletPerDay, err = envInt("SPONSOR_MAX_RULE_CHANGES_PER_WALLET_PER_DAY", 10); err != nil || cfg.SponsorMaxRuleChangesPerWalletPerDay <= 0 {
		return nil, errors.New("SPONSOR_MAX_RULE_CHANGES_PER_WALLET_PER_DAY must be a positive integer")
	}
	if cfg.SponsorMaxStroopsPerWallet, err = envXLM("SPONSOR_MAX_XLM_PER_WALLET", "2"); err != nil {
		return nil, err
	}
	if cfg.SponsorMaxStroopsPerDay, err = envXLM("SPONSOR_MAX_XLM_PER_DAY", "200"); err != nil {
		return nil, err
	}
	maxInclusion, err := envInt("MAX_INCLUSION_FEE_STROOPS", 20_000)
	if err != nil || maxInclusion < 100 {
		return nil, errors.New("MAX_INCLUSION_FEE_STROOPS must be an integer of at least 100")
	}
	cfg.MaxInclusionFeeStroops = int64(maxInclusion)
	if cfg.SyncWait, err = envSeconds("SPONSOR_SYNC_WAIT_SECONDS", 20); err != nil {
		return nil, err
	}
	if err := loadForward(cfg); err != nil {
		return nil, err
	}
	// The HTTP server's write timeout is 30s: answer well before it.
	if cfg.SyncWait > 25*time.Second {
		return nil, errors.New("SPONSOR_SYNC_WAIT_SECONDS must be at most 25")
	}
	return cfg, nil
}

// loadKeypair reads <PREFIX>_ADDRESS and <PREFIX>_PRIVATE_KEY and checks they match.
func loadKeypair(prefix string) (*keypair.Full, error) {
	addr := os.Getenv(prefix + "_ADDRESS")
	seed := os.Getenv(prefix + "_PRIVATE_KEY")
	if addr == "" || seed == "" {
		return nil, fmt.Errorf("%s_ADDRESS and %s_PRIVATE_KEY are required", prefix, prefix)
	}
	kp, err := keypair.ParseFull(seed)
	if err != nil {
		return nil, fmt.Errorf("%s_PRIVATE_KEY is invalid: %w", prefix, err)
	}
	if kp.Address() != addr {
		return nil, fmt.Errorf("%s_ADDRESS does not match %s_PRIVATE_KEY", prefix, prefix)
	}
	return kp, nil
}

// envXLM parses a decimal XLM amount ("50", "1.5") into stroops.
func envXLM(key, fallback string) (int64, error) {
	v := getEnv(key, fallback)
	stroops, err := amount.ParseInt64(v)
	if err != nil || stroops <= 0 {
		return 0, fmt.Errorf("%s must be a positive XLM amount, got %q", key, v)
	}
	return stroops, nil
}

// loadForward reads forward-mode settings.
func loadForward(cfg *Gasless) error {
	cfg.ForwardEnabled = getEnv("FORWARD_ENABLED", "true") == "true"
	cfg.USDCContractID = os.Getenv("USDC_CONTRACT_ID")
	if cfg.USDCContractID != "" && !strkey.IsValidContractAddress(cfg.USDCContractID) {
		return errors.New("USDC_CONTRACT_ID must be the USDC SAC's C-address")
	}
	margin, err := envInt("FEE_MARGIN_BPS", 2500)
	if err != nil || margin < 0 || margin > 50_000 {
		return errors.New("FEE_MARGIN_BPS must be an integer between 0 and 50000")
	}
	cfg.FeeMarginBps = int64(margin)
	if cfg.ExecutorAuthLedgers, err = envInt("EXECUTOR_AUTH_LEDGERS", 60); err != nil || cfg.ExecutorAuthLedgers < 10 {
		return errors.New("EXECUTOR_AUTH_LEDGERS must be an integer of at least 10")
	}
	if v := os.Getenv("XLM_USD_PRICE"); v != "" {
		p, err := strconv.ParseFloat(v, 64)
		if err != nil || p <= 0 {
			return fmt.Errorf("XLM_USD_PRICE must be a positive number, got %q", v)
		}
		cfg.XLMUSDPrice = p
	}
	if cfg.XLMUSDMin, err = envFloat("XLM_USD_MIN", 0.01); err != nil {
		return err
	}
	if cfg.XLMUSDMax, err = envFloat("XLM_USD_MAX", 10); err != nil {
		return err
	}
	if cfg.XLMUSDMin >= cfg.XLMUSDMax {
		return errors.New("XLM_USD_MIN must be below XLM_USD_MAX")
	}
	if cfg.XLMUSDPrice > 0 && (cfg.XLMUSDPrice < cfg.XLMUSDMin || cfg.XLMUSDPrice > cfg.XLMUSDMax) {
		return fmt.Errorf("XLM_USD_PRICE %v is outside [XLM_USD_MIN, XLM_USD_MAX]", cfg.XLMUSDPrice)
	}
	staleMin, err := envInt("PRICE_MAX_STALE_MINUTES", 30)
	if err != nil || staleMin < 0 {
		return errors.New("PRICE_MAX_STALE_MINUTES must be a non-negative integer")
	}
	cfg.PriceMaxStale = time.Duration(staleMin) * time.Minute
	if cfg.ForwardMaxFailuresPerWallet, err = envInt("FORWARD_MAX_FAILURES_PER_WALLET", 24); err != nil || cfg.ForwardMaxFailuresPerWallet <= 0 {
		return errors.New("FORWARD_MAX_FAILURES_PER_WALLET must be a positive integer")
	}
	windowHours, err := envInt("FORWARD_FAILURE_WINDOW_HOURS", 6)
	if err != nil || windowHours <= 0 {
		return errors.New("FORWARD_FAILURE_WINDOW_HOURS must be a positive integer")
	}
	cfg.ForwardFailureWindow = time.Duration(windowHours) * time.Hour
	if cfg.ForwardMaxInFlightPerWallet, err = envInt("FORWARD_MAX_IN_FLIGHT_PER_WALLET", 5); err != nil || cfg.ForwardMaxInFlightPerWallet <= 0 {
		return errors.New("FORWARD_MAX_IN_FLIGHT_PER_WALLET must be a positive integer")
	}
	if cfg.ForwardLossAlertStroops, err = envXLM("FORWARD_LOSS_ALERT_XLM_PER_DAY", "50"); err != nil {
		return err
	}
	sweep := getEnv("FORWARDER_SWEEP_ALERT", "10")
	if cfg.ForwarderSweepAlertUnits, err = amount.ParseInt64(sweep); err != nil || cfg.ForwarderSweepAlertUnits < 0 {
		return fmt.Errorf("FORWARDER_SWEEP_ALERT must be a non-negative token amount, got %q", sweep)
	}
	cfg.CoinGeckoPriceURL = getEnv("COINGECKO_PRICE_URL",
		"https://api.coingecko.com/api/v3/simple/price?ids=stellar&vs_currencies=usd&include_last_updated_at=true")
	cfg.CoinGeckoAPIKey = os.Getenv("COINGECKO_API_KEY")
	return nil
}
