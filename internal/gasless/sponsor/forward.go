package sponsor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"strconv"
	"sync"
	"time"

	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/latch/relayer/internal/signer"
)

// Forward mode: the user reimburses the network fee in XLM or USDC through
// the FeeForwarder contract. The wallet is a contract and can't pay its own
// fee, so the funder still pays the XLM; FeeForwarder collects it back from
// the user in the same transaction.
//
// FeeForwarder.forward(fee_token, fee_amount, max_fee_amount,
// expiration_ledger, target_contract, target_fn, target_args, user, relayer):
//   - the user authorizes (fee_token, max_fee_amount, expiration_ledger,
//     target_contract, target_fn, target_args), with the fee token's approve
//     (when the allowance is short) and the target call beneath it;
//   - the executor (relayer) authorizes all nine arguments, so this service
//     fills in fee_amount (≤ max_fee_amount) and its own address, then signs.

// forwardFn is FeeForwarder's entrypoint.
const forwardFn = "forward"

// Argument positions in forward().
const (
	argFeeToken = iota
	argFeeAmount
	argMaxFee
	argExpiration
	argTarget
	argTargetFn
	argTargetArgs
	argUser
	argRelayer
	forwardArgCount
)

// FeeToken is a token users may pay fees in. Both allowed tokens are SACs
// with 7 decimals, so one stroop of XLM is one unit of either.
type FeeToken struct {
	Contract string `json:"contract"` // SAC C-address
	Symbol   string `json:"symbol"`   // "XLM" or "USDC"
	Native   bool   `json:"native"`   // XLM's own SAC: fee units are stroops, no price needed
}

// PriceSource reports XLM's price in USD. USDC is treated as one dollar.
type PriceSource interface {
	XLMUSD(ctx context.Context) (float64, error)
}

// Forward configures forward mode.
type Forward struct {
	ForwarderID string
	// Executor holds FeeForwarder's executor role and signs the relayer's
	// authorization for every forward().
	Executor signer.Signer
	Tokens   map[string]FeeToken // by contract
	Prices   PriceSource
	// MarginBps is added on top of the network cost before converting:
	// covers resource drift between simulations and price movement.
	MarginBps int64
	// AuthLedgers is how long the executor's signature stays valid.
	AuthLedgers uint32
	// MinXLMUSD and MaxXLMUSD bound a plausible XLM price. A price outside
	// them, or no price at all, is never used: the last good price stands in
	// for up to PriceMaxStale (with an error log and OnPriceFallback each
	// time), then USDC fees are refused. A bad feed must not make USDC fees
	// free or extortionate.
	MinXLMUSD, MaxXLMUSD float64
	PriceMaxStale        time.Duration
	// OnPriceFallback, when set, is told each time the last good price is
	// used ("unavailable" or "out_of_range") or none is left ("refused").
	OnPriceFallback func(reason string)

	mu         sync.Mutex
	lastGood   float64
	lastGoodAt time.Time
}

