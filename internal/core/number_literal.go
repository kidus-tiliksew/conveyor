package core

import "strings"

// NegativeNumberLiteral reports whether a decimal or hexadecimal number
// literal denotes a value below zero. It reads the digits, not a converted
// float64: -1e-400 converts to negative zero, which compares equal to zero, so
// a check after the conversion accepts it (req-usage-telemetry AC-2.3). A
// literal of zero, such as -0.0, is not negative.
func NegativeNumberLiteral(literal string) bool {
	digits, negative := strings.CutPrefix(strings.ToLower(strings.TrimSpace(literal)), "-")
	if !negative {
		return false
	}
	nonzero, exponent := "123456789", "e"
	if hexadecimal, ok := strings.CutPrefix(digits, "0x"); ok {
		digits, nonzero, exponent = hexadecimal, "123456789abcdef", "p"
	}
	mantissa, _, _ := strings.Cut(digits, exponent)
	return strings.ContainsAny(mantissa, nonzero)
}
