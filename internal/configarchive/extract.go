package configarchive

import (
	"io"
	"os"
	"path"
)

// Extract checks the archive from r with the same rules as Inspect and
// writes it under dir, which must exist and should be empty.
//
// Every file system operation goes through an os.Root opened on dir, which
// refuses names and links that lead outside it, in addition to the checks.
// Links are created last, after all files, so no file is ever written
// through a link. Modes, owners and times in the archive are ignored:
// files are 0644 (0755 when the owner's execute bit is set), directories
// 0755. On error, what was written stays in dir; the runner's work
// directory is thrown away with the Job.
func Extract(r io.Reader, dir string, lim Limits) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = walk(r, lim, rootSink{root})
	return err
}

type rootSink struct{ root *os.Root }

func (s rootSink) dir(name string) error {
	return s.root.MkdirAll(name, 0o755)
}

func (s rootSink) parent(name string) error {
	if d := path.Dir(name); d != "." {
		return s.root.MkdirAll(d, 0o755)
	}
	return nil
}

func (s rootSink) file(name string, executable bool, body io.Reader) error {
	if err := s.parent(name); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if executable {
		mode = 0o755
	}
	f, err := s.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (s rootSink) link(name, target string) error {
	if err := s.parent(name); err != nil {
		return err
	}
	return s.root.Symlink(target, name)
}
