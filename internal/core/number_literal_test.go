package core

import "testing"

func TestNegativeNumberLiteral(t *testing.T) {
	for literal, want := range map[string]bool{
		"-1": true, "-0.5": true, "-1e-400": true, "-0.0000001E-999": true, " -5e-324 ": true, "-0x1p-2000": true, "-0x0.ap-9999": true,
		"0": false, "1e-400": false, "-0": false, "-0.0": false, "-0e9": false, "-0.00e-12": false, "-0x0p5": false, "": false, "-": false, "-Inf": false, "NaN": false,
	} {
		if got := NegativeNumberLiteral(literal); got != want {
			t.Errorf("NegativeNumberLiteral(%q) = %t, want %t", literal, got, want)
		}
	}
}
