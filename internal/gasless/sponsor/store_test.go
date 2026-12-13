package sponsor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/latch/relayer/internal/testdb"
	"github.com/latch/relayer/migrations"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	db := testdb.New(t)
	if err := migrations.Run(context.Background(), db, migrations.Gasless); err != nil {
		t.Fatal(err)
	}
	return NewStore(db)
}

func reservation(id, wallet string, fee int64) Reservation {
	return Reservation{RequestID: id, PayloadHash: "h-" + id, Wallet: wallet, Mode: ModeSponsored,
		Contract: "C", Function: "add_context_rule", MaxFeeStroops: fee}
}

var roomy = Limits{MaxTxPerWallet: 100, MaxStroopsPerWallet: 1 << 40, MaxStroopsPerDay: 1 << 40}

func TestStore_ReserveIsIdempotent(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	rec, existing, err := s.Reserve(ctx, reservation("req_1", "W", 100), roomy)
	if err != nil || existing || rec.Status != StatusPending {
		t.Fatalf("first: %+v existing=%v err=%v", rec, existing, err)
	}
	rec, existing, err = s.Reserve(ctx, reservation("req_1", "W", 100), roomy)
	if err != nil || !existing || rec.RequestID != "req_1" {
		t.Fatalf("repeat: %+v existing=%v err=%v", rec, existing, err)
	}
	other := reservation("req_1", "W", 100)
	other.PayloadHash = "different"
	if _, _, err := s.Reserve(ctx, other, roomy); !errors.Is(err, ErrConflict) {
		t.Fatalf("different body: err = %v", err)
	}
}

