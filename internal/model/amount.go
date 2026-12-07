// Amount is a whole number of base units (1 USDC is 1000000) of any size, backed by math/big. It reads and
// writes Postgres numeric(78,0) as text, turns into JSON as a quoted string, and refuses fractions, exponents
// and anything that is not plain digits with an optional minus sign. Values never change after they are made.

package model

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
)

var ErrBadAmount = errors.New("amount must be a whole number of base units")

// digits matches a whole number written in plain decimal digits.
var digits = regexp.MustCompile(`^-?[0-9]+$`)

// Amount is a whole number of base units; its zero value is 0.
type Amount struct {
	v *big.Int
}

// NewAmount returns the amount for a small whole number.
func NewAmount(n int64) Amount {
	return Amount{v: big.NewInt(n)}
}

// ParseAmount reads an amount written as plain decimal digits.
func ParseAmount(s string) (Amount, error) {
	if !digits.MatchString(s) {
		return Amount{}, fmt.Errorf("%w: %q", ErrBadAmount, s)
	}
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return Amount{}, fmt.Errorf("%w: %q", ErrBadAmount, s)
	}
	return Amount{v: v}, nil
}

// MustAmount reads an amount and panics if it is not valid; for constants and tests only.
func MustAmount(s string) Amount {
	a, err := ParseAmount(s)
	if err != nil {
		panic(err)
	}
	return a
}

// big returns the amount as a big.Int, treating the zero value as 0.
func (a Amount) big() *big.Int {
	if a.v == nil {
		return new(big.Int)
	}
	return a.v
}

// BigInt returns a copy of the amount as a big.Int.
func (a Amount) BigInt() *big.Int {
	return new(big.Int).Set(a.big())
}

// String writes the amount as plain decimal digits.
func (a Amount) String() string {
	return a.big().String()
}

// Sign returns -1, 0 or 1 for a negative, zero or positive amount.
func (a Amount) Sign() int {
	return a.big().Sign()
}

// IsZero reports whether the amount is 0.
func (a Amount) IsZero() bool {
	return a.Sign() == 0
}

// Cmp returns -1, 0 or 1 as a is less than, equal to or greater than b.
func (a Amount) Cmp(b Amount) int {
	return a.big().Cmp(b.big())
}

// Add returns a plus b.
func (a Amount) Add(b Amount) Amount {
	return Amount{v: new(big.Int).Add(a.big(), b.big())}
}

// Sub returns a minus b.
func (a Amount) Sub(b Amount) Amount {
	return Amount{v: new(big.Int).Sub(a.big(), b.big())}
}

// Neg returns minus a.
func (a Amount) Neg() Amount {
	return Amount{v: new(big.Int).Neg(a.big())}
}

// Scan reads a numeric value from the database.
func (a *Amount) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*a = Amount{}
		return nil
	case []byte:
		return a.set(string(v))
	case string:
		return a.set(v)
	case int64:
		*a = NewAmount(v)
		return nil
	default:
		return fmt.Errorf("%w: cannot scan %T", ErrBadAmount, src)
	}
}

// set replaces the amount with the one written in s.
func (a *Amount) set(s string) error {
	parsed, err := ParseAmount(s)
	if err != nil {
		return err
	}
	*a = parsed
	return nil
}

// Value writes the amount to the database as text, which Postgres reads into numeric exactly.
func (a Amount) Value() (driver.Value, error) {
	return a.String(), nil
}

// MarshalJSON writes the amount as a quoted string of digits.
func (a Amount) MarshalJSON() ([]byte, error) {
	return json.Marshal(a.String())
}

// UnmarshalJSON reads the amount from a quoted string of digits.
func (a *Amount) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("%w: amounts are JSON strings", ErrBadAmount)
	}
	return a.set(s)
}
