package ports

import "testing"

func TestAllocateSkipsUsedReservedAndBusyPorts(t *testing.T) {
	p := New(100, 104, "127.0.0.1")
	busy := map[int]bool{102: true}
	p.probe = func(_ string, port int) bool { return !busy[port] }

	got, err := p.Allocate(map[int]bool{100: true})
	if err != nil || got != 101 {
		t.Fatalf("first allocation = %d, %v; want 101", got, err)
	}
	// 101 is now reserved, 102 is bound by another process.
	got, err = p.Allocate(map[int]bool{100: true})
	if err != nil || got != 103 {
		t.Fatalf("second allocation = %d, %v; want 103", got, err)
	}
	p.Release(101)
	got, _ = p.Allocate(map[int]bool{100: true})
	if got != 101 {
		t.Fatalf("released port was not handed out again, got %d", got)
	}
}

func TestAllocateExhausted(t *testing.T) {
	p := New(10, 11, "127.0.0.1")
	p.probe = func(string, int) bool { return true }
	if _, err := p.Allocate(map[int]bool{10: true, 11: true}); err != ErrExhausted {
		t.Fatalf("want ErrExhausted, got %v", err)
	}
}

func TestClaim(t *testing.T) {
	p := New(10, 20, "127.0.0.1")
	p.probe = func(string, int) bool { return true }
	if err := p.Claim(5, nil); err == nil {
		t.Fatal("claiming a port outside the pool must fail")
	}
	if err := p.Claim(12, map[int]bool{12: true}); err == nil {
		t.Fatal("claiming a used port must fail")
	}
	if err := p.Claim(13, nil); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := p.Claim(13, nil); err == nil {
		t.Fatal("claiming the same port twice must fail")
	}
}