func TestStore_WalletCaps(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	lim := Limits{MaxTxPerWallet: 2, MaxStroopsPerWallet: 1_000, MaxStroopsPerDay: 1 << 40}

	if _, _, err := s.Reserve(ctx, reservation("a1", "A", 400), lim); err != nil {
		t.Fatal(err)
	}
	// Spend: 400 reserved + 700 > 1,000.
	if _, _, err := s.Reserve(ctx, reservation("a2", "A", 700), lim); !errors.Is(err, ErrWalletCap) {
		t.Fatalf("spend cap: err = %v", err)
	}
	// Once charged, the actual fee counts instead of the reservation.
	charged := int64(100)
	if _, err := s.Finish(ctx, "a1", Outcome{Status: StatusSuccess, FeeChargedStroops: &charged}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, reservation("a2", "A", 700), lim); err != nil {
		t.Fatalf("after charge settled: %v", err)
	}
	// Count: two used.
	if _, _, err := s.Reserve(ctx, reservation("a3", "A", 1), lim); !errors.Is(err, ErrWalletCap) {
		t.Fatalf("count cap: err = %v", err)
	}
	// Rejected submissions cost nothing and don't count.
	if _, err := s.Finish(ctx, "a2", Outcome{Status: StatusRejected, ErrorCode: "channels_busy"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, reservation("a3", "A", 1), lim); err != nil {
		t.Fatalf("after a rejection: %v", err)
	}
	// Another wallet is unaffected.
	if _, _, err := s.Reserve(ctx, reservation("b1", "B", 400), lim); err != nil {
		t.Fatalf("other wallet: %v", err)
	}
}

func ruleChange(id, wallet string, fee int64) Reservation {
	r := reservation(id, wallet, fee)
	r.Purpose = PurposeRuleChange
	r.Function = "update_context_rule_valid_until"
	return r
}

func TestStore_RuleChangesHaveTheirOwnDailyCap(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	lim := Limits{MaxTxPerWallet: 1, MaxStroopsPerWallet: 1 << 40, MaxStroopsPerDay: 1 << 40,
		MaxRuleChangesPerWalletPerDay: 2}

	// Setup uses up the lifetime allowance.
	if _, _, err := s.Reserve(ctx, reservation("setup1", "A", 100), lim); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, reservation("setup2", "A", 100), lim); !errors.Is(err, ErrWalletCap) {
		t.Fatalf("setup cap: err = %v", err)
	}
	// Rule changes still go through, up to their own cap.
	for _, id := range []string{"rc1", "rc2"} {
		if _, _, err := s.Reserve(ctx, ruleChange(id, "A", 100), lim); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if _, _, err := s.Reserve(ctx, ruleChange("rc3", "A", 100), lim); !errors.Is(err, ErrRuleChangeCap) {
		t.Fatalf("rule-change cap: err = %v", err)
	}
	// Rule changes don't count against setup either: another wallet's setup is unaffected.
	if _, _, err := s.Reserve(ctx, reservation("setupB", "B", 100), lim); err != nil {
		t.Fatalf("other wallet setup: %v", err)
	}
	// They age out of the 24h window.
	if _, err := s.db.Exec(ctx, `UPDATE sponsored_transactions SET created_at = NOW() - INTERVAL '25 hours' WHERE request_id = 'rc1'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, ruleChange("rc3", "A", 100), lim); err != nil {
		t.Fatalf("after one left the window: %v", err)
	}
}

func TestStore_UnknownPurposeCountsAsSetup(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	lim := Limits{MaxTxPerWallet: 1, MaxStroopsPerWallet: 1 << 40, MaxStroopsPerDay: 1 << 40,
		MaxRuleChangesPerWalletPerDay: 10}

	odd := reservation("x1", "A", 100)
	odd.Purpose = "something_else"
	if _, _, err := s.Reserve(ctx, odd, lim); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, reservation("x2", "A", 100), lim); !errors.Is(err, ErrWalletCap) {
		t.Fatalf("unknown purpose should use the setup allowance: err = %v", err)
	}
}

func TestStore_RuleChangesShareTheDailyBudget(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	lim := Limits{MaxTxPerWallet: 100, MaxStroopsPerWallet: 1 << 40, MaxStroopsPerDay: 150,
		MaxRuleChangesPerWalletPerDay: 100}

	if _, _, err := s.Reserve(ctx, reservation("s1", "A", 100), lim); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, ruleChange("rc1", "B", 100), lim); !errors.Is(err, ErrDailyBudget) {
		t.Fatalf("daily budget: err = %v", err)
	}
}

func TestStore_DailyBudgetHoldsUnderConcurrency(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	lim := Limits{MaxTxPerWallet: 100, MaxStroopsPerWallet: 1 << 40, MaxStroopsPerDay: 1_000}

	// 20 wallets race for a budget that fits 10 reservations of 100.
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := s.Reserve(ctx, reservation(fmt.Sprintf("d%02d", i), fmt.Sprintf("W%d", i), 100), lim)
			if err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			} else if !errors.Is(err, ErrDailyBudget) {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 10 {
		t.Fatalf("%d reservations fit, want exactly 10", ok)
	}
}

func TestStore_FinishIsFinal(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	if _, _, err := s.Reserve(ctx, reservation("f1", "W", 100), roomy); err != nil {
		t.Fatal(err)
	}
	if err := s.SetHash(ctx, "f1", "abc"); err != nil {
		t.Fatal(err)
	}
	fee := int64(90)
	rec, err := s.Finish(ctx, "f1", Outcome{Status: StatusSuccess, FeeChargedStroops: &fee})
	if err != nil || rec.Status != StatusSuccess || rec.TxHash != "abc" || *rec.FeeChargedStroops != 90 {
		t.Fatalf("finish: %+v err=%v", rec, err)
	}
	rec, err = s.Finish(ctx, "f1", Outcome{Status: StatusFailed, ErrorCode: "late"})
	if err != nil || rec.Status != StatusSuccess {
		t.Fatalf("a final record changed: %+v err=%v", rec, err)
	}
}

func TestStore_Stale(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	for _, id := range []string{"s1", "s2", "s3"} {
		if _, _, err := s.Reserve(ctx, reservation(id, "W", 1), roomy); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Finish(ctx, "s2", Outcome{Status: StatusUnconfirmed, TxHash: "h2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Finish(ctx, "s3", Outcome{Status: StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE sponsored_transactions SET updated_at = NOW() - INTERVAL '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	stale, err := s.Stale(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range stale {
		got[r.RequestID] = r.TxHash
	}
	if len(got) != 2 || got["s2"] != "h2" {
		t.Fatalf("stale = %+v, want s1 (pending) and s2 (unconfirmed)", stale)
	}
}

func TestStore_ForwardModeSkipsCapsAndKeepsUserFee(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	tight := Limits{MaxTxPerWallet: 1, MaxStroopsPerWallet: 1, MaxStroopsPerDay: 1,
		MaxForwardFailuresPerWallet: 10, ForwardFailureWindow: 6 * time.Hour, MaxForwardInFlightPerWallet: 10}
	for i := range 3 {
		res := reservation(fmt.Sprintf("fwd%d", i), "W", 1_000)
		res.Mode = ModeForward
		res.UserFee = &UserFee{Token: "CUSDC", Symbol: "USDC", Amount: 12_650}
		rec, _, err := s.Reserve(ctx, res, tight)
		if err != nil {
			t.Fatalf("forward reservation %d: %v", i, err)
		}
		if rec.UserFee == nil || rec.UserFee.Amount != 12_650 || rec.UserFee.Symbol != "USDC" {
			t.Fatalf("user fee = %+v", rec.UserFee)
		}
	}
	// Forward rows don't count against sponsored caps either.
	if _, _, err := s.Reserve(ctx, reservation("sp1", "W", 1), Limits{MaxTxPerWallet: 1, MaxStroopsPerWallet: 10, MaxStroopsPerDay: 10}); err != nil {
		t.Fatalf("sponsored after forward rows: %v", err)
	}
}

func forwardRes(id, wallet string, fee int64) Reservation {
	r := reservation(id, wallet, fee)
	r.Mode = ModeForward
	return r
}

func failForward(t *testing.T, s *Store, id string, fee int64) {
	t.Helper()
	if _, err := s.Finish(context.Background(), id, Outcome{Status: StatusFailed, FeeChargedStroops: &fee}); err != nil {
		t.Fatal(err)
	}
}

func TestStore_ForwardFailureCap(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	lim := Limits{MaxForwardFailuresPerWallet: 3, ForwardFailureWindow: 6 * time.Hour, MaxForwardInFlightPerWallet: 100}

	// Three on-chain failures: the next is refused.
	for _, id := range []string{"f1", "f2", "f3"} {
		if _, _, err := s.Reserve(ctx, forwardRes(id, "A", 100), lim); err != nil {
			t.Fatal(err)
		}
		failForward(t, s, id, 90)
	}
	if _, _, err := s.Reserve(ctx, forwardRes("f4", "A", 100), lim); !errors.Is(err, ErrForwardFailures) {
		t.Fatalf("after 3 failures: err = %v", err)
	}
	// Successes and rejections never count.
	other := []string{"ok1", "rej1"}
	for _, id := range other {
		if _, _, err := s.Reserve(ctx, forwardRes(id, "B", 100), lim); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Finish(ctx, "ok1", Outcome{Status: StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Finish(ctx, "rej1", Outcome{Status: StatusRejected, ErrorCode: "channels_busy"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, forwardRes("b3", "B", 100), lim); err != nil {
		t.Fatalf("other wallet with no failures: %v", err)
	}
	// Failures age out of the 6h window.
	if _, err := s.db.Exec(ctx, `UPDATE sponsored_transactions SET created_at = NOW() - INTERVAL '7 hours' WHERE request_id = 'f1'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, forwardRes("f4", "A", 100), lim); err != nil {
		t.Fatalf("after one failure left the window: %v", err)
	}
}

func TestStore_ForwardInFlightCap(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	lim := Limits{MaxForwardFailuresPerWallet: 100, ForwardFailureWindow: 6 * time.Hour, MaxForwardInFlightPerWallet: 2}

	for _, id := range []string{"i1", "i2"} {
		if _, _, err := s.Reserve(ctx, forwardRes(id, "A", 100), lim); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.Reserve(ctx, forwardRes("i3", "A", 100), lim); !errors.Is(err, ErrForwardInFlight) {
		t.Fatalf("third in flight: err = %v", err)
	}
	// Unconfirmed still counts as in flight; settling frees a slot.
	if _, err := s.Finish(ctx, "i1", Outcome{Status: StatusUnconfirmed, TxHash: "h"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, forwardRes("i3", "A", 100), lim); !errors.Is(err, ErrForwardInFlight) {
		t.Fatalf("unconfirmed still in flight: err = %v", err)
	}
	if _, err := s.Finish(ctx, "i2", Outcome{Status: StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reserve(ctx, forwardRes("i3", "A", 100), lim); err != nil {
		t.Fatalf("after one settled: %v", err)
	}
}

func TestStore_InFlightCapHoldsUnderConcurrency(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	lim := Limits{MaxForwardFailuresPerWallet: 100, ForwardFailureWindow: 6 * time.Hour, MaxForwardInFlightPerWallet: 5}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := s.Reserve(ctx, forwardRes(fmt.Sprintf("c%02d", i), "A", 100), lim); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			} else if !errors.Is(err, ErrForwardInFlight) {
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 5 {
		t.Fatalf("%d in flight, want exactly 5", ok)
	}
}

func TestStore_ForwardLoss(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	lim := Limits{MaxForwardFailuresPerWallet: 100, ForwardFailureWindow: 6 * time.Hour, MaxForwardInFlightPerWallet: 100}
	for _, id := range []string{"x1", "x2", "x3"} {
		if _, _, err := s.Reserve(ctx, forwardRes(id, "A", 1000), lim); err != nil {
			t.Fatal(err)
		}
	}
	failForward(t, s, "x1", 70)
	failForward(t, s, "x2", 80)
	if _, err := s.Finish(ctx, "x3", Outcome{Status: StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	// A sponsored failure is Latch's own spend, not a forward loss.
	if _, _, err := s.Reserve(ctx, reservation("sp", "A", 1000), roomy); err != nil {
		t.Fatal(err)
	}
	failForward(t, s, "sp", 500)

	loss, err := s.ForwardLoss(ctx, 24*time.Hour)
	if err != nil || loss != 150 {
		t.Fatalf("loss = %d err = %v, want 150", loss, err)
	}
}
