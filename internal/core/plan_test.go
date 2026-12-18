package core

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestJCSVectors(t *testing.T) {
	raw := `{"דּ":0,"😀":1,"€":2,"\r":"\u000f\b\t\n\f\r<>","1":3,"\u0080":4,"ö":5}`
	want := `{"\r":"\u000f\b\t\n\f\r<>","1":3,"":4,"ö":5,"€":2,"😀":1,"דּ":0}`
	if got, err := Canonical([]byte(raw)); err != nil || got != want {
		t.Fatalf("canonical %q %v", got, err)
	}
	for _, raw := range []string{`{"a":0,"\u0061":1}`, `1.5`, `9007199254740992`, `"\udc00"`, `true false`} {
		if _, err := Canonical([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}
func TestRunReplay(t *testing.T) {
	d := Definition{Version: "eval/1", Repeats: 2}
	for _, a := range []string{"tool1", "tool2", "tool3", "tool4"} {
		d.Cells = append(d.Cells, Cell{Task: Task{Domain: "order", Input: "i"}, Subject: Subject{Adapter: a, Roles: []string{"y", "x"}}, Assessment: Assessment{Rule: "r"}, Binding: Binding{Environment: "local", TimeoutMS: 1, MaxNanoUSD: "9223372036854775807"}})
	}
	p, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	d.Cells[0].Subject.Roles = []string{"x", "y"}
	other, err := Compile(d)
	if err != nil || other.ID != p.ID {
		t.Fatal("set order affects identity")
	}
	a, err := NewRun(p, "a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewRun(p, "b")
	if err != nil {
		t.Fatal(err)
	}
	again, err := NewRun(p, "a")
	if err != nil || len(a.Trials) != 8 || !reflect.DeepEqual(a, again) || a.Trials[0].ID == b.Trials[0].ID {
		t.Fatal("run identity collision")
	}
}
func TestDependencyDirection(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal("no sources")
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil || strings.Contains(strings.Split(p, "/")[0], ".") || strings.HasPrefix(p, "dfs-eval/") || p == "database/sql" {
				t.Fatalf("forbidden core dependency %s", p)
			}
		}
	}
}
func TestMatrixSelectionIntegrity(t *testing.T) {
	item := Item{ID: "q", Pool: "dev", Category: "fix", Task: Task{Domain: "order", Input: "item"}, Assessment: Assessment{Rule: "rule"}}
	s, err := ResolveSuite(Catalog{item}, Selector{Pool: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	m := Matrix{Systems: []Subject{{Adapter: "a", Model: "one"}, {Adapter: "a", Model: "two"}}, Only: []string{"a", "unavailable"}, Binding: Binding{TimeoutMS: 10, Environment: "box", MaxNanoUSD: "1", Price: "p"}, Repeats: 1}
	if _, _, err := Expand(m, s); err == nil {
		t.Error("missing system masked by duplicate adapter")
	}
	m.Only = nil
	m.Models = []string{"one"}
	if _, _, err := Expand(m, s); err == nil {
		t.Error("incompatible system accepted")
	}
	m.Models = nil
	d, _, err := Expand(m, s)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	p.Cells[0].ID = "modified"
	if _, err := NewRun(p, "run"); err == nil {
		t.Error("tampered cell identity accepted")
	}
}
