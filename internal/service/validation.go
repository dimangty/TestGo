package service

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"myposts/internal/domain"

	"github.com/google/uuid"
)

var loginPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{3,32}$`)

func validateDevice(raw string) (uuid.UUID, error) {
	id, ok := domain.ParseUUID(raw, true)
	if !ok {
		return uuid.Nil, fmt.Errorf("user_identify_string: %w", domain.ErrInvalidArgument)
	}
	return id, nil
}

func validateCredentials(login, password, rawDevice string) (string, uuid.UUID, error) {
	login = strings.TrimSpace(login)
	if !loginPattern.MatchString(login) {
		return "", uuid.Nil, fmt.Errorf("login: %w", domain.ErrInvalidArgument)
	}
	if len(password) > 72 || !utf8.ValidString(password) || utf8.RuneCountInString(password) < 8 {
		return "", uuid.Nil, fmt.Errorf("password: %w", domain.ErrInvalidArgument)
	}
	device, err := validateDevice(rawDevice)
	return strings.ToLower(login), device, err
}

func normalizePostText(value string, max int) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 || utf8.RuneCountInString(value) > max {
		return "", domain.ErrInvalidArgument
	}
	return value, nil
}
