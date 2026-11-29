package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

var errBadCheckPayload = errors.New("stored check.run payload is not decodable")

type checkRun struct {
	ItemID     string  `json:"item_id"`
	Title      *string `json:"title"`
	Result     string  `json:"result"`
	Passed     *int32  `json:"passed"`
	Total      *int32  `json:"total"`
	DurationMS int32   `json:"duration_ms"`
	At         string  `json:"at"`
}

// checkPayload is what the events endpoint stores for a check.run (design 3.8); the output is never kept.
type checkPayload struct {
	ItemID     string `json:"item_id"`
	Result     string `json:"result"`
	Passed     *int32 `json:"passed"`
	Total      *int32 `json:"total"`
	DurationMS int32  `json:"duration_ms"`
}

// checks answers GET /v1/checks (design 3.10, W5): the learner's last 10 check.run events, newest
// first. passed and total are null when the CLI sent neither, and title is null for an item no
// longer in the catalog.
func (a Auth) checks(w http.ResponseWriter, r *http.Request) {
	p, _ := principalOf(r.Context())
	rows, err := a.Catalog.ListLearnerCheckRuns(r.Context(), p.learner)
	if err != nil {
		readFailed(w, r, err)
		return
	}
	out := struct {
		Checks []checkRun `json:"checks"`
	}{Checks: make([]checkRun, 0, len(rows))}
	for _, x := range rows {
		var pl checkPayload
		if err := json.Unmarshal(x.Payload, &pl); err != nil {
			readFailed(w, r, errBadCheckPayload)
			return
		}
		out.Checks = append(out.Checks, checkRun{ItemID: pl.ItemID, Title: textPtr(x.Title), Result: pl.Result, Passed: pl.Passed,
			Total: pl.Total, DurationMS: pl.DurationMS, At: x.At.Time.UTC().Format(time.RFC3339)})
	}
	writeNoStore(w, out)
}
