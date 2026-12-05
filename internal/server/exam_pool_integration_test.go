//go:build integration

package server_test

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// The exam pool (design 3.13, R52): its refill, its rotation, and the Start that absorbs a warm exam row.

func examPoolFlags(t *testing.T, slots, pool string) {
	t.Helper()
	flag(t, "max_exam_machines", slots)
	flag(t, "exam_warm_pool_size", pool)
	t.Cleanup(func() {
		flag(t, "max_exam_machines", "2")
		flag(t, "exam_warm_pool_size", "0")
	})
}

const warmExamRow = "INSERT INTO machines (kind, state, runner_id, instance_id, private_ip, ready_at, expires_at) " +
	"VALUES ('exam', 'warm', gen_random_uuid(), 'inst-exam', '10.9.0.7', now(), now() + interval '%s')"

func TestExamPoolRefillRotationAndCeilings(t *testing.T) {
	quietMachines(t)
	asOwner(t, "DELETE FROM machines")
	t.Cleanup(func() { asOwner(t, "DELETE FROM machines") })
	flag(t, "max_concurrent_machines", "10")
	examPoolFlags(t, "3", "2")
	s := poolStore(t)

	if res := balance(t, s); res.ExamRefilled != 2 {
		t.Fatalf("first refill: %+v", res)
	}
	if got := dbq(t, "SELECT count(*)||'/'||count(DISTINCT runner_id)||'/'||count(*) FILTER (WHERE org_id IS NULL AND learner_id IS NULL AND attempt_id IS NULL) FROM machines WHERE kind = 'exam' AND state = 'creating'"); got != "2/2/2" {
		t.Fatalf("pool rows (count/distinct runner ids/ownerless): %s", got)
	}
	if res := balance(t, s); res.ExamRefilled != 0 || res.Refilled != 0 {
		t.Fatalf("a full pool changed: %+v", res)
	}

	// A pool larger than the slots is read as the slots, and an exam in use takes its slot out of the pool.
	asOwner(t, "DELETE FROM machines")
	flag(t, "exam_warm_pool_size", "9")
	learner := poolLearners(t, 1)[0]
	asOwner(t, "INSERT INTO machines (org_id, learner_id, kind, state, expires_at) SELECT org_id, id, 'exam', 'paused', now() + interval '3 hours' FROM learners WHERE id = '"+learner+"'")
	if res := balance(t, s); res.ExamRefilled != 2 {
		t.Fatalf("3 slots, 1 in use: %+v", res)
	}

	// The machine ceiling bounds it too.
	asOwner(t, "DELETE FROM machines WHERE learner_id IS NULL")
	flag(t, "max_concurrent_machines", "2")
	if res := balance(t, s); res.ExamRefilled != 1 {
		t.Fatalf("ceiling 2 with one held: %+v", res)
	}
	flag(t, "max_concurrent_machines", "10")

	// A warm exam row past its hour is rotated like a lab one and its replacement waits for the destroy.
	asOwner(t, "DELETE FROM machines")
	asOwner(t, strings.Replace(warmExamRow, "interval '%s'", "interval '1 hour'", 1))
	asOwner(t, "UPDATE machines SET expires_at = now() - interval '1 minute'")
	flag(t, "exam_warm_pool_size", "1")
	flag(t, "max_exam_machines", "1")
	if res := balance(t, s); res.Rotated != 1 || res.ExamRefilled != 0 {
		t.Fatalf("rotation: %+v", res)
	}
	if got := dbq(t, "SELECT state||'/'||end_reason FROM machines"); got != "stopping/rotated" {
		t.Fatalf("rotated row: %s", got)
	}
	destroyStopping(t)
	if res := balance(t, s); res.ExamRefilled != 1 {
		t.Fatalf("replacement: %+v", res)
	}
	if res := balance(t, s); res != (repo.PoolResult{}) {
		t.Fatalf("settled pool changed: %+v", res)
	}
}

