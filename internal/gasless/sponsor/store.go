package sponsor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Status is a submission's state, as stored.
type Status string

const (
	StatusPending     Status = "pending"
	StatusSuccess     Status = "success"
	StatusFailed      Status = "failed"
	StatusUnconfirmed Status = "unconfirmed"
	StatusRejected    Status = "rejected"
)

// Final reports whether s will not change again.
func (s Status) Final() bool {
	return s == StatusSuccess || s == StatusFailed || s == StatusRejected
}

// Record is one submission's stored state: what latch-api gets back.
type Record struct {
	RequestID         string `json:"request_id"`
	Wallet            string `json:"wallet"`
	Mode              Mode   `json:"mode"`
	Status            Status `json:"status"`
	TxHash            string `json:"tx_hash,omitempty"`
	FeeChargedStroops *int64 `json:"fee_charged_stroops,omitempty"`
	ErrorCode         string `json:"error_code,omitempty"`
	ErrorMessage      string `json:"error_message,omitempty"`
	// UserFee is set in forward mode: what the user reimbursed.
	UserFee   *UserFee  `json:"user_fee,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	payloadHash string
}

// Limits are the sponsorship caps, and forward mode's exposure caps.
type Limits struct {
	MaxTxPerWallet      int   // sponsored setup transactions per wallet, ever
	MaxStroopsPerWallet int64 // sponsored setup spend per wallet, ever
	MaxStroopsPerDay    int64 // sponsored spend across all wallets, rolling 24h
	// MaxRuleChangesPerWalletPerDay caps sponsored rule changes per wallet
	// over a rolling 24h. They are an ongoing owner action, so they don't
	// draw on the lifetime setup allowance; MaxStroopsPerDay still applies.
	MaxRuleChangesPerWalletPerDay int

	// Forward mode: the user reimburses the fee, but only if the transaction
	// succeeds. If it fails on-chain, FeeForwarder's fee collection reverts
	// with it while the funder's fee-bump is still charged — by accident
	// (swap slippage) or on purpose (moving funds out between simulation and
	// inclusion). Per wallet, failures are capped over a rolling window, and
	// in-flight forwards separately so a burst can't race past that cap.
	// Losses across all wallets raise an alert (Resolver), never a stop.
	MaxForwardFailuresPerWallet int
	ForwardFailureWindow        time.Duration
	MaxForwardInFlightPerWallet int
}

var (
	// ErrConflict: request_id was already used for a different body.
	ErrConflict = errors.New("request_id was already used for a different transaction")
	// ErrWalletCap: the wallet has used its sponsorship allowance.
	ErrWalletCap = errors.New("wallet sponsorship cap reached")
	// ErrRuleChangeCap: the wallet has used today's sponsored rule changes.
	ErrRuleChangeCap = errors.New("wallet rule-change sponsorship cap reached; try again later")
	// ErrDailyBudget: Latch's daily sponsorship budget is spent.
	ErrDailyBudget = errors.New("daily sponsorship budget reached")
	// ErrForwardFailures: the wallet's user-paid transactions failed on-chain
	// (unreimbursed) too many times within the failure window.
	ErrForwardFailures = errors.New("too many failed user-paid transactions for this wallet; try again later")
	// ErrForwardInFlight: the wallet has too many user-paid transactions in
	// flight at once.
	ErrForwardInFlight = errors.New("too many user-paid transactions in flight for this wallet; retry once one settles")
)

// Store keeps sponsored_transactions.
type Store struct{ db *pgxpool.Pool }

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

const recordColumns = `request_id, payload_hash, wallet, mode, status, COALESCE(tx_hash, ''),
	fee_charged_stroops, COALESCE(error_code, ''), COALESCE(error_message, ''),
	user_fee_token, user_fee_symbol, user_fee_amount, created_at, updated_at`

func scanRecord(row pgx.Row) (Record, error) {
	var r Record
	var feeToken, feeSymbol *string
	var feeAmount *int64
	err := row.Scan(&r.RequestID, &r.payloadHash, &r.Wallet, &r.Mode, &r.Status, &r.TxHash,
		&r.FeeChargedStroops, &r.ErrorCode, &r.ErrorMessage,
		&feeToken, &feeSymbol, &feeAmount, &r.CreatedAt, &r.UpdatedAt)
	if err == nil && feeToken != nil && feeAmount != nil {
		r.UserFee = &UserFee{Token: *feeToken, Amount: *feeAmount}
		if feeSymbol != nil {
			r.UserFee.Symbol = *feeSymbol
		}
	}
	return r, err
}

// Get returns the record for requestID, or found=false.
func (s *Store) Get(ctx context.Context, requestID string) (Record, bool, error) {
	r, err := scanRecord(s.db.QueryRow(ctx, `SELECT `+recordColumns+`
		FROM sponsored_transactions WHERE request_id = $1`, requestID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("get sponsored transaction: %w", err)
	}
	return r, true, nil
}

// Reservation is what Reserve needs to know about a new submission.
type Reservation struct {
	RequestID     string
	PayloadHash   string
	Wallet        string
	Mode          Mode
	Purpose       Purpose
	Contract      string
	Function      string
	MaxFeeStroops int64
	// UserFee is set in forward mode.
	UserFee *UserFee
}

// spendSQL is what a row counts against a cap: the charged fee once known,
// else the reservation. Rejected rows never sent anything and count nothing.
const spendSQL = `COALESCE(SUM(COALESCE(fee_charged_stroops, fee_reserved_stroops)), 0)`

// Reserve records a new pending submission if it fits every cap. If
// request_id exists with the same body it returns that record and
// existing=true; with a different body, ErrConflict.
//
// The checks and the insert run under one advisory lock, so concurrent
// submissions — across instances — can't overrun a cap together.
func (s *Store) Reserve(ctx context.Context, res Reservation, lim Limits) (rec Record, existing bool, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('sponsored_transactions'))`); err != nil {
			return fmt.Errorf("lock: %w", err)
		}

		prev, err := scanRecord(tx.QueryRow(ctx, `SELECT `+recordColumns+`
			FROM sponsored_transactions WHERE request_id = $1`, res.RequestID))
		switch {
		case err == nil:
			if prev.payloadHash != res.PayloadHash {
				return ErrConflict
			}
			rec, existing = prev, true
			return nil
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("look up request: %w", err)
		}

		// Sponsored: caps on what Latch pays for. Forward: caps on what Latch
		// could lose when a forward fails unreimbursed.
		switch res.Mode {
		case ModeSponsored:
			if err := checkCaps(ctx, tx, res, lim); err != nil {
				return err
			}
		case ModeForward:
			if err := checkForwardExposure(ctx, tx, res, lim); err != nil {
				return err
			}
		}

		var feeToken, feeSymbol *string
		var feeAmount *int64
		if f := res.UserFee; f != nil {
			feeToken, feeSymbol, feeAmount = &f.Token, &f.Symbol, &f.Amount
		}
		rec, err = scanRecord(tx.QueryRow(ctx, `
			INSERT INTO sponsored_transactions
				(request_id, payload_hash, wallet, mode, purpose, target_contract, target_function, fee_reserved_stroops,
				 user_fee_token, user_fee_symbol, user_fee_amount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			RETURNING `+recordColumns,
			res.RequestID, res.PayloadHash, res.Wallet, res.Mode, res.Purpose.budget(), res.Contract, res.Function, res.MaxFeeStroops,
			feeToken, feeSymbol, feeAmount))
		if err != nil {
			return fmt.Errorf("insert sponsored transaction: %w", err)
		}
		return nil
	})
	return rec, existing, err
}

