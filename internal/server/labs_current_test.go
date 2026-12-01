package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

type fakeLabReader struct {
	row   repo.GetLabViewRow
	found bool
	err   error
	asked []pgtype.UUID
}

func (f *fakeLabReader) CurrentLab(_ context.Context, learner pgtype.UUID) (repo.GetLabViewRow, bool, error) {
	f.asked = append(f.asked, learner)
	return f.row, f.found, f.err
}

func currentHandler(rd *fakeLabReader, rl *RateLimits) http.Handler {
	f := &fakeSessions{row: activeRow(time.Now(), false), learner: repo.Learner{Username: "ada"}}
	return New(fakeReady{}, Auth{Store: f, Labs: &Labs{Reader: rd}}, rl, nil, nil)
}

func getCurrent(h http.Handler) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1/labs/current", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGetLabsCurrentAnswers(t *testing.T) {
	ready := repo.GetLabViewRow{State: "ready", ItemID: pgtype.Text{String: "a/b", Valid: true}}
	cases := []struct {
		name string
		rd   *fakeLabReader
		code int
		want string
	}{
		{"none", &fakeLabReader{}, 200, `{"lab":null}`},
		{"found", &fakeLabReader{row: ready, found: true}, 200, `"state":"ready"`},
		{"error", &fakeLabReader{err: context.DeadlineExceeded}, 500, `"server_error"`},
	}
	for _, c := range cases {
		rec := getCurrent(currentHandler(c.rd, NewRateLimits(1)))
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s %v", c.name, rec.Code, rec.Body, rec.Header())
		}
	}
}

func TestGetLabsCurrentReadsOnlyTheCallersLab(t *testing.T) {
	rd := &fakeLabReader{}
	getCurrent(currentHandler(rd, NewRateLimits(1)))
	if len(rd.asked) != 1 || rd.asked[0] != activeRow(time.Now(), false).LearnerID {
		t.Fatalf("asked %v", rd.asked)
	}
}

func TestGetLabsCurrentTakesTheReadBudget(t *testing.T) {
	rd := &fakeLabReader{}
	rl := NewRateLimits(1)
	rl.Read = newMemLimiter(2, time.Hour, 100, time.Now)
	h := currentHandler(rd, rl)
	getCurrent(h)
	getCurrent(h)
	if rec := getCurrent(h); rec.Code != 429 || rec.Header().Get("Retry-After") == "" || len(rd.asked) != 2 {
		t.Fatalf("over budget: %d calls=%d", rec.Code, len(rd.asked))
	}
}

func TestMachineNotifyPayload(t *testing.T) {
	id := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	got := string(repo.MachinePayload(id, "preparing"))
	if got != `{"event":"machine","id":"01000000-0000-0000-0000-000000000000","state":"preparing"}` {
		t.Fatal(got)
	}
	if name, data := streamFrame([]byte(got)); name != "machine" || strings.Contains(string(data), "event") {
		t.Fatalf("%s %s", name, data)
	}
}
