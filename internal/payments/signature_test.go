package payments

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestVerifySignature(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"type":"payment.succeeded","id":"evt_1"}`)
	valid := Sign("secret", now.Unix(), body)
	_, signature, _ := strings.Cut(valid, ",v1=")

	tests := []struct {
		name      string
		secret    string
		header    string
		body      []byte
		wantError error
	}{
		{"valid", "secret", valid, body, nil},
		{"wrong secret", "wrong", valid, body, errInvalidSignature},
		{"altered body", "secret", valid, []byte(`{"type":"payment.failed","id":"evt_1"}`), errInvalidSignature},
		{"altered timestamp", "secret", "t=" + strconv.FormatInt(now.Unix()+1, 10) + ",v1=" + signature, body, errInvalidSignature},
		{"missing t", "secret", "v1=" + signature, body, errInvalidSignature},
		{"missing v1", "secret", "t=" + strconv.FormatInt(now.Unix(), 10), body, errInvalidSignature},
		{"non-hex v1", "secret", "t=1700000000,v1=not-hex", body, errInvalidSignature},
		{"empty header", "secret", "", body, errInvalidSignature},
		{"duplicate t", "secret", valid + ",t=1700000000", body, errInvalidSignature},
		{"non-numeric t", "secret", "t=nope,v1=" + signature, body, errInvalidSignature},
		{"old timestamp", "secret", Sign("secret", now.Unix()-301, body), body, errSignatureExpired},
		{"future timestamp", "secret", Sign("secret", now.Unix()+301, body), body, errSignatureExpired},
		{"299 seconds old", "secret", Sign("secret", now.Unix()-299, body), body, nil},
		{"299 seconds future", "secret", Sign("secret", now.Unix()+299, body), body, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := verifySignature(tt.secret, tt.header, tt.body, now, signatureTolerance)
			if !errors.Is(err, tt.wantError) {
				t.Fatalf("verifySignature() error = %v, want %v", err, tt.wantError)
			}
		})
	}
}

func TestVerifySignatureAllowsRotatingSecretsAndUnknownKeys(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	body := []byte("payload")
	header := "v0=ignored,t=1700000000,v1=00,v1=" + strings.TrimPrefix(Sign("secret", now.Unix(), body), "t=1700000000,v1=")
	if err := verifySignature("secret", header, body, now, signatureTolerance); err != nil {
		t.Fatalf("verifySignature() error = %v, want nil", err)
	}
}

func TestVerifySignatureUsesExactRawBody(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	body := []byte("{ \"data\" : {\"amount\":50000,\"order_id\":\"abc\"}, \"type\":\"payment.succeeded\", \"id\":\"evt_1\" }\n")
	if err := verifySignature("secret", Sign("secret", now.Unix(), body), body, now, signatureTolerance); err != nil {
		t.Fatalf("verifySignature() error = %v, want nil", err)
	}
	altered := []byte(strings.TrimSpace(string(body)))
	if err := verifySignature("secret", Sign("secret", now.Unix(), body), altered, now, signatureTolerance); !errors.Is(err, errInvalidSignature) {
		t.Fatalf("altered raw body error = %v, want invalid signature", err)
	}
}
