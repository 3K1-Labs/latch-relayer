package sponsor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// maxPriceBody bounds a CoinGecko response read.
const maxPriceBody = 64 << 10

// maxPriceAge is how old CoinGecko's own last update may be before its price
// is refused: a stalled feed must not look healthy.
const maxPriceAge = 10 * time.Minute

// FixedPrice is a configured XLM/USD price. For testnet, where no market
// price exists, and for tests.
type FixedPrice float64

func (p FixedPrice) XLMUSD(context.Context) (float64, error) { return float64(p), nil }

// CoinGeckoPrice reads XLM/USD from CoinGecko's simple/price endpoint,
// caching it for TTL. A failed refresh is an error: Forward decides whether
// the last good price may stand in, and alerts when it does.
type CoinGeckoPrice struct {
	URL    string // e.g. https://api.coingecko.com/api/v3/simple/price?ids=stellar&vs_currencies=usd&include_last_updated_at=true
	APIKey string // optional demo key, sent as x-cg-demo-api-key; keyless calls share a low public rate limit
	TTL    time.Duration
	Client *http.Client

	mu      sync.Mutex
	price   float64
	fetched time.Time
}

func (s *CoinGeckoPrice) XLMUSD(ctx context.Context) (float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.price > 0 && time.Since(s.fetched) < s.TTL {
		return s.price, nil
	}
	p, err := s.fetch(ctx)
	if err != nil {
		return 0, err
	}
	s.price, s.fetched = p, time.Now()
	return p, nil
}

func (s *CoinGeckoPrice) fetch(ctx context.Context) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if s.APIKey != "" {
		req.Header.Set("x-cg-demo-api-key", s.APIKey)
	}
	client := s.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("coingecko: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("coingecko: status %d", resp.StatusCode)
	}
	var body struct {
		Stellar *struct {
			USD           *float64 `json:"usd"`
			LastUpdatedAt int64    `json:"last_updated_at"`
		} `json:"stellar"`
	}
	// The response is tens of bytes; never read more than maxPriceBody.
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxPriceBody)).Decode(&body); err != nil {
		return 0, fmt.Errorf("coingecko: decode: %w", err)
	}
	if body.Stellar == nil || body.Stellar.USD == nil || *body.Stellar.USD <= 0 {
		return 0, errors.New("coingecko: no XLM price")
	}
	if body.Stellar.LastUpdatedAt <= 0 {
		return 0, errors.New("coingecko: no last_updated_at")
	}
	if age := time.Since(time.Unix(body.Stellar.LastUpdatedAt, 0)); age > maxPriceAge {
		return 0, fmt.Errorf("coingecko: XLM price is %s old", age.Round(time.Second))
	}
	return *body.Stellar.USD, nil
}

// Quote is what latch-api needs to build a forward() call the user signs.
type Quote struct {
	FeeForwarder string `json:"fee_forwarder"`
	// Relayer is the executor address to pass as forward()'s relayer
	// argument. This service rewrites it anyway.
	Relayer  string `json:"relayer"`
	FeeToken string `json:"fee_token"`
	Symbol   string `json:"symbol"`
	// MaxFeeAmount is the max_fee_amount to sign, in the token's units (7
	// decimals). It covers the highest inclusion fee this service will bid,
	// so a later surge can't push the real fee above it. The user is charged
	// the actual cost, usually much less.
	MaxFeeAmount int64 `json:"max_fee_amount"`
}

// MaxResourceFeeStroops bounds the resource fee a quote accepts: 100 XLM,
// far above any real Soroban transaction, and far below where the fee math
// could overflow.
const MaxResourceFeeStroops = 1_000_000_000

// Quote prices the most a forward() whose simulation reported resourceFee
// stroops can cost, in token.
func (s *Submitter) Quote(ctx context.Context, token string, resourceFee int64) (Quote, error) {
	f := s.Forward
	if f == nil {
		return Quote{}, ErrForwardNotBuilt
	}
	ft, ok := f.Tokens[token]
	if !ok {
		return Quote{}, invalid("fee_token %s is not an accepted fee token", token)
	}
	if resourceFee < 0 || resourceFee > MaxResourceFeeStroops {
		return Quote{}, invalid("resource_fee_stroops must be between 0 and %d", MaxResourceFeeStroops)
	}
	maxFee, err := f.FeeInToken(ctx, ft, s.maxBid(resourceFee))
	if err != nil {
		return Quote{}, err
	}
	return Quote{
		FeeForwarder: f.ForwarderID,
		Relayer:      f.Executor.Address(),
		FeeToken:     ft.Contract,
		Symbol:       ft.Symbol,
		MaxFeeAmount: maxFee,
	}, nil
}

// FeeTokens lists the accepted fee tokens.
func (s *Submitter) FeeTokens() []FeeToken {
	if s.Forward == nil {
		return nil
	}
	out := make([]FeeToken, 0, len(s.Forward.Tokens))
	for _, t := range s.Forward.Tokens {
		out = append(out, t)
	}
	return out
}

// SponsoredCalls returns the SPONSORED_CALLS policy, so latch-api can check
// its own list of calls to sponsor against it.
func (s *Submitter) SponsoredCalls() []string { return s.Policy.Calls() }

// ForwardAddresses returns the FeeForwarder and the executor (forward()'s
// relayer argument), or empty strings when forward mode is off.
func (s *Submitter) ForwardAddresses() (feeForwarder, relayer string) {
	if s.Forward == nil {
		return "", ""
	}
	return s.Forward.ForwarderID, s.Forward.Executor.Address()
}
