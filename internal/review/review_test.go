package review

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/model"
)

const patch = `diff --git a/app.go b/app.go
index 1111111..2222222 100644
--- a/app.go
+++ b/app.go
@@ -1,4 +1,4 @@
 package app
--- a removed line that looks like a header
+++ an added line that looks like a header
 
 func A() {}
@@ -20,2 +20,3 @@ func B() {
 	x := 1
+	y := 2
 	return
\ No newline at end of file
diff --git a/old.go b/renamed.go
similarity index 90%
rename from old.go
rename to renamed.go
--- a/old.go
+++ b/renamed.go
@@ -5 +5 @@
-a
+b
diff --git a/gone.go b/gone.go
deleted file mode 100644
--- a/gone.go
+++ /dev/null
@@ -1 +0,0 @@
-bye
diff --git a/new.go b/new.go
new file mode 100644
--- /dev/null
+++ b/new.go
@@ -0,0 +1,2 @@
+package app
+
`

func TestParseDiff(t *testing.T) {
	d := ParseDiff(patch)
	if diff := cmp.Diff([]string{"app.go", "renamed.go", "new.go"}, d.Files()); diff != "" {
		t.Error(diff)
	}
	cases := []struct {
		path    string
		line    int
		ok      bool
		oldPath string
		oldLine int
	}{
		{"app.go", 1, true, "app.go", 1},
		{"app.go", 2, true, "app.go", 0},
		{"app.go", 3, true, "app.go", 3},
		{"app.go", 4, true, "app.go", 4},
		{"app.go", 5, false, "", 0},
		{"app.go", 20, true, "app.go", 20},
		{"app.go", 21, true, "app.go", 0},
		{"app.go", 22, true, "app.go", 21},
		{"./app.go", 21, true, "app.go", 0},
		{"renamed.go", 5, true, "old.go", 0},
		{"gone.go", 1, false, "", 0},
		{"new.go", 2, true, "new.go", 0},
		{"new.go", 3, false, "", 0},
		{"missing.go", 1, false, "", 0},
	}
	for _, c := range cases {
		got, ok := d.Anchor(model.ReviewLineComment{Path: c.path, Line: c.line, Body: "b"})
		if ok != c.ok {
			t.Errorf("%s:%d ok = %v, want %v", c.path, c.line, ok, c.ok)
			continue
		}
		if ok && (got.OldPath != c.oldPath || got.OldLine != c.oldLine || got.Path != strings.TrimPrefix(c.path, "./")) {
			t.Errorf("%s:%d = %+v", c.path, c.line, got)
		}
	}
}

func TestCandidates(t *testing.T) {
	pr := func(n int, author, created string, mod func(*model.OpenPR)) model.OpenPR {
		p := model.OpenPR{ReviewablePR: model.ReviewablePR{Number: n}, Author: author, CreatedAt: created}
		if mod != nil {
			mod(&p)
		}
		return p
	}
	prs := []model.OpenPR{
		pr(1, "Amy", "2026-03-01", nil),
		pr(2, "bob", "2026-01-01", nil),
		pr(3, "amy", "2026-02-01", func(p *model.OpenPR) { p.Draft = true }),
		pr(4, "amy", "2026-02-02", func(p *model.OpenPR) { p.Fork = true }),
		pr(5, "amy", "2026-02-03", func(p *model.OpenPR) { p.Labels = []string{"No-Bot"} }),
		pr(6, "carl", "2026-02-04", nil),
	}
	numbers := func(list []model.OpenPR) []int {
		var out []int
		for _, p := range list {
			out = append(out, p.Number)
		}
		return out
	}
	if diff := cmp.Diff([]int{2, 5, 6, 1}, numbers(Candidates(prs, nil))); diff != "" {
		t.Errorf("no filter: %s", diff)
	}
	f := &config.ReviewFilter{Authors: []string{"amy", "bob"}, Drafts: true, SkipLabels: []string{"no-bot"}}
	if diff := cmp.Diff([]int{2, 3, 1}, numbers(Candidates(prs, f))); diff != "" {
		t.Errorf("filter: %s", diff)
	}
}

func TestMarkers(t *testing.T) {
	bodies := []string{
		"first\n\n" + Marker("reviewer", "AAA111", false),
		Marker("security", "bbb222", true),
		"no marker",
		Body("reviewer", "ccc333", 0, nil, true),
	}
	want := []Record{{SHA: "aaa111"}, {SHA: "ccc333", Approved: true}}
	if diff := cmp.Diff(want, Reviewed(bodies, "reviewer")); diff != "" {
		t.Error(diff)
	}
	if !IsMarkedBy(bodies[1], "security") || IsMarkedBy(bodies[1], "reviewer") || IsMarkedBy(bodies[2], "reviewer") {
		t.Error("IsMarkedBy")
	}
}

