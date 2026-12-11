package catalog

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/kibanyadev/dojo/internal/exam/checks"
)

const checksDirName = "checks"

// readChecks validates a variant directory against R76 and R77: only variant.yaml, setup.sh, checks/,
// solution.sh and wrong-*.sh; checks/ holds checks.yaml and baseline.json and nothing else; an exam
// with a machine item needs checks.yaml, and every watch path needs a baseline.
func readChecks(tree fs.FS, exam *Exam, v *Variant, dir string) error {
	ents, err := fs.ReadDir(tree, dir)
	if err != nil {
		return err
	}
	var haveChecks bool
	for _, e := range ents {
		name := e.Name()
		switch {
		case name == checksDirName && e.IsDir():
			haveChecks = true
		case name == checksDirName:
			return &Error{File: path.Join(dir, name), Msg: "must be a directory (links are refused)"}
		case (name == VariantFileName || name == "setup.sh" || name == "solution.sh" || isWrongFix(name)) && e.Type().IsRegular():
		default:
			return &Error{File: path.Join(dir, name), Msg: "is not allowed in a variant directory (variant.yaml, setup.sh, checks/, solution.sh and wrong-*.sh only)"}
		}
	}
	var machine []string
	for _, it := range exam.Items {
		if it.Kind == ExamKindMachine {
			machine = append(machine, it.Code)
		}
	}
	cdir := path.Join(dir, checksDirName)
	if !haveChecks {
		if len(machine) > 0 {
			return &Error{File: cdir, Msg: "is missing (the exam has a machine item, which needs checks)"}
		}
		return nil
	}
	cents, err := fs.ReadDir(tree, cdir)
	if err != nil {
		return err
	}
	for _, e := range cents {
		if n := e.Name(); (n != checks.FileName && n != checks.BaselineName) || !e.Type().IsRegular() {
			return &Error{File: path.Join(cdir, n), Msg: "is refused (checks.yaml and baseline.json, as regular files, only)"}
		}
	}
	file := path.Join(cdir, checks.FileName)
	raw, err := fs.ReadFile(tree, file)
	if errors.Is(err, fs.ErrNotExist) {
		return &Error{File: cdir, Msg: "has no " + checks.FileName}
	}
	if err != nil {
		return err
	}
	if v.Checks, err = checks.Parse(file, raw, machine); err != nil {
		return err
	}
	bfile := path.Join(cdir, checks.BaselineName)
	raw, err = fs.ReadFile(tree, bfile)
	switch {
	case errors.Is(err, fs.ErrNotExist) && len(v.Checks.Watch) > 0:
		return &Error{File: cdir, Msg: fmt.Sprintf("has no %s (watch names %d paths)", checks.BaselineName, len(v.Checks.Watch))}
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	v.Baseline, err = checks.ParseBaseline(bfile, raw, v.Checks.Watch)
	return err
}

func isWrongFix(name string) bool {
	return strings.HasPrefix(name, "wrong-") && strings.HasSuffix(name, ".sh")
}