// xlmUSD returns a usable XLM/USD price: the source's when it is plausible,
// else the last good one while it is fresh enough.
func (f *Forward) xlmUSD(ctx context.Context) (float64, error) {
	price, err := f.Prices.XLMUSD(ctx)
	reason := ""
	switch {
	case err != nil || price <= 0 || math.IsNaN(price) || math.IsInf(price, 0):
		reason = "unavailable"
	case (f.MinXLMUSD > 0 && price < f.MinXLMUSD) || (f.MaxXLMUSD > 0 && price > f.MaxXLMUSD):
		reason = "out_of_range"
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if reason == "" {
		f.lastGood, f.lastGoodAt = price, time.Now()
		return price, nil
	}
	if f.lastGood > 0 && time.Since(f.lastGoodAt) <= f.PriceMaxStale {
		slog.Error("ALERT gasless: XLM price unusable; using the last good price",
			"reason", reason, "price", price, "err", err, "last_good", f.lastGood,
			"age", time.Since(f.lastGoodAt).Round(time.Second), "max_stale", f.PriceMaxStale)
		f.fallback(reason)
		return f.lastGood, nil
	}
	slog.Error("ALERT gasless: XLM price unusable and no recent good price; refusing USDC fees",
		"reason", reason, "price", price, "err", err, "min", f.MinXLMUSD, "max", f.MaxXLMUSD)
	f.fallback("refused")
	return 0, fmt.Errorf("%w: XLM/USD %v (%s)", ErrPriceUnavailable, price, reason)
}

func (f *Forward) fallback(reason string) {
	if f.OnPriceFallback != nil {
		f.OnPriceFallback(reason)
	}
}

var (
	// ErrFeeTooLow: the user's signed max_fee_amount doesn't cover the
	// current network cost. Nothing was sent; quote again and re-sign.
	ErrFeeTooLow = errors.New("max_fee_amount does not cover the network fee")
	// ErrPriceUnavailable: no XLM price to convert a USDC fee with.
	ErrPriceUnavailable = errors.New("fee price unavailable")
)

// forwardCall is a validated forward() invocation.
type forwardCall struct {
	args       []xdr.ScVal
	token      FeeToken
	maxFee     int64
	user       string
	target     string
	targetFn   string
	targetArgs xdr.ScVal
}

// sep41DebitFns are SEP-41 calls that move or approve tokens from a source
// address. The index is the argument that holds that source/owner.
var sep41DebitFns = map[string]int{
	"transfer":      0,
	"burn":          0,
	"approve":       0,
	"transfer_from": 1,
	"burn_from":     1,
}

// sep41ArgCount is the exact SEP-41 arity of each debit function.
var sep41ArgCount = map[string]int{
	"transfer":      3,
	"burn":          2,
	"approve":       4,
	"transfer_from": 4,
	"burn_from":     3,
}

// parseForward checks a call is forward() on the configured FeeForwarder
// for wallet, paid in an allowed token.
func (f *Forward) parseForward(call Call, wallet string) (forwardCall, error) {
	if call.Contract != f.ForwarderID || call.Function != forwardFn {
		return forwardCall{}, invalid("forward mode must invoke %s.%s", f.ForwarderID, forwardFn)
	}
	args := call.HostFunction.MustInvokeContract().Args
	if len(args) != forwardArgCount {
		return forwardCall{}, invalid("forward() takes %d arguments, got %d", forwardArgCount, len(args))
	}
	token, err := scAddr(args[argFeeToken])
	if err != nil {
		return forwardCall{}, invalid("fee_token: %v", err)
	}
	ft, ok := f.Tokens[token]
	if !ok {
		return forwardCall{}, invalid("fee_token %s is not an accepted fee token", token)
	}
	maxFee, err := scI128(args[argMaxFee])
	if err != nil || maxFee <= 0 {
		return forwardCall{}, invalid("max_fee_amount must be a positive i128")
	}
	if args[argExpiration].Type != xdr.ScValTypeScvU32 {
		return forwardCall{}, invalid("expiration_ledger must be a u32")
	}
	target, err := scAddr(args[argTarget])
	if err != nil {
		return forwardCall{}, invalid("target_contract: %v", err)
	}
	if args[argTargetFn].Type != xdr.ScValTypeScvSymbol || args[argTargetFn].Sym == nil {
		return forwardCall{}, invalid("target_fn must be a symbol")
	}
	targetFn := string(*args[argTargetFn].Sym)
	targetArgs, err := scVec(args[argTargetArgs])
	if err != nil {
		return forwardCall{}, invalid("target_args: %v", err)
	}
	if err := f.checkTarget(target, targetFn, targetArgs); err != nil {
		return forwardCall{}, err
	}
	user, err := scAddr(args[argUser])
	if err != nil || user != wallet {
		return forwardCall{}, invalid("user must be the request's wallet")
	}
	// fee_amount and relayer are this service's to set; any value is replaced.
	return forwardCall{
		args: args, token: ft, maxFee: maxFee, user: user,
		target: target, targetFn: targetFn, targetArgs: args[argTargetArgs],
	}, nil
}

// checkTarget refuses a forward() whose inner call could spend the
// FeeForwarder's collected fees or the executor's own balances. Finding #4
// on the contract is the same rule: the forwarder must never be the
// target, and a token debit must not name the forwarder or the executor
// as the source.
func (f *Forward) checkTarget(target, fn string, args []xdr.ScVal) error {
	if target == f.ForwarderID {
		return invalid("target_contract must not be the FeeForwarder")
	}
	_, feeToken := f.Tokens[target]
	srcIdx, debit := sep41DebitFns[fn]
	if feeToken && !debit {
		return invalid("fee token %s only allows transfer, burn, approve, transfer_from, or burn_from", target)
	}
	if !debit {
		return nil
	}
	if n := sep41ArgCount[fn]; len(args) != n {
		return invalid("target %s takes %d arguments, got %d", fn, n, len(args))
	}
	src, err := scAddr(args[srcIdx])
	if err != nil {
		return invalid("target %s source: %v", fn, err)
	}
	if src == f.ForwarderID || src == f.Executor.Address() {
		return invalid("target %s must not debit the FeeForwarder or the executor", fn)
	}
	return nil
}

// withFee returns the host function with fee_amount and relayer filled in.
func (f *Forward) withFee(call Call, feeAmount int64) (xdr.HostFunction, error) {
	inv := call.HostFunction.MustInvokeContract()
	args := append([]xdr.ScVal(nil), inv.Args...)
	args[argFeeAmount] = i128(feeAmount)
	relayer, err := accountScVal(f.Executor.Address())
	if err != nil {
		return xdr.HostFunction{}, err
	}
	args[argRelayer] = relayer
	inv.Args = args
	return xdr.HostFunction{Type: xdr.HostFunctionTypeHostFunctionTypeInvokeContract, InvokeContract: &inv}, nil
}

// FeeInToken converts a cost in stroops to the token's units, adding the
// margin and rounding up.
func (f *Forward) FeeInToken(ctx context.Context, token FeeToken, stroops int64) (int64, error) {
	if stroops < 0 {
		return 0, fmt.Errorf("negative cost %d", stroops)
	}
	// Big integers throughout: stroops × (10,000 + margin) can pass int64.
	withMargin := new(big.Rat).SetFrac(
		new(big.Int).Mul(big.NewInt(stroops), big.NewInt(10_000+f.MarginBps)),
		big.NewInt(10_000))
	if !token.Native {
		price, err := f.xlmUSD(ctx)
		if err != nil {
			return 0, err
		}
		// The shortest decimal form, not SetFloat64: 0.2 as a float64 is a
		// hair above 0.2, which would round every fee up by a unit.
		p, ok := new(big.Rat).SetString(strconv.FormatFloat(price, 'f', -1, 64))
		if !ok {
			return 0, fmt.Errorf("%w: bad price %v", ErrPriceUnavailable, price)
		}
		withMargin.Mul(withMargin, p)
	}
	// Ceil: never charge less than the cost because of rounding.
	q, r := new(big.Int).QuoRem(withMargin.Num(), withMargin.Denom(), new(big.Int))
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, fmt.Errorf("fee overflows: %s", q)
	}
	return max(q.Int64(), 1), nil
}

