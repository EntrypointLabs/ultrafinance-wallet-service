// Converts between Amount (whole base units) and the decimal strings venues such as Hyperliquid use, like
// "12.5" for 12500000 base units of 6-decimal USDC. Pure string and math/big arithmetic, never floats.
// ParseUnits refuses a value finer than one base unit; ParseUnitsDown drops the extra digits toward zero and
// is only for balances a venue reports with more digits than the asset holds.

package model

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

var ErrTooPrecise = errors.New("amount has more decimals than the asset holds")

// decimalText matches a plain decimal number with an optional minus sign and fraction.
var decimalText = regexp.MustCompile(`^(-?)([0-9]+)(?:\.([0-9]+))?$`)

// FormatUnits writes whole base units as a plain decimal string with no trailing zeros, such as 12500000 at 6 as "12.5".
func FormatUnits(a Amount, decimals int16) string {
	s := a.big().String()
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	d := int(decimals)
	if d <= 0 {
		return sign + s
	}
	if len(s) <= d {
		s = strings.Repeat("0", d-len(s)+1) + s
	}
	whole, frac := s[:len(s)-d], strings.TrimRight(s[len(s)-d:], "0")
	if frac != "" {
		whole += "." + frac
	}
	return sign + whole
}

// ParseUnits reads a decimal string as whole base units and refuses any non-zero digit beyond decimals.
func ParseUnits(s string, decimals int16) (Amount, error) {
	return parseUnits(s, decimals, false)
}

// ParseUnitsDown reads a decimal string as whole base units, dropping digits beyond decimals toward zero; an empty string is 0.
func ParseUnitsDown(s string, decimals int16) (Amount, error) {
	if s == "" {
		return NewAmount(0), nil
	}
	return parseUnits(s, decimals, true)
}

// NotionalDown multiplies an unsigned size by a price, both decimal strings, and returns the value in base units rounded down.
func NotionalDown(size, price string, decimals int16) (Amount, error) {
	sz, ok1 := new(big.Rat).SetString(size)
	px, ok2 := new(big.Rat).SetString(price)
	if !ok1 || !ok2 || sz.Sign() < 0 || px.Sign() < 0 {
		return Amount{}, fmt.Errorf("%w: size %q or price %q", ErrBadAmount, size, price)
	}
	return ParseUnitsDown(new(big.Rat).Mul(sz, px).FloatString(int(decimals)+1), decimals)
}

// parseUnits splits the text into whole and fraction digits and scales it to base units.
func parseUnits(s string, decimals int16, truncate bool) (Amount, error) {
	m := decimalText.FindStringSubmatch(s)
	if m == nil {
		return Amount{}, fmt.Errorf("%w: %q", ErrBadAmount, s)
	}
	sign, whole, frac := m[1], m[2], m[3]
	d := max(int(decimals), 0)
	if len(frac) > d {
		extra := frac[d:]
		if !truncate && strings.Trim(extra, "0") != "" {
			return Amount{}, fmt.Errorf("%w: %q at %d decimals", ErrTooPrecise, s, decimals)
		}
		frac = frac[:d]
	}
	frac += strings.Repeat("0", d-len(frac))
	digits := strings.TrimLeft(whole+frac, "0")
	if digits == "" {
		return NewAmount(0), nil
	}
	return ParseAmount(sign + digits)
}
