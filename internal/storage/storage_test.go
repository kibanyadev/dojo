package storage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The arguments are refused before any request, so no service is needed.
func TestArgumentsAreValidatedBeforeTheNetwork(t *testing.T) {
	c, err := LoadConfig(env(nil), true)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	good := strings.Repeat("a", 64)
	puts := []struct {
		name, key, sha string
		size           int64
	}{
		{"bad key", "../x", good, 1},
		{"short sha", "k", "abc", 1},
		{"non-hex sha", "k", strings.Repeat("z", 64), 1},
		{"unknown size", "k", good, -1},
	}
	for _, p := range puts {
		if err := s.Put(ctx, p.key, strings.NewReader("x"), p.size, p.sha); err == nil {
			t.Errorf("put %s accepted", p.name)
		}
	}
	for _, ttl := range []time.Duration{0, -time.Minute, MaxPresignTTL + time.Second} {
		if _, err := s.PresignGet(ctx, "k", ttl); err == nil {
			t.Errorf("ttl %s accepted", ttl)
		}
	}
	if _, err := s.PresignGet(ctx, "a//b", time.Minute); err == nil {
		t.Error("bad key presigned")
	}
	if _, err := s.Stat(ctx, ""); err == nil {
		t.Error("empty key statted")
	}
}

// Signing needs no network: the region is set, so the client never looks the bucket up.
func TestPresignUsesThePublicEndpointOffline(t *testing.T) {
	c, err := LoadConfig(env(map[string]string{
		"DOJO_S3_ENDPOINT":        "http://s3:9000",
		"DOJO_S3_PUBLIC_ENDPOINT": "http://localhost:9000",
	}), true)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.PresignGet(context.Background(), "a/b.tar", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u, "http://localhost:9000/dojo-catalog/a/b.tar?") || !strings.Contains(u, "X-Amz-Signature=") {
		t.Fatalf("got %s", u)
	}
}

func TestAWSDefaultsToVirtualHostedRegionalEndpoint(t *testing.T) {
	s, err := New(Config{Region: "eu-west-1", Bucket: "dojo-pro-catalog", AccessKey: "a", SecretKey: "b"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.PresignGet(context.Background(), "k", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// minio-go picks the dualstack host of the region for a bare s3.<region> endpoint.
	if !strings.HasPrefix(u, "https://dojo-pro-catalog.s3.") || !strings.Contains(u, ".eu-west-1.amazonaws.com/k?") {
		t.Fatalf("got %s", u)
	}
}

// Stat is a HEAD. A service whose HEAD under-reports the size (3) while the GET sends 100 bytes
// leaves only the bounded read and the check after it between Get and an oversize body.
func TestGetNeverReturnsMoreThanTheCap(t *testing.T) {
	body := []byte(strings.Repeat("0123456789", 10))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.Header().Set("ETag", `"x"`)
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "3")
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	s, err := New(Config{Region: "us-east-1", Bucket: "bkt", Endpoint: srv.URL, PublicEndpoint: srv.URL, PathStyle: true, AccessKey: "a", SecretKey: "b"})
	if err != nil {
		t.Fatal(err)
	}
	for _, max := range []int64{3, 5, 99} {
		got, err := s.Get(context.Background(), "k", max)
		if !errors.Is(err, ErrTooLarge) || got != nil {
			t.Errorf("max %d: %d bytes, %v", max, len(got), err)
		}
	}
	if got, err := s.Get(context.Background(), "k", 100); err != nil || len(got) != 100 {
		t.Errorf("max 100: %d bytes, %v", len(got), err)
	}
}

func TestGetRefusesBadArgumentsBeforeTheNetwork(t *testing.T) {
	s, err := New(Config{Region: "us-east-1", Bucket: "bkt", Endpoint: "http://127.0.0.1:1", PublicEndpoint: "http://127.0.0.1:1", PathStyle: true, AccessKey: "a", SecretKey: "b"})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"staging/" + strings.Repeat("a", 32): "reserved",
		"a/../b":                             "segment",
		`a\b`:                                "backslash",
		"":                                   "1 to 1024",
	} {
		_, err := s.Get(context.Background(), key, 10)
		if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), want) {
			t.Errorf("key %q: %v, want an error naming %q", key, err, want)
		}
	}
	if _, err := s.Get(context.Background(), "k", -1); err == nil || errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), "negative") {
		t.Errorf("negative cap: %v", err)
	}
}
