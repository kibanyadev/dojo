//go:build integration

package server_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// Story rows go through the learner's class-6 lock and the one-a-day rule (design 3.10). Every test here scopes
// to kind 'story' and the fixture's learner, so other inbox kinds are never read or counted.

func storyFixture(t *testing.T, zone string) (browserKeys, string) {
	t.Helper()
	pushFixture(t)
	clean := func() { asOwner(t, "DELETE FROM inbox_items WHERE kind IN ('check', 'story')") }
	clean()
	t.Cleanup(clean)
	if zone != "" {
		asOwner(t, "UPDATE learners SET time_zone = '"+zone+"' WHERE github_id = 1001")
	}
	k, token := newBrowserKeys(t), newToken(t)
	addSubscription(t, k, fakePushURL(t)+"/push/"+token)
	return k, token
}

func addStory(t *testing.T, ref string) {
	t.Helper()
	asOwner(t, fmt.Sprintf("INSERT INTO inbox_items (org_id, learner_id, kind, ref, title, body, url, push_state, push_next_at) "+
		"SELECT org_id, id, 'story', '%s', 'Story %s', 'A new story.', '/s/%s', 'pending', now() FROM learners WHERE github_id = 1001", ref, ref, ref))
}

func storyState(t *testing.T, ref string) string {
	t.Helper()
	return asOwner(t, fmt.Sprintf("SELECT push_state || '|' || push_tries || '|' || (pushed_at IS NOT NULL) FROM inbox_items WHERE kind = 'story' AND ref = '%s'", ref))
}

func at(h, d int) func() time.Time {
	return func() time.Time { return time.Date(2026, 1, d, h, 0, 0, 0, time.UTC) }
}

func TestPushStoryOneADayIntegration(t *testing.T) {
	_, token := storyFixture(t, "")
	store := reviewStore(t)

	addStory(t, "s1")
	if n := pushTick(t, pushWorker(t, store, at(12, 15))); n != 1 || len(fakePushes(t, token)) != 1 {
		t.Fatalf("first story: wrote %d", n)
	}
	if s := storyState(t, "s1"); s != "sent|0|true" {
		t.Fatalf("s1: %s", s)
	}

	// A second story the same local day is skipped, and stays skipped on the next day.
	addStory(t, "s2")
	if n := pushTick(t, pushWorker(t, store, at(15, 15))); n != 1 || len(fakePushes(t, token)) != 1 {
		t.Fatalf("second story: wrote %d", n)
	}
	if s := storyState(t, "s2"); s != "skipped|0|false" {
		t.Fatalf("s2: %s", s)
	}
	if n := pushTick(t, pushWorker(t, store, at(12, 16))); n != 0 || len(fakePushes(t, token)) != 1 {
		t.Fatalf("skipped story came back: %d", n)
	}

	// The next local day a new story goes out.
	addStory(t, "s3")
	if n := pushTick(t, pushWorker(t, store, at(12, 16))); n != 1 || len(fakePushes(t, token)) != 2 {
		t.Fatalf("next day: wrote %d", n)
	}
	if s := storyState(t, "s3"); s != "sent|0|true" {
		t.Fatalf("s3: %s", s)
	}
}

func TestPushStoryDayFollowsTheLearnersZoneIntegration(t *testing.T) {
	_, token := storyFixture(t, "Asia/Tokyo")
	store := reviewStore(t)
	utc := func(d, h, m int) func() time.Time {
		return func() time.Time { return time.Date(2026, 1, d, h, m, 0, 0, time.UTC) }
	}

	// 23:30 UTC on the 15th is 08:30 on the 16th in Tokyo; 00:30 UTC on the 16th is 09:30, the same Tokyo day.
	addStory(t, "t1")
	if n := pushTick(t, pushWorker(t, store, utc(15, 23, 30))); n != 1 || len(fakePushes(t, token)) != 1 {
		t.Fatalf("t1: wrote %d", n)
	}
	addStory(t, "t2")
	if n := pushTick(t, pushWorker(t, store, utc(16, 0, 30))); n != 1 || len(fakePushes(t, token)) != 1 {
		t.Fatalf("t2: wrote %d", n)
	}
	if s := storyState(t, "t2"); s != "skipped|0|false" {
		t.Fatalf("t2 crosses the UTC midnight but not the Tokyo one: %s", s)
	}

	// 23:30 UTC on the 16th is 08:30 on the 17th in Tokyo: a new day there, the same UTC day as t2.
	addStory(t, "t3")
	if n := pushTick(t, pushWorker(t, store, utc(16, 23, 30))); n != 1 || len(fakePushes(t, token)) != 2 {
		t.Fatalf("t3: wrote %d", n)
	}
	if s := storyState(t, "t3"); s != "sent|0|true" {
		t.Fatalf("t3: %s", s)
	}
}

