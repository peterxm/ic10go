package minify

import (
	"strings"
	"testing"
)

func TestMinifyRelativeBranchTarget(t *testing.T) {
	src := "move r0 0\nloop:\nadd r0 r0 1\nbrlt r0 3 loop\ns d0 Setting r0\n"
	out, err := Minify(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "loop") {
		t.Fatalf("label survived minify:\n%s", out)
	}
	if !strings.Contains(out, "brlt r0 3 -1") {
		t.Fatalf("relative offset was not recalculated:\n%s", out)
	}
}

func TestMinifyJrDisablesDeadCodeElimination(t *testing.T) {
	src := "move r0 2\njr r0\nj 0\ns d0 Setting 1\n"
	out, err := Minify(src, Options{DeadCode: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "s d0 Setting 1") {
		t.Fatalf("code reachable via jr was deleted:\n%s", out)
	}
}

func TestStackFoldAliasSourceOrder(t *testing.T) {
	src := `alias dev d0
move sp 2
loop:
pop r9
l r0 r9 On
s dev Setting r0
brgt sp 0 -3
alias dev d1
`
	out, err := StackFold(src, map[int]int{0: 444, 1: 555})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "s d0 Setting r0") {
		t.Fatalf("alias was resolved with a later rebinding:\n%s", out)
	}
	if strings.Contains(out, "s d1 Setting r0") {
		t.Fatalf("wrong device binding:\n%s", out)
	}
}
