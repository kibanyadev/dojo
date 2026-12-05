package repo

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIsPastDeadline(t *testing.T) {
	trigger := &pgconn.PgError{Code: "23514", Message: "a running attempt past its deadline is submitted, not lost"}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"the trigger":          {trigger, true},
		"wrapped":              {fmt.Errorf("lose attempt: %w", trigger), true},
		"machine not lost":     {&pgconn.PgError{Code: "23514", Message: "the machine of the attempt is not lost"}, false},
		"other code":           {&pgconn.PgError{Code: "40001", Message: "past its deadline"}, false},
		"not a database error": {errors.New("past its deadline"), false},
		"nil":                  {nil, false},
	} {
		if got := isPastDeadline(tc.err); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
