package admin

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/flags"
)

type flagSet struct {
	Op, Key, Expected, Reason string
	Val                       flags.Value
}

type fakeFlags struct {
	rows   map[string]FlagRow
	listed []FlagRow
	setErr error
	sets   []flagSet
	counts TeardownCounts
	spend  ExamSpend
}

func (f *fakeFlags) ExamSpend(context.Context) (ExamSpend, error) { return f.spend, nil }

func (f *fakeFlags) Teardown(context.Context) (TeardownCounts, error) { return f.counts, nil }

func (f *fakeFlags) List(context.Context) ([]FlagRow, error) { return f.listed, nil }

func (f *fakeFlags) Get(_ context.Context, key string) (FlagRow, error) {
	r, ok := f.rows[key]
	if !ok {
		return FlagRow{}, ErrNotFound
	}
	return r, nil
}

func (f *fakeFlags) Set(_ context.Context, op Operator, key string, val flags.Value, expected, reason string) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.sets = append(f.sets, flagSet{op.Login, key, expected, reason, val})
	return nil
}

func flagRow(key, raw string) FlagRow {
	r := FlagRow{Key: key, Raw: raw}
	if d, ok := flags.Lookup(key); ok {
		r.Def = &d
	}
	return r
}

func TestFlagsListShowsEveryKeyAndTheLastChange(t *testing.T) {
	e := newEnv(t)
	open := flagRow("hosted_labs_open", "false")
	open.Last = &FlagChange{At: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC), Operator: "ada", Reason: "ticket 5"}
	e.flags.listed = []FlagRow{open, flagRow("ai_cap_month", "250"), flagRow("warm_pool_size", "1")}
	body := e.do(http.MethodGet, "/flags", signedIn(t, e)).Body.String()
	for _, want := range []string{"hosted_labs_open", "ai_cap_month", "warm_pool_size", "ada, 2 Dec 2026 09:00 UTC: ticket 5",
		"No change recorded.", "Not editable here", `href="/flags/hosted_labs_open"`, `href="/flags/warm_pool_size"`, "Learners can start hosted labs."} {
		if !strings.Contains(body, want) {
			t.Errorf("list lacks %q", want)
		}
	}
	if strings.Contains(body, `href="/flags/ai_cap_month"`) {
		t.Error("a key outside the registry has a change link")
	}
}

func TestFlagsListShowsTheKeptEvidenceCounts(t *testing.T) {
	e := newEnv(t)
	e.flags.counts = TeardownCounts{Stuck: 3, Waiting: 7}
	body := e.do(http.MethodGet, "/flags", signedIn(t, e)).Body.String()
	for _, want := range []string{"Kept evidence", "3 disks with 5 or more failed deletions.", "7 disks kept for more than 21 days that are not due"} {
		if !strings.Contains(body, want) {
			t.Errorf("list lacks %q", want)
		}
	}
}

func TestFlagsNoticeOnlyForARealChange(t *testing.T) {
	e := newEnv(t)
	s := signedIn(t, e)
	if body := e.do(http.MethodGet, "/flags?changed=hosted_labs_open&to=true", s).Body.String(); !strings.Contains(body, "Changed hosted_labs_open to true.") {
		t.Fatalf("no notice: %s", body)
	}
	if body := e.do(http.MethodGet, "/flags?changed=hosted_labs_open&to=%3Cb%3E", s).Body.String(); strings.Contains(body, "Changed") {
		t.Fatalf("notice for a made-up value: %s", body)
	}
}

func TestFlagFormPages(t *testing.T) {
	e := newEnv(t)
	s := signedIn(t, e)
	e.flags.rows["hosted_labs_open"] = flagRow("hosted_labs_open", "false")
	e.flags.rows["warm_pool_size"] = flagRow("warm_pool_size", "1")
	e.flags.rows["ai_cap_month"] = flagRow("ai_cap_month", "250")
	if body := e.do(http.MethodGet, "/flags/hosted_labs_open", s).Body.String(); !strings.Contains(body, `type="checkbox"`) || !strings.Contains(body, `name="expected" value="false"`) {
		t.Fatalf("bool form: %s", body)
	}
	if body := e.do(http.MethodGet, "/flags/warm_pool_size", s).Body.String(); !strings.Contains(body, `type="number"`) || !strings.Contains(body, `min="0" max="50"`) {
		t.Fatalf("int form: %s", body)
	}
	if rec := e.do(http.MethodGet, "/flags/ai_cap_month", s); rec.Code != http.StatusForbidden {
		t.Fatalf("outside the registry: %d", rec.Code)
	}
	if rec := e.do(http.MethodGet, "/flags/nope", s); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown: %d", rec.Code)
	}
	wantRedirect(t, e.do(http.MethodGet, "/flags"), "/signin")
}

