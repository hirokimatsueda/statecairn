package configarchive

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"
)

// FromRepository turns a repository archive into a configuration archive.
//
// The repository archive is a tar.gz whose entries all lie under one
// top-level directory, as GitHub's tarball endpoint returns. The name of
// that directory is not documented, so only its being one directory is
// relied on. The directory is removed and the whole repository becomes the
// configuration, so that modules outside the working directory can be
// referred to; terraform runs in workdir (a clean relative path, or ""
// for the root), which must hold at least one entry. The result is checked
// with Inspect's rules, as the CLI's uploads are. Global pax headers carry
// no file and are skipped. Modes, owners and times are not kept.
//
// It returns the configuration archive (tar.gz), or ErrTooLarge, a
// *RejectError, or an error of r, as Inspect does. lim bounds both the
// repository archive and the result.
func FromRepository(r io.Reader, workdir string, lim Limits) ([]byte, Summary, error) {
	if workdir != "" {
		if err := (&walker{lim: lim}).checkName(workdir, workdir); err != nil {
			return nil, Summary{}, reject("the working directory is not a clean relative path")
		}
	}
	src := &source{r: r, max: lim.MaxCompressed}
	rp := &repacker{lim: lim, workdir: workdir}
	out, err := rp.run(src)
	if err != nil {
		var re *RejectError
		switch {
		case src.over:
			return nil, Summary{}, ErrTooLarge
		case src.readErr != nil:
			return nil, Summary{}, src.readErr
		case rp.cnt != nil && rp.cnt.over, rp.over:
			return nil, Summary{}, reject("the decompressed repository archive exceeds %d bytes", lim.MaxUncompressed)
		case errors.As(err, &re):
			return nil, Summary{}, err
		case errors.Is(err, io.ErrUnexpectedEOF):
			return nil, Summary{}, reject("the repository archive is truncated")
		default:
			return nil, Summary{}, reject("the repository archive is not a valid tar.gz")
		}
	}
	sum, err := Inspect(bytes.NewReader(out), lim)
	if err != nil {
		return nil, Summary{}, err
	}
	return out, sum, nil
}

type repacker struct {
	lim     Limits
	workdir string
	cnt     *counter
	content int64
	over    bool
}

func (p *repacker) run(src io.Reader) ([]byte, error) {
	gz, err := gzip.NewReader(bufio.NewReader(src))
	if err != nil {
		return nil, err
	}
	gz.Multistream(false)
	p.cnt = &counter{r: gz, max: p.lim.MaxUncompressed}
	tr := tar.NewReader(p.cnt)

	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	top, entries, inWorkdir := "", 0, 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if entries++; entries > p.lim.MaxEntries {
			return nil, reject("the repository archive has more than %d entries", p.lim.MaxEntries)
		}
		if strings.ContainsAny(hdr.Name, "\x00\\") || strings.HasPrefix(hdr.Name, "/") {
			return nil, reject("the repository archive has an entry with an invalid name")
		}
		first, rest, _ := strings.Cut(strings.TrimSuffix(hdr.Name, "/"), "/")
		switch {
		case first == "" || first == "." || first == "..":
			return nil, reject("the repository archive has an entry with an invalid name")
		case top == "":
			top = first
		case first != top:
			return nil, reject("the repository archive does not have exactly one top-level directory")
		}
		if rest == "" {
			if hdr.Typeflag != tar.TypeDir {
				return nil, reject("the repository archive does not have exactly one top-level directory")
			}
			continue
		}
		// Whether the directory entries are there is not documented; an
		// entry inside the working directory shows it is one (Inspect
		// refuses entries inside a link or a file).
		if p.workdir == "" || strings.HasPrefix(rest, p.workdir+"/") {
			inWorkdir++
		}
		if err := p.write(tw, tr, hdr, rest); err != nil {
			return nil, err
		}
	}
	if inWorkdir == 0 {
		return nil, reject("the working directory has no files in the repository")
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// write copies one entry under name. Names and link targets are checked
// afterwards, by Inspect on the result.
func (p *repacker) write(tw *tar.Writer, body io.Reader, hdr *tar.Header, name string) error {
	out := &tar.Header{Name: name, Typeflag: hdr.Typeflag}
	switch hdr.Typeflag {
	case tar.TypeDir:
		out.Name, out.Mode = name+"/", 0o755
	case tar.TypeReg:
		out.Mode, out.Size = 0o644, hdr.Size
		if hdr.Mode&0o100 != 0 {
			out.Mode = 0o755
		}
	case tar.TypeSymlink:
		out.Mode, out.Linkname = 0o777, hdr.Linkname
	default:
		return reject("%s has an unsupported entry type %q", quote(name), hdr.Typeflag)
	}
	if len(name) > p.lim.MaxNameLen || len(hdr.Linkname) > p.lim.MaxNameLen {
		return reject("%s is longer than %d bytes", quote(name), p.lim.MaxNameLen)
	}
	if err := tw.WriteHeader(out); err != nil {
		return err
	}
	if hdr.Typeflag != tar.TypeReg {
		return nil
	}
	// The bytes read are bounded, also where archive/tar fills a sparse
	// file's holes without reading (as walker.content does).
	n, err := io.Copy(tw, io.LimitReader(body, p.lim.MaxUncompressed-p.content+1))
	p.content += n
	if p.content > p.lim.MaxUncompressed {
		p.over = true
		return errUncompressed
	}
	return err
}
