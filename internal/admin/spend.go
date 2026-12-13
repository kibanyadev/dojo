package admin

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kibanyadev/dojo/internal/flags"
)

// ExamSpend is the R87 view: this UTC month's exam machine time, the alarm, and the exam reviewer tokens.
type ExamSpend struct {
	Seconds, TokensIn, TokensOut int64
	AlarmH                       int
}

// Over is true at or above the alarm; an alarm of 0 is off.
func (s ExamSpend) Over() bool { return flags.SpendOver(s.Seconds, s.AlarmH) }

// Hours is the machine time in whole hours.
func (s ExamSpend) Hours() int64 { return s.Seconds / 3600 }

// SpendReader is the data the A1 and A3 banner needs.
type SpendReader interface {
	ExamSpend(ctx context.Context) (ExamSpend, error)
}

// spendSQL counts this UTC month by the start of the session or the review row.
const spendSQL = `SELECT
	(SELECT coalesce(sum(coalesce(seconds, greatest(0, extract(epoch FROM now() - started_at))::bigint)), 0)::bigint
		FROM hosted_sessions WHERE counted_as = 'exam' AND started_at >= date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'),
	(SELECT coalesce(sum(tokens_in), 0)::bigint FROM ai_reviews
		WHERE item_id LIKE 'exam:%' AND created_at >= date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'),
	(SELECT coalesce(sum(tokens_out), 0)::bigint FROM ai_reviews
		WHERE item_id LIKE 'exam:%' AND created_at >= date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'),
	(SELECT value::text FROM system_flags WHERE key = '` + flags.SpendAlarmKey + `')`

func readExamSpend(ctx context.Context, pool *pgxpool.Pool) (ExamSpend, error) {
	var s ExamSpend
	var raw *string
	if err := pool.QueryRow(ctx, spendSQL).Scan(&s.Seconds, &s.TokensIn, &s.TokensOut, &raw); err != nil {
		return s, err
	}
	if raw != nil {
		if v, ok := flags.Decode(flags.SpendAlarmKey, []byte(*raw)); ok {
			s.AlarmH = v.Int
		}
	}
	return s, nil
}

// ExamSpend implements SpendReader.
func (s PGFlags) ExamSpend(ctx context.Context) (ExamSpend, error) { return readExamSpend(ctx, s.Pool) }

// ExamSpend implements SpendReader.
func (s PGReview) ExamSpend(ctx context.Context) (ExamSpend, error) {
	return readExamSpend(ctx, s.Pool)
}

// spendFor returns the spend for a page, or nil when it cannot be read: the page still renders.
func spendFor(ctx context.Context, r *http.Request, sr SpendReader) *ExamSpend {
	s, err := sr.ExamSpend(ctx)
	if err != nil {
		slog.Error("exam spend failed", "route", r.Pattern, "error", oneLine(err))
		return nil
	}
	return &s
}

const spendTemplate = `{{define "spend"}}{{if .Spend}}<section class="card" aria-labelledby="spend"><h2 id="spend">Exam spend this month</h2>
{{if .Spend.Over}}<p class="alert" role="alert">Exam machines used {{.Spend.Hours}} hours this month, over the alarm at {{.Spend.AlarmH}}.</p>{{end}}
<p>Exam reviewer tokens this month: {{.Spend.TokensIn}} in, {{.Spend.TokensOut}} out.</p></section>{{end}}{{end}}`
