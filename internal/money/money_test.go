package money

import "testing"

func TestParseKES(t *testing.T) {
	good := map[string]int64{
		"1500": 150000, "1500.00": 150000, "1,500.00": 150000, " 1500.5 ": 150050,
		"0.01": 1, "10.1": 1010, "999999.99": 99999999,
	}
	for in, want := range good {
		got, err := ParseKES(in)
		if err != nil || got != want {
			t.Errorf("ParseKES(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	bad := []string{"", "  ", "-5", "+5", "0", "0.00", "1.234", "abc", "1e3", "1.", ".5", "12.3a", "99999999999"}
	for _, in := range bad {
		if got, err := ParseKES(in); err == nil {
			t.Errorf("ParseKES(%q) = %d, want an error", in, got)
		}
	}
}

func TestFormatKES(t *testing.T) {
	cases := map[int64]string{150000: "1,500.00", 1: "0.01", 100000000: "1,000,000.00", 1010: "10.10"}
	for in, want := range cases {
		if got := FormatKES(in); got != want {
			t.Errorf("FormatKES(%d) = %q, want %q", in, got, want)
		}
	}
}