func TestPushStoryUTCDayIntegration(t *testing.T) {
	_, token := storyFixture(t, "")
	store := reviewStore(t)
	// 20:00 on the 15th and 09:00 on the 16th are 13 hours apart but on different UTC days.
	addStory(t, "u1")
	pushTick(t, pushWorker(t, store, at(20, 15)))
	addStory(t, "u2")
	if n := pushTick(t, pushWorker(t, store, at(9, 16))); n != 1 || len(fakePushes(t, token)) != 2 {
		t.Fatalf("u2: wrote %d", n)
	}
}

func TestPushStoryQuietHoursAndChecksIntegration(t *testing.T) {
	_, token := storyFixture(t, "")
	store := reviewStore(t)
	addStory(t, "q1")
	if n := pushTick(t, pushWorker(t, store, at(23, 15))); n != 1 || len(fakePushes(t, token)) != 0 {
		t.Fatalf("quiet story: wrote %d", n)
	}
	if s := storyState(t, "q1"); s != "skipped|0|false" {
		t.Fatalf("q1: %s", s)
	}
	// A skipped story does not count as the day's story, and checks are not stories: neither blocks a story.
	addCheck(t, "foundations/c1")
	addStory(t, "q2")
	if n := pushTick(t, pushWorker(t, store, at(12, 15))); n != 2 || len(fakePushes(t, token)) != 2 {
		t.Fatalf("check and story: wrote %d", n)
	}
	if s := checkState(t, "foundations/c1"); s != "sent|0|true" {
		t.Fatalf("check: %s", s)
	}
	if s := storyState(t, "q2"); s != "sent|0|true" {
		t.Fatalf("q2: %s", s)
	}
}

func storyLearner(t *testing.T) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	if err := id.Scan(asOwner(t, "SELECT id FROM learners WHERE github_id = 1001")); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPushStoryLockHeldElsewhereIntegration(t *testing.T) {
	_, token := storyFixture(t, "")
	store := reviewStore(t)
	learner := storyLearner(t)
	addStory(t, "l1")

	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := store.WithStoryLock(context.Background(), learner, func(context.Context, repo.StoryTx) (bool, error) {
			close(held)
			<-release
			return false, nil
		})
		done <- err
	}()
	<-held
	n := pushTick(t, pushWorker(t, store, at(12, 15)))
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n != 0 || len(fakePushes(t, token)) != 0 {
		t.Fatalf("sent while the lock was held: %d", n)
	}
	if s := storyState(t, "l1"); s != "pending|0|false" {
		t.Fatalf("l1: %s", s)
	}
	secs := asOwner(t, "SELECT round(extract(epoch FROM push_next_at - now()))::int FROM inbox_items WHERE kind = 'story'")
	if secs != "5" && secs != "4" {
		t.Fatalf("lease moved by %ss, want 5", secs)
	}

	// Once the lock is free and the 5 s are over, the row is sent.
	asOwner(t, "UPDATE inbox_items SET push_next_at = now() WHERE kind = 'story'")
	if n := pushTick(t, pushWorker(t, store, at(12, 15))); n != 1 || len(fakePushes(t, token)) != 1 {
		t.Fatalf("after release: %d", n)
	}
}

func TestPushStoryLockedRowSkippedAsSameDayIntegration(t *testing.T) {
	_, token := storyFixture(t, "")
	store := reviewStore(t)
	addStory(t, "m1")
	addStory(t, "m2")
	// m1 is pushed by someone else while m2's lease is on hold; m2 then finds the day taken.
	asOwner(t, "UPDATE inbox_items SET push_state = 'sent', pushed_at = '2026-01-15 09:00:00+00' WHERE kind = 'story' AND ref = 'm1'")
	if n := pushTick(t, pushWorker(t, store, at(12, 15))); n != 1 || len(fakePushes(t, token)) != 0 {
		t.Fatalf("m2: wrote %d", n)
	}
	if s := storyState(t, "m2"); s != "skipped|0|false" {
		t.Fatalf("m2: %s", s)
	}
}

func TestPushStoryWorkersRaceSendAtMostOneIntegration(t *testing.T) {
	_, token := storyFixture(t, "")
	store := reviewStore(t)
	for i := range 6 {
		addStory(t, fmt.Sprintf("r%d", i))
	}
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := pushWorker(t, store, at(12, 15)).Tick(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	// Rows a worker found locked were moved 5 s ahead: bring them back and let a final tick decide them.
	asOwner(t, "UPDATE inbox_items SET push_next_at = now() WHERE kind = 'story' AND push_state = 'pending'")
	pushTick(t, pushWorker(t, store, at(12, 15)))
	if got := len(fakePushes(t, token)); got != 1 {
		t.Fatalf("pushes %d, want 1", got)
	}
	if s := asOwner(t, "SELECT count(*) FROM inbox_items WHERE kind = 'story' AND push_state = 'sent'"); s != "1" {
		t.Fatalf("sent rows: %s", s)
	}
	if s := asOwner(t, "SELECT count(*) FROM inbox_items WHERE kind = 'story' AND push_state = 'skipped'"); s != "5" {
		t.Fatalf("skipped rows: %s", s)
	}
}
