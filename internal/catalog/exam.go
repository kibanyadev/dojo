package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/kibanyadev/dojo/internal/exam/checks"
	"github.com/kibanyadev/dojo/internal/exam/limits"
)

// Exam content formats and limits from section 3.13.
const (
	ExamsDir            = "exams"
	ExamFileName        = "exam.yaml"
	VariantFileName     = "variant.yaml"
	ExamKindMachine     = "machine"
	ExamKindRubric      = "rubric"
	MaxExamParts        = 6
	MaxExamItems        = 8
	MaxExamTitle        = 80
	MaxExamCriteria     = 12
	MaxExamCriterion    = 200
	MaxDefendChars      = 300
	DefendQuestions     = 3
	maxExamCodeLen      = 24
	MaxCriterionIDBytes = 32
)

var (
	examCodeRE  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
	criterionRE = regexp.MustCompile(fmt.Sprintf(`^[a-z0-9-]{1,%d}$`, MaxCriterionIDBytes))
)

// ExamPart is one part of the work day, in the order the strip shows them.
type ExamPart struct {
	Code  string `yaml:"code"`
	Title string `yaml:"title"`
}

// ExamItem is one scored item: a machine check or an answer box (a rubric item).
type ExamItem struct {
	Code  string `yaml:"code"`
	Kind  string `yaml:"kind"`
	Part  string `yaml:"part"`
	Title string `yaml:"title"`
}

// Exam is exams/<role>/exam.yaml, the rules and the items shared by every variant.
type Exam struct {
	Role            string     `yaml:"role"`
	DurationMinutes int        `yaml:"duration_minutes"`
	PauseMinutes    int        `yaml:"pause_minutes"`
	PassItems       int        `yaml:"pass_items"`
	TestOut         bool       `yaml:"test_out"`
	Parts           []ExamPart `yaml:"parts"`
	Items           []ExamItem `yaml:"items"`

	// Filled by Load and LoadExam, sorted by id; ParseExam leaves it empty.
	Variants []*Variant `yaml:"-"`
}

// DurationS is the exam's length in seconds, as stored (exam_defs.duration_s).
func (e *Exam) DurationS() int { return e.DurationMinutes * 60 }

// PauseS is the longest pause in seconds (exam_defs.pause_s).
func (e *Exam) PauseS() int { return e.PauseMinutes * 60 }

// VariantPart is the message a work-day part shows: who sends it and what it says (Markdown).
type VariantPart struct {
	From From   `yaml:"from" json:"from"`
	Body string `yaml:"body" json:"body"`
}

// ExamCriterion is one line of a rubric item's rubric; the checker reads it, a learner never does.
type ExamCriterion struct {
	ID       string `yaml:"id" json:"id"`
	Text     string `yaml:"text" json:"text"`
	Required bool   `yaml:"required" json:"required"`
}

// Variant is one work day (exams/<role>/<variant>/variant.yaml).
type Variant struct {
	ID      string                     `yaml:"id"`
	Parts   map[string]VariantPart     `yaml:"parts"`
	Rubrics map[string][]ExamCriterion `yaml:"rubrics"`
	Defend  []string                   `yaml:"defend"`

	// Setup is read by Load, LoadExam and BuildExamBundle (CRLF turned into LF); ParseVariant
	// leaves it empty.
	Setup []byte `yaml:"-"`

	// Read by Load, LoadExam and BuildExamBundle from checks/; Baseline is empty when watch is.
	Checks   *checks.File    `yaml:"-"`
	Baseline checks.Baseline `yaml:"-"`
}

// ParseExam decodes and validates the bytes of an exam.yaml; file names it in errors. It does not
// know the directory the file came from nor catalog.yaml (LoadExam and Load check those).
func ParseExam(file string, raw []byte) (*Exam, error) {
	var e Exam
	if err := decodeStrict(file, raw, &e); err != nil {
		return nil, err
	}
	is := &issues{file: file}
	e.validate(is)
	if err := is.err(); err != nil {
		return nil, err
	}
	return &e, nil
}

func checkExamCode(is *issues, field, code string, seen map[string]bool) {
	switch {
	case !examCodeRE.MatchString(code):
		is.add(field, "%q must match [a-z][a-z0-9-]{0,%d}", code, maxExamCodeLen-1)
	case seen[code]:
		is.add(field, "%q appears twice", code)
	}
	seen[code] = true
}

