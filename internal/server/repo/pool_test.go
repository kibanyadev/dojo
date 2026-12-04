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

func TestDecodeIntFlag(t *testing.T) {
	cases := []struct {
		key, raw string
		want     int64
	}{
		{"warm_pool_size", "3", 3},
		{"max_concurrent_machines", "500", 500},
		{"max_concurrent_machines", "501", 0},
		{"warm_pool_size", "-1", 0},
		{"warm_pool_size", "2.5", 0},
		{"warm_pool_size", `"3"`, 0},
		{"warm_pool_size", "true", 0},
		{"warm_pool_size", "", 0},
		{"hosted_labs_open", "true", 0},
		{"unknown_key", "3", 0},
	}
	for _, c := range cases {
		if got := decodeIntFlag(c.key, []byte(c.raw)); got != c.want {
			t.Errorf("%s %q: %d, want %d", c.key, c.raw, got, c.want)
		}
	}
}

func TestDecodeBoolFlag(t *testing.T) {
	cases := []struct {
		key, raw string
		want     bool
	}{
		{"hosted_labs_open", "true", true},
		{"hosted_labs_open", "false", false},
		{"hosted_labs_open", `"true"`, false},
		{"hosted_labs_open", "1", false},
		{"hosted_labs_open", "null", false},
		{"hosted_labs_open", "", false},
		{"warm_pool_size", "true", false},
		{"unknown_key", "true", false},
	}
	for _, c := range cases {
		if got := decodeBoolFlag(c.key, []byte(c.raw)); got != c.want {
			t.Errorf("%s %q: %v, want %v", c.key, c.raw, got, c.want)
		}
	}
}

func TestFreeExamSlots(t *testing.T) {
	cases := []struct {
		name                string
		max, inUse, pool, w int64
	}{
		{"all free", 2, 0, 0, 2},
		{"one in use", 2, 1, 0, 1},
		{"pool counts", 2, 0, 1, 1},
		{"in use and pool", 2, 1, 1, 0},
		{"over the slots", 2, 3, 1, 0},
		{"no slots", 0, 0, 0, 0},
	}
	for _, c := range cases {
		if got := freeExamSlots(c.max, c.inUse, c.pool); got != c.w {
			t.Errorf("%s: %d, want %d", c.name, got, c.w)
		}
	}
}
