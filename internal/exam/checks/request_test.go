package checks_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/exam/checks"
)

const baseline = `{"/etc/cups/printers.conf":{"type":"file","mode":"0640","uid":0,"gid":7,"size":12,"lines":["a"]},
"/srv/shared":{"type":"dir","mode":"2770","uid":0,"gid":1000,"size":0}}`

const request = `{"version": 1, "checks": [
 {"id": "queue-accepts", "item": "fixes", "path": "/etc/cups/printers.conf", "text": {"has_line": "Accepting Yes"}},
 {"id": "share-private", "item": "fixes", "any": [
   {"path": "/srv/shared", "is": {"type": "dir", "group": "finance", "mode": "2770"}},
   {"path": "/srv/shared", "is": {"type": "dir", "group": "finance", "mode": "2750"}}]},
 {"id": "nightly-on", "item": "fixes", "unit": {"name": "nightly-sync.service", "enabled": true}}],
 "watch": ["/etc/cups/printers.conf", "/srv/shared"], "baseline": ` + baseline + `}`

func TestParseRequest(t *testing.T) {
	r, err := checks.ParseRequest([]byte(request))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Checks) != 3 || r.Checks[0].Text.HasLine != "Accepting Yes" || len(r.Checks[1].Any) != 2 ||
		!*r.Checks[2].Unit.Enabled || r.Baseline["/srv/shared"].GID != 1000 {
		t.Errorf("request = %+v", r)
	}
}

func TestRequestFromFile(t *testing.T) {
	f, err := checks.Parse("checks.yaml", []byte(valid), []string{"fixes"})
	if err != nil {
		t.Fatal(err)
	}
	b := checks.Baseline{
		"/etc/cups/printers.conf": {Type: "file", Mode: "0640"},
		"/srv/shared":             {Type: "dir", Mode: "2770"},
	}
	raw, err := json.Marshal(checks.Request{Version: checks.Version, Checks: f.Checks, Watch: f.Watch, Baseline: b})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "label") || strings.Contains(string(raw), "floor 2") {
		t.Errorf("labels reached the request: %s", raw)
	}
	if _, err := checks.ParseRequest(raw); err != nil {
		t.Errorf("a request built from a valid file: %v", err)
	}
}

// R81's defend step sends watch and baseline only; its answer has no results.
func TestParseRequestWatchOnly(t *testing.T) {
	for name, raw := range map[string]string{
		"empty checks":  `{"version":1,"checks":[],"watch":["/srv/shared","/srv/shared2"],"baseline":` + siblings + `}`,
		"no checks key": `{"version":1,"watch":["/srv/shared","/srv/shared2"],"baseline":` + siblings + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			r, err := checks.ParseRequest([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := checks.ParseAnswer([]byte(`{"version":1,"results":[],"changes":[{"path":"/srv/shared2","kind":"mode"}],"duration_ms":3}`), r); err != nil {
				t.Errorf("answer with no results: %v", err)
			}
			if _, err := checks.ParseAnswer([]byte(`{"version":1,"results":[{"id":"a","passed":true,"reason":"ok"}],"changes":[],"duration_ms":3}`), r); err == nil {
				t.Error("a result for a check the request did not send was accepted")
			}
		})
	}
}

const siblings = `{"/srv/shared":{"type":"dir","mode":"2770","uid":0,"gid":1000,"size":0},
"/srv/shared2":{"type":"dir","mode":"0755","uid":0,"gid":0,"size":0}}`

