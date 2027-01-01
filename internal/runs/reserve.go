package runs

import (
	"context"
	"math/big"
	"time"

	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/store"
)

const (
	// minMemoryMB is the least memory that a run can have.
	minMemoryMB = 128
	// assumedMemoryMB is for a run whose memory nobody knows.
	assumedMemoryMB = 4096
	// maxReserve is above every limit, and far from overflowing a sum.
	maxReserve = 2 * money.Max
)

// chargeLimit is an SQL expression over the table runs: the most that the run
// was allowed to cost. Zero means that it has no limit of its own.
const chargeLimit = `coalesce(limit_micros, reserved_micros)`

// openRun is an SQL condition over the table runs: the run may still spend. The
// index runs_open has the same one.
const openRun = `state IN ('starting', 'running', 'uncertain')`

// MinReserve is the least that a run with this memory reserves: what it can
// spend before the proxy looks at it again. Zero stands for unknown memory.
func (s *Service) MinReserve(memoryMB int64) int64 {
	if memoryMB <= 0 {
		memoryMB = assumedMemoryMB
	}
	// A run is due PollEvery after the last check, and the worker that reads it
	// comes by every WorkerEvery.
	n := big.NewInt(s.ReserveMicros)
	n.Mul(n, big.NewInt(max(memoryMB, minMemoryMB)))
	n.Mul(n, new(big.Int).Add(big.NewInt(int64(s.PollEvery)), big.NewInt(int64(s.WorkerEvery))))
	d := new(big.Int).Mul(big.NewInt(1024), big.NewInt(int64(time.Hour)))
	// Rounded up, so that no run reserves nothing.
	n.Add(n, d).Sub(n, big.NewInt(1)).Quo(n, d)
	if !n.IsInt64() {
		return maxReserve
	}
	return min(n.Int64(), maxReserve)
}

// LeastReserve is what the smallest run reserves. Less is not enough to start
// anything.
func (s *Service) LeastReserve() int64 { return max(1, s.MinReserve(minMemoryMB)) }

// roomForRun refuses when a key or its paying account has as many open runs as
// it may. It leaves out the run row in except. The caller holds the lock on the
// account when the answer decides about a run.
func (s *Service) roomForRun(ctx context.Context, db store.DB, payer, key, except string) error {
	var all, ofKey int64
	err := db.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE api_key_id::text = $2) FROM runs
		WHERE `+family+` AND `+openRun+` AND id::text <> $3`, payer, key, except).Scan(&all, &ofKey)
	switch {
	case err != nil:
		return err
	case s.MaxOpenPerKey > 0 && key != "" && ofKey >= s.MaxOpenPerKey:
		return ErrKeyRuns
	case s.MaxOpenPerAccount > 0 && all >= s.MaxOpenPerAccount:
		return ErrAccountRuns
	}
	return nil
}
