package github

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The clients are built in init(), so each case re-runs this test binary with
// its own environment and no tests selected.
func TestInitWithInvalidAppPrivateKey(t *testing.T) {
	for name, key := range map[string]string{
		"unset":         "",
		"short":         "fakekey",
		"no PEM header": "FAKEKEYMATERIAL1234567890",
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = []string{"GITHUB_APP_ID=1", "GITHUB_APP_INSTALLATION_ID=2", "GITHUB_APP_PRIVATE_KEY=" + key}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("init() failed: %v\n%s", err, out)
			}
			for _, want := range []string{"Failed to create jwt transport", "Failed to create github client"} {
				if !strings.Contains(string(out), want) {
					t.Errorf("log is missing %q:\n%s", want, out)
				}
			}
			if key != "" && strings.Contains(string(out), key[:min(len(key), 5)]) {
				t.Errorf("log contains part of the private key:\n%s", out)
			}
		})
	}
}
