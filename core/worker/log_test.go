package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/credentials"
)

// kept is a table for log lines, in memory.
type kept struct {
	lines   []string
	batches int
	fail    int    // how many batches to refuse
	during  func() // happens while a batch is refused
}

func (k *kept) store(_ context.Context, streams, lines []string) error {
	if k.fail > 0 {
		k.fail--
		if k.during != nil {
			k.during()
		}
		return errors.New("not now")
	}
	k.batches++
	for i := range lines {
		k.lines = append(k.lines, streams[i]+": "+lines[i])
	}
	return nil
}

// noSecrets is the filter of a step without credentials.
func noSecrets(t *testing.T) *credentials.Filter {
	t.Helper()
	e := credentials.Store{}
	_, f, err := e.Read(t.Context(), catalog.Node{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestLimitsOfALog(t *testing.T) {
	k := &kept{}
	l := newStepLog(noSecrets(t), k.store)
	out := l.writers().Stdout
	fmt.Fprintln(out, strings.Repeat("a", longestLine))
	fmt.Fprintln(out, strings.Repeat("b", longestLine+1))
	fmt.Fprint(out, strings.Repeat("c", 3*longestRaw))
	if n := len(out.(*stream).line); n != longestRaw {
		t.Errorf("%d bytes of a line in memory", n)
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "bad \x00 and \xff")
	for i := range mostLines {
		fmt.Fprintln(out, i)
	}
	l.note("a remark")
	l.close()
	fmt.Fprintln(out, "too late")
	if err := l.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(k.lines) != mostLines+2 {
		t.Fatalf("%d lines", len(k.lines))
	}
	for i, want := range map[int]string{
		0: "stdout: " + strings.Repeat("a", longestLine), 1: "stdout: " + strings.Repeat("b", longestLine) + " [cut]",
		2: "stdout: " + strings.Repeat("c", longestLine) + " [cut]", 3: "stdout: bad \uFFFD and \uFFFD",
		4: "stdout: 0", mostLines - 1: "stdout: 9995", mostLines: "engine: a remark",
		mostLines + 1: "engine: 4 more lines were dropped: a step may write 10000 lines in one attempt, and no faster than they can be stored",
	} {
		if k.lines[i] != want {
			t.Errorf("line %d: %.80s, want %.80s", i, k.lines[i], want)
		}
	}
}

// An abandoned node can go on writing for ever.
func TestLogThatIsClosed(t *testing.T) {
	k := &kept{}
	l := newStepLog(noSecrets(t), k.store)
	out := l.writers().Notes
	l.close()
	if n, err := fmt.Fprintln(out, "too late"); n != 9 || err != nil || len(l.lines) != 0 {
		t.Errorf("wrote %d, %v, and kept %v", n, err, l.lines)
	}
}

// While the database is away the log must not fill the memory.
func TestLogThatIsNotStored(t *testing.T) {
	k := &kept{}
	l := newStepLog(noSecrets(t), k.store)
	out := l.writers().Stderr
	for range 5000 { // 80 MiB
		fmt.Fprintln(out, strings.Repeat("x", longestLine))
	}
	if l.size > mostWaiting {
		t.Errorf("%d bytes wait", l.size)
	}
	l.close()
	if err := l.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if last := k.lines[len(k.lines)-1]; len(k.lines) != 1025 || !strings.HasPrefix(last, "engine: 3976 more lines were dropped") {
		t.Errorf("%d lines, the last is %.80s", len(k.lines), last)
	}
}

func TestBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := &kept{fail: 2}
		l := newStepLog(noSecrets(t), k.store)
		w := l.writers()
		k.during = func() { fmt.Fprintf(w.Stderr, "during %d\n", k.fail) }
		over, finish := context.WithCancel(t.Context())
		go l.keep(over, t.Context(), time.Second)
		fmt.Fprint(w.Stdout, "a\nb\nc")
		fmt.Fprint(w.Stderr, "d\n")
		time.Sleep(1500 * time.Millisecond) // the first one fails
		fmt.Fprint(w.Stdout, "c\n")
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got, want := strings.Join(k.lines, "|"), "stdout: a|stdout: b|stderr: d|stderr: during 1|stdout: cc|stderr: during 0"; got != want || k.batches != 1 {
			t.Errorf("%d batches: %s", k.batches, got)
		}
		// A large batch does not wait.
		began := time.Now()
		for range largeBatch/longestLine + 1 {
			fmt.Fprintln(w.Stdout, strings.Repeat("x", longestLine))
		}
		synctest.Wait()
		if k.batches < 2 || time.Since(began) != 0 {
			t.Errorf("%d batches after %v", k.batches, time.Since(began))
		}
		finish()
		synctest.Wait()
	})
}
