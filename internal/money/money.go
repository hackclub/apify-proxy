// Package money converts between USD decimals, micro-USD and cents without
// floating point.
package money

import (
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

const (
	// MicrosPerUSD is the number of micro-USD in one US dollar.
	MicrosPerUSD int64 = 1_000_000
	// MicrosPerCent is the number of micro-USD in one US cent.
	MicrosPerCent int64 = 10_000
	// Max is the largest amount accepted from outside: one billion dollars.
	Max = 1_000_000_000 * MicrosPerUSD
)

// ErrInvalid reports an amount that is malformed, negative or out of range.
var ErrInvalid = errors.New("invalid USD amount")

// ParseUSD converts a non-negative decimal such as "0.2654" or "1e-05" to
// micro-USD, rounding half up.
func ParseUSD(s string) (int64, error) {
	if s == "" || len(s) > 64 || strings.ContainsAny(s, "/_xXpP") {
		return 0, ErrInvalid
	}
	// big.Rat expands exponents, so an unbounded one would exhaust memory.
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(s[i+1:])
		if err != nil || exp > 30 || exp < -60 {
			return 0, ErrInvalid
		}
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() < 0 {
		return 0, ErrInvalid
	}
	r.Mul(r, new(big.Rat).SetInt64(MicrosPerUSD))
	r.Add(r, big.NewRat(1, 2))
	n := new(big.Int).Quo(r.Num(), r.Denom())
	if !n.IsInt64() || n.Int64() > Max {
		return 0, ErrInvalid
	}
	return n.Int64(), nil
}

// USD formats micro-USD as a plain decimal without trailing zeros.
func USD(micros int64) string {
	sign := ""
	if micros < 0 {
		sign, micros = "-", -micros
	}
	s := fmt.Sprintf("%d.%06d", micros/MicrosPerUSD, micros%MicrosPerUSD)
	return sign + strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
}

// WholeCents returns the whole cents contained in a positive balance. The
// sub-cent remainder stays in the balance. A credit balance yields zero.
func WholeCents(micros int64) int64 {
	if micros <= 0 {
		return 0
	}
	return micros / MicrosPerCent
}
