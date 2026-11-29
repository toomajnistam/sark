package textdiff

import (
	"strings"
	"testing"
)

func TestUnified(t *testing.T) {
	a := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n"
	b := "a\nb\nC\nd\ne\nf\ng\nh\ni\nj\nk\n"
	d := Unified("x.go", a, b)
	for _, w := range []string{"--- a/x.go", "-c\n+C\n", "+k\n", "@@ -1,6 +1,6 @@"} {
		if !strings.Contains(d, w) {
			t.Fatalf("missing %q in\n%s", w, d)
		}
	}
	if Unified("x", a, a) != "" {
		t.Fatal("equal should be empty")
	}
	if d := Unified("n", "", "new\n"); !strings.Contains(d, "+new") {
		t.Fatal(d)
	}
}
