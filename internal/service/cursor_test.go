package service

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"myposts/internal/domain"
)

// Version 1, UnixMicro(-1234567), and UUID 12345678-9abc-4def-8abc-123456789abc.
const samplePostCursor = "Af______7Sl5EjRWeJq8Te-KvBI0VniavA"

func TestCursor(t *testing.T) {
	id := uuid.MustParse("12345678-9abc-4def-8abc-123456789abc")
	instant := time.UnixMicro(-1234567).UTC()
	if got := encodeCursor(domain.Cursor{CreatedAt: instant, ID: id}); got != samplePostCursor {
		t.Errorf("encodeCursor = %q, want %q", got, samplePostCursor)
	}

	for _, tc := range []struct {
		name string
		at   time.Time
	}{
		{"signed microseconds", instant},
		{"first instant in year 1", time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"last microsecond in year 9999", time.Date(9999, 12, 31, 23, 59, 59, 999999000, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := samplePostCursor
			if !tc.at.Equal(instant) {
				token = cursorWithTimeMicros(t, tc.at.UnixMicro())
			}
			got, err := decodeCursor(token)
			if err != nil || !got.CreatedAt.Equal(tc.at) || got.ID != id {
				t.Fatalf("decodeCursor = (%+v, %v), want (%s, %s)", got, err, tc.at, id)
			}
		})
	}
}

func TestDecodeCursorRejectsInvalidValues(t *testing.T) {
	data := cursorFixtureBytes(t)
	data[0] = 2
	wrongVersion := base64.RawURLEncoding.EncodeToString(data)
	data = cursorFixtureBytes(t)
	clear(data[9:])
	nilID := base64.RawURLEncoding.EncodeToString(data)

	for _, tc := range []struct{ name, cursor string }{
		{"empty", ""},
		{"short", samplePostCursor[:32]},
		{"long", samplePostCursor + "AA"},
		{"padding", samplePostCursor + "=="},
		{"newline", samplePostCursor[:10] + "\n" + samplePostCursor[10:]},
		{"invalid alphabet", "+" + samplePostCursor[1:]},
		{"nonzero unused bits", samplePostCursor[:33] + "B"},
		{"unknown version", wrongVersion},
		{"nil UUID", nilID},
		{"before year 1", cursorWithTimeMicros(t, time.Time{}.UnixMicro()-1)},
		{"year 10000", cursorWithTimeMicros(t, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC).UnixMicro())},
		{"large signed count", cursorWithTimeMicros(t, math.MinInt64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := decodeCursor(tc.cursor); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("decodeCursor(%q) = (%+v, %v), want ErrInvalidArgument", tc.cursor, got, err)
			}
		})
	}
}

func cursorFixtureBytes(t *testing.T) []byte {
	t.Helper()
	data, err := base64.RawURLEncoding.DecodeString(samplePostCursor)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func cursorWithTimeMicros(t *testing.T, micros int64) string {
	t.Helper()
	data := cursorFixtureBytes(t)
	binary.BigEndian.PutUint64(data[1:9], uint64(micros))
	return base64.RawURLEncoding.EncodeToString(data)
}
