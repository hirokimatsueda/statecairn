package configarchive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

// repoArchive is a repository archive as GitHub's tarball endpoint is
// described: every entry under one top-level directory. The directory's
// name here is made up; its real form is not documented.
func repoArchive(t *testing.T) []byte {
	return archive(t,
		ent{typ: tar.TypeXGlobalHeader, pax: map[string]string{"comment": "0123456789abcdef0123456789abcdef01234567"}},
		dir("top/"),
		file("top/README.md", "readme"),
		dir("top/modules/"),
		file("top/modules/vpc.tf", "vpc"),
		dir("top/envs/"),
		dir("top/envs/prod/"),
		file("top/envs/prod/main.tf", "main"),
		ent{name: "top/envs/prod/run.sh", body: "#!/bin/sh", mode: 0o755},
		symlink("top/envs/prod/shared.tf", "../../modules/vpc.tf"),
		dir("top/envs/dev/"),
		file("top/envs/dev/main.tf", "dev"),
	)
}

// listEntries returns "name mode [-> target]" of each entry.
func listEntries(t *testing.T, data []byte) []string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	var out []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		s := fmt.Sprintf("%s %o", h.Name, h.Mode)
		if h.Linkname != "" {
			s += " -> " + h.Linkname
		}
		out = append(out, s)
	}
}

func TestFromRepositoryWholeRepository(t *testing.T) {
	// A link stays inside the whole repository, so it is kept.
	out, sum, err := FromRepository(bytes.NewReader(repoArchive(t)), "", DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"README.md 644", "modules/ 755", "modules/vpc.tf 644", "envs/ 755", "envs/prod/ 755", "envs/prod/main.tf 644",
		"envs/prod/run.sh 755", "envs/prod/shared.tf 777 -> ../../modules/vpc.tf", "envs/dev/ 755", "envs/dev/main.tf 644"}
	if got := listEntries(t, out); !slices.Equal(got, want) {
		t.Errorf("entries\n got %v\nwant %v", got, want)
	}
	if sum.Entries != len(want) {
		t.Errorf("summary %+v", sum)
	}
}

func TestFromRepositoryWorkingDirectory(t *testing.T) {
	// The whole repository is kept: envs/prod/shared.tf leads out of the
	// working directory to a module, but stays inside the repository.
	whole, _, err := FromRepository(bytes.NewReader(repoArchive(t)), "", DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	for _, wd := range []string{"envs/prod", "envs"} {
		out, _, err := FromRepository(bytes.NewReader(repoArchive(t)), wd, DefaultLimits())
		if err != nil {
			t.Fatalf("%s: %v", wd, err)
		}
		if !bytes.Equal(out, whole) {
			t.Errorf("%s: the archive differs from the whole repository's", wd)
		}
	}
	// The result goes through Extract as an upload from the CLI would.
	if err := Extract(bytes.NewReader(whole), t.TempDir(), DefaultLimits()); err != nil {
		t.Error(err)
	}
}

func TestFromRepositoryRejects(t *testing.T) {
	small := DefaultLimits()
	small.MaxEntries = 3
	cases := map[string]struct {
		archive []byte
		workdir string
		lim     Limits
	}{
		"link out of the repository":  {archive(t, dir("top/"), file("top/main.tf", ""), symlink("top/l", "../../etc")), "", DefaultLimits()},
		"missing working directory":   {repoArchive(t), "envs/stage", DefaultLimits()},
		"working directory is a file": {repoArchive(t), "README.md", DefaultLimits()},
		"unclean working directory":   {repoArchive(t), "envs/../envs/dev", DefaultLimits()},
		"absolute working directory":  {repoArchive(t), "/envs/dev", DefaultLimits()},
		"two top-level directories": {archive(t, dir("a/"), file("a/main.tf", "x"), dir("b/"), file("b/main.tf", "y")),
			"", DefaultLimits()},
		"file at the top level":  {archive(t, file("main.tf", "x")), "", DefaultLimits()},
		"dot-dot as top":         {archive(t, file("../main.tf", "x")), "", DefaultLimits()},
		"absolute name":          {archive(t, file("/top/main.tf", "x")), "", DefaultLimits()},
		"escaping name":          {archive(t, dir("top/"), file("top/../../etc/passwd", "x")), "", DefaultLimits()},
		"hard link":              {archive(t, dir("top/"), ent{name: "top/h", link: "top/x", typ: tar.TypeLink}), "", DefaultLimits()},
		"too many entries":       {repoArchive(t), "envs/dev", small},
		"empty repository":       {archive(t, dir("top/")), "", DefaultLimits()},
		"link working directory": {archive(t, dir("top/"), symlink("top/wd", "x"), file("top/x/main.tf", "x")), "wd", DefaultLimits()},
		"not gzip":               {[]byte("not an archive"), "", DefaultLimits()},
	}
	for name, c := range cases {
		_, _, err := FromRepository(bytes.NewReader(c.archive), c.workdir, c.lim)
		var re *RejectError
		if !errors.As(err, &re) {
			t.Errorf("%s: err %v, want a rejection", name, err)
		}
	}
}

func TestFromRepositoryLimits(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxCompressed = 64
	if _, _, err := FromRepository(bytes.NewReader(repoArchive(t)), "", lim); !errors.Is(err, ErrTooLarge) {
		t.Errorf("compressed: %v", err)
	}
	lim = DefaultLimits()
	lim.MaxUncompressed = 1 << 10
	big := archive(t, dir("top/"), file("top/big.tf", strings.Repeat("x", 4<<10)))
	var re *RejectError
	if _, _, err := FromRepository(bytes.NewReader(big), "", lim); !errors.As(err, &re) {
		t.Errorf("uncompressed: %v", err)
	}
	// A broken connection is not blamed on the archive.
	broken := errors.New("connection reset")
	if _, _, err := FromRepository(&failingReader{data: repoArchive(t)[:40], err: broken}, "", DefaultLimits()); !errors.Is(err, broken) {
		t.Errorf("read error: %v", err)
	}
}
