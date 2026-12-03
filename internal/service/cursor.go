package service

import (
	"encoding/base64"
	"encoding/binary"
	"time"

	"github.com/google/uuid"
	"myposts/internal/domain"
)

const (
	cursorVersion = 0x01
	cursorSize    = 1 + 8 + 16 // version, signed Unix microseconds, UUID
)

var cursorEncoding = base64.RawURLEncoding.Strict()

func encodeCursor(cursor domain.Cursor) string {
	var data [cursorSize]byte
	data[0] = cursorVersion
	binary.BigEndian.PutUint64(data[1:9], uint64(cursor.CreatedAt.UnixMicro()))
	copy(data[9:], cursor.ID[:])
	return cursorEncoding.EncodeToString(data[:])
}

func decodeCursor(encoded string) (domain.Cursor, error) {
	// The fixed encoded length and full decode also rule out CR/LF that Go's
	// strict decoder would otherwise ignore.
	if len(encoded) != cursorEncoding.EncodedLen(cursorSize) {
		return domain.Cursor{}, domain.ErrInvalidArgument
	}
	var data [cursorSize]byte
	n, err := cursorEncoding.Decode(data[:], []byte(encoded))
	if err != nil || n != len(data) || data[0] != cursorVersion {
		return domain.Cursor{}, domain.ErrInvalidArgument
	}
	createdAt := time.UnixMicro(int64(binary.BigEndian.Uint64(data[1:9]))).UTC()
	id := uuid.UUID(data[9:])
	if createdAt.Year() < 1 || createdAt.Year() > 9999 || id == uuid.Nil {
		return domain.Cursor{}, domain.ErrInvalidArgument
	}
	return domain.Cursor{CreatedAt: createdAt, ID: id}, nil
}
