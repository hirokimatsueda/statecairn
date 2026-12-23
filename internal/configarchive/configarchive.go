// Package configarchive checks and extracts the configuration archives
// (tar.gz) that the CLI uploads.
//
// The API server calls Inspect when an archive arrives; the runner calls
// Extract, which applies the same rules again while writing the files, so
// neither side trusts the other (threat-model T-4).
//
// Accepted entries are directories, regular files and symbolic links,
// which is what the CLI's packer writes. Names must be clean relative
// paths, no name may pass through a link or a file, and every link must
// stay inside the archive when it is actually followed, link by link.
package configarchive

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits bounds the work an archive can cause. Sizes count bytes actually
// read, never sizes the archive claims.
type Limits struct {
	MaxCompressed   int64 // bytes of the tar.gz
	MaxUncompressed int64 // bytes of the decompressed tar stream, and separately of the file contents
	MaxEntries      int   // directories, files and links together
	MaxNameLen      int   // bytes of a name or a link target
	MaxDepth        int   // path elements of a name
}

// DefaultLimits returns the default limits.
func DefaultLimits() Limits {
	return Limits{
		MaxCompressed:   64 << 20,
		MaxUncompressed: 256 << 20,
		MaxEntries:      10000,
		MaxNameLen:      1024,
		MaxDepth:        64,
	}
}

// maxHops bounds the links followed while resolving one link, as a
// system's symlink loop limit does.
const maxHops = 40

// maxResolveSteps bounds the path elements walked while resolving all the
// links of one archive, so that crafted chains cannot make the check slow.
const maxResolveSteps = 1 << 20

// ErrTooLarge reports that the compressed archive exceeds MaxCompressed
// (the API answers 413 for it).
var ErrTooLarge = errors.New("configarchive: compressed archive exceeds the size limit")

// RejectError reports an archive that breaks a rule. Its message is safe
// to show to the uploader: entry names in it are sanitized and truncated.
// Do not log it (names come from the user's configuration).
type RejectError struct{ msg string }

func (e *RejectError) Error() string { return "configuration archive rejected: " + e.msg }

func reject(format string, args ...any) error {
	return &RejectError{msg: fmt.Sprintf(format, args...)}
}

// Summary describes an accepted archive.
type Summary struct {
	Entries      int
	Uncompressed int64
}

// Inspect reads the whole archive from r and checks it without writing
// anything. It returns ErrTooLarge, a *RejectError, or an error from r
// itself (such as a dropped connection), which is neither.
func Inspect(r io.Reader, lim Limits) (Summary, error) {
	return walk(r, lim, discardSink{})
}

type kind int

const (
	kindDir kind = iota + 1
	kindFile
	kindLink
)

// sink receives the accepted entries in archive order. Links arrive only
// after every entry has been read and every link has been resolved.
type sink interface {
	dir(name string) error
	file(name string, executable bool, body io.Reader) error
	link(name, target string) error
}

type discardSink struct{}

func (discardSink) dir(string) error { return nil }
func (discardSink) file(_ string, _ bool, body io.Reader) error {
	_, err := io.Copy(io.Discard, body)
	return err
}
func (discardSink) link(string, string) error { return nil }

// source counts the raw bytes and remembers whether the caller's reader
// failed, so that a broken connection is not reported as a bad archive.
type source struct {
	r       io.Reader
	n, max  int64
	over    bool
	readErr error
}

func (s *source) Read(p []byte) (int, error) {
	if s.n >= s.max {
		// Allow reading one byte past the limit to tell "exactly at the
		// limit" from "over".
		p = p[:min(len(p), 1)]
	}
	n, err := s.r.Read(p)
	s.n += int64(n)
	if s.n > s.max {
		s.over = true
		return 0, ErrTooLarge
	}
	if err != nil && err != io.EOF {
		s.readErr = err
	}
	return n, err
}

// counter limits the decompressed stream.
type counter struct {
	r      io.Reader
	n, max int64
	over   bool
}

var errUncompressed = errors.New("configarchive: decompressed size limit exceeded")

