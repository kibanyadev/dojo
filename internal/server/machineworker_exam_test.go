package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const examAttemptText = "00000000-0000-0000-0000-000000000009"

func examLease(state, step string) repo.MachineLease {
	l := mlease(state, step)
	l.Kind, l.ItemID, l.AttemptID = "exam", "", muid(9)
	return l
}

// examTestBundle is an exam bundle (setup.sh and a checks/ tree) with its ref.
func examTestBundle(t *testing.T) ([]byte, repo.ExamBundleRef) {
	t.Helper()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, body string }{{"setup.sh", "#!/bin/sh\necho EXAM\n"}, {"checks/checks.yaml", "checks: []\n"}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw.Bytes())
	return raw.Bytes(), repo.ExamBundleRef{Key: "exams/r/d/x.tar.gz", SHA256: hex.EncodeToString(sum[:]), Bytes: int64(raw.Len())}
}

func newExamWorker(t *testing.T, l repo.MachineLease) (*MachineWorker, *fakeMachineStore, *fakeMachineRunner, *machineLog, *int64) {
	t.Helper()
	w, st, rn, log := newMachineWorker(l)
	data, ref := examTestBundle(t)
	st.examRef = ref
	var max int64
	w.Bundles = fakeMachineBundles{data: data, max: &max}
	return w, st, rn, log, &max
}

func TestMachineWorkerExamStepOrder(t *testing.T) {
	for _, tc := range []struct {
		step string
		want []string
	}{
		{"machine", []string{"create", "advance:preparing/boot"}},
		{"boot", []string{"assign:" + examAttemptText, "setup:#!/bin/sh\necho EXAM", "advance:preparing/setup"}},
		{"setup", []string{"keys", "advance:ready/key"}},
	} {
		w, st, rn, log, max := newExamWorker(t, examLease("preparing", tc.step))
		if n, err := w.Tick(context.Background()); err != nil || n != 1 {
			t.Fatalf("%q: %d %v", tc.step, n, err)
		}
		if !reflect.DeepEqual(log.calls, tc.want) {
			t.Fatalf("%q: calls %q, want %q", tc.step, log.calls, tc.want)
		}
		if tc.step == "machine" && !reflect.DeepEqual(rn.kinds, []string{runnerapi.KindExam}) {
			t.Errorf("the exam machine was created as %v", rn.kinds)
		}
		if tc.step == "boot" && *max != st.examRef.Bytes {
			t.Errorf("bundle read under cap %d, want the snapshot's %d", *max, st.examRef.Bytes)
		}
	}
}

func TestMachineWorkerLabIsStillCreatedAsALab(t *testing.T) {
	w, _, rn, _ := newMachineWorker(mlease("preparing", "machine"))
	_, _ = w.Tick(context.Background())
	if !reflect.DeepEqual(rn.kinds, []string{runnerapi.KindLab}) {
		t.Fatalf("kinds %v", rn.kinds)
	}
}

func TestMachineWorkerExamWritesNoLabEvents(t *testing.T) {
	w, st, _, _, _ := newExamWorker(t, examLease("preparing", "setup"))
	_, _ = w.Tick(context.Background())
	if len(st.events) != 0 || st.moves[0].State != "ready" {
		t.Fatalf("events %v moves %+v", st.events, st.moves)
	}
	for _, e := range []repo.MachineEnd{{Ended: true, LearnerID: muid(4), State: "destroyed"}, {Ended: true, LearnerID: muid(4), State: "failed", EndReason: "setup"}} {
		w, st, _, _, _ = newExamWorker(t, examLease("stopping", ""))
		st.end = e
		_, _ = w.Tick(context.Background())
		if len(st.events) != 0 || len(st.failedEvents) != 0 {
			t.Fatalf("end %+v wrote events %v %v", e, st.events, st.failedEvents)
		}
	}
}

// The bundle is the snapshot's: its size is the cap, and a different size, hash or shape never reaches the machine.
func TestMachineWorkerExamBundleChecks(t *testing.T) {
	data, ref := examTestBundle(t)
	for _, tc := range []struct {
		name string
		mod  func(*fakeMachineStore, *MachineWorker)
	}{
		{"sha mismatch", func(st *fakeMachineStore, _ *MachineWorker) { st.examRef.SHA256 = strings.Repeat("0", 64) }},
		{"size mismatch", func(st *fakeMachineStore, _ *MachineWorker) { st.examRef.Bytes++ }},
		{"ticket bundle", func(_ *fakeMachineStore, w *MachineWorker) { w.Bundles = fakeMachineBundles{} }},
		{"ref unreadable", func(st *fakeMachineStore, _ *MachineWorker) { st.examErr = errors.New("db down") }},
		{"storage error", func(_ *fakeMachineStore, w *MachineWorker) { w.Bundles = fakeMachineBundles{err: errors.New("down")} }},
	} {
		w, st, _, log := newMachineWorker(examLease("preparing", "boot"))
		st.examRef = ref
		w.Bundles = fakeMachineBundles{data: data}
		tc.mod(st, w)
		if n, _ := w.Tick(context.Background()); n != 0 {
			t.Errorf("%s: the row moved", tc.name)
		}
		for _, c := range log.calls {
			if strings.HasPrefix(c, "assign") || strings.HasPrefix(c, "setup") || strings.HasPrefix(c, "advance") {
				t.Errorf("%s: %q reached the machine", tc.name, c)
			}
		}
	}
}
