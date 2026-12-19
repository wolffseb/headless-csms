package compliance_test

import (
	"os/exec"
	"strings"
	"testing"
)

// TestTheBinaryShipsNoTestTooling: the mock eMSP and its validators are test
// tooling. If cmd/cpms ever depended on them, they would ship in the binary
// and run against real partners.
func TestTheBinaryShipsNoTestTooling(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "-deps", "github.com/wolffseb/cli-cpms/cmd/cpms").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	deps := strings.Fields(string(out))
	if len(deps) < 10 {
		t.Fatalf("go list -deps listed only %v", deps)
	}
	for _, d := range deps {
		for _, banned := range []string{"/internal/ocpitest", "/internal/compliance"} {
			if strings.Contains(d, banned) {
				t.Errorf("cmd/cpms depends on %s, which is test tooling", d)
			}
		}
	}
}