func (c *counter) Read(p []byte) (int, error) {
	if c.over {
		return 0, errUncompressed
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > c.max {
		c.over = true
		return 0, errUncompressed
	}
	return n, err
}

type walker struct {
	lim     Limits
	src     *source
	cnt     *counter
	entries map[string]kind // names of the entries
	parents map[string]bool // every proper prefix of every name
	links   map[string]string
	order   []string // link names in archive order
	// content counts the file bytes handed to the sink. It differs from
	// the stream size for sparse files, whose holes archive/tar fills with
	// zeros without reading them; bounding it too keeps a sparse entry the
	// type check missed from writing or scanning unbounded zeros.
	content int64
	over    bool
}

func walk(r io.Reader, lim Limits, out sink) (Summary, error) {
	w := &walker{
		lim:     lim,
		src:     &source{r: r, max: lim.MaxCompressed},
		entries: map[string]kind{},
		parents: map[string]bool{},
		links:   map[string]string{},
	}
	err := w.run(out)
	if err != nil {
		return Summary{}, w.classify(err)
	}
	return Summary{Entries: len(w.entries), Uncompressed: w.cnt.n}, nil
}

// classify turns low-level failures into the documented error kinds.
// Limits and the caller's reader take precedence over format errors,
// because gzip and tar report them as corrupt input.
func (w *walker) classify(err error) error {
	switch {
	case w.src.over:
		return ErrTooLarge
	case w.src.readErr != nil:
		return w.src.readErr
	case w.cnt != nil && w.cnt.over, w.over:
		return reject("the decompressed archive exceeds %d bytes", w.lim.MaxUncompressed)
	}
	var se sinkError
	if errors.As(err, &se) {
		return se.err
	}
	var re *RejectError
	if errors.As(err, &re) {
		return err
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return reject("the archive is truncated")
	}
	return reject("the archive is not a valid tar.gz")
}

func (w *walker) run(out sink) error {
	// gzip reads through a ByteReader without reading ahead, so the bytes
	// after the gzip member stay in br and can be checked below.
	br := bufio.NewReader(w.src)
	gz, err := gzip.NewReader(br)
	if err != nil {
		return err
	}
	gz.Multistream(false)
	w.cnt = &counter{r: gz, max: w.lim.MaxUncompressed}
	tr := tar.NewReader(w.cnt)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if err := w.entry(hdr, tr, out); err != nil {
			return err
		}
	}
	// After the end-of-archive marker, only zero padding may follow, up to
	// the end of the gzip member, and nothing may follow the member.
	if err := zerosOnly(w.cnt); err != nil {
		return err
	}
	if _, err := br.ReadByte(); err != io.EOF {
		if err == nil {
			return reject("data follows the gzip stream")
		}
		return err
	}
	if err := w.resolveAll(); err != nil {
		return err
	}
	for _, name := range w.order {
		if err := out.link(name, w.links[name]); err != nil {
			return sinkError{err}
		}
	}
	return nil
}

// sinkError marks a failure of the destination (Extract's file system),
// which classify passes through instead of blaming the archive.
type sinkError struct{ err error }

func (e sinkError) Error() string { return e.err.Error() }
func (e sinkError) Unwrap() error { return e.err }

// trackReader remembers a read error of an entry's body, so that a sink
// failure can be told apart from a broken archive.
// It also adds the bytes to the walker's content count.
type trackReader struct {
	r   io.Reader
	w   *walker
	err error
}

func (t *trackReader) Read(p []byte) (int, error) {
	if t.w.over {
		t.err = errUncompressed
		return 0, t.err
	}
	n, err := t.r.Read(p)
	t.w.content += int64(n)
	if t.w.content > t.w.lim.MaxUncompressed {
		t.w.over = true
		t.err = errUncompressed
		return 0, t.err
	}
	if err != nil && err != io.EOF {
		t.err = err
	}
	return n, err
}