// signExecutorEntry signs a recorded executor authorization entry, valid
// until expirationLedger. The signature is the account format soroban
// expects for a G-address: Vec[Map{public_key: Bytes, signature: Bytes}].
func signExecutorEntry(ctx context.Context, s signer.Signer, passphrase string, entry xdr.SorobanAuthorizationEntry, expirationLedger uint32) (xdr.SorobanAuthorizationEntry, error) {
	if entry.Credentials.Type != xdr.SorobanCredentialsTypeSorobanCredentialsAddress || entry.Credentials.Address == nil {
		return xdr.SorobanAuthorizationEntry{}, errors.New("executor entry must use address credentials")
	}
	if len(entry.RootInvocation.SubInvocations) != 0 {
		return xdr.SorobanAuthorizationEntry{}, errors.New("executor entry must not authorize sub-invocations")
	}
	creds := *entry.Credentials.Address
	creds.SignatureExpirationLedger = xdr.Uint32(expirationLedger)

	preimage := xdr.HashIdPreimage{
		Type: xdr.EnvelopeTypeEnvelopeTypeSorobanAuthorization,
		SorobanAuthorization: &xdr.HashIdPreimageSorobanAuthorization{
			NetworkId:                 xdr.Hash(sha256.Sum256([]byte(passphrase))),
			Nonce:                     creds.Nonce,
			SignatureExpirationLedger: creds.SignatureExpirationLedger,
			Invocation:                entry.RootInvocation,
		},
	}
	raw, err := preimage.MarshalBinary()
	if err != nil {
		return xdr.SorobanAuthorizationEntry{}, fmt.Errorf("encode auth preimage: %w", err)
	}
	sig, err := s.Sign(ctx, sha256.Sum256(raw))
	if err != nil {
		return xdr.SorobanAuthorizationEntry{}, fmt.Errorf("sign executor auth: %w", err)
	}
	pub, err := strkey.Decode(strkey.VersionByteAccountID, s.Address())
	if err != nil {
		return xdr.SorobanAuthorizationEntry{}, fmt.Errorf("executor public key: %w", err)
	}
	pubSym, sigSym := xdr.ScSymbol("public_key"), xdr.ScSymbol("signature")
	pubBytes, sigBytes := xdr.ScBytes(pub), xdr.ScBytes(sig)
	m := xdr.ScMap{
		{Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &pubSym}, Val: xdr.ScVal{Type: xdr.ScValTypeScvBytes, Bytes: &pubBytes}},
		{Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &sigSym}, Val: xdr.ScVal{Type: xdr.ScValTypeScvBytes, Bytes: &sigBytes}},
	}
	mp := &m
	vec := xdr.ScVec{{Type: xdr.ScValTypeScvMap, Map: &mp}}
	vp := &vec
	creds.Signature = xdr.ScVal{Type: xdr.ScValTypeScvVec, Vec: &vp}

	signed := entry
	signed.Credentials = xdr.SorobanCredentials{Type: xdr.SorobanCredentialsTypeSorobanCredentialsAddress, Address: &creds}
	return signed, nil
}

