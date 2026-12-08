package payment

import (
	"encoding/json"
	"testing"
)

func TestNormalizeRef(t *testing.T) {
	cases := map[string]string{"  hse 12a ": "HSE12A", "Inv-001": "INV-001", "\tabc\n": "ABC", "": ""}
	for in, want := range cases {
		if got := NormalizeRef(in); got != want {
			t.Errorf("NormalizeRef(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestApply(t *testing.T) {
	cases := []struct {
		expected, paid, incoming int64
		wantPaid                 int64
		wantStatus               Status
		wantOver                 int64
	}{
		{150000, 0, 50000, 50000, Partial, 0},        // first part-payment
		{150000, 50000, 100000, 150000, Paid, 0},     // completes exactly
		{150000, 0, 200000, 200000, Paid, 50000},     // overpaid in one go
		{150000, 150000, 1000, 151000, Paid, 1000},   // paying an already-paid order is reported
		{150000, 100000, 60000, 160000, Paid, 10000}, // completes and overshoots
	}
	for _, c := range cases {
		p, s, o := Apply(c.expected, c.paid, c.incoming)
		if p != c.wantPaid || s != c.wantStatus || o != c.wantOver {
			t.Errorf("Apply(%d,%d,%d) = %d,%s,%d; want %d,%s,%d",
				c.expected, c.paid, c.incoming, p, s, o, c.wantPaid, c.wantStatus, c.wantOver)
		}
	}
}

func TestValidate(t *testing.T) {
	ok := Incoming{TxID: "RKT1", AccountRef: "HSE12", AmountCents: 100, Raw: json.RawMessage(`{}`)}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid payment rejected: %v", err)
	}
	for name, mutate := range map[string]func(*Incoming){
		"no tx id":   func(p *Incoming) { p.TxID = " " },
		"no ref":     func(p *Incoming) { p.AccountRef = "  " },
		"zero money": func(p *Incoming) { p.AmountCents = 0 },
		"no raw":     func(p *Incoming) { p.Raw = nil },
	} {
		p := ok
		mutate(&p)
		if p.Validate() == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
