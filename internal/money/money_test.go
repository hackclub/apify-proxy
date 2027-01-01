package money

import "testing"

func TestParseUSD(t *testing.T) {
	good := map[string]int64{"0": 0, "0.2654": 265400, "1e-05": 10, "0.0000005": 1, "0.0000004": 0, "5": 5_000_000, "1.5E1": 15_000_000, "0.1": 100_000}
	for in, want := range good {
		if got, err := ParseUSD(in); err != nil || got != want {
			t.Errorf("ParseUSD(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "-1", "NaN", "Inf", "1/3", "1e999999999", "1e-999999999", "0x10", "abc", "1e20"} {
		if got, err := ParseUSD(in); err == nil {
			t.Errorf("ParseUSD(%q) = %d, want an error", in, got)
		}
	}
}

func TestUSDRoundTrip(t *testing.T) {
	for micros, want := range map[int64]string{0: "0", 1: "0.000001", 265400: "0.2654", 5_000_000: "5", -1_500_000: "-1.5", 100_000_000: "100"} {
		if got := USD(micros); got != want {
			t.Errorf("USD(%d) = %s, want %s", micros, got, want)
		}
	}
}

func TestWholeCents(t *testing.T) {
	for in, want := range map[int64]int64{9_999: 0, 10_000: 1, 19_999: 1, -50_000: 0, 1_234_567: 123} {
		if got := WholeCents(in); got != want {
			t.Errorf("WholeCents(%d) = %d, want %d", in, got, want)
		}
	}
}