func zerosOnly(r io.Reader) error {
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		for _, b := range buf[:n] {
			if b != 0 {
				return reject("data follows the end of the tar archive")
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (w *walker) entry(hdr *tar.Header, body io.Reader, out sink) error {
	if len(w.entries)+1 > w.lim.MaxEntries {
		return reject("the archive has more than %d entries", w.lim.MaxEntries)
	}
	var k kind
	switch hdr.Typeflag {
	case tar.TypeDir:
		k = kindDir
	case tar.TypeReg: // archive/tar also reports the legacy '\x00' type as TypeReg
		k = kindFile
	case tar.TypeSymlink:
		k = kindLink
	case tar.TypeLink:
		return reject("%s is a hard link", quote(hdr.Name))
	case tar.TypeChar, tar.TypeBlock:
		return reject("%s is a device file", quote(hdr.Name))
	case tar.TypeFifo:
		return reject("%s is a FIFO", quote(hdr.Name))
	default:
		return reject("%s has an unsupported entry type %q", quote(hdr.Name), hdr.Typeflag)
	}
	for key := range hdr.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return reject("%s is a sparse file", quote(hdr.Name))
		}
	}

	name := hdr.Name
	if k == kindDir {
		name = strings.TrimSuffix(name, "/")
	}
	if err := w.checkName(hdr.Name, name); err != nil {
		return err
	}
	if _, dup := w.entries[name]; dup {
		return reject("%s appears more than once", quote(name))
	}
	if w.parents[name] && k != kindDir {
		return reject("%s is used as a directory", quote(name))
	}
	for p := path.Dir(name); p != "."; p = path.Dir(p) {
		if pk, ok := w.entries[p]; ok && pk != kindDir {
			return reject("%s is inside %s, which is not a directory", quote(name), quote(p))
		}
		w.parents[p] = true
	}
	w.entries[name] = k

	switch k {
	case kindDir:
		if err := out.dir(name); err != nil {
			return sinkError{err}
		}
		return nil
	case kindFile:
		tb := &trackReader{r: body, w: w}
		if err := out.file(name, hdr.Mode&0o100 != 0, tb); err != nil {
			if tb.err != nil {
				return tb.err // the archive, not the destination, failed
			}
			return sinkError{err}
		}
		return nil
	default:
		if err := w.checkTarget(name, hdr.Linkname); err != nil {
			return err
		}
		w.links[name] = hdr.Linkname
		w.order = append(w.order, name)
		return nil
	}
}

// checkName requires a clean relative path: raw is the name in the
// archive, name the same without a directory's trailing slash.
func (w *walker) checkName(raw, name string) error {
	switch {
	case len(raw) > w.lim.MaxNameLen:
		return reject("%s is longer than %d bytes", quote(raw), w.lim.MaxNameLen)
	case name == "":
		return reject("an entry has an empty name")
	case strings.ContainsAny(raw, "\x00\\"):
		return reject("%s contains a NUL or backslash", quote(raw))
	case strings.HasPrefix(name, "/"):
		return reject("%s is an absolute path", quote(raw))
	}
	elems := strings.Split(name, "/")
	for _, e := range elems {
		if e == "" || e == "." || e == ".." {
			return reject("%s is not a clean relative path", quote(raw))
		}
	}
	if len(elems) > w.lim.MaxDepth {
		return reject("%s is nested deeper than %d levels", quote(raw), w.lim.MaxDepth)
	}
	return nil
}

func (w *walker) checkTarget(name, target string) error {
	switch {
	case target == "":
		return reject("link %s has an empty target", quote(name))
	case len(target) > w.lim.MaxNameLen:
		return reject("link %s has a target longer than %d bytes", quote(name), w.lim.MaxNameLen)
	case strings.ContainsAny(target, "\x00\\"):
		return reject("link %s has a target with a NUL or backslash", quote(name))
	case strings.HasPrefix(target, "/"):
		return reject("link %s has an absolute target; use a relative path", quote(name))
	}
	return nil
}

// resolveAll follows every link the way the kernel would, element by
// element, replacing each link met on the way (including links inside
// other links' targets) by its target. A purely textual check is not
// enough: with a/l -> .. and x -> a/l/.., x looks inside but names the
// parent of the root.
func (w *walker) resolveAll() error {
	steps := 0
	for _, name := range w.order {
		if err := w.resolve(name, &steps); err != nil {
			return err
		}
	}
	return nil
}

func (w *walker) resolve(name string, steps *int) error {
	var stack []string // the resolved directory so far, from the root
	if d := path.Dir(name); d != "." {
		stack = strings.Split(d, "/")
	}
	pending := strings.Split(w.links[name], "/")
	hops := 0
	for len(pending) > 0 {
		*steps++
		if *steps > maxResolveSteps {
			return reject("the links in the archive are too complex to check")
		}
		e := pending[0]
		pending = pending[1:]
		switch e {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return reject("link %s points outside the configuration directory", quote(name))
			}
			stack = stack[:len(stack)-1]
			continue
		}
		stack = append(stack, e)
		target, isLink := w.links[strings.Join(stack, "/")]
		if !isLink {
			continue
		}
		hops++
		if hops > maxHops {
			return reject("link %s is part of a loop or a chain longer than %d links", quote(name), maxHops)
		}
		stack = stack[:len(stack)-1]
		pending = append(strings.Split(target, "/"), pending...)
	}
	return nil
}

// quote makes an entry name safe to show: non-printable characters become
// '?', and the result is cut at 256 bytes on a character boundary.
func quote(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			r = '?'
		}
		if b.Len()+utf8.RuneLen(r) > 256 {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
	}
	return `"` + b.String() + `"`
}
