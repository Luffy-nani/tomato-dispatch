package auth

import (
	"context"
	"strings"
	"testing"
)

func TestSeedAdminRejectsInvalidPasswordLengths(t *testing.T) {
	service := NewService(nil, NewTokenIssuer("a-secret-long-enough-for-tests"))
	for _, password := range []string{"short", strings.Repeat("x", 73), strings.Repeat("€", 25)} {
		if err := service.SeedAdmin(context.Background(), "admin@example.com", password); err == nil {
			t.Errorf("SeedAdmin() accepted password with %d bytes", len(password))
		}
	}
}