func (e *Exam) validate(is *issues) {
	checkSlug(is, "role", e.Role)
	if e.DurationMinutes < limits.MinDurationMinutes || e.DurationMinutes > limits.MaxDurationMinutes {
		is.add("duration_minutes", "must be %d to %d, got %d", limits.MinDurationMinutes, limits.MaxDurationMinutes, e.DurationMinutes)
	}
	if e.PauseMinutes < limits.MinPauseMinutes || e.PauseMinutes > limits.MaxPauseMinutes {
		is.add("pause_minutes", "must be %d to %d, got %d", limits.MinPauseMinutes, limits.MaxPauseMinutes, e.PauseMinutes)
	}
	if n := len(e.Parts); n < 1 || n > MaxExamParts {
		is.add("parts", "needs 1 to %d parts, got %d", MaxExamParts, n)
	}
	parts := map[string]bool{}
	for i, p := range e.Parts {
		f := fmt.Sprintf("parts[%d]", i)
		checkExamCode(is, f+".code", p.Code, parts)
		checkText(is, f+".title", p.Title, MaxExamTitle)
	}
	if n := len(e.Items); n < 1 || n > MaxExamItems {
		is.add("items", "needs 1 to %d items, got %d", MaxExamItems, n)
	}
	items := map[string]bool{}
	used := map[string]bool{}
	for i, it := range e.Items {
		f := fmt.Sprintf("items[%d]", i)
		checkExamCode(is, f+".code", it.Code, items)
		if it.Kind != ExamKindMachine && it.Kind != ExamKindRubric {
			is.add(f+".kind", "%q must be %q or %q", it.Kind, ExamKindMachine, ExamKindRubric)
		}
		if !parts[it.Part] {
			is.add(f+".part", "%q is not one of the parts", it.Part)
		}
		used[it.Part] = true
		checkText(is, f+".title", it.Title, MaxExamTitle)
	}
	for i, p := range e.Parts {
		if parts[p.Code] && !used[p.Code] {
			is.add(fmt.Sprintf("parts[%d]", i), "part %q has no item", p.Code)
		}
	}
	if n := len(e.Items); n >= 1 && (e.PassItems < 1 || e.PassItems > n) {
		is.add("pass_items", "must be 1 to the %d items, got %d", n, e.PassItems)
	}
}

// RubricCodes returns the codes of the rubric items, in order.
func (e *Exam) RubricCodes() []string {
	var out []string
	for _, it := range e.Items {
		if it.Kind == ExamKindRubric {
			out = append(out, it.Code)
		}
	}
	return out
}

// ParseVariant decodes and validates the bytes of a variant.yaml against the exam it belongs to:
// its parts and rubrics must be exactly the exam's parts and rubric items.
func ParseVariant(file string, raw []byte, exam *Exam) (*Variant, error) {
	var v Variant
	if err := decodeStrict(file, raw, &v); err != nil {
		return nil, err
	}
	is := &issues{file: file}
	v.validate(is, exam)
	if err := is.err(); err != nil {
		return nil, err
	}
	return &v, nil
}

func (v *Variant) validate(is *issues, exam *Exam) {
	checkID(is, v.ID)
	if role, _, ok := strings.Cut(v.ID, "/"); ok && role != exam.Role {
		is.add("id", "%q starts with %q, but the exam is for role %q", v.ID, role, exam.Role)
	}

	want := map[string]bool{}
	for _, p := range exam.Parts {
		want[p.Code] = true
		if _, ok := v.Parts[p.Code]; !ok {
			is.add("parts", "is missing part %q", p.Code)
		}
	}
	for _, code := range sortedKeys(v.Parts) {
		p := v.Parts[code]
		if !want[code] {
			is.add("parts", "has %q, which is not a part of exam.yaml", code)
			continue
		}
		f := "parts." + code
		checkText(is, f+".from.name", p.From.Name, MaxFromChars)
		checkText(is, f+".from.role", p.From.Role, MaxFromChars)
		checkMarkdown(is, f+".body", p.Body, MaxBriefBytes)
	}

	rubricItems := map[string]bool{}
	for _, c := range exam.RubricCodes() {
		rubricItems[c] = true
		if _, ok := v.Rubrics[c]; !ok {
			is.add("rubrics", "is missing the rubric of item %q", c)
		}
	}
	for _, code := range sortedKeys(v.Rubrics) {
		if !rubricItems[code] {
			is.add("rubrics", "has %q, which is not a rubric item of exam.yaml", code)
			continue
		}
		checkExamRubric(is, "rubrics."+code, v.Rubrics[code])
	}

	if len(v.Defend) != DefendQuestions {
		is.add("defend", "needs exactly %d questions, got %d", DefendQuestions, len(v.Defend))
	}
	for i, q := range v.Defend {
		checkText(is, fmt.Sprintf("defend[%d]", i), q, MaxDefendChars)
	}
}

