package checks_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/exam/checks"
)

var authored = []string{"Authored one?", "Authored two?", "Authored three?"}

func TestDefendQuestions(t *testing.T) {
	const wants = "/etc/systemd/system/multi-user.target.wants"
	tests := []struct {
		name    string
		watch   []string
		changes []checks.Change
		want    []string
	}{
		{"no diff gives the authored three", []string{"/etc/a"}, nil, authored},
		{"changed with one line", []string{"/etc/a"}, []checks.Change{{Path: "/etc/a", Kind: "changed", From: 12, To: 12}},
			[]string{"Why did you change /etc/a (line 12)?", "Authored one?", "Authored two?"}},
		{"changed with a range", []string{"/etc/a"}, []checks.Change{{Path: "/etc/a", Kind: "changed", From: 12, To: 14}},
			[]string{"Why did you change /etc/a (lines 12 to 14)?", "Authored one?", "Authored two?"}},
		{"changed with no lines", []string{"/etc/a"}, []checks.Change{{Path: "/etc/a", Kind: "changed"}},
			[]string{"Why did you change /etc/a?", "Authored one?", "Authored two?"}},
		{"added removed mode owner type", []string{"/a", "/b", "/c"}, []checks.Change{{Path: "/a", Kind: "added"}, {Path: "/b", Kind: "removed"}, {Path: "/c", Kind: "mode"}},
			[]string{"Why did you add /a?", "Why did you remove /b?", "Why did you change the permissions of /c?"}},
		{"owner", []string{"/a"}, []checks.Change{{Path: "/a", Kind: "owner"}},
			[]string{"Why did you change the owner of /a?", "Authored one?", "Authored two?"}},
		{"type", []string{"/a"}, []checks.Change{{Path: "/a", Kind: "type"}},
			[]string{"Why did you replace /a with a different kind of file?", "Authored one?", "Authored two?"}},
		{"an added wants entry is an enabled unit", []string{wants}, []checks.Change{{Path: wants + "/nightly.service", Kind: "added"}},
			[]string{"Why did you enable nightly.service?", "Authored one?", "Authored two?"}},
		{"one question per watch path, the first change", []string{"/srv/shared", "/etc/a"},
			[]checks.Change{{Path: "/srv/shared", Kind: "mode"}, {Path: "/srv/shared/x", Kind: "added"}, {Path: "/srv/shared/y", Kind: "added"}, {Path: "/etc/a", Kind: "removed"}},
			[]string{"Why did you change the permissions of /srv/shared?", "Why did you remove /etc/a?", "Authored one?"}},
		{"an entry change names the entry", []string{"/srv/shared"}, []checks.Change{{Path: "/srv/shared/x", Kind: "added"}},
			[]string{"Why did you add /srv/shared/x?", "Authored one?", "Authored two?"}},
		{"at most three from the diff", []string{"/a", "/b", "/c", "/d"},
			[]checks.Change{{Path: "/a", Kind: "added"}, {Path: "/b", Kind: "added"}, {Path: "/c", Kind: "added"}, {Path: "/d", Kind: "added"}},
			[]string{"Why did you add /a?", "Why did you add /b?", "Why did you add /c?"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := checks.DefendQuestions(tc.changes, tc.watch, authored); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDefendQuestionsAuthoredEdges(t *testing.T) {
	got := checks.DefendQuestions(nil, nil, []string{"Only one?"})
	if want := []string{"Only one?", checks.DefendFallback, checks.DefendFallback}; !reflect.DeepEqual(got, want) {
		t.Errorf("short authored list: %q", got)
	}
	long := strings.Repeat("x", 400)
	got = checks.DefendQuestions([]checks.Change{{Path: "/" + long, Kind: "added"}}, []string{"/" + long}, []string{long})
	for _, q := range got {
		if n := len([]rune(q)); n < 1 || n > 300 {
			t.Errorf("question of %d characters", n)
		}
	}
}

func TestParseBundledNeedsNoExam(t *testing.T) {
	f, err := checks.ParseBundled("checks.yaml", []byte(valid))
	if err != nil || len(f.Watch) == 0 || len(f.Checks) == 0 {
		t.Fatalf("ParseBundled = %+v, %v", f, err)
	}
	if _, err := checks.ParseBundled("checks.yaml", []byte("watch: [relative]\n")); err == nil {
		t.Error("a relative watch path was accepted")
	}
}
