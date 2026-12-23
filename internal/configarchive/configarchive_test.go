package configarchive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// ent is one archive entry for the tests. typ defaults to a regular file.
type ent struct {
	name, body, link string
	typ              byte
	mode             int64
	pax              map[string]string
}

func dir(name string) ent             { return ent{name: name, typ: tar.TypeDir} }
func file(name, body string) ent      { return ent{name: name, body: body} }
func symlink(name, target string) ent { return ent{name: name, link: target, typ: tar.TypeSymlink} }

// tarOf writes the entries as the CLI's packer does (format chosen by
// archive/tar), plus extra bytes after the end-of-archive marker.
func tarOf(t *testing.T, ents []ent, trailer []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range ents {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		h := &tar.Header{Name: e.name, Typeflag: typ, Mode: mode, Linkname: e.link, PAXRecords: e.pax}
		if typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if typ == tar.TypeXGlobalHeader {
			h = &tar.Header{Typeflag: typ, PAXRecords: e.pax}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("WriteHeader(%q): %v", e.name, err)
		}
		if typ == tar.TypeReg {
			if _, err := io.WriteString(tw, e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return append(b.Bytes(), trailer...)
}

func gz(t *testing.T, raw []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func archive(t *testing.T, ents ...ent) []byte { return gz(t, tarOf(t, ents, nil)) }

// patchFirst rewrites the first header block of a tar stream (name and/or
// type flag) and fixes its checksum, to make entries archive/tar refuses
// to write. typ < 0 keeps the type flag.
func patchFirst(t *testing.T, raw []byte, name string, typ int) []byte {
	t.Helper()
	raw = bytes.Clone(raw)
	h := raw[:512]
	if name != "" {
		clear(h[0:100])
		copy(h[0:100], name)
	}
	if typ >= 0 {
		h[156] = byte(typ)
	}
	copy(h[148:156], "        ")
	sum := 0
	for _, c := range h {
		sum += int(c)
	}
	copy(h[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return raw
}

// paxSparse builds a PAX-format GNU sparse file (version 0.1) by hand:
// archive/tar no longer writes sparse files. The map makes a file of
// 1 GiB from one byte of data, which must be refused before it is read.
func paxSparse(t *testing.T) []byte {
	t.Helper()
	var recs strings.Builder
	for _, kv := range [][2]string{
		{"GNU.sparse.major", "0"},
		{"GNU.sparse.minor", "1"},
		{"GNU.sparse.name", "s"},
		{"GNU.sparse.realsize", "1073741824"},
		{"GNU.sparse.numblocks", "1"},
		{"GNU.sparse.map", "1073741823,1"},
	} {
		rec := " " + kv[0] + "=" + kv[1] + "\n"
		n := len(rec)
		for len(fmt.Sprint(n))+len(rec) != n {
			n = len(fmt.Sprint(n)) + len(rec)
		}
		fmt.Fprintf(&recs, "%d%s", n, rec)
	}
	raw := tarOf(t, []ent{file("pax", recs.String()), file("s", "x")}, nil)
	return gz(t, patchFirst(t, raw, "", tar.TypeXHeader))
}

func valid(t *testing.T) []ent {
	return []ent{
		dir("modules/"),
		dir("modules/net/"),
		file("main.tf", "terraform {}\n"),
		file("modules/net/main.tf", "variable \"x\" {}\n"),
		{name: "scripts/run.sh", body: "#!/bin/sh\n", mode: 0o755},
		symlink("shared.tf", "main.tf"),
		symlink("modules/net/up.tf", "../../main.tf"),
		symlink("mods", "modules"),
		symlink("chain.tf", "shared.tf"),
		symlink("dangling.tf", "missing/x.tf"),
		file(strings.Repeat("d/", 60)+"long.tf", "x"), // longer than the 100-byte ustar name field
	}
}

func TestInspectAccepts(t *testing.T) {
	cases := map[string][]byte{
		"cli-like":                   archive(t, valid(t)...),
		"empty":                      archive(t), // destroy without a configuration directory
		"zero padding after the end": gz(t, tarOf(t, []ent{file("a.tf", "x")}, make([]byte, 4096))),
		"directory without slash":    archive(t, ent{name: "d", typ: tar.TypeDir}, file("d/a.tf", "x")),
		"file before its directory":  archive(t, file("d/a.tf", "x"), dir("d/")),
		"link to dir through link":   archive(t, dir("a/"), symlink("a/l", ".."), symlink("x", "a/l/a")),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Inspect(bytes.NewReader(data), DefaultLimits()); err != nil {
				t.Fatalf("Inspect: %v", err)
			}
		})
	}
	sum, err := Inspect(bytes.NewReader(cases["cli-like"]), DefaultLimits())
	if err != nil || sum.Entries != len(valid(t)) || sum.Uncompressed == 0 {
		t.Fatalf("Summary = %+v, %v", sum, err)
	}
}

func TestLegacyTypeIsRegular(t *testing.T) {
	raw := patchFirst(t, tarOf(t, []ent{file("a.tf", "x")}, nil), "", '\x00')
	if _, err := Inspect(bytes.NewReader(gz(t, raw)), DefaultLimits()); err != nil {
		t.Fatalf("archive/tar reports '\\x00' as a regular file, so it is accepted: %v", err)
	}
}

type rejectCase struct {
	data []byte
	want string // a part of the message
}

func rejectCases(t *testing.T) map[string]rejectCase {
	one := tarOf(t, []ent{file("a.tf", "x")}, nil)
	long := strings.Repeat("a", 1025)
	deep := strings.Repeat("d/", 64) + "f"
	chain := []ent{}
	for i := range 42 {
		chain = append(chain, symlink(fmt.Sprintf("l%d", i), fmt.Sprintf("l%d", i+1)))
	}
	return map[string]rejectCase{
		"not gzip":          {[]byte("plain text"), "not a valid tar.gz"},
		"gzip but not tar":  {gz(t, []byte(strings.Repeat("x", 1024))), "not a valid tar.gz"},
		"truncated":         {gz(t, tarOf(t, []ent{file("a.tf", strings.Repeat("x", 600))}, nil)[:612]), "truncated"},
		"junk after tar":    {gz(t, tarOf(t, []ent{file("a.tf", "x")}, []byte("junk"))), "follows the end of the tar"},
		"junk after gzip":   {append(gz(t, one), "junk"...), "follows the gzip stream"},
		"second gzip":       {append(gz(t, one), gz(t, one)...), "follows the gzip stream"},
		"hard link":         {archive(t, file("a.tf", "x"), ent{name: "b.tf", typ: tar.TypeLink, link: "a.tf"}), "hard link"},
		"char device":       {archive(t, ent{name: "c", typ: tar.TypeChar}), "device"},
		"block device":      {archive(t, ent{name: "b", typ: tar.TypeBlock}), "device"},
		"fifo":              {archive(t, ent{name: "p", typ: tar.TypeFifo}), "FIFO"},
		"old gnu sparse":    {gz(t, patchFirst(t, one, "", tar.TypeGNUSparse)), ""},
		"pax sparse":        {paxSparse(t), "sparse"},
		"global header":     {archive(t, ent{name: "g", typ: tar.TypeXGlobalHeader, pax: map[string]string{"comment": "x"}}), "unsupported entry type"},
		"dotdot":            {archive(t, file("../a.tf", "x")), "clean relative path"},
		"inner dotdot":      {archive(t, file("a/../b.tf", "x")), "clean relative path"},
		"dot":               {archive(t, file("./a.tf", "x")), "clean relative path"},
		"double slash":      {archive(t, file("a//b.tf", "x")), "clean relative path"},
		"absolute":          {archive(t, file("/etc/passwd", "x")), "absolute"},
		"backslash":         {archive(t, file(`a\b.tf`, "x")), "backslash"},
		"root dir":          {archive(t, dir("/")), "empty name"},
		"empty name":        {gz(t, patchFirst(t, tarOf(t, []ent{file("a", "")}, nil), "\x00", -1)), ""},
		"file twice":        {archive(t, file("a.tf", "x"), file("a.tf", "y")), "more than once"},
		"dir then file":     {archive(t, dir("a/"), file("a", "x")), "more than once"},
		"file then link":    {archive(t, file("a.tf", "x"), symlink("a.tf", "b.tf")), "more than once"},
		"inside a file":     {archive(t, file("f", "x"), file("f/a.tf", "y")), "not a directory"},
		"file under later":  {archive(t, file("f/a.tf", "y"), file("f", "x")), "used as a directory"},
		"through a link":    {archive(t, symlink("l", "d"), file("l/a.tf", "x")), "not a directory"},
		"link after child":  {archive(t, file("l/a.tf", "x"), symlink("l", "/tmp")), "used as a directory"},
		"long name":         {archive(t, file(long, "x")), "longer than"},
		"too deep":          {archive(t, file(deep, "x")), "deeper than"},
		"absolute target":   {archive(t, symlink("l", "/etc/passwd")), "absolute target"},
		"empty target":      {archive(t, symlink("l", "")), "empty target"},
		"backslash target":  {archive(t, symlink("l", `..\x`)), "backslash"},
		"long target":       {archive(t, symlink("l", long)), "longer than"},
		"escaping target":   {archive(t, symlink("l", "../x")), "outside"},
		"deep escape":       {archive(t, dir("a/"), symlink("a/l", "../../x")), "outside"},
		"escape via a link": {archive(t, dir("a/"), symlink("a/l", ".."), symlink("x", "a/l/..")), "outside"},
		"escape via chain":  {archive(t, symlink("up", ".."), symlink("x", "up")), "outside"},
		"loop":              {archive(t, symlink("a", "b"), symlink("b", "a")), "loop"},
		"self loop":         {archive(t, symlink("a", "a/x")), "loop"},
		"long chain":        {archive(t, chain...), "loop"},
	}
}

func TestInspectRejects(t *testing.T) {
	for name, c := range rejectCases(t) {
		t.Run(name, func(t *testing.T) {
			_, err := Inspect(bytes.NewReader(c.data), DefaultLimits())
			var re *RejectError
			if !errors.As(err, &re) {
				t.Fatalf("Inspect = %v, want a *RejectError", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Inspect = %q, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestLimits(t *testing.T) {
	small := func(f func(*Limits)) Limits { l := DefaultLimits(); f(&l); return l }
	data := archive(t, file("a.tf", strings.Repeat("x", 1000)), file("b.tf", "y"))
	bomb := archive(t, file("zeros", string(make([]byte, 8<<20))))

	t.Run("compressed at the limit", func(t *testing.T) {
		if _, err := Inspect(bytes.NewReader(data), small(func(l *Limits) { l.MaxCompressed = int64(len(data)) })); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("compressed over the limit", func(t *testing.T) {
		_, err := Inspect(bytes.NewReader(data), small(func(l *Limits) { l.MaxCompressed = int64(len(data)) - 1 }))
		if !errors.Is(err, ErrTooLarge) {
			t.Fatalf("Inspect = %v, want ErrTooLarge", err)
		}
	})
	t.Run("decompressed", func(t *testing.T) {
		_, err := Inspect(bytes.NewReader(bomb), small(func(l *Limits) { l.MaxUncompressed = 1 << 20 }))
		var re *RejectError
		if !errors.As(err, &re) || !strings.Contains(err.Error(), "decompressed") {
			t.Fatalf("Inspect = %v", err)
		}
		if len(bomb) > 1<<20 {
			t.Fatalf("the bomb is %d bytes compressed; the test needs it small", len(bomb))
		}
	})
	t.Run("entries", func(t *testing.T) {
		if _, err := Inspect(bytes.NewReader(data), small(func(l *Limits) { l.MaxEntries = 2 })); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(bytes.NewReader(data), small(func(l *Limits) { l.MaxEntries = 1 }))
		if err == nil || !strings.Contains(err.Error(), "more than 1 entries") {
			t.Fatalf("Inspect = %v", err)
		}
	})
	t.Run("size header larger than the body", func(t *testing.T) {
		raw := tarOf(t, []ent{file("a.tf", strings.Repeat("x", 600))}, nil)
		_, err := Inspect(bytes.NewReader(gz(t, raw[:512+100])), DefaultLimits())
		if err == nil || !strings.Contains(err.Error(), "truncated") {
			t.Fatalf("Inspect = %v", err)
		}
	})
}

type failingReader struct {
	data []byte
	err  error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if len(f.data) == 0 {
		return 0, f.err
	}
	n := copy(p, f.data)
	f.data = f.data[n:]
	return n, nil
}

func TestReaderErrorIsNotBlamedOnTheArchive(t *testing.T) {
	broken := errors.New("connection reset")
	data := archive(t, file("a.tf", strings.Repeat("x", 100000)))
	_, err := Inspect(&failingReader{data: data[:len(data)/2], err: broken}, DefaultLimits())
	if !errors.Is(err, broken) {
		t.Fatalf("Inspect = %v, want the reader's error", err)
	}
}

func TestQuote(t *testing.T) {
	if got := quote("a\x1b[31mb\nc"); got != `"a?[31mb?c"` {
		t.Fatalf("quote = %s", got)
	}
	got := quote(strings.Repeat("あ", 200))
	if len(got) > 256+len(`"..."`) || !strings.HasSuffix(got, `..."`) {
		t.Fatalf("quote = %d bytes: %s", len(got), got)
	}
	if strings.ContainsRune(got, '�') {
		t.Fatal("quote cut a character in the middle")
	}
}

func TestExtract(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symbolic links needs privileges on Windows; CI runs on Linux")
	}
	dst := t.TempDir()
	if err := Extract(bytes.NewReader(archive(t, valid(t)...)), dst, DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if read("main.tf") != "terraform {}\n" || read("shared.tf") != "terraform {}\n" ||
		read("modules/net/up.tf") != "terraform {}\n" || read("mods/net/main.tf") != "variable \"x\" {}\n" {
		t.Fatal("extracted contents differ")
	}
	modes := map[string]fs.FileMode{"main.tf": 0o644, "scripts/run.sh": 0o755, "modules": fs.ModeDir | 0o755}
	for name, want := range modes {
		fi, err := os.Lstat(filepath.Join(dst, name))
		if err != nil {
			t.Fatal(err)
		}
		// The umask may only clear bits.
		if fi.Mode()&^want != 0 || fi.Mode().Type() != want.Type() {
			t.Errorf("%s: mode %v, want %v", name, fi.Mode(), want)
		}
	}
	if fi, err := os.Lstat(filepath.Join(dst, "shared.tf")); err != nil || fi.Mode().Type() != fs.ModeSymlink {
		t.Errorf("shared.tf is not a symbolic link: %v %v", fi, err)
	}
	if target, err := os.Readlink(filepath.Join(dst, "dangling.tf")); err != nil || target != "missing/x.tf" {
		t.Errorf("dangling.tf -> %q, %v", target, err)
	}
}

func TestExtractNoSetuid(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix modes")
	}
	dst := t.TempDir()
	data := archive(t, ent{name: "s", body: "x", mode: 0o4777})
	if err := Extract(bytes.NewReader(data), dst, DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dst, "s"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky|0o022) != 0 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

// TestExtractStaysInside runs every rejected archive through Extract into
// a directory with a sibling, and checks that nothing appears next to it.
func TestExtractStaysInside(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links")
	}
	for name, c := range rejectCases(t) {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dst := filepath.Join(parent, "config")
			if err := os.Mkdir(dst, 0o755); err != nil {
				t.Fatal(err)
			}
			err := Extract(bytes.NewReader(c.data), dst, DefaultLimits())
			var re *RejectError
			if !errors.As(err, &re) {
				t.Fatalf("Extract = %v, want a *RejectError", err)
			}
			entries, err := os.ReadDir(parent)
			if err != nil || len(entries) != 1 {
				t.Fatalf("parent has %v (%v)", entries, err)
			}
			// Rejected links are never created.
			filepath.WalkDir(dst, func(p string, d fs.DirEntry, err error) error {
				if err == nil && d.Type() == fs.ModeSymlink {
					t.Errorf("link %s was created", p)
				}
				return nil
			})
		})
	}
}

func TestExtractDoesNotOverwrite(t *testing.T) {
	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(dst, "a.tf"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Extract(bytes.NewReader(archive(t, file("a.tf", "new"))), dst, DefaultLimits())
	if err == nil || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("Extract = %v, want fs.ErrExist", err)
	}
	var re *RejectError
	if errors.As(err, &re) {
		t.Fatal("a destination failure must not be reported as a bad archive")
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "a.tf")); string(b) != "old" {
		t.Fatalf("a.tf = %q", b)
	}
}

// TestContentIsBounded checks the second bound on file contents, which
// catches bytes that do not come from the stream (sparse holes).
func TestContentIsBounded(t *testing.T) {
	w := &walker{lim: Limits{MaxUncompressed: 10}, src: &source{}}
	tb := &trackReader{r: bytes.NewReader(make([]byte, 11)), w: w}
	if _, err := io.Copy(io.Discard, tb); !errors.Is(err, errUncompressed) || !w.over {
		t.Fatalf("Copy = %v", err)
	}
	if err := w.classify(tb.err); err == nil || !strings.Contains(err.Error(), "decompressed") {
		t.Fatalf("classify = %v", err)
	}
}