func checkExamRubric(is *issues, field string, rubric []ExamCriterion) {
	if n := len(rubric); n < 1 || n > MaxExamCriteria {
		is.add(field, "needs 1 to %d criteria, got %d", MaxExamCriteria, n)
	}
	ids := map[string]bool{}
	var required bool
	for i, c := range rubric {
		f := fmt.Sprintf("%s[%d]", field, i)
		switch {
		case !criterionRE.MatchString(c.ID):
			is.add(f+".id", "%q must match [a-z0-9-]{1,%d}", c.ID, MaxCriterionIDBytes)
		case ids[c.ID]:
			is.add(f+".id", "%q appears twice", c.ID)
		}
		ids[c.ID] = true
		checkText(is, f+".text", c.Text, MaxExamCriterion)
		required = required || c.Required
	}
	if len(rubric) > 0 && !required {
		is.add(field, "needs at least one required criterion")
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// readExam reads and validates exams/<role>/exam.yaml, without its variants.
func readExam(tree fs.FS, role string) (*Exam, error) {
	file := path.Join(ExamsDir, role, ExamFileName)
	raw, err := fs.ReadFile(tree, file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &Error{File: path.Join(ExamsDir, role), Msg: "has no " + ExamFileName}
	}
	if err != nil {
		return nil, err
	}
	e, err := ParseExam(file, raw)
	if err != nil {
		return nil, err
	}
	if e.Role != role {
		return nil, &Error{File: file, Field: "role", Msg: fmt.Sprintf("is %q, want %q (the directory)", e.Role, role)}
	}
	return e, nil
}

// readVariant reads and validates exams/<id>/variant.yaml and its setup.sh against the exam.
func readVariant(tree fs.FS, exam *Exam, id string) (*Variant, error) {
	dir := path.Join(ExamsDir, id)
	file := path.Join(dir, VariantFileName)
	raw, err := fs.ReadFile(tree, file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &Error{File: dir, Msg: "has no " + VariantFileName}
	}
	if err != nil {
		return nil, err
	}
	v, err := ParseVariant(file, raw, exam)
	if err != nil {
		return nil, err
	}
	if v.ID != id {
		return nil, &Error{File: file, Field: "id", Msg: fmt.Sprintf("is %q, want %q (the directory path)", v.ID, id)}
	}
	setupPath := path.Join(dir, "setup.sh")
	info, err := fs.Lstat(tree, setupPath)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file (links and devices are refused)", setupPath)
	}
	setup, err := fs.ReadFile(tree, setupPath)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	v.Setup = bytes.ReplaceAll(setup, []byte("\r\n"), []byte("\n"))
	if err := readChecks(tree, exam, v, dir); err != nil {
		return nil, err
	}
	return v, nil
}

// subdirs lists the directory names under dir, sorted; a missing dir has none.
func subdirs(tree fs.FS, dir string) ([]string, error) {
	ents, err := fs.ReadDir(tree, dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// LoadExam reads and validates exams/<role>/exam.yaml and every variant directory beside it. A
// role with an exam and no variant is valid (R48). It does not read catalog.yaml (Load checks that
// the role has_exam).
func LoadExam(tree fs.FS, role string) (*Exam, error) {
	e, err := readExam(tree, role)
	if err != nil {
		return nil, err
	}
	dirs, err := subdirs(tree, path.Join(ExamsDir, role))
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, d := range dirs {
		v, err := readVariant(tree, e, role+"/"+d)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		e.Variants = append(e.Variants, v)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return e, nil
}

// loadExams reads every exams/<role>/ and checks each against the roles of catalog.yaml.
func loadExams(tree fs.FS, c *Catalog) error {
	roles, err := subdirs(tree, ExamsDir)
	if err != nil {
		return err
	}
	hasExam := map[string]bool{}
	known := map[string]bool{}
	for _, r := range c.Roles {
		known[r.Slug] = true
		hasExam[r.Slug] = r.HasExam
	}
	var errs []error
	for _, role := range roles {
		file := path.Join(ExamsDir, role, ExamFileName)
		e, err := LoadExam(tree, role)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		switch {
		case !known[role]:
			errs = append(errs, &Error{File: file, Field: "role", Msg: fmt.Sprintf("%q is not a role in %s", role, catalogFileName)})
		case !hasExam[role]:
			errs = append(errs, &Error{File: file, Field: "role", Msg: fmt.Sprintf("role %q has has_exam false in %s", role, catalogFileName)})
		default:
			c.Exams = append(c.Exams, e)
		}
	}
	return errors.Join(errs...)
}