// checkCaps refuses a sponsored reservation that would overrun the wallet's
// allowance for its purpose, or the daily budget. Runs under Reserve's lock.
func checkCaps(ctx context.Context, tx pgx.Tx, res Reservation, lim Limits) error {
	switch res.Purpose.budget() {
	case PurposeRuleChange:
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*)
			FROM sponsored_transactions
			WHERE wallet = $1 AND mode = $2 AND purpose = 'rule_change' AND status <> 'rejected'
			  AND created_at > NOW() - INTERVAL '24 hours'`,
			res.Wallet, res.Mode).Scan(&count); err != nil {
			return fmt.Errorf("wallet rule-change usage: %w", err)
		}
		if count >= lim.MaxRuleChangesPerWalletPerDay {
			return ErrRuleChangeCap
		}
	default:
		var count int
		var walletSpend int64
		if err := tx.QueryRow(ctx, `SELECT count(*), `+spendSQL+`
			FROM sponsored_transactions
			WHERE wallet = $1 AND mode = $2 AND purpose = 'setup' AND status <> 'rejected'`,
			res.Wallet, res.Mode).Scan(&count, &walletSpend); err != nil {
			return fmt.Errorf("wallet usage: %w", err)
		}
		if count >= lim.MaxTxPerWallet || walletSpend+res.MaxFeeStroops > lim.MaxStroopsPerWallet {
			return ErrWalletCap
		}
	}

	var daySpend int64
	if err := tx.QueryRow(ctx, `SELECT `+spendSQL+`
		FROM sponsored_transactions
		WHERE mode = $1 AND status <> 'rejected' AND created_at > NOW() - INTERVAL '24 hours'`,
		res.Mode).Scan(&daySpend); err != nil {
		return fmt.Errorf("daily usage: %w", err)
	}
	if daySpend+res.MaxFeeStroops > lim.MaxStroopsPerDay {
		return ErrDailyBudget
	}
	return nil
}

// Outcome is how a submission ended (or where it stands).
type Outcome struct {
	Status            Status
	TxHash            string
	FeeChargedStroops *int64
	ErrorCode         string
	ErrorMessage      string
}

// Finish records an outcome. A final record is never changed again.
func (s *Store) Finish(ctx context.Context, requestID string, o Outcome) (Record, error) {
	rec, err := scanRecord(s.db.QueryRow(ctx, `
		UPDATE sponsored_transactions SET
			status              = $2,
			tx_hash             = COALESCE(NULLIF($3, ''), tx_hash),
			fee_charged_stroops = COALESCE($4, fee_charged_stroops),
			error_code          = NULLIF($5, ''),
			error_message       = NULLIF($6, ''),
			updated_at          = NOW()
		WHERE request_id = $1 AND status NOT IN ('success', 'failed', 'rejected')
		RETURNING `+recordColumns,
		requestID, o.Status, o.TxHash, o.FeeChargedStroops, o.ErrorCode, o.ErrorMessage))
	if errors.Is(err, pgx.ErrNoRows) {
		// Already final (or unknown): return what is stored.
		r, found, gerr := s.Get(ctx, requestID)
		if gerr != nil {
			return Record{}, gerr
		}
		if !found {
			return Record{}, fmt.Errorf("finish %s: no such request", requestID)
		}
		return r, nil
	}
	if err != nil {
		return Record{}, fmt.Errorf("finish sponsored transaction: %w", err)
	}
	return rec, nil
}

// SetHash records the hash of a transaction about to be sent, so a crash or a
// lost response can be resolved by looking it up instead of paying again.
func (s *Store) SetHash(ctx context.Context, requestID, hash string) error {
	_, err := s.db.Exec(ctx, `UPDATE sponsored_transactions SET tx_hash = $2, updated_at = NOW()
		WHERE request_id = $1 AND status = 'pending'`, requestID, hash)
	if err != nil {
		return fmt.Errorf("record hash: %w", err)
	}
	return nil
}

// checkForwardExposure refuses a forward reservation when the wallet has had
// MaxForwardFailuresPerWallet forwards fail on-chain within
// ForwardFailureWindow, or already has MaxForwardInFlightPerWallet pending or
// unconfirmed. Runs under Reserve's lock, so concurrent submissions can't
// race past either limit.
func checkForwardExposure(ctx context.Context, tx pgx.Tx, res Reservation, lim Limits) error {
	var failures, inFlight int
	if err := tx.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE status = 'failed' AND created_at > NOW() - make_interval(secs => $2)),
			count(*) FILTER (WHERE status IN ('pending', 'unconfirmed'))
		FROM sponsored_transactions
		WHERE wallet = $1 AND mode = 'forward' AND status <> 'rejected'`,
		res.Wallet, lim.ForwardFailureWindow.Seconds()).Scan(&failures, &inFlight); err != nil {
		return fmt.Errorf("forward wallet exposure: %w", err)
	}
	if failures >= lim.MaxForwardFailuresPerWallet {
		return ErrForwardFailures
	}
	if inFlight >= lim.MaxForwardInFlightPerWallet {
		return ErrForwardInFlight
	}
	return nil
}

// ForwardLoss is what forwards that failed on-chain within window cost the
// funder: charged fee-bumps nobody reimbursed.
func (s *Store) ForwardLoss(ctx context.Context, window time.Duration) (int64, error) {
	var loss int64
	if err := s.db.QueryRow(ctx, `SELECT `+spendSQL+` FROM sponsored_transactions
		WHERE mode = 'forward' AND status = 'failed' AND created_at > NOW() - make_interval(secs => $1)`,
		window.Seconds()).Scan(&loss); err != nil {
		return 0, fmt.Errorf("forward loss: %w", err)
	}
	return loss, nil
}