// setRootFeeAmount rewrites fee_amount in an executor entry recorded with a
// placeholder, so the signature covers the amount actually charged.
func setRootFeeAmount(entry xdr.SorobanAuthorizationEntry, feeAmount int64) (xdr.SorobanAuthorizationEntry, error) {
	fn := entry.RootInvocation.Function
	if fn.Type != xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeContractFn || fn.ContractFn == nil ||
		string(fn.ContractFn.FunctionName) != forwardFn || len(fn.ContractFn.Args) != forwardArgCount {
		return xdr.SorobanAuthorizationEntry{}, errors.New("executor entry is not a forward() authorization")
	}
	if len(entry.RootInvocation.SubInvocations) != 0 {
		return xdr.SorobanAuthorizationEntry{}, errors.New("executor entry must not authorize sub-invocations")
	}
	inv := *fn.ContractFn
	args := append([]xdr.ScVal(nil), inv.Args...)
	args[argFeeAmount] = i128(feeAmount)
	inv.Args = args
	out := entry
	out.RootInvocation.Function.ContractFn = &inv
	return out, nil
}

// ── ScVal helpers ────────────────────────────────────────────────────────────

// validateExecutorEntry refuses to sign a recorded executor authorization
// that is not exactly FeeForwarder.forward(...) for this request, with the
// executor as relayer and no nested calls. A nested xlm.transfer from the
// executor would otherwise be covered by the same signature.
func (f *Forward) validateExecutorEntry(entry xdr.SorobanAuthorizationEntry, fc forwardCall) error {
	addr, err := authAddress(entry.Credentials)
	if err != nil {
		return fmt.Errorf("executor entry: %w", err)
	}
	if addr != f.Executor.Address() {
		return fmt.Errorf("executor entry authorizes %s, want %s", addr, f.Executor.Address())
	}
	if n := len(entry.RootInvocation.SubInvocations); n != 0 {
		return fmt.Errorf("executor entry has %d sub-invocations, want none", n)
	}
	fn := entry.RootInvocation.Function
	if fn.Type != xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeContractFn || fn.ContractFn == nil {
		return errors.New("executor entry is not a contract call")
	}
	inv := fn.ContractFn
	contract, err := scAddressString(inv.ContractAddress)
	if err != nil || contract != f.ForwarderID {
		return fmt.Errorf("executor entry targets %s, want FeeForwarder %s", contract, f.ForwarderID)
	}
	if string(inv.FunctionName) != forwardFn {
		return fmt.Errorf("executor entry invokes %s, want %s", inv.FunctionName, forwardFn)
	}
	if len(inv.Args) != forwardArgCount {
		return fmt.Errorf("executor entry has %d arguments, want %d", len(inv.Args), forwardArgCount)
	}
	relayer, err := scAddr(inv.Args[argRelayer])
	if err != nil || relayer != f.Executor.Address() {
		return errors.New("executor entry relayer argument is not the executor")
	}
	return matchForwardArgs(inv.Args, fc)
}

