package runner

import (
	"os/exec"
	"strings"
	"testing"
)

// TestDependencies keeps the runner small: besides the
// standard library it may use only the configuration archive checks. In
// particular no AWS SDK, OpenPGP or database driver.
func TestDependencies(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal("the go command is needed to list dependencies:", err)
	}
	out, err := exec.Command(goBin, "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	allowed := map[string]bool{
		"github.com/hirokimatsueda/statecairn/internal/runner":        true,
		"github.com/hirokimatsueda/statecairn/internal/configarchive": true,
	}
	for _, p := range strings.Fields(string(out)) {
		if !allowed[p] {
			t.Errorf("the runner depends on %s", p)
		}
	}
}
