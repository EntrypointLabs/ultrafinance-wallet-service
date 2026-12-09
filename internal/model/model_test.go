// Checks Amount: parsing accepts only whole numbers, values far beyond 64 bits survive a round trip through
// text, JSON and the database scanner, and arithmetic never changes the values it started from.

package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestParseAmountRefusesFractions checks that only plain whole numbers are accepted.
func TestParseAmountRefusesFractions(t *testing.T) {
	for _, bad := range []string{"", "1.5", "1e6", " 1", "0x10", "+1"} {
		_, err := ParseAmount(bad)
		require.ErrorIs(t, err, ErrBadAmount, bad)
	}
	a, err := ParseAmount("-42")
	require.NoError(t, err)
	require.Equal(t, -1, a.Sign())
}

// TestAmountRoundTrips checks that a 78 digit amount survives JSON, the scanner and the driver value unchanged.
func TestAmountRoundTrips(t *testing.T) {
	huge := "999999999999999999999999999999999999999999999999999999999999999999999999999999"
	a := MustAmount(huge)
	raw, err := json.Marshal(a)
	require.NoError(t, err)
	require.JSONEq(t, `"`+huge+`"`, string(raw))
	var back Amount
	require.NoError(t, json.Unmarshal(raw, &back))
	require.Equal(t, 0, a.Cmp(back))
	var scanned Amount
	require.NoError(t, scanned.Scan([]byte(huge)))
	v, err := scanned.Value()
	require.NoError(t, err)
	require.Equal(t, huge, v)
	require.Error(t, json.Unmarshal([]byte(`5`), &back))
}

// TestFormatUnits checks base units are written as exact plain decimals, including tiny, huge and negative values.
func TestFormatUnits(t *testing.T) {
	require.Equal(t, "0.000001", FormatUnits(NewAmount(1), 6))
	require.Equal(t, "12.5", FormatUnits(NewAmount(12_500_000), 6))
	require.Equal(t, "12", FormatUnits(NewAmount(12_000_000), 6))
	require.Equal(t, "0", FormatUnits(NewAmount(0), 6))
	require.Equal(t, "-0.25", FormatUnits(NewAmount(-250_000), 6))
	require.Equal(t, "-3.000001", FormatUnits(NewAmount(-3_000_001), 6))
	require.Equal(t, "7", FormatUnits(NewAmount(7), 0))
	huge := "123456789012345678901234567890123456789012345678901234567890123456789012345678"
	require.Equal(t, huge[:len(huge)-6]+"."+huge[len(huge)-6:], FormatUnits(MustAmount(huge), 6))
}

// TestParseUnits checks decimal strings become exact base units and finer values are refused.
func TestParseUnits(t *testing.T) {
	cases := map[string]string{
		"0.000001": "1", "12.5": "12500000", "12": "12000000", "12.500000000": "12500000",
		"-1.5": "-1500000", "-0.000001": "-1", "0": "0", "-0.0": "0", "007.10": "7100000",
		"123456789012345678901234567890123456789012345678901234567890123456789012.5": "123456789012345678901234567890123456789012345678901234567890123456789012500000",
	}
	for in, want := range cases {
		got, err := ParseUnits(in, 6)
		require.NoError(t, err, in)
		require.Equal(t, want, got.String(), in)
	}
	_, err := ParseUnits("0.0000001", 6)
	require.ErrorIs(t, err, ErrTooPrecise)
	_, err = ParseUnits("-12.3456789", 6)
	require.ErrorIs(t, err, ErrTooPrecise)
	for _, bad := range []string{"", "1e6", "abc", ".5", "5.", "+1", " 1", "1,5", "NaN"} {
		_, err := ParseUnits(bad, 6)
		require.ErrorIs(t, err, ErrBadAmount, bad)
	}
}

// TestParseUnitsDown checks extra digits are dropped toward zero for positive and negative values.
func TestParseUnitsDown(t *testing.T) {
	got, err := ParseUnitsDown("12.3456789", 6)
	require.NoError(t, err)
	require.Equal(t, "12345678", got.String())
	got, err = ParseUnitsDown("-12.3456789", 6)
	require.NoError(t, err)
	require.Equal(t, "-12345678", got.String())
	got, err = ParseUnitsDown("0.00000099", 6)
	require.NoError(t, err)
	require.True(t, got.IsZero())
	got, err = ParseUnitsDown("", 6)
	require.NoError(t, err)
	require.True(t, got.IsZero())
	_, err = ParseUnitsDown("1e2", 6)
	require.ErrorIs(t, err, ErrBadAmount)
}

// TestNotionalDown checks size times price is rounded down to base units and a negative or unreadable input is refused.
func TestNotionalDown(t *testing.T) {
	got, err := NotionalDown("0.5", "3000.1234567", 6)
	require.NoError(t, err)
	require.Equal(t, "1500061728", got.String())
	for _, bad := range [][2]string{{"-1", "2"}, {"1", "x"}, {"", "1"}} {
		_, err := NotionalDown(bad[0], bad[1], 6)
		require.ErrorIs(t, err, ErrBadAmount)
	}
}

// TestAmountArithmeticDoesNotMutate checks that Add and Sub return new values and the zero value means 0.
func TestAmountArithmeticDoesNotMutate(t *testing.T) {
	a, b := NewAmount(10), NewAmount(3)
	require.Equal(t, "13", a.Add(b).String())
	require.Equal(t, "7", a.Sub(b).String())
	require.Equal(t, "10", a.String())
	var zero Amount
	require.True(t, zero.IsZero())
	require.Equal(t, "-3", zero.Sub(b).String())
}
