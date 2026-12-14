package lut

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A 2-point LUT that inverts colors: halfway it is a flat 0.5 gray.
const invertCube = `TITLE "invert"
LUT_3D_SIZE 2
1 1 1
0 1 1
1 0 1
0 0 1
1 1 0
0 1 0
1 0 0
0 0 0
`

func TestBlendCube(t *testing.T) {
	got, err := blendCube(strings.NewReader(invertCube), 0.5)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	if lines[0] != `TITLE "invert"` || lines[1] != "LUT_3D_SIZE 2" || len(lines) != 10 {
		t.Fatalf("header or size wrong:\n%s", got)
	}
	for _, l := range lines[2:] {
		if l != "0.500000 0.500000 0.500000" {
			t.Fatalf("row %q, want gray", l)
		}
	}
	zero, _ := blendCube(strings.NewReader(invertCube), 0)
	rows := strings.Split(strings.TrimSpace(string(zero)), "\n")[2:]
	// identity: red changes fastest
	if rows[1] != "1.000000 0.000000 0.000000" || rows[6] != "0.000000 1.000000 1.000000" {
		t.Fatalf("amount 0 is not the identity: %v", rows)
	}
}

func TestBlendFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "inv.cube")
	os.WriteFile(p, []byte(invertCube), 0o644)
	if got, _ := Blend(p, 1); got != p {
		t.Fatalf("amount 1 should return the source, got %s", got)
	}
	out, err := Blend(p, 0.3)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(out); err != nil {
		t.Fatalf("blended cube invalid: %v", err)
	}
	if _, err := Blend(p, -1); err == nil {
		t.Fatal("negative amount accepted")
	}
}
