package offmem

import "testing"

func TestGrowWithinAndBeyondCap(t *testing.T) {
	m, err := New(2, 8*PageSize)
	if err != nil {
		t.Fatal(err)
	}
	b := *m.Slice()
	b[len(b)-1] = 7
	base := &b[0]
	if old := m.Grow(5, MaxPages); old != 2 {
		t.Fatalf("Grow(5) = %d, want 2", old)
	}
	b = *m.Slice()
	if &b[0] != base || len(b) != 7*PageSize || b[2*PageSize-1] != 7 || b[len(b)-1] != 0 {
		t.Fatal("grow moved or lost memory")
	}
	b[len(b)-1] = 1
	if old := m.Grow(2, MaxPages); old != -1 {
		t.Fatalf("Grow past cap = %d, want -1", old)
	}
	if old := m.Grow(1, 7); old != -1 {
		t.Fatalf("Grow past module max = %d, want -1", old)
	}
	if m.Pages() != 7 || m.CapPages() != 8 {
		t.Fatalf("pages %d cap %d after failed grow", m.Pages(), m.CapPages())
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if len(*m.Slice()) != 0 || m.Grow(1, MaxPages) != -1 {
		t.Fatal("closed memory still usable")
	}
	if m.Close() == nil {
		t.Fatal("second Close succeeded")
	}
}

func TestInvalidSizes(t *testing.T) {
	if _, err := New(3, 2*PageSize); err == nil {
		t.Fatal("initial size above cap accepted")
	}
	if _, err := New(0, 0); err == nil {
		t.Fatal("zero cap accepted")
	}
}
