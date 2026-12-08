package kcb

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const sample = `{"transactionReference":"FT00026252","requestId":"c7d702cb-6b5f-4fa6-8b57-436d0f789017",
 "channelCode":"202","timestamp":"20211111103005","transactionAmount":"100.00","currency":"KES",
 "customerReference":"inv-0001","customerName":"John Doe","customerMobileNumber":"25471111111",
 "balance":"100000.00","narration":"Payment for goods","creditAccountIdentifier":"JD001",
 "organizationShortCode":"777777","tillNumber":"150150"}`

func TestParse(t *testing.T) {
	p, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if p.TxID != "FT00026252" || p.AccountRef != "INV-0001" || p.AmountCents != 10000 || p.Source != "kcb" {
		t.Fatalf("%+v", p)
	}
	if want := time.Date(2021, 11, 11, 7, 30, 5, 0, time.UTC); !p.PaidAt.Equal(want) {
		t.Fatalf("paid_at %v, want %v", p.PaidAt, want)
	}
	ack := Ack(p).(map[string]any)
	if ack["transactionID"] != "FT00026252" || ack["statusCode"] != 0 {
		t.Fatalf("ack %v", ack)
	}
}

func TestOddTimestampDoesNotRefuseMoney(t *testing.T) {
	p, err := Parse([]byte(strings.Replace(sample, "20211111103005", "2021111103005", 1)))
	if err != nil || !p.PaidAt.IsZero() {
		t.Fatalf("err=%v paid_at=%v", err, p.PaidAt)
	}
}

func TestRejects(t *testing.T) {
	for name, body := range map[string]string{
		"not json": `[`,
		"no ref":   strings.Replace(sample, `"inv-0001"`, `""`, 1),
		"no tx":    strings.Replace(sample, `"FT00026252"`, `""`, 1),
		"usd":      strings.Replace(sample, `"KES"`, `"USD"`, 1),
		"float":    strings.Replace(sample, `"100.00"`, `"1e2"`, 1),
	} {
		if _, err := Parse([]byte(body)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestVerifySignature(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	verify, err := VerifySignature(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(sample))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])

	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Signature", base64.StdEncoding.EncodeToString(sig))
	if err := verify(r, []byte(sample)); err != nil {
		t.Fatalf("genuine signature refused: %v", err)
	}
	if verify(r, []byte(strings.Replace(sample, "100.00", "900.00", 1))) == nil {
		t.Fatal("a tampered amount passed")
	}
	r.Header.Del("Signature")
	if verify(r, []byte(sample)) == nil {
		t.Fatal("a missing signature passed")
	}
	if _, err := VerifySignature([]byte("not a key")); err == nil {
		t.Fatal("garbage key accepted")
	}
}
