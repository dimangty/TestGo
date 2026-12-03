package service

import (
	"errors"
	"strings"
	"testing"

	"myposts/internal/domain"
)

func TestCredentialsValidation(t *testing.T) {
	t.Parallel()
	const device = "c246e048-ab15-439f-9292-d11e89b083bf"
	for _, tc := range []struct {
		name, login, password, device string
		valid                         bool
	}{
		{"normalizes", " UsE-r_1 ", " 123456 ", device, true},
		{"72 bytes", "u_1", strings.Repeat("я", 36), device, true},
		{"overlong", "u_1", strings.Repeat("я", 37), device, false},
		{"short", "u_1", "短短短短短短短", device, false},
		{"non ASCII login", "useré", "12345678", device, false},
		{"short login", "aa", "12345678", device, false},
		{"uppercase uuid", "u_1", "12345678", strings.ToUpper(device), false},
		{"not v4", "u_1", "12345678", "c246e048-ab15-139f-9292-d11e89b083bf", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			login, _, err := validateCredentials(tc.login, tc.password, tc.device)
			if tc.valid && (err != nil || login != strings.ToLower(strings.TrimSpace(tc.login))) || !tc.valid && !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("login=%q err=%v", login, err)
			}
		})
	}
}
