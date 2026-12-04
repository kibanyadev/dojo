package catalog_test

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/kibanyadev/dojo/internal/catalog"
)

const fixtureVariantID = "support-l1/day-01"

func TestBuildExamBundle(t *testing.T) {
	b, err := catalog.BuildExamBundle(os.DirFS("testdata/catalog"), fixtureVariantID)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b.Data)
	if b.SHA256 != hex.EncodeToString(sum[:]) {
		t.Error("SHA256 is not the hash of Data")
	}
	if want := "exams/support-l1/day-01/" + b.SHA256 + ".tar.gz"; b.Key() != want {
		t.Errorf("key = %s, want %s", b.Key(), want)
	}
	var names []string
	for _, h := range listTar(t, b.Data) {
		names = append(names, h.Name)
		if h.ModTime.Unix() != 0 || h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" {
			t.Errorf("%s: mtime %v uid %d gid %d", h.Name, h.ModTime, h.Uid, h.Gid)
		}
		if h.Name == "setup.sh" && h.Mode != 0o755 {
			t.Errorf("setup.sh mode %o", h.Mode)
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
			t.Errorf("%s: type %q", h.Name, h.Typeflag)
		}
	}
	if got := strings.Join(names, " "); got != "setup.sh" {
		t.Errorf("entries = %s, want setup.sh only (no variant.yaml, which holds the rubrics)", got)
	}
}

func TestBuildExamBundleIsReproducible(t *testing.T) {
	a, err := catalog.BuildExamBundle(examTree(), fixtureVariantID)
	if err != nil {
		t.Fatal(err)
	}
	m := examTree()
	m["exams/support-l1/day-01/setup.sh"].ModTime = m["exams/support-l1/day-01/setup.sh"].ModTime.AddDate(1, 0, 0)
	b, err := catalog.BuildExamBundle(m, fixtureVariantID)
	if err != nil {
		t.Fatal(err)
	}
	if a.SHA256 != b.SHA256 {
		t.Error("the hash changed with the file time")
	}
	m["exams/support-l1/day-01/setup.sh"] = &fstest.MapFile{Data: []byte("#!/bin/sh\r\n")}
	c, err := catalog.BuildExamBundle(m, fixtureVariantID)
	if err != nil {
		t.Fatal(err)
	}
	if c.SHA256 != a.SHA256 {
		t.Error("CRLF in setup.sh changed the hash")
	}
}

func TestBuildExamBundleWithChecks(t *testing.T) {
	m := examTree()
	m["exams/support-l1/day-01/checks/a.sh"] = &fstest.MapFile{Data: []byte("a")}
	m["exams/support-l1/day-01/checks/sub/b.txt"] = &fstest.MapFile{Data: []byte("b")}
	// checks/ never reaches a learner, so a name a ticket's files/ refuses is fine here.
	m["exams/support-l1/day-01/checks/wrong-fix.sh"] = &fstest.MapFile{Data: []byte("w")}
	b, err := catalog.BuildExamBundle(m, fixtureVariantID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, h := range listTar(t, b.Data) {
		names = append(names, h.Name)
	}
	if got, want := strings.Join(names, " "), "checks/ checks/a.sh checks/sub/ checks/sub/b.txt checks/wrong-fix.sh setup.sh"; got != want {
		t.Errorf("entries = %s, want %s", got, want)
	}
}

func TestBuildExamBundleErrors(t *testing.T) {
	tests := []struct {
		name   string
		id     string
		mutate func(fstest.MapFS)
		want   string
	}{
		{"unknown variant", "support-l1/day-09", func(fstest.MapFS) {}, "not found"},
		{"malformed id", "day-01", func(fstest.MapFS) {}, "not found"},
		{"no setup.sh", fixtureVariantID, func(m fstest.MapFS) { delete(m, "exams/support-l1/day-01/setup.sh") }, "setup.sh"},
		{"broken variant", fixtureVariantID, func(m fstest.MapFS) {
			m["exams/support-l1/day-01/variant.yaml"] = &fstest.MapFile{Data: []byte("nope: 1\n")}
		}, "variant.yaml"},
		{"colliding names", fixtureVariantID, func(m fstest.MapFS) {
			m["exams/support-l1/day-01/checks/A.sh"] = &fstest.MapFile{Data: []byte("a")}
			m["exams/support-l1/day-01/checks/a.sh"] = &fstest.MapFile{Data: []byte("a")}
		}, "letter case"},
		{"checks is a file", fixtureVariantID, func(m fstest.MapFS) {
			m["exams/support-l1/day-01/checks"] = &fstest.MapFile{Data: []byte("a")}
		}, "directory"},
		{"too large", fixtureVariantID, func(m fstest.MapFS) {
			m["exams/support-l1/day-01/checks/big"] = &fstest.MapFile{Data: make([]byte, catalog.MaxUnpackedBytes+1)}
		}, "more than"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := examTree()
			tt.mutate(m)
			if _, err := catalog.BuildExamBundle(m, tt.id); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v lacks %q", err, tt.want)
			}
		})
	}
}

func TestExamBundleKeyIsNeverUnderBundles(t *testing.T) {
	k := catalog.ExamBundleKey(fixtureVariantID, "abc")
	if k != "exams/support-l1/day-01/abc.tar.gz" || strings.HasPrefix(k, "bundles/") {
		t.Errorf("key = %s", k)
	}
}

func TestBuildExamBundleRefusesLinks(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		mutate func(t *testing.T, dir string)
		want   string
	}{
		{"symlinked setup.sh", func(t *testing.T, dir string) {
			must(t, os.Remove(filepath.Join(dir, "setup.sh")))
			linkOrSkip(t, outside, filepath.Join(dir, "setup.sh"))
		}, "not a regular file"},
		{"symlinked checks dir", func(t *testing.T, dir string) {
			linkOrSkip(t, filepath.Dir(outside), filepath.Join(dir, "checks"))
		}, "must be a directory"},
		{"symlink inside checks", func(t *testing.T, dir string) {
			must(t, os.MkdirAll(filepath.Join(dir, "checks"), 0o755))
			linkOrSkip(t, outside, filepath.Join(dir, "checks", "link"))
		}, "is refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "exams", "support-l1", "day-01")
			must(t, os.MkdirAll(dir, 0o755))
			must(t, os.WriteFile(filepath.Join(root, "catalog.yaml"), []byte(validCatalog), 0o644))
			must(t, os.WriteFile(filepath.Join(root, "exams", "support-l1", "exam.yaml"), []byte(validExam), 0o644))
			must(t, os.WriteFile(filepath.Join(dir, "variant.yaml"), []byte(validVariant), 0o644))
			must(t, os.WriteFile(filepath.Join(dir, "setup.sh"), []byte("s"), 0o644))
			tt.mutate(t, dir)
			if _, err := catalog.BuildExamBundle(os.DirFS(root), fixtureVariantID); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v lacks %q", err, tt.want)
			}
		})
	}
}

func linkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
}
