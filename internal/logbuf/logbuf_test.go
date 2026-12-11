package logbuf

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"
)

func TestTail(t *testing.T) {
	b := New(1 << 20)
	fmt.Fprint(b, "one\ntwo\nthree\n")
	for n, want := range map[int]string{-1: "one\ntwo\nthree\n", 0: "", 1: "three\n", 2: "two\nthree\n", 3: "one\ntwo\nthree\n", 9: "one\ntwo\nthree\n"} {
		if got := string(b.Tail(n)); got != want {
			t.Errorf("Tail(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestTailLeadingNewline(t *testing.T) {
	b := New(1 << 20)
	fmt.Fprint(b, "\nx\n")
	if got := string(b.Tail(1)); got != "x\n" {
		t.Fatalf("Tail(1) = %q", got)
	}
}

func TestDropsWholeLines(t *testing.T) {
	b := New(10)
	fmt.Fprint(b, "aaaa\nbbbb\ncccc\n")
	if got := string(b.Tail(-1)); got != "cccc\n" {
		t.Fatalf("kept %q", got)
	}
}

func TestFollow(t *testing.T) {
	b := New(1 << 20)
	fmt.Fprint(b, "old1\nold2\n")
	ctx, cancel := context.WithCancel(context.Background())
	r := b.Open(ctx, 1, true)
	defer r.Close()
	go func() {
		time.Sleep(50 * time.Millisecond)
		fmt.Fprint(b, "new\n")
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	got, _ := io.ReadAll(r)
	if string(got) != "old2\nnew\n" {
		t.Fatalf("followed %q", got)
	}
	r.Close()
	if len(b.followers) != 0 {
		t.Fatal("follower not removed")
	}
}
