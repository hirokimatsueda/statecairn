package runner

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// isOverrideFile reports whether Terraform treats name as an override
// file (Terraform documentation "Override Files").
func isOverrideFile(name string) bool {
	switch {
	case name == "override.tf", name == "override.tf.json":
		return true
	case strings.HasSuffix(name, "_override.tf"), strings.HasSuffix(name, "_override.tf.json"):
		return true
	}
	return false
}

// laterOverride returns the name of an override file in the configuration's
// root that sorts after OverrideFile, or "". Terraform applies override
// files in the lexical order of their names, later ones winning, so such a
// file could set the backend over statecairn's.
func laterOverride(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if n := e.Name(); isOverrideFile(n) && n > OverrideFile {
			return n, nil
		}
	}
	return "", nil
}

// workingDir returns the directory wd in the extracted configuration
// config. wd must be a clean relative path ("" is config itself) whose
// every element is a real directory, not a link, so that terraform cannot
// be sent outside the configuration whatever the API said.
func workingDir(config, wd string) (string, error) {
	if wd == "" {
		return config, nil
	}
	if strings.ContainsAny(wd, "\x00\\") || strings.HasPrefix(wd, "/") || path.Clean(wd) != wd {
		return "", errors.New("the working directory is not a clean relative path")
	}
	root, err := os.OpenRoot(config)
	if err != nil {
		return "", err
	}
	defer root.Close()
	p := ""
	for _, e := range strings.Split(wd, "/") {
		if e == "." || e == ".." {
			return "", errors.New("the working directory is not a clean relative path")
		}
		p = path.Join(p, e)
		fi, err := root.Lstat(p)
		if err != nil {
			return "", err
		}
		if !fi.IsDir() {
			return "", errors.New("the working directory is not a directory")
		}
	}
	return filepath.Join(config, filepath.FromSlash(wd)), nil
}

// stateWatcher sends the State terraform writes during an apply: at most
// every StateMinInterval while it changes, and once at the end.
type stateWatcher struct {
	r *run

	mu       sync.Mutex
	sent     []byte // the State last sent, or placed
	lastSent time.Time
}

func (w *stateWatcher) watch(ctx context.Context) {
	t := time.NewTicker(w.r.o.StatePollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := w.send(ctx, false); err != nil {
			// A rejected intermediate State (a serial already used) is not
			// fatal; the final one is.
			w.r.logf("storing an intermediate state failed")
		}
	}
}

// send sends the State if it changed since the last send; unless final,
// only StateMinInterval after the last send.
func (w *stateWatcher) send(ctx context.Context, final bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !final && time.Since(w.lastSent) < w.r.o.StateMinInterval {
		return nil
	}
	state, err := os.ReadFile(w.r.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if bytes.Equal(state, w.sent) {
		return nil
	}
	// terraform show reads a copy, so that it does not touch the State the
	// apply is writing.
	snapshot := filepath.Join(w.r.stateDir, "snapshot.tfstate")
	if err := os.WriteFile(snapshot, state, 0o600); err != nil {
		return err
	}
	defer os.Remove(snapshot)
	var doc bytes.Buffer
	if code := w.r.terraform(&doc, "show", "-json", snapshot); code != 0 {
		return errors.New("terraform show failed")
	}
	if err := w.r.c.PutState(ctx, state, doc.Bytes()); err != nil {
		return err
	}
	w.sent, w.lastSent = state, time.Now()
	return nil
}

// stateRetries bounds the tries of sending the final State.
const stateRetries = 5

// sendFinal sends the final State, trying again while the API cannot be
// reached or answers with a server error: the resources may have changed,
// and a State lost here is not written anywhere else.
// A refusal (4xx) is not tried again.
func (w *stateWatcher) sendFinal(ctx context.Context) error {
	var err error
	for i := 0; i < stateRetries; i++ {
		if i > 0 {
			time.Sleep(w.r.o.StateRetryInterval)
		}
		if err = w.send(ctx, true); err == nil || !retryable(err) {
			return err
		}
		w.r.logf("storing the final state failed; trying again")
	}
	return err
}

// retryable reports whether a request may succeed if sent again: it did
// not reach the API, or the API answered with a server error.
func retryable(err error) bool {
	var se *statusError
	if errors.As(err, &se) {
		return se.status >= 500
	}
	return true
}
