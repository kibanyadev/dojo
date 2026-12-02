package repo

import "testing"

func TestPoolShortfall(t *testing.T) {
	cases := []struct {
		name                            string
		warm, creating, held, size, max int64
		want                            int64
	}{
		{"empty pool, room", 0, 0, 0, 1, 10, 1},
		{"pool full", 1, 0, 3, 1, 10, 0},
		{"creating counts", 0, 1, 3, 1, 10, 0},
		{"several short", 1, 0, 2, 3, 10, 2},
		{"ceiling reached", 0, 0, 10, 2, 10, 0},
		{"ceiling leaves one", 0, 0, 9, 3, 10, 1},
		{"over the ceiling", 0, 0, 12, 2, 10, 0},
		{"pool of zero", 0, 0, 0, 0, 10, 0},
		{"pool bigger than size", 3, 0, 3, 1, 10, 0},
	}
	for _, c := range cases {
		if got := poolShortfall(c.warm, c.creating, c.held, c.size, c.max); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}
