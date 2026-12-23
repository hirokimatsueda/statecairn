package logs

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

// Escape sequences and control characters go; newline, tab and text stay;
// invalid UTF-8 becomes U+FFFD.
func TestClean(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"plain":         {"Plan: 1 to add.\n\tok", "Plan: 1 to add.\n\tok"},
		"colors":        {"\x1b[1m\x1b[32mApply complete!\x1b[0m\x1b[0m", "Apply complete!"},
		"bell and nul":  {"a\x07b\x00c\x7fd", "abcd"},
		"carriage ret":  {"line\r\n", "line\n"},
		"osc title":     {"\x1b]0;title\x07after", "after"},
		"osc st":        {"\x1b]8;;https://example.com\x1b\\link", "link"},
		"charset":       {"\x1b(Bx", "x"},
		"malformed csi": {"\x1b[1\x01m", "m"},
		"lone esc":      {"a\x1b", "a"},
		"cut-off csi":   {"a\x1b[3", "a"},
		"utf8":          {"変更なし ✓", "変更なし ✓"},
		"invalid utf8":  {"a\xffb\xe3\x81", "a�b��"}, // one U+FFFD per invalid byte
		"c1":            {"a\u0085b\u009bc", "abc"},
		"replacement":   {"�", "�"},
	} {
		got, n := clean([]byte(c.in), true)
		if got != c.want || n != len(c.in) {
			t.Errorf("%s: clean(%q) = %q, %d; want %q, %d", name, c.in, got, n, c.want, len(c.in))
		}
	}
}

// Unless final, a character or escape sequence cut off at the end is left
// for the next read.
func TestCleanHoldsBackCutOffEnd(t *testing.T) {
	for name, c := range map[string]struct {
		in   string
		want string
		n    int
	}{
		"half character": {"ab\xe3\x81", "ab", 2},
		"half csi":       {"ab\x1b[3", "ab", 2},
		"just esc":       {"ab\x1b", "ab", 2},
		"half osc":       {"ab\x1b]0;tit", "ab", 2},
		"complete":       {"ab\x1b[0mc", "abc", 7},
	} {
		got, n := clean([]byte(c.in), false)
		if got != c.want || n != c.n {
			t.Errorf("%s: clean(%q, false) = %q, %d; want %q, %d", name, c.in, got, n, c.want, c.n)
		}
	}
	// A run-away sequence is not held back forever.
	long := "a\x1b]" + strings.Repeat("x", maxEscape)
	if got, n := clean([]byte(long), false); n != len(long) || !strings.HasPrefix(got, "a]x") {
		t.Errorf("long OSC: %q, %d", got[:min(len(got), 8)], n)
	}
}

func TestReadDiff(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, planID, _ := f.run()
	diff := func(offset int64) Diff {
		t.Helper()
		d, err := ReadDiff(ctx, f.app, planID, offset)
		if err != nil {
			t.Fatalf("ReadDiff(%d): %v", offset, err)
		}
		return d
	}

	if d := diff(0); d.Data != "" || d.NextOffset != 0 || d.Complete {
		t.Errorf("empty running log: %+v", d)
	}
	// "あ" is 3 bytes. The first chunk ends inside it; the second
	// completes it and ends inside an escape sequence.
	f.appendOK(planID, 0, "x\xe3")
	if d := diff(0); d.Data != "x" || d.NextOffset != 1 || d.Complete {
		t.Errorf("cut character: %+v", d)
	}
	f.appendOK(planID, 1, "\x81\x82\x1b[3")
	if d := diff(1); d.Data != "あ" || d.NextOffset != 4 || d.Complete {
		t.Errorf("cut escape: %+v", d)
	}
	f.appendOK(planID, 2, "2mgreen\x1b[0m\n")
	if d := diff(4); d.Data != "green\n" || d.NextOffset != 19 || d.Complete {
		t.Errorf("after the rest: %+v", d)
	}
	// Past the end: nothing, pointing at the end.
	if d := diff(100); d.Data != "" || d.NextOffset != 19 || d.Complete {
		t.Errorf("past the end: %+v", d)
	}
	if _, err := ReadDiff(ctx, f.app, planID, -1); !errors.Is(err, ErrOffset) {
		t.Errorf("negative offset: %v", err)
	}
	// Complete only once the phase has ended and the end was read.
	f.sql(`UPDATE plans SET status = 'finished' WHERE id = $1`, planID)
	if d := diff(0); d.Data != "xあgreen\n" || d.NextOffset != 19 || !d.Complete {
		t.Errorf("ended, read from 0: %+v", d)
	}
	if d := diff(19); d.Data != "" || !d.Complete {
		t.Errorf("ended, at the end: %+v", d)
	}
	if _, err := ReadDiff(ctx, f.app, "plan-missing", 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown plan: %v", err)
	}
}

// One read returns at most MaxDiff bytes of the log, ending on a character
// boundary.
func TestReadDiffLimit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, planID, _ := f.run()
	// 64 KiB of "あ" (3 bytes) does not end on a character boundary.
	f.appendOK(planID, 0, strings.Repeat("あ", MaxDiff/3+1)[:MaxDiff])
	f.appendOK(planID, 1, strings.Repeat("あ", 10)[1:])
	d, err := ReadDiff(ctx, f.app, planID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if d.NextOffset != MaxDiff/3*3 || len(d.Data) != MaxDiff/3*3 || strings.ContainsRune(d.Data, utf8.RuneError) {
		t.Errorf("first read: next %d, %d bytes", d.NextOffset, len(d.Data))
	}
	d, err = ReadDiff(ctx, f.app, planID, d.NextOffset)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(d.Data, utf8.RuneError) || d.Data != strings.Repeat("あ", 10) {
		t.Errorf("second read: %q", d.Data)
	}
}

func TestReadDiffTruncated(t *testing.T) {
	f := newFixture(t)
	old := maxLog
	maxLog = 10
	t.Cleanup(func() { maxLog = old })
	_, planID, _ := f.run()
	f.appendOK(planID, 0, strings.Repeat("a", 20))
	d, err := ReadDiff(context.Background(), f.app, planID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Truncated || !strings.Contains(d.Data, "log truncated") {
		t.Errorf("%+v", d)
	}
}

// WriteText writes the whole log cleaned, across chunks and batches.
func TestWriteText(t *testing.T) {
	f := newFixture(t)
	_, planID, _ := f.run()
	// Chunks end alternately inside a character ("あ" is e3 81 82) and
	// inside an escape sequence, which the next chunk completes.
	var want strings.Builder
	n := textBatch*2 + 3
	for i := range n + 1 {
		prefix, body, suffix := "", "line\n", "\xe3"
		if i%2 == 1 {
			suffix = "\x1b[3"
		}
		if i > 0 {
			if i%2 == 1 {
				prefix = "\x81\x82"
				want.WriteString("あ")
			} else {
				prefix = "1m"
			}
		}
		if i == n {
			body, suffix = "end", ""
		}
		f.appendOK(planID, i, prefix+body+suffix)
		want.WriteString(body)
	}
	var buf bytes.Buffer
	if err := WriteText(context.Background(), f.app, planID, &buf); err != nil {
		t.Fatal(err)
	}
	if buf.String() != want.String() {
		t.Errorf("got %d bytes, want %d", buf.Len(), want.Len())
	}
	if err := WriteText(context.Background(), f.app, "run-x", &buf); !errors.Is(err, ErrNotFound) {
		t.Errorf("bad log ID: %v", err)
	}
}
