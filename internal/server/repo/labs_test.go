package repo

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIsActiveLabConflict(t *testing.T) {
	pg := func(code, constraint string) error {
		return fmt.Errorf("insert lab: %w", &pgconn.PgError{Code: code, ConstraintName: constraint})
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"the one-active-lab index", pg("23505", "machines_one_active_lab_idx"), true},
		{"another unique index", pg("23505", "machines_runner_id_key"), false},
		{"another error code", pg("23514", "machines_one_active_lab_idx"), false},
		{"plain error", errors.New("boom"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := isActiveLabConflict(c.err); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