func TestBodyApproved(t *testing.T) {
	want := "🤖 **vteam reviewer** reviewed `0123456`: 1 comment, approved\n\n<!-- vteam-review agent=reviewer sha=0123456789 approved -->"
	if got := Body("reviewer", "0123456789", 1, nil, true); got != want {
		t.Errorf("got %q", got)
	}
}

func TestBody(t *testing.T) {
	got := Body("reviewer", "0123456789", 2, []model.ReviewLineComment{{Path: "a.go", Line: 3, Body: "Rename."}}, false)
	want := "🤖 **vteam reviewer** reviewed `0123456`: 3 comments\n\n**Comments on lines outside the diff**\n\n- `a.go:3`: Rename.\n\n" +
		"<!-- vteam-review agent=reviewer sha=0123456789 -->"
	if diff := cmp.Diff(want, got); diff != "" {
		t.Error(diff)
	}
	if got := Body("reviewer", "0123456789", 0, nil, false); got != "🤖 **vteam reviewer** reviewed `0123456`: no comments\n\n<!-- vteam-review agent=reviewer sha=0123456789 -->" {
		t.Errorf("empty review body = %q", got)
	}
}

func TestPlace(t *testing.T) {
	d := ParseDiff(patch)
	cases := []struct {
		path       string
		line, want int
		exact, ok  bool
	}{
		{"app.go", 21, 21, true, true},
		{"app.go", 10, 4, false, true},
		{"app.go", 12, 4, false, true},
		{"app.go", 13, 20, false, true},
		{"app.go", 99, 22, false, true},
		{"renamed.go", 1, 5, false, true},
		{"gone.go", 1, 0, false, false},
		{"other.go", 1, 0, false, false},
	}
	for _, c := range cases {
		got, exact, ok := d.Place(model.ReviewLineComment{Path: c.path, Line: c.line, Body: "b"})
		if ok != c.ok || exact != c.exact || (ok && got.Line != c.want) {
			t.Errorf("%s:%d = line %d exact %v ok %v, want %d %v %v", c.path, c.line, got.Line, exact, ok, c.want, c.exact, c.ok)
		}
	}
	if got, _, _ := d.Place(model.ReviewLineComment{Path: "app.go", Line: 12}); got.OldLine != 4 {
		t.Errorf("old line = %d, want 4", got.OldLine)
	}
}

func TestRanges(t *testing.T) {
	want := []FileRanges{{"app.go", "1-4, 20-22"}, {"renamed.go", "5"}, {"new.go", "1-2"}}
	if diff := cmp.Diff(want, ParseDiff(patch).Ranges()); diff != "" {
		t.Error(diff)
	}
}

func TestParseDiffWithEscapeSequences(t *testing.T) {
	d := ParseDiff("diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1,3 +1,4 @@\n \x1b[31mred\x1b[0m\n-\x1b[2Jold\n+\x1b[32mgreen\x1b[0m\n+\x1b]0;title\x07\n plain\n" +
		"diff --git a/b.txt b/b.txt\n--- a/b.txt\n+++ b/b.txt\n@@ -1 +1 @@\n-x\n+y\n")
	if diff := cmp.Diff([]FileRanges{{Path: "a.txt", Lines: "1-4"}, {Path: "b.txt", Lines: "1"}}, d.Ranges()); diff != "" {
		t.Error(diff)
	}
	got, ok := d.Anchor(model.ReviewLineComment{Path: "a.txt", Line: 4, Body: "x"})
	if want := (model.InlineComment{Path: "a.txt", OldPath: "a.txt", Line: 4, OldLine: 3, Body: "x"}); !ok || got != want {
		t.Errorf("got %+v, %v", got, ok)
	}
}

func TestRemarks(t *testing.T) {
	outside := []model.ReviewLineComment{{Path: "a.go", Line: 3, Body: "rename"}}
	for name, tt := range map[string]struct{ body, want string }{
		"a person's comment":                             {" please rename\n", "please rename"},
		"a vteam review with inline comments only":       {Body("reviewer", "abc1234def", 2, nil, true), ""},
		"a vteam review with comments outside the diff":  {Body("reviewer", "abc1234def", 0, outside, false), "**Comments on lines outside the diff**\n\n- `a.go:3`: rename"},
		"a comment that quotes the headline, not marked": {"🤖 **vteam reviewer** reviewed `abc`: is this right?", "🤖 **vteam reviewer** reviewed `abc`: is this right?"},
	} {
		if got := Remarks(tt.body); got != tt.want {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
}
