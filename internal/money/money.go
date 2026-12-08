// Package money converts provider amount strings to integer cents without ever using floating point.
package money

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// MaxCents caps a single amount (KES 10,000,000.00) so a malformed value can never overflow.
const MaxCents = 1_000_000_000

// ParseKES turns "1500", "1500.5", "1,500.00" or " 1500.00 " into cents (150000).
// It rejects negatives, more than two decimals, empty strings and anything that is not a number.
func ParseKES(s string) (int64, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	if s == "" {
		return 0, errors.New("empty amount")
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, fmt.Errorf("amount %q must be a plain positive number", s)
	}
	whole, frac, hasDot := strings.Cut(s, ".")
	if whole == "" || (hasDot && frac == "") {
		return 0, fmt.Errorf("amount %q is not a valid number", s)
	}
	if len(frac) > 2 {
		return 0, fmt.Errorf("amount %q has more than two decimal places", s)
	}
	for len(frac) < 2 {
		frac += "0"
	}
	if !allDigits(whole) || !allDigits(frac) {
		return 0, fmt.Errorf("amount %q is not a valid number", s)
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w > MaxCents/100 {
		return 0, fmt.Errorf("amount %q is out of range", s)
	}
	f, _ := strconv.ParseInt(frac, 10, 64)
	cents := w*100 + f
	if cents <= 0 {
		return 0, fmt.Errorf("amount %q must be greater than zero", s)
	}
	if cents > MaxCents {
		return 0, fmt.Errorf("amount %q is out of range", s)
	}
	return cents, nil
}

// FormatKES renders cents as "1,500.00".
func FormatKES(cents int64) string {
	neg := cents < 0
	if neg {
		cents = -cents
	}
	whole := strconv.FormatInt(cents/100, 10)
	var b strings.Builder
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	out := fmt.Sprintf("%s.%02d", b.String(), cents%100)
	if neg {
		out = "-" + out
	}
	return out
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
