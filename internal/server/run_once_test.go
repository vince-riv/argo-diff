package server

import (
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

func TestLogEnvironmentVariables(t *testing.T) {
	origLogger, origLevel := log.Logger, zerolog.GlobalLevel()
	t.Cleanup(func() { log.Logger = origLogger; zerolog.SetGlobalLevel(origLevel) })
	var buf strings.Builder
	log.Logger = zerolog.New(&buf)
	zerolog.SetGlobalLevel(zerolog.DebugLevel)

	t.Setenv("GITHUB_WEBHOOK_SECRET", "ABC_SOMETHING_XYZ")
	t.Setenv("GITLAB_TOKEN", "short")
	t.Setenv("ARGOCD_OPTS", "--header 'X-Auth: SOMETHING'")
	t.Setenv("ARGO_DIFF_REQUIRE_APP_MATCH", "true")
	t.Setenv("ARGOCD_AUTH_TOKEN", "")
	logEnvironmentVariables()

	out := buf.String()
	for _, leak := range []string{"SOMETHING", "short"} {
		if strings.Contains(out, leak) {
			t.Errorf("debug log leaks %q:\n%s", leak, out)
		}
	}
	for _, want := range []string{
		`"GITHUB_WEBHOOK_SECRET":"AB[REDACTED]Z"`,
		`"GITLAB_TOKEN":"[REDACTED]"`,
		`"ARGOCD_OPTS":"--[REDACTED]'"`,
		`"ARGO_DIFF_REQUIRE_APP_MATCH":"true"`,
		`"ARGOCD_AUTH_TOKEN":"<not set>"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("debug log is missing %s:\n%s", want, out)
		}
	}
}
