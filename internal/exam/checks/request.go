package checks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
)

// Version is the request and answer format version.
const Version = 1

// Bounds of the request the runner carries to dojo-check and of the answer it prints.
const (
	MaxRequestBytes = 256 << 10
	MaxAnswerBytes  = 16 << 10
)

// Request is what the API sends to the checker: the variant's checks without labels, its watch
// paths and their baseline.
type Request struct {
	Version  int      `json:"version"`
	Checks   []Check  `json:"checks"`
	Watch    []string `json:"watch"`
	Baseline Baseline `json:"baseline"`
}

// ParseRequest decodes a request strictly and validates it as the catalog load does.
func ParseRequest(raw []byte) (*Request, error) {
	var r Request
	if err := decodeStrict("request", raw, MaxRequestBytes, &r); err != nil {
		return nil, err
	}
	is := &issues{file: "request"}
	if r.Version != Version {
		is.add("", "version", "must be %d, got %d", Version, r.Version)
	}
	f := File{Watch: r.Watch, Checks: r.Checks}
	f.validate(is, nil, true)
	r.Baseline.validate(is, r.Watch)
	if err := is.err(); err != nil {
		return nil, err
	}
	return &r, nil
}

func decodeStrict(what string, raw []byte, maxBytes int, v any) error {
	if len(raw) > maxBytes {
		return fmt.Errorf("%s: larger than %d bytes", what, maxBytes)
	}
	if err := scanKeys(raw, reflect.TypeOf(v)); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: more than one JSON value", what)
	}
	return nil
}
