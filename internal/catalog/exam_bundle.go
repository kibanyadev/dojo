package catalog

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
)

// BuildExamBundle validates the exam variant <role>/<variant> in the tree and builds its bundle:
// setup.sh and checks/ (checks.yaml and baseline.json), nothing else (variant.yaml holds the rubrics and the
// learner-facing text, and stays out). The rules are those of BuildBundle: reproducible bytes,
// LF line endings for setup.sh, links and devices refused, the same caps. Its key is under exams/.
func BuildExamBundle(tree fs.FS, id string) (*Bundle, error) {
	role, _, ok := strings.Cut(id, "/")
	if !ok || !idRE.MatchString(id) || len(id) > maxIDLen {
		return nil, fmt.Errorf("%w: %q (expected <role>/<variant>)", ErrNotFound, id)
	}
	dir := path.Join(ExamsDir, id)
	if _, err := fs.Stat(tree, path.Join(dir, VariantFileName)); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: exam variant %s", ErrNotFound, id)
	}
	exam, err := readExam(tree, role)
	if err != nil {
		return nil, err
	}
	v, err := readVariant(tree, exam, id)
	if err != nil {
		return nil, err
	}
	if err := noSymlinkAbove(tree, dir); err != nil {
		return nil, err
	}
	info, err := fs.Lstat(tree, path.Join(dir, "setup.sh"))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s/setup.sh: not a regular file (links and devices are refused)", dir)
	}
	entries := []entry{{name: "setup.sh", data: v.Setup, exec: true}}
	extra, err := collectFiles(tree, dir, "checks", false)
	if err != nil {
		return nil, err
	}
	b, err := pack(id, append(entries, extra...))
	if err != nil {
		return nil, err
	}
	b.exam = true
	return b, nil
}