func TestParseRequestErrors(t *testing.T) {
	rq := func(from, to string) string { return strings.Replace(request, from, to, 1) }
	tests := []struct{ name, json, want string }{
		{"version", rq(`"version": 1`, `"version": 2`), "version"},
		{"unknown field", rq(`"version": 1`, `"version": 1, "x": 1`), "unknown field"},
		{"label", rq(`"item": "fixes", "path"`, `"item": "fixes", "label": "l", "path"`), "unknown field"},
		{"two values", request + request, "more than one"},
		{"too big", `{"version":1,"watch":["` + strings.Repeat("a", checks.MaxRequestBytes) + `"]}`, "larger"},
		{"outside roots", rq(`"path": "/etc/cups/printers.conf"`, `"path": "/usr/bin/sudo"`), "under one of"},
		{"bad item", rq(`"item": "fixes"`, `"item": "Fixes!"`), "item"},
		{"no item", rq(`"item": "fixes", `, ``), "item"},
		{"no checks", `{"version":1,"checks":[],"watch":[],"baseline":{}}`, "1 to 64"},
		{"neither checks nor watch", `{"version":1}`, "1 to 64"},
		{"nested watch", rq(`"watch": ["/etc/cups/printers.conf", "/srv/shared"], "baseline": {`, `"watch": ["/etc/cups/printers.conf", "/srv/shared", "/srv/shared/a"], "baseline": {"/srv/shared/a":{"type":"file","mode":"0644","uid":0,"gid":0,"size":0},`), "inside watch path"},
		{"watch without baseline", rq(`"/srv/shared":{"type":"dir","mode":"2770","uid":0,"gid":1000,"size":0}`, `"/srv/x":{"type":"dir","mode":"2770"}`), "no baseline"},
		{"upper-case key", rq(`"version": 1`, `"Version": 1`), "unknown field"},
		{"upper-case nested key", rq(`"item": "fixes", "path"`, `"ITEM": "fixes", "path"`), "unknown field"},
		{"duplicate key", rq(`"version": 1`, `"version": 1, "version": 1`), "duplicate"},
		{"duplicate baseline path", rq(`"/srv/shared":{"type"`, `"/srv/shared":{"type":"dir","mode":"0755"},"/srv/shared":{"type"`), "duplicate"},
		{"dup id", rq(`"id": "nightly-on"`, `"id": "share-private"`), "appears twice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := checks.ParseRequest([]byte(tt.json))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func mustRequest(t *testing.T) *checks.Request {
	t.Helper()
	r, err := checks.ParseRequest([]byte(request))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const answer = `{"version": 1,
 "results": [{"id": "queue-accepts", "passed": false, "reason": "wrong_content"},
  {"id": "nightly-on", "passed": true, "reason": "ok"}, {"id": "share-private", "passed": false, "reason": "wrong_mode"}],
 "changes": [{"path": "/etc/cups/printers.conf", "kind": "changed", "from": 12, "to": 14},
  {"path": "/etc/cups/printers.conf", "kind": "mode"},
  {"path": "/srv/shared/new.txt", "kind": "added"}],
 "duration_ms": 41}
`

func requestWithEntries(t *testing.T) *checks.Request {
	t.Helper()
	raw := strings.Replace(request, `"uid":0,"gid":1000,"size":0}`, `"uid":0,"gid":1000,"size":0,"entries":{"old.txt":{"type":"file","mode":"0644","uid":0,"gid":0,"size":1}}}`, 1)
	r, err := checks.ParseRequest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestParseAnswerEntriesAgainstBaseline(t *testing.T) {
	an := func(from, to string) string { return strings.Replace(answer, from, to, 1) }
	ok := an(`"/srv/shared/new.txt", "kind": "added"`, `"/srv/shared/old.txt", "kind": "removed"`)
	if _, err := checks.ParseAnswer([]byte(ok), requestWithEntries(t)); err != nil {
		t.Errorf("removing a baseline entry: %v", err)
	}
	if _, err := checks.ParseAnswer([]byte(answer), requestWithEntries(t)); err != nil {
		t.Errorf("adding a new entry: %v", err)
	}
	bad := an(`/srv/shared/new.txt`, `/srv/shared/old.txt`)
	if _, err := checks.ParseAnswer([]byte(bad), requestWithEntries(t)); err == nil {
		t.Error("an added entry the baseline already holds was accepted")
	}
}

func TestParseAnswer(t *testing.T) {
	a, err := checks.ParseAnswer([]byte(answer), mustRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Results) != 3 || !a.Results[1].Passed || a.Changes[0].To != 14 || a.Changes[2].Path != "/srv/shared/new.txt" || a.DurationMS != 41 {
		t.Errorf("answer = %+v", a)
	}
}

func TestParseAnswerUnknownLines(t *testing.T) {
	ans := strings.Replace(answer, `"from": 12, "to": 14`, `"from": 0, "to": 0`, 1)
	if ans == answer {
		t.Fatal("fixture changed")
	}
	if _, err := checks.ParseAnswer([]byte(ans), mustRequest(t)); err != nil {
		t.Errorf("a changed file now over 64 KiB, lines unknown: %v", err)
	}
	half := strings.Replace(answer, `"from": 12, "to": 14`, `"from": 0, "to": 14`, 1)
	if _, err := checks.ParseAnswer([]byte(half), mustRequest(t)); err == nil {
		t.Error("half-known lines were accepted")
	}
}

func TestParseAnswerSanitizesEntryNames(t *testing.T) {
	for name, raw := range map[string]string{
		"control":   `x\u001b[31m`,
		"long":      strings.Repeat("a", 121),
		"invalid":   `\ufffd`,
		"format":    `a\u202eb`,
		"separator": `a\u2028b`,
	} {
		t.Run(name, func(t *testing.T) {
			ans := strings.Replace(answer, `/srv/shared/new.txt`, `/srv/shared/`+raw, 1)
			a, err := checks.ParseAnswer([]byte(ans), mustRequest(t))
			if err != nil {
				t.Fatal(err)
			}
			if got := a.Changes[2].Path; got != "/srv/shared/(a file)" {
				t.Errorf("path = %q", got)
			}
		})
	}
	ans := strings.Replace(answer, `/srv/shared/new.txt`, `/srv/shared/año 2026.txt`, 1)
	a, err := checks.ParseAnswer([]byte(ans), mustRequest(t))
	if err != nil || a.Changes[2].Path != "/srv/shared/año 2026.txt" {
		t.Errorf("a printable name was replaced: %v %+v", err, a)
	}
}

func TestParseAnswerErrors(t *testing.T) {
	an := func(from, to string) string { return strings.Replace(answer, from, to, 1) }
	var five strings.Builder
	five.WriteString(`"changes": [`)
	for i := range 5 {
		fmt.Fprintf(&five, `{"path": "/srv/shared/a%d", "kind": "added"},`, i)
	}
	tests := []struct{ name, json, want string }{
		{"version", an(`"version": 1`, `"version": 0`), "version"},
		{"unknown field", an(`"duration_ms": 41`, `"duration_ms": 41, "content": "x"`), "unknown field"},
		{"two values", answer + answer, "more than one"},
		{"too big", `{"version":1,"x":"` + strings.Repeat("a", checks.MaxAnswerBytes) + `"}`, "larger"},
		{"id missing", an(`{"id": "nightly-on", "passed": true, "reason": "ok"}, `, ``), "ids"},
		{"id unknown", an(`"id": "nightly-on"`, `"id": "other"`), "ids"},
		{"id twice", an(`"id": "nightly-on"`, `"id": "queue-accepts"`), "ids"},
		{"reason unknown", an(`"reason": "wrong_mode"`, `"reason": "the file says hello"`), "reason"},
		{"passed with a failure reason", an(`"passed": true, "reason": "ok"`, `"passed": true, "reason": "missing"`), "passed"},
		{"failed with ok", an(`"passed": false, "reason": "wrong_mode"`, `"passed": false, "reason": "ok"`), "passed"},
		{"kind unknown", an(`"kind": "mode"`, `"kind": "content"`), "kind"},
		{"path not watched", an(`"/srv/shared/new.txt"`, `"/etc/passwd"`), "watch"},
		{"two levels down", an(`"/srv/shared/new.txt"`, `"/srv/shared/a/b"`), "watch"},
		{"out of order", an(`"path": "/srv/shared/new.txt", "kind": "added"`, `"path": "/srv/shared/new.txt", "kind": "added"}, {"path": "/etc/cups/printers.conf", "kind": "owner"`), "order"},
		{"five for one path", an(`"changes": [`, five.String()), "at most 4"},
		{"lines on mode", an(`"kind": "mode"`, `"kind": "mode", "from": 1, "to": 1`), "lines"},
		{"from after to", an(`"from": 12, "to": 14`, `"from": 14, "to": 12`), "lines"},
		{"dot entry", an(`/srv/shared/new.txt`, `/srv/shared/.`), "watch"},
		{"dotdot entry", an(`/srv/shared/new.txt`, `/srv/shared/..`), "watch"},
		{"slash in entry", an(`/srv/shared/new.txt`, `/srv/shared//`), "watch"},
		{"lines past the cap", an(`"to": 14`, `"to": 1048577`), "lines"},
		{"lines without baseline lines", an(`{"path": "/srv/shared/new.txt", "kind": "added"}`, `{"path": "/srv/shared/new.txt", "kind": "added"}, {"path": "/srv/shared", "kind": "changed", "from": 1, "to": 1}`), "lines"},
		{"entry under a file", an(`/srv/shared/new.txt`, `/etc/cups/printers.conf/x`), "dir"},
		{"removed entry not in baseline", an(`"/srv/shared/new.txt", "kind": "added"`, `"/srv/shared/new.txt", "kind": "removed"`), "baseline"},
		{"duplicate change", an(`{"path": "/etc/cups/printers.conf", "kind": "mode"}`, `{"path": "/etc/cups/printers.conf", "kind": "changed", "from": 1, "to": 1}`), "twice"},
		{"two unnamed entries", an(`{"path": "/srv/shared/new.txt", "kind": "added"}`, `{"path": "/srv/shared/\u001b", "kind": "added"}, {"path": "/srv/shared/\u001c", "kind": "added"}`), "twice"},
		{"upper-case key", an(`"version": 1`, `"VERSION": 1`), "unknown field"},
		{"upper-case nested key", an(`"reason": "ok"`, `"REASON": "ok"`), "unknown field"},
		{"duplicate key", an(`"duration_ms": 41`, `"duration_ms": 41, "duration_ms": 42`), "duplicate"},
		{"duplicate nested key", an(`"passed": true`, `"passed": true, "passed": false`), "duplicate"},
		{"negative duration", an(`"duration_ms": 41`, `"duration_ms": -1`), "duration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := checks.ParseAnswer([]byte(tt.json), mustRequest(t))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}