// matchForwardArgs checks that simulation recorded the same user-authorized
// fields the request was validated with, so a substituted inner call cannot
// be signed.
func matchForwardArgs(args []xdr.ScVal, fc forwardCall) error {
	user, err := scAddr(args[argUser])
	if err != nil || user != fc.user {
		return errors.New("simulated forward user does not match the request")
	}
	token, err := scAddr(args[argFeeToken])
	if err != nil || token != fc.token.Contract {
		return errors.New("simulated forward fee_token does not match the request")
	}
	target, err := scAddr(args[argTarget])
	if err != nil || target != fc.target {
		return errors.New("simulated forward target_contract does not match the request")
	}
	if args[argTargetFn].Type != xdr.ScValTypeScvSymbol || args[argTargetFn].Sym == nil || string(*args[argTargetFn].Sym) != fc.targetFn {
		return errors.New("simulated forward target_fn does not match the request")
	}
	if !scValEqual(args[argTargetArgs], fc.targetArgs) {
		return errors.New("simulated forward target_args do not match the request")
	}
	maxFee, err := scI128(args[argMaxFee])
	if err != nil || maxFee != fc.maxFee {
		return errors.New("simulated forward max_fee_amount does not match the request")
	}
	if !scValEqual(args[argExpiration], fc.args[argExpiration]) {
		return errors.New("simulated forward expiration_ledger does not match the request")
	}
	return nil
}

func scValEqual(a, b xdr.ScVal) bool {
	ab, errA := a.MarshalBinary()
	bb, errB := b.MarshalBinary()
	return errA == nil && errB == nil && bytes.Equal(ab, bb)
}

func scVec(v xdr.ScVal) ([]xdr.ScVal, error) {
	if v.Type != xdr.ScValTypeScvVec || v.Vec == nil || *v.Vec == nil {
		return nil, errors.New("not a vec")
	}
	return []xdr.ScVal(**v.Vec), nil
}

func scAddr(v xdr.ScVal) (string, error) {
	if v.Type != xdr.ScValTypeScvAddress || v.Address == nil {
		return "", errors.New("not an address")
	}
	return scAddressString(*v.Address)
}

func scI128(v xdr.ScVal) (int64, error) {
	if v.Type != xdr.ScValTypeScvI128 || v.I128 == nil {
		return 0, errors.New("not an i128")
	}
	if v.I128.Hi != 0 || uint64(v.I128.Lo) > math.MaxInt64 {
		return 0, errors.New("i128 out of range")
	}
	return int64(v.I128.Lo), nil
}

func i128(n int64) xdr.ScVal {
	return xdr.ScVal{Type: xdr.ScValTypeScvI128, I128: &xdr.Int128Parts{Hi: 0, Lo: xdr.Uint64(n)}}
}

func accountScVal(g string) (xdr.ScVal, error) {
	aid, err := xdr.AddressToAccountId(g)
	if err != nil {
		return xdr.ScVal{}, fmt.Errorf("account %s: %w", g, err)
	}
	return xdr.ScVal{Type: xdr.ScValTypeScvAddress, Address: &xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeAccount, AccountId: &aid}}, nil
}
