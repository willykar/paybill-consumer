package daraja

import (
	"strings"
	"testing"
	"time"
)

const sample = `{
  "TransactionType": "Pay Bill", "TransID": "rktqdm7w6s", "TransTime": "20261207143005",
  "TransAmount": "1500.00", "BusinessShortCode": "600638", "BillRefNumber": " hse 12a ",
  "InvoiceNumber": "", "OrgAccountBalance": "49197.00", "ThirdPartyTransID": "",
  "MSISDN": "2547 ***** 126", "FirstName": "Jane", "MiddleName": "", "LastName": "Doe"
}`

func TestParse(t *testing.T) {
	p, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if p.TxID != "RKTQDM7W6S" || p.AccountRef != "HSE12A" || p.AmountCents != 150000 {
		t.Fatalf("got %+v", p)
	}
	if p.PayerName != "Jane Doe" || p.Source != "daraja" || len(p.Raw) == 0 {
		t.Fatalf("got %+v", p)
	}
	want := time.Date(2026, 12, 7, 14, 30, 5, 0, EAT)
	if !p.PaidAt.Equal(want) || p.PaidAt.UTC().Hour() != 11 {
		t.Fatalf("PaidAt %v, want %v (11:30 UTC)", p.PaidAt, want)
	}
}

func TestParseRejectsBadInput(t *testing.T) {
	cases := map[string]string{
		"not json":       `{"TransID":`,
		"no id":          strings.Replace(sample, `"rktqdm7w6s"`, `""`, 1),
		"float-ish":      strings.Replace(sample, `"1500.00"`, `"15.005"`, 1),
		"negative":       strings.Replace(sample, `"1500.00"`, `"-1500"`, 1),
		"no account ref": strings.Replace(sample, `" hse 12a "`, `"  "`, 1),
		"bad time":       strings.Replace(sample, `"20261207143005"`, `"07/12/2026"`, 1),
	}
	for name, body := range cases {
		if _, err := Parse([]byte(body)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
