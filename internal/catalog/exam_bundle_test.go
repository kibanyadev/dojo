package catalog_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
	if got := strings.Join(names, " "); got != "checks/ checks/baseline.json checks/checks.yaml setup.sh" {
		t.Errorf("entries = %s, want setup.sh and checks/ only (no variant.yaml, which holds the rubrics)", got)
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
	m["exams/support-l1/day-01/checks/baseline.json"] = &fstest.MapFile{Data: []byte("{}")}
	// The harness files stay beside the variant and never enter the bundle.
	m["exams/support-l1/day-01/solution.sh"] = &fstest.MapFile{Data: []byte("s")}
	m["exams/support-l1/day-01/wrong-fix.sh"] = &fstest.MapFile{Data: []byte("w")}
	b, err := catalog.BuildExamBundle(m, fixtureVariantID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, h := range listTar(t, b.Data) {
		names = append(names, h.Name)
	}
	if got, want := strings.Join(names, " "), "checks/ checks/baseline.json checks/checks.yaml setup.sh"; got != want {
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
		{"checks is a file", fixtureVariantID, func(m fstest.MapFS) {
			m["exams/support-l1/day-01/checks"] = &fstest.MapFile{Data: []byte("a")}
		}, "directory"},
		{"other file in the variant", fixtureVariantID, func(m fstest.MapFS) {
			m["exams/support-l1/day-01/notes.md"] = &fstest.MapFile{Data: []byte("n")}
		}, "notes.md"},
		{"other file in checks", fixtureVariantID, func(m fstest.MapFS) {
			m["exams/support-l1/day-01/checks/a.sh"] = &fstest.MapFile{Data: []byte("a")}
		}, "checks/a.sh"},
		{"no checks", fixtureVariantID, func(m fstest.MapFS) {
			delete(m, "exams/support-l1/day-01/checks/checks.yaml")
		}, "checks"},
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

func TestReadExamBundle(t *testing.T) {
	b, err := catalog.BuildExamBundle(os.DirFS("testdata/catalog"), fixtureVariantID)
	if err != nil {
		t.Fatal(err)
	}
	o, err := catalog.ReadExamBundle(b.Data, b.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if script, ok := o.File("setup.sh"); !ok || !strings.HasPrefix(string(script), "#!") {
		t.Errorf("setup.sh = %q, %v", script, ok)
	}
	if o.Ticket != nil {
		t.Error("an exam bundle has no ticket")
	}
	if _, err := catalog.ReadExamBundle(b.Data, strings.Repeat("0", 64)); err == nil {
		t.Error("a wrong hash was accepted")
	}
	if _, err := catalog.ReadExamBundle(make([]byte, catalog.MaxBundleBytes+1), b.SHA256); err == nil {
		t.Error("an oversized bundle was accepted")
	}
}

func TestReadExamBundleKeepsChecksAndRefusesTicketShapes(t *testing.T) {
	pack := func(files map[string]string) ([]byte, string) {
		var raw bytes.Buffer
		gz := gzip.NewWriter(&raw)
		tw := tar.NewWriter(gz)
		for _, n := range slices.Sorted(maps.Keys(files)) {
			if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o755, Size: int64(len(files[n])), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(files[n])); err != nil {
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
		return raw.Bytes(), hex.EncodeToString(sum[:])
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		ok    bool
	}{
		{"setup and both check files", map[string]string{"setup.sh": "#!/bin/sh\n", "checks/checks.yaml": "x", "checks/baseline.json": "{}"}, true},
		{"a loose file under checks", map[string]string{"setup.sh": "#!/bin/sh\n", "checks/solution.sh": "x"}, false},
		{"setup only", map[string]string{"setup.sh": "#!/bin/sh\n"}, true},
		{"no setup", map[string]string{"checks/a.sh": "x"}, false},
		{"a ticket file", map[string]string{"setup.sh": "x", "check.sh": "x"}, false},
		{"files/ is a ticket's", map[string]string{"setup.sh": "x", "files/a": "x"}, false},
		{"a file under setup.sh", map[string]string{"setup.sh": "x", "setup.sh/a": "x"}, false},
	} {
		data, sum := pack(tc.files)
		_, err := catalog.ReadExamBundle(data, sum)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok = %v", tc.name, err, tc.ok)
		}
	}
}