func TestExamStartAbsorbsAWarmExamRow(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	examPoolFlags(t, "1", "1")
	asOwner(t, strings.Replace(warmExamRow, "%s", "1 hour", 1))
	warm := dbq(t, "SELECT id||'/'||runner_id FROM machines")
	id := preflightFor(t, ada)
	// exam_slot counts the warm row: the only slot is the pool's.
	if _, out := ada.exam(http.MethodGet, "/v1/exams/current", nil); lineStatus(attemptOf(t, out), "exam_slot") != "ok" {
		t.Fatalf("exam_slot with a warm row: %s", out)
	}

	// The one slot is the warm row's, and absorbing it needs no free slot.
	a := startExam(t, ada)
	if a.State != "preparing" {
		t.Fatalf("started: %+v", a)
	}
	if got := dbq(t, "SELECT state||'/'||end_reason FROM machines WHERE id = '"+strings.Split(warm, "/")[0]+"'"); got != "destroyed/absorbed" {
		t.Fatalf("pool row: %s", got)
	}
	if got := dbq(t, "SELECT kind||'/'||state||'/'||step||'/'||from_pool||'/'||(runner_id = '"+strings.Split(warm, "/")[1]+"')||'/'||instance_id||'/'||host(private_ip)||'/'||(attempt_id = '"+id+"')||'/'||(learner_id IS NOT NULL)"+
		" FROM machines WHERE attempt_id IS NOT NULL"); got != "exam/preparing/boot/true/true/inst-exam/10.9.0.7/true/true" {
		t.Fatalf("absorbed row: %s", got)
	}
	if n := dbq(t, "SELECT count(*) FROM machines WHERE state <> 'destroyed'"); n != "1" {
		t.Fatalf("%s live rows after the absorption", n)
	}
}

func TestExamStartIgnoresAnExpiredWarmRowAndLabPoolRows(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	examPoolFlags(t, "1", "1")
	asOwner(t, strings.Replace(warmExamRow, "%s", "1 hour", 1))
	asOwner(t, "UPDATE machines SET expires_at = now() - interval '1 minute'")
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, ready_at, expires_at) VALUES ('lab', 'warm', gen_random_uuid(), 'inst-lab', now(), now() + interval '1 hour')")
	preflightFor(t, ada)
	// The expired pool row still holds the only slot, and a lab pool machine is never given to an exam.
	if code, out := ada.exam(http.MethodPost, "/v1/exams/current/start", confirm); code != 503 || !strings.Contains(out, "exam_full") {
		t.Fatalf("start: %d %s", code, out)
	}
	if got := dbq(t, "SELECT count(*) FROM machines WHERE state = 'warm'"); got != "2" {
		t.Fatalf("a refused start moved pool rows: %s", got)
	}
}

// A pool row is booted with no variant setup; the absorbed row runs the snapshot's setup and key steps on it.
func TestExamPoolRowIsSetUpAfterAbsorption(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	b, err := catalog.BuildExamBundle(os.DirFS("../catalog/testdata/catalog"), "support-l1/day-01")
	if err != nil {
		t.Fatal(err)
	}
	putExamBundle(t, b)
	asOwner(t, "UPDATE exam_variants SET bundle_key = '"+b.Key()+"', bundle_sha256 = '"+b.SHA256+"', bundle_bytes = "+strconv.Itoa(len(b.Data)))

	dropQuietMachines(t)()
	endLiveMachines(t)
	asOwner(t, "DELETE FROM machines")
	flag(t, "warm_pool_size", "0")
	// Registered before examPoolFlags, so it runs after the flags are back at 0: the live pool must not refill a
	// row between this cleanup and the flag reset.
	t.Cleanup(func() {
		flag(t, "warm_pool_size", "1")
		endLiveMachines(t)
		asOwner(t, "DELETE FROM machines")
	})
	examPoolFlags(t, "1", "1")
	balance(t, poolStore(t))
	wait := func(want, what string) {
		t.Helper()
		for end := time.Now().Add(180 * time.Second); dbq(t, "SELECT coalesce(string_agg(state||'/'||coalesce(step, ''), ','), '') FROM machines WHERE state <> 'destroyed' AND kind = 'exam'") != want; time.Sleep(200 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %s", what, dbq(t, "SELECT state, step, tries, failure_detail FROM machines"))
			}
		}
	}
	wait("warm/", "the pool row never warmed")
	runner := dbq(t, "SELECT runner_id FROM machines WHERE state = 'warm'")
	name := "dojo-m-" + runner
	if got := dockerExec(t, name, "sh", "-c", "ls /etc/exam-fixture 2>&1 || true"); strings.Contains(got, "printer.conf") {
		t.Fatalf("the warm machine already had the variant's setup: %q", got)
	}

	id := preflightFor(t, ada)
	startExam(t, ada)
	wait("ready/key", "the absorbed row never got ready")
	if got := dbq(t, "SELECT runner_id FROM machines WHERE attempt_id = '"+id+"'"); got != runner {
		t.Fatalf("the exam did not take the pool machine: %s, want %s", got, runner)
	}
	if got := dockerExec(t, name, "cat", "/etc/exam-fixture/printer.conf"); !strings.Contains(got, "queue=stuck") {
		t.Fatalf("the exam setup.sh did not run on the pool machine: %q", got)
	}
}
