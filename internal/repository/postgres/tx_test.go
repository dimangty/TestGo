package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"myposts/internal/domain"
)

func TestDBErrorForDroppedConnection(t *testing.T) {
	for _, err := range []error{io.EOF, io.ErrUnexpectedEOF} {
		if got := dbError(context.Background(), "commit transaction", fmt.Errorf("read response: %w", err)); !errors.Is(got, domain.ErrUnavailable) {
			t.Errorf("dropped connection %v must map to unavailable; got %v", err, got)
		}
	}
}