func TestFlagPost(t *testing.T) {
	tests := []struct {
		name     string
		key      string
		form     url.Values
		setErr   error
		want     int
		wantText string
		wantSet  *flagSet
	}{
		{"opens a bool", "hosted_labs_open", url.Values{"value": {"false", "true"}, "expected": {"false"}, "reason": {" go live "}}, nil, 303, "",
			&flagSet{"ada", "hosted_labs_open", "false", "go live", flags.Value{Kind: flags.KindBool, Bool: true}}},
		{"unchecked box is off", "hosted_labs_open", url.Values{"value": {"false"}, "expected": {"true"}, "reason": {"x"}}, nil, 303, "",
			&flagSet{"ada", "hosted_labs_open", "true", "x", flags.Value{Kind: flags.KindBool}}},
		{"int", "warm_pool_size", url.Values{"value": {"3"}, "expected": {"1"}, "reason": {"x"}}, nil, 303, "",
			&flagSet{"ada", "warm_pool_size", "1", "x", flags.Value{Kind: flags.KindInt, Int: 3}}},
		{"missing reason", "warm_pool_size", url.Values{"value": {"3"}, "expected": {"1"}}, nil, 400, "Write a reason.", nil},
		{"blank reason", "warm_pool_size", url.Values{"value": {"3"}, "expected": {"1"}, "reason": {"  "}}, nil, 400, "Write a reason.", nil},
		{"long reason", "warm_pool_size", url.Values{"value": {"3"}, "expected": {"1"}, "reason": {strings.Repeat("a", 501)}}, nil, 400, "too long", nil},
		{"out of range", "warm_pool_size", url.Values{"value": {"51"}, "expected": {"1"}, "reason": {"x"}}, nil, 400, "That value is out of range (0 to 50).", nil},
		{"not a number", "warm_pool_size", url.Values{"value": {"1e3"}, "expected": {"1"}, "reason": {"x"}}, nil, 400, "Enter a whole number", nil},
		{"leading zero", "warm_pool_size", url.Values{"value": {"03"}, "expected": {"1"}, "reason": {"x"}}, nil, 400, "Enter a whole number", nil},
		{"no value", "hosted_labs_open", url.Values{"expected": {"false"}, "reason": {"x"}}, nil, 400, "Choose on or off.", nil},
		{"stale", "warm_pool_size", url.Values{"value": {"3"}, "expected": {"1"}, "reason": {"x"}}, &FlagStaleError{Current: "8"}, 409,
			"Someone changed this flag since you opened it. It is now 8.", nil},
		{"unchanged", "warm_pool_size", url.Values{"value": {"1"}, "expected": {"1"}, "reason": {"x"}}, ErrFlagUnchanged, 400, "already the value", nil},
		{"cap order", "supporter_soft_cap_h", url.Values{"value": {"120"}, "expected": {"60"}, "reason": {"x"}}, flags.CheckCaps("supporter_soft_cap_h", 120, 60, 100), 400,
			"The soft cap cannot be above the hard cap (100).", nil},
		{"exam limit", "max_exam_machines", url.Values{"value": {"11"}, "expected": {"1"}, "reason": {"x"}},
			flags.CheckLimits("max_exam_machines", 11, func(string) (int, bool) { return 10, true }), 400,
			"The exam slots cannot be above the machine ceiling (10).", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			s := signedIn(t, e)
			raw := "1"
			e.flags.rows[tt.key] = flagRow(tt.key, raw)
			e.flags.setErr = tt.setErr
			tt.form.Set(csrfField, pageToken(t, e, s))
			rec := e.post("/flags/"+tt.key, tt.form, nil, s)
			if rec.Code != tt.want || !strings.Contains(rec.Body.String(), tt.wantText) {
				t.Fatalf("got %d %s", rec.Code, rec.Body.String())
			}
			if tt.wantSet == nil {
				if tt.setErr == nil && len(e.flags.sets) != 0 {
					t.Fatalf("a refused form reached the store: %+v", e.flags.sets)
				}
				return
			}
			if len(e.flags.sets) != 1 || e.flags.sets[0] != *tt.wantSet {
				t.Fatalf("sets = %+v", e.flags.sets)
			}
			if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/flags?changed="+tt.key) {
				t.Fatalf("location = %q", loc)
			}
		})
	}
}

func TestFlagPostRefusals(t *testing.T) {
	e := newEnv(t)
	s := signedIn(t, e)
	e.flags.rows["warm_pool_size"] = flagRow("warm_pool_size", "1")
	e.flags.rows["ai_cap_month"] = flagRow("ai_cap_month", "250")
	form := func(tok string) url.Values {
		return url.Values{csrfField: {tok}, "value": {"2"}, "expected": {"1"}, "reason": {"x"}}
	}
	tok := pageToken(t, e, s)
	for name, rec := range map[string]int{
		"bad csrf":        e.post("/flags/warm_pool_size", form("nope"), nil, s).Code,
		"cross-site":      e.post("/flags/warm_pool_size", form(tok), map[string]string{"Sec-Fetch-Site": "cross-site"}, s).Code,
		"null origin":     e.post("/flags/warm_pool_size", form(tok), map[string]string{"Origin": "null"}, s).Code,
		"not in registry": e.post("/flags/ai_cap_month", form(tok), nil, s).Code,
		"unknown key":     e.post("/flags/nope", form(tok), nil, s).Code,
		"no session":      e.post("/flags/warm_pool_size", form(tok), nil).Code,
	} {
		if rec == http.StatusOK || rec == http.StatusSeeOther && name != "no session" || len(e.flags.sets) != 0 {
			t.Errorf("%s: %d, sets %+v", name, rec, e.flags.sets)
		}
	}
	if code := e.post("/flags/warm_pool_size", form(tok), map[string]string{"Origin": "null", "Sec-Fetch-Site": "same-origin"}, s).Code; code != http.StatusSeeOther {
		t.Fatalf("same-origin null origin form: %d", code)
	}
}
