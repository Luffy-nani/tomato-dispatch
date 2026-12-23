package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

const signatureTolerance = 5 * time.Minute

var (
	errInvalidSignature = errors.New("invalid signature")
	errSignatureExpired = errors.New("signature timestamp outside tolerance")
)

type signatureError struct {
	reason string
	cause  error
}

func (e *signatureError) Error() string { return e.reason }
func (e *signatureError) Unwrap() error { return e.cause }

func invalidSignature(reason string) error {
	return &signatureError{reason: reason, cause: errInvalidSignature}
}

func Sign(secret string, t int64, body []byte) string {
	timestamp := strconv.FormatInt(t, 10)
	return "t=" + timestamp + ",v1=" + hex.EncodeToString(signatureMAC(secret, timestamp, body))
}

func signatureMAC(secret, timestamp string, body []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(timestamp + "."))
	_, _ = mac.Write(body)
	return mac.Sum(nil)
}

func verifySignature(secret, header string, body []byte, now time.Time, tolerance time.Duration) error {
	var timestamp int64
	var timestampText string
	timestampCount := 0
	var signatures []string
	for _, field := range strings.Split(header, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok || key == "" || value == "" {
			return invalidSignature("malformed header")
		}
		switch key {
		case "t":
			timestampCount++
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return invalidSignature("non-numeric timestamp")
			}
			timestamp = parsed
			timestampText = value
		case "v1":
			signatures = append(signatures, value)
		}
	}
	if timestampCount == 0 {
		return invalidSignature("missing timestamp")
	}
	if timestampCount != 1 {
		return invalidSignature("duplicate timestamp")
	}
	if len(signatures) == 0 {
		return invalidSignature("missing v1")
	}
	if outsideTolerance(now.Unix(), timestamp, int64(tolerance/time.Second)) {
		return &signatureError{reason: errSignatureExpired.Error(), cause: errSignatureExpired}
	}

	expected := signatureMAC(secret, timestampText, body)
	for _, signature := range signatures {
		candidate, err := hex.DecodeString(signature)
		if err == nil && hmac.Equal(expected, candidate) {
			return nil
		}
	}
	return invalidSignature("signature mismatch")
}

func outsideTolerance(now, timestamp, tolerance int64) bool {
	if timestamp > now {
		return uint64(timestamp)-uint64(now) > uint64(tolerance)
	}
	return uint64(now)-uint64(timestamp) > uint64(tolerance)
}
