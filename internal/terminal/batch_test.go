package terminal

import (
	"strings"
	"testing"
)

func TestBatcherHoldsBackIncompleteSequences(t *testing.T) {
	var b batcher
	b.add([]byte("héllo \xe2\x82"))
	if got := strings.Join(b.take(false), ""); got != "héllo " {
		t.Fatalf("split rune: %q", got)
	}
	b.add([]byte("\xac done \x1b[3"))
	if got := strings.Join(b.take(false), ""); got != "€ done " {
		t.Fatalf("after completing the rune: %q", got)
	}
	b.add([]byte("1mred\x1b]0;tit"))
	if got := strings.Join(b.take(false), ""); got != "\x1b[31mred" {
		t.Fatalf("after completing CSI: %q", got)
	}
	b.add([]byte("le\x07!"))
	if got := strings.Join(b.take(false), ""); got != "\x1b]0;title\x07!" {
		t.Fatalf("after completing OSC: %q", got)
	}
	b.add([]byte("tail \x1b["))
	if got := strings.Join(b.take(true), ""); got != "tail \x1b[" {
		t.Fatalf("final take keeps nothing back: %q", got)
	}
}

func TestBatcherStripsShellIntegration(t *testing.T) {
	var b batcher
	b.add([]byte("a\x1b]133;A\x07b\x1b]633;E;ls\x1b\\c\x1b]0;keep\x07d"))
	if got := strings.Join(b.take(true), ""); got != "abc\x1b]0;keep\x07d" {
		t.Fatalf("got %q", got)
	}
}

func TestBatcherSplitsLargeOutput(t *testing.T) {
	var b batcher
	b.add([]byte(strings.Repeat("é", maxBatch)))
	pieces := b.take(true)
	if len(pieces) < 2 {
		t.Fatalf("%d pieces", len(pieces))
	}
	total := 0
	for _, p := range pieces {
		if len(p) > maxBatch {
			t.Fatalf("piece of %d bytes", len(p))
		}
		if !strings.HasPrefix(p, "é") {
			t.Fatal("a piece starts inside a character")
		}
		total += len(p)
	}
	if total != 2*maxBatch {
		t.Fatalf("lost bytes: %d", total)
	}
}

func TestBatcherGivesUpHoldingLongSequences(t *testing.T) {
	var b batcher
	b.add([]byte("x\x1b]0;" + strings.Repeat("y", maxHoldBack+10)))
	if got := strings.Join(b.take(false), ""); !strings.HasPrefix(got, "x\x1b]0;") {
		t.Fatalf("held back more than %d bytes", maxHoldBack)
	}
}
