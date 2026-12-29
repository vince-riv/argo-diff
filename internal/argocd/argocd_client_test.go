package argocd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// makeExitError runs a trivial failing command to obtain a real *exec.ExitError
// with exit code 1, then stamps the given stderr onto it for test purposes.
func makeExitError(t *testing.T, stderr []byte) *exec.ExitError {
	t.Helper()
	cmd := exec.Command("false")
	err := cmd.Run()
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("expected *exec.ExitError from running 'false', got %T: %v", err, err)
	}
	exitErr.Stderr = stderr
	return exitErr
}

var lokiClusterRoleDiff = `===== rbac.authorization.k8s.io/ClusterRoleBinding /loki-clusterrolebinding ======
--- /var/folders/4h/55t7qz1s27d2dpzp1dvcm5h40000gp/T/argocd-diff1365729858/loki-clusterrolebinding-live.yaml	2024-12-15 21:55:28
+++ /var/folders/4h/55t7qz1s27d2dpzp1dvcm5h40000gp/T/argocd-diff1365729858/loki-clusterrolebinding	2024-12-15 21:55:28
@@ -5,9 +5,9 @@
     app.kubernetes.io/instance: loki
     app.kubernetes.io/managed-by: Helm
     app.kubernetes.io/name: loki
-    app.kubernetes.io/version: 3.2.0
+    app.kubernetes.io/version: 3.3.1
     argocd.argoproj.io/instance: loki
-    helm.sh/chart: loki-6.18.0
+    helm.sh/chart: loki-6.23.0
   managedFields:
   - apiVersion: rbac.authorization.k8s.io/v1
     fieldsType: FieldsV1
`

var argocdCliVersionOutput = `argocd: v2.13.1+dc12345
  BuildDate: 2024-12-11T19:59:16Z
  GitCommit: dc43124058130db9a747d141d86d7c2f4aac7bf9
  GitTreeState: clean
  GoVersion: go1.23.4
  Compiler: gc
  Platform: darwin/arm64
argocd-server: v2.13.2+dc43124
  BuildDate: 2024-12-11T18:37:15Z
  GitCommit: dc43124058130db9a747d141d86d7c2f4aac7bf9
  GitTreeState: clean
  GoVersion: go1.23.1
  Compiler: gc
  Platform: linux/amd64
  Kustomize Version: v5.4.3 2024-07-19T16:40:33Z
  Helm Version: v3.15.4+gfa9efb0
  Kubectl Version: v0.31.0
  Jsonnet Version: v0.20.0
`

func TestParseArgoCDVersion(t *testing.T) {
	_, _, err := parseArgoCDVersion([]byte("garbage"))
	if err == nil {
		t.Error("Expected an error from garbage test string")
	}
	clientV, serverV, err := parseArgoCDVersion([]byte(argocdCliVersionOutput))
	if err != nil {
		t.Error("Unexpected an error from valid test string")
	}
	if clientV != "v2.13.1" {
		t.Errorf("Client version %s is not expected (%s)", clientV, "v2.13.1")
	}
	if serverV != "v2.13.2" {
		t.Errorf("Server version %s is not expected (%s)", clientV, "v2.13.2")
	}
}

func TestParseArgoCDClientVersion(t *testing.T) {
	_, err := parseArgoCDClientVersion([]byte("garbage"))
	if err == nil {
		t.Error("Expected an error from garbage test string")
	}
	// "argocd version --client" output has no "argocd-server:" line at all.
	clientOnlyOutput := `argocd: v3.5.2+dc12345
  BuildDate: 2026-01-11T19:59:16Z
  GitCommit: dc43124058130db9a747d141d86d7c2f4aac7bf9
  GitTreeState: clean
  GoVersion: go1.23.4
  Compiler: gc
  Platform: darwin/arm64
`
	clientV, err := parseArgoCDClientVersion([]byte(clientOnlyOutput))
	if err != nil {
		t.Errorf("Unexpected error from valid client-only test string: %v", err)
	}
	if clientV != "v3.5.2" {
		t.Errorf("Client version %s is not expected (%s)", clientV, "v3.5.2")
	}
	// Also tolerant of the full "argocd version" output (extra
	// "argocd-server:" line is simply ignored).
	clientV, err = parseArgoCDClientVersion([]byte(argocdCliVersionOutput))
	if err != nil {
		t.Errorf("Unexpected error from full version output: %v", err)
	}
	if clientV != "v2.13.1" {
		t.Errorf("Client version %s is not expected (%s)", clientV, "v2.13.1")
	}
}

func TestExtractFirstLin(t *testing.T) {
	firstLine, remaining := extractFirstLine(lokiClusterRoleDiff)
	expectedFirstLine := "===== rbac.authorization.k8s.io/ClusterRoleBinding /loki-clusterrolebinding ======"
	if firstLine != expectedFirstLine {
		t.Errorf("Expected first line '%s', got '%s'", expectedFirstLine, firstLine)
	}
	if len(remaining) == 0 {
		t.Error("Remaining string is empty")
	}
}

func TestExtractKubernetesFields(t *testing.T) {
	var group, kind, namespace, name string

	group, kind, namespace, name = extractKubernetesFields("===== policy/PodDisruptionBudget loki/loki-read ======")
	if group != "policy" {
		t.Errorf("Expected group 'policy', got %s", group)
	}
	if kind != "PodDisruptionBudget" {
		t.Errorf("Expected kind 'PodDisruptionBudget', got %s", kind)
	}
	if namespace != "loki" {
		t.Errorf("Expected namespace 'loki', got %s", namespace)
	}
	if name != "loki-read" {
		t.Errorf("Expected name 'loki-read', got %s", name)
	}

	group, kind, namespace, name = extractKubernetesFields("===== apps/StatefulSet loki/loki-chunks-cache ======")
	if group != "apps" {
		t.Errorf("Expected group 'apps', got %s", group)
	}
	if kind != "StatefulSet" {
		t.Errorf("Expected kind 'StatefulSet', got %s", kind)
	}
	if namespace != "loki" {
		t.Errorf("Expected namespace 'loki', got %s", namespace)
	}
	if name != "loki-chunks-cache" {
		t.Errorf("Expected name 'loki-chunks-cache', got %s", name)
	}

	group, kind, namespace, name = extractKubernetesFields("===== /ServiceAccount loki/loki-canary ======")
	if group != "" {
		t.Errorf("Expected group '', got %s", group)
	}
	if kind != "ServiceAccount" {
		t.Errorf("Expected kind 'ServiceAccount', got %s", kind)
	}
	if namespace != "loki" {
		t.Errorf("Expected namespace 'loki', got %s", namespace)
	}
	if name != "loki-canary" {
		t.Errorf("Expected name 'loki-canary', got %s", name)
	}

	group, kind, namespace, name = extractKubernetesFields("===== /Service loki/loki-results-cache ======")
	if group != "" {
		t.Errorf("Expected group '', got %s", group)
	}
	if kind != "Service" {
		t.Errorf("Expected kind 'Service', got %s", kind)
	}
	if namespace != "loki" {
		t.Errorf("Expected namespace 'loki', got %s", namespace)
	}
	if name != "loki-results-cache" {
		t.Errorf("Expected name 'loki-results-cache', got %s", name)
	}

	group, kind, namespace, name = extractKubernetesFields("===== rbac.authorization.k8s.io/ClusterRoleBinding /loki-clusterrolebinding ======")
	if group != "rbac.authorization.k8s.io" {
		t.Errorf("Expected group 'rbac.authorization.k8s.io', got %s", group)
	}
	if kind != "ClusterRoleBinding" {
		t.Errorf("Expected kind 'ClusterRoleBinding', got %s", kind)
	}
	if namespace != "" {
		t.Errorf("Expected namespace '', got %s", namespace)
	}
	if name != "loki-clusterrolebinding" {
		t.Errorf("Expected name 'loki-clusterrolebinding', got %s", name)
	}

	group, kind, namespace, name = extractKubernetesFields("===== rbac.authorization.k8s.io/ClusterRole /loki-clusterrole ======")
	if group != "rbac.authorization.k8s.io" {
		t.Errorf("Expected group 'rbac.authorization.k8s.io', got %s", group)
	}
	if kind != "ClusterRole" {
		t.Errorf("Expected kind 'ClusterRole', got %s", kind)
	}
	if namespace != "" {
		t.Errorf("Expected namespace '', got %s", namespace)
	}
	if name != "loki-clusterrole" {
		t.Errorf("Expected name 'loki-clusterrole', got %s", name)
	}
}

func TestDiffApplicationExitCodeHandling(t *testing.T) {
	originalExecArgoCdCli := execArgoCdCli
	defer func() { execArgoCdCli = originalExecArgoCdCli }()

	t.Run("exit 1 with stdout diff is treated as changes", func(t *testing.T) {
		diffOutput := []byte(lokiClusterRoleDiff)
		execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
			return diffOutput, makeExitError(t, nil)
		}
		appResList, err := diffApplication(context.Background(), "argo-diff", "argocd", "HEAD", nil, nil)
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if len(appResList) != 1 {
			t.Fatalf("expected 1 changed resource, got %d", len(appResList))
		}
		if appResList[0].Kind != "ClusterRoleBinding" {
			t.Errorf("expected kind ClusterRoleBinding, got %s", appResList[0].Kind)
		}
	})

	t.Run("exit 1 with empty stdout and stderr is treated as a render failure", func(t *testing.T) {
		execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
			return nil, makeExitError(t, []byte("FATA[0000] failed to generate manifest"))
		}
		appResList, err := diffApplication(context.Background(), "argo-diff", "argocd", "HEAD", nil, nil)
		if err == nil {
			t.Fatal("expected an error for exit 1 with empty stdout, got nil")
		}
		if appResList != nil {
			t.Errorf("expected nil appResList on error, got %v", appResList)
		}
	})
}

// TestExecArgoCdCliConcurrentArgvIsolation exercises the real argv construction in
// execArgoCdCli (unlike every other test in this package, which replaces execArgoCdCli
// wholesale and so can never see this bug). It reproduces commonCliArgv with spare
// capacity, the same shape init() produces when several optional flags are set, and calls
// execArgoCdCli concurrently. A plain append(commonCliArgv, args...) writes each call's args
// into that shared spare capacity, so concurrent callers observe each other's argv. Run with
// -race to catch the underlying data race directly.
func TestExecArgoCdCliConcurrentArgvIsolation(t *testing.T) {
	originalCommonCliArgv := commonCliArgv
	defer func() { commonCliArgv = originalCommonCliArgv }()
	commonCliArgv = append(make([]string, 0, 16),
		"--server", "argocd.example.com",
		"--auth-token", "tok",
		"--insecure", "--plaintext", "--grpc-web",
		"--grpc-web-root-path", "/argocd")
	if cap(commonCliArgv) <= len(commonCliArgv) {
		t.Fatalf("test setup invalid: need spare capacity in commonCliArgv, got len=%d cap=%d", len(commonCliArgv), cap(commonCliArgv))
	}

	t.Setenv("ARGOCD_CLI_CMD_NAME", writeArgvEchoScript(t))

	const workers = 16
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			want := []string{"app", "diff", fmt.Sprintf("pool-app-%d", i)}
			out, err := execArgoCdCli(context.Background(), want)
			if err != nil {
				errs[i] = fmt.Errorf("worker %d: %w", i, err)
				return
			}
			gotArgv := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
			got := gotArgv[len(gotArgv)-len(want):]
			if !slices.Equal(got, want) {
				errs[i] = fmt.Errorf("worker %d: argv corrupted: wanted %v got %v (full argv %v)", i, want, got, gotArgv)
			}
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

// writeArgvEchoScript writes a fake argocd CLI that prints each argv element on its own line,
// so tests can assert on exactly what execArgoCdCli passed to the real exec.Cmd.
func writeArgvEchoScript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-argocd.sh")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("failed to write fake argocd script: %v", err)
	}
	return path
}

func TestDiffApplicationAppNamespaceArg(t *testing.T) {
	t.Run("--app-namespace passed for default argocd namespace", func(t *testing.T) {
		orig := execArgoCdCli
		defer func() { execArgoCdCli = orig }()
		var captured []string
		execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
			captured = args
			return nil, nil
		}
		_, _ = diffApplication(context.Background(), "my-app", "argocd", "abc123", nil, nil)
		nsIdx := slices.Index(captured, "--app-namespace")
		if nsIdx == -1 {
			t.Fatalf("expected --app-namespace in args %v", captured)
		}
		if captured[nsIdx+1] != "argocd" {
			t.Errorf("expected --app-namespace value 'argocd', got %q", captured[nsIdx+1])
		}
	})

	t.Run("--app-namespace passed for non-default namespace", func(t *testing.T) {
		orig := execArgoCdCli
		defer func() { execArgoCdCli = orig }()
		var captured []string
		execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
			captured = args
			return nil, nil
		}
		_, _ = diffApplication(context.Background(), "my-app", "non-default-namespace", "abc123", nil, nil)
		nsIdx := slices.Index(captured, "--app-namespace")
		if nsIdx == -1 {
			t.Fatalf("expected --app-namespace in args %v", captured)
		}
		if captured[nsIdx+1] != "non-default-namespace" {
			t.Errorf("expected --app-namespace value 'non-default-namespace', got %q", captured[nsIdx+1])
		}
	})

	t.Run("--app-namespace passed in multi-source path", func(t *testing.T) {
		orig := execArgoCdCli
		defer func() { execArgoCdCli = orig }()
		var captured []string
		execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
			captured = args
			return nil, nil
		}
		_, _ = diffApplication(context.Background(), "my-app", "non-default-namespace", "", []string{"abc123"}, []int{1})
		nsIdx := slices.Index(captured, "--app-namespace")
		if nsIdx == -1 {
			t.Fatalf("expected --app-namespace in multi-source args %v", captured)
		}
		if captured[nsIdx+1] != "non-default-namespace" {
			t.Errorf("expected --app-namespace value 'non-default-namespace', got %q", captured[nsIdx+1])
		}
	})
}

// mockExecArgoCdCliWithClientVersion returns an execArgoCdCli stub that
// answers "version --client" with clientVersion and otherwise records the
// call's args into *captured (last call wins) and returns empty output.
func mockExecArgoCdCliWithClientVersion(clientVersion string, captured *[]string) func(ctx context.Context, args []string) ([]byte, error) {
	return func(ctx context.Context, args []string) ([]byte, error) {
		if slices.Equal(args, []string{"version", "--client"}) {
			return []byte(fmt.Sprintf("argocd: %s\n", clientVersion)), nil
		}
		*captured = args
		return []byte(""), nil
	}
}

// resetSupportsManifestsAppNamespaceCache clears the process-wide cache
// populated by supportsManifestsAppNamespace(), and restores it afterward so
// other tests aren't affected by whichever client version this test fed it.
func resetSupportsManifestsAppNamespaceCache(t *testing.T) {
	t.Helper()
	orig := cachedSupportsManifestsAppNamespace
	cachedSupportsManifestsAppNamespace = nil
	t.Cleanup(func() { cachedSupportsManifestsAppNamespace = orig })
}

func TestGetApplicationManifestsAppNamespaceArg(t *testing.T) {
	t.Run("--app-namespace passed for default argocd namespace on a supporting client", func(t *testing.T) {
		resetSupportsManifestsAppNamespaceCache(t)
		orig := execArgoCdCli
		defer func() { execArgoCdCli = orig }()
		var captured []string
		execArgoCdCli = mockExecArgoCdCliWithClientVersion("v3.5.2", &captured)
		_, _ = getApplicationManifests(context.Background(), "my-app", "argocd", "abc123")
		nsIdx := slices.Index(captured, "--app-namespace")
		if nsIdx == -1 {
			t.Fatalf("expected --app-namespace in args %v", captured)
		}
		if captured[nsIdx+1] != "argocd" {
			t.Errorf("expected --app-namespace value 'argocd', got %q", captured[nsIdx+1])
		}
	})

	t.Run("--app-namespace passed for non-default namespace on a supporting client", func(t *testing.T) {
		resetSupportsManifestsAppNamespaceCache(t)
		orig := execArgoCdCli
		defer func() { execArgoCdCli = orig }()
		var captured []string
		execArgoCdCli = mockExecArgoCdCliWithClientVersion("v3.5.2", &captured)
		_, _ = getApplicationManifests(context.Background(), "my-app", "non-default-namespace", "abc123")
		nsIdx := slices.Index(captured, "--app-namespace")
		if nsIdx == -1 {
			t.Fatalf("expected --app-namespace in args %v", captured)
		}
		if captured[nsIdx+1] != "non-default-namespace" {
			t.Errorf("expected --app-namespace value 'non-default-namespace', got %q", captured[nsIdx+1])
		}
	})

	t.Run("--app-namespace omitted for a client older than 3.5.0", func(t *testing.T) {
		resetSupportsManifestsAppNamespaceCache(t)
		orig := execArgoCdCli
		defer func() { execArgoCdCli = orig }()
		var captured []string
		execArgoCdCli = mockExecArgoCdCliWithClientVersion("v3.4.9", &captured)
		_, _ = getApplicationManifests(context.Background(), "my-app", "non-default-namespace", "abc123")
		if slices.Contains(captured, "--app-namespace") {
			t.Errorf("expected --app-namespace to be omitted for an old client, got args %v", captured)
		}
	})

	t.Run("--app-namespace omitted when the client version can't be determined", func(t *testing.T) {
		resetSupportsManifestsAppNamespaceCache(t)
		orig := execArgoCdCli
		defer func() { execArgoCdCli = orig }()
		var captured []string
		execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
			if slices.Equal(args, []string{"version", "--client"}) {
				return nil, fmt.Errorf("exec: \"argocd\": executable file not found in $PATH")
			}
			captured = args
			return []byte(""), nil
		}
		_, _ = getApplicationManifests(context.Background(), "my-app", "non-default-namespace", "abc123")
		if slices.Contains(captured, "--app-namespace") {
			t.Errorf("expected --app-namespace to be omitted when client version lookup fails, got args %v", captured)
		}
	})

	t.Run("a failed lookup is retried on the next call rather than cached", func(t *testing.T) {
		resetSupportsManifestsAppNamespaceCache(t)
		orig := execArgoCdCli
		defer func() { execArgoCdCli = orig }()
		var versionCalls int
		var captured []string
		execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
			if slices.Equal(args, []string{"version", "--client"}) {
				versionCalls++
				if versionCalls == 1 {
					return nil, fmt.Errorf("exec: \"argocd\": executable file not found in $PATH")
				}
				return []byte("argocd: v3.5.2\n"), nil
			}
			captured = args
			return []byte(""), nil
		}
		_, _ = getApplicationManifests(context.Background(), "my-app", "argocd", "abc123")
		if slices.Contains(captured, "--app-namespace") {
			t.Fatalf("expected --app-namespace to be omitted on the first (failed lookup) call, got args %v", captured)
		}
		_, _ = getApplicationManifests(context.Background(), "my-app", "argocd", "def456")
		if versionCalls != 2 {
			t.Fatalf("expected the version lookup to be retried after a failure, got %d calls", versionCalls)
		}
		if !slices.Contains(captured, "--app-namespace") {
			t.Errorf("expected --app-namespace to be applied once the retried lookup succeeds, got args %v", captured)
		}
	})

	t.Run("client version is only looked up once per process", func(t *testing.T) {
		resetSupportsManifestsAppNamespaceCache(t)
		orig := execArgoCdCli
		defer func() { execArgoCdCli = orig }()
		var versionCalls int
		var captured []string
		execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
			if slices.Equal(args, []string{"version", "--client"}) {
				versionCalls++
				return []byte("argocd: v3.5.2\n"), nil
			}
			captured = args
			return []byte(""), nil
		}
		_, _ = getApplicationManifests(context.Background(), "my-app", "argocd", "abc123")
		_, _ = getApplicationManifests(context.Background(), "my-app", "argocd", "def456")
		if versionCalls != 1 {
			t.Errorf("expected exactly 1 client version lookup across 2 calls, got %d", versionCalls)
		}
		if !slices.Contains(captured, "--app-namespace") {
			t.Errorf("expected --app-namespace to still be applied on the second call, got args %v", captured)
		}
	})

	// addNotice is swapped here (rather than reading config.Notices()) so
	// each subtest captures only the notice its own call raises. config's
	// list is process-wide and resetNotices() is unexported, so reading
	// through config.Notices() would also pass on notices any other test -
	// in this file or run concurrently - happened to have already raised.
	t.Run("an old client raises a comment notice naming its version", func(t *testing.T) {
		resetSupportsManifestsAppNamespaceCache(t)
		origExec := execArgoCdCli
		defer func() { execArgoCdCli = origExec }()
		origNotice := addNotice
		defer func() { addNotice = origNotice }()
		var captured []string
		var notices []string
		execArgoCdCli = mockExecArgoCdCliWithClientVersion("v3.4.9", &captured)
		addNotice = func(s string) { notices = append(notices, s) }
		_, _ = getApplicationManifests(context.Background(), "my-app", "non-default-namespace", "abc123")
		found := false
		for _, n := range notices {
			if strings.Contains(n, "3.4.9") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected a notice naming client version 3.4.9, got %v", notices)
		}
	})

	t.Run("a failed client version lookup raises a comment notice", func(t *testing.T) {
		resetSupportsManifestsAppNamespaceCache(t)
		origExec := execArgoCdCli
		defer func() { execArgoCdCli = origExec }()
		origNotice := addNotice
		defer func() { addNotice = origNotice }()
		var notices []string
		execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
			if slices.Equal(args, []string{"version", "--client"}) {
				return nil, fmt.Errorf("exec: \"argocd\": executable file not found in $PATH")
			}
			return []byte(""), nil
		}
		addNotice = func(s string) { notices = append(notices, s) }
		_, _ = getApplicationManifests(context.Background(), "my-app", "non-default-namespace", "abc123")
		found := false
		for _, n := range notices {
			if strings.Contains(n, "could not determine") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected a notice saying the CLI version could not be determined, got %v", notices)
		}
	})
}

func TestAppManifestHelper(t *testing.T) {
	output, filepath, err := readFileToByteArray(appManifestsOutput1)
	if err != nil {
		t.Errorf("Failed to read %s: %v", filepath, err)
	}
	manifests, err := appManifestHelper(output)
	if err != nil {
		t.Errorf("appManifestHelper() failed on contents of %s: %v", filepath, err)
	}
	if len(manifests) != 1 {
		t.Errorf("appManifestHelper() - expected 1 manifest, got %d", len(manifests))
	}

	output, filepath, err = readFileToByteArray(appManifestsOutputArgoApps)
	if err != nil {
		t.Errorf("Failed to read %s: %v", filepath, err)
	}
	manifests, err = appManifestHelper(output)
	if err != nil {
		t.Errorf("appManifestHelper() failed on contents of %s: %v", filepath, err)
	}
	if len(manifests) != 4 {
		t.Errorf("appManifestHelper() - expected 4 manifests, got %d", len(manifests))
	}
}

// setAppDiffTestConfig sets appDiffOpts and appDiffServerSideDiff for one
// test, restoring both afterward.
func setAppDiffTestConfig(t *testing.T, opts []string, serverSideDiff string) {
	t.Helper()
	origOpts, origSSD := appDiffOpts, appDiffServerSideDiff
	appDiffOpts, appDiffServerSideDiff = opts, serverSideDiff
	t.Cleanup(func() { appDiffOpts, appDiffServerSideDiff = origOpts, origSSD })
}

// captureDiffArgs runs diffApplication() against a mocked CLI and returns the argv it passed.
func captureDiffArgs(t *testing.T, revision string, revisions []string, srcPos []int) []string {
	t.Helper()
	orig := execArgoCdCli
	t.Cleanup(func() { execArgoCdCli = orig })
	var captured []string
	execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
		captured = args
		return nil, nil
	}
	_, _ = diffApplication(context.Background(), "my-app", "argocd", revision, revisions, srcPos)
	return captured
}

func TestParseAppDiffOpts(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		for _, env := range []string{"", "   "} {
			opts, err := parseAppDiffOpts(env)
			if err != nil || len(opts) != 0 {
				t.Errorf("parseAppDiffOpts(%q) = %v, %v; want no opts, no error", env, opts, err)
			}
		}
	})

	t.Run("allowed flags pass through", func(t *testing.T) {
		opts, err := parseAppDiffOpts("--server-side-diff-concurrency=1 --server-side-diff-max-batch-kb 100 --refresh")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"--server-side-diff-concurrency=1", "--server-side-diff-max-batch-kb", "100", "--refresh"}
		if !slices.Equal(opts, want) {
			t.Errorf("got %q, want %q", opts, want)
		}
	})

	t.Run("quoted value with a space stays one argument", func(t *testing.T) {
		opts, err := parseAppDiffOpts(`--some-flag "a b" --other='c d'`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"--some-flag", "a b", "--other=c d"}
		if !slices.Equal(opts, want) {
			t.Errorf("got %q, want %q", opts, want)
		}
	})

	t.Run("unbalanced quote is an error", func(t *testing.T) {
		if _, err := parseAppDiffOpts(`--some-flag "a b`); err == nil {
			t.Error("expected an error for an unbalanced quote")
		}
	})

	t.Run("rejected flags", func(t *testing.T) {
		var cases []string
		for name := range rejectedAppDiffFlags {
			cases = append(cases, "--"+name, "--"+name+"=v", "--refresh --"+name+" v")
		}
		cases = append(cases, "-N", "-Nfoo", "-N=foo", "-N foo")
		cases = append(cases, "-H", "-Hfoo", "-H=foo", "-H 'Authorization: Bearer x'")
		for _, env := range cases {
			opts, err := parseAppDiffOpts(env)
			if err == nil {
				t.Errorf("parseAppDiffOpts(%q) = %q; want an error", env, opts)
				continue
			}
			if !strings.Contains(err.Error(), "not allowed") {
				t.Errorf("parseAppDiffOpts(%q) error %q does not say the flag is not allowed", env, err)
			}
		}
	})

	t.Run("global flags argo-diff sets are rejected", func(t *testing.T) {
		// listed explicitly, so dropping one from rejectedAppDiffFlags fails here
		for _, name := range []string{"server", "auth-token", "insecure", "plaintext", "grpc-web", "grpc-web-root-path", "header"} {
			if _, ok := rejectedAppDiffFlags[name]; !ok {
				t.Errorf("--%s is missing from rejectedAppDiffFlags", name)
			}
		}
	})

	t.Run("positional arguments are rejected", func(t *testing.T) {
		for _, env := range []string{
			"server-side-diff-concurrency=1",
			"--",
			"--server-side-diff-concurrency=1 --",
			"-- --refresh",
			"-",
			"--server-side-diff-concurrency=1 stray",
			"-xvalue stray",
			"--some-flag a b",
		} {
			opts, err := parseAppDiffOpts(env)
			if err == nil {
				t.Errorf("parseAppDiffOpts(%q) = %q; want an error", env, opts)
			}
		}
	})

	t.Run("values after flags that take them pass", func(t *testing.T) {
		for _, env := range []string{
			"--server-side-diff-max-batch-kb 100",
			"--a=1 --b 2 --c",
			"-x val",
			"--some-flag -",
		} {
			if _, err := parseAppDiffOpts(env); err != nil {
				t.Errorf("parseAppDiffOpts(%q) unexpected error: %v", env, err)
			}
		}
	})

	t.Run("errors do not echo the value", func(t *testing.T) {
		const secret = "s3cr3t-token"
		for _, env := range []string{
			`--some-flag "` + secret,
			"--some-flag=1 " + secret,
			"--auth-token=" + secret,
			"-H" + secret,
		} {
			_, err := parseAppDiffOpts(env)
			if err == nil {
				t.Errorf("parseAppDiffOpts(%q): want an error", env)
				continue
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("parseAppDiffOpts(%q) error %q leaks the value", env, err)
			}
		}
	})

	t.Run("error names the flag", func(t *testing.T) {
		_, err := parseAppDiffOpts("--server-side-diff-concurrency=1 --revision=abc")
		if err == nil || !strings.Contains(err.Error(), "--revision") {
			t.Errorf("expected an error naming --revision, got %v", err)
		}
		_, err = parseAppDiffOpts("-Nfoo")
		if err == nil || !strings.Contains(err.Error(), "-N") {
			t.Errorf("expected an error naming -N, got %v", err)
		}
	})
}

func TestDiffApplicationAppDiffOpts(t *testing.T) {
	t.Run("opts unset leaves argv unchanged", func(t *testing.T) {
		setAppDiffTestConfig(t, nil, "")
		got := captureDiffArgs(t, "abc123", nil, nil)
		want := []string{"app", "diff", "my-app", "--app-namespace", "argocd", "--revision", "abc123"}
		if !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("opts appended last", func(t *testing.T) {
		setAppDiffTestConfig(t, []string{"--server-side-diff-concurrency=1"}, "")
		got := captureDiffArgs(t, "abc123", nil, nil)
		want := []string{"app", "diff", "my-app", "--app-namespace", "argocd", "--revision", "abc123", "--server-side-diff-concurrency=1"}
		if !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("opts appended after --server-side-diff", func(t *testing.T) {
		setAppDiffTestConfig(t, []string{"--server-side-diff-concurrency=1"}, "true")
		got := captureDiffArgs(t, "abc123", nil, nil)
		want := []string{"app", "diff", "my-app", "--app-namespace", "argocd", "--revision", "abc123", "--server-side-diff=true", "--server-side-diff-concurrency=1"}
		if !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("opts appended last in multi-revision path", func(t *testing.T) {
		setAppDiffTestConfig(t, []string{"--server-side-diff-concurrency=1"}, "true")
		got := captureDiffArgs(t, "", []string{"abc123", "1.2.3"}, []int{1, 2})
		want := []string{"app", "diff", "my-app", "--app-namespace", "argocd",
			"--revisions", "abc123", "--revisions", "1.2.3",
			"--source-positions", "1", "--source-positions", "2",
			"--server-side-diff=true", "--server-side-diff-concurrency=1"}
		if !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("app manifests does not get opts", func(t *testing.T) {
		resetSupportsManifestsAppNamespaceCache(t)
		setAppDiffTestConfig(t, []string{"--server-side-diff-concurrency=1"}, "true")
		orig := execArgoCdCli
		defer func() { execArgoCdCli = orig }()
		var captured []string
		execArgoCdCli = mockExecArgoCdCliWithClientVersion("v3.5.2", &captured)
		_, _ = getApplicationManifests(context.Background(), "my-app", "argocd", "abc123")
		if slices.Contains(captured, "--server-side-diff-concurrency=1") {
			t.Errorf("app manifests argv %q must not contain ARGOCD_APP_DIFF_OPTS", captured)
		}
	})
}

func TestRedactValue(t *testing.T) {
	for in, want := range map[string]string{
		"ABC_SOMETHING_XYZ":              "AB[REDACTED]Z",
		"ABC_SOMETHING_XYZ\n":            "AB[REDACTED]Z",
		"123456789012":                   "12[REDACTED]2",
		"12345678901":                    "[REDACTED]", // too short to show any of it
		"abc":                            "[REDACTED]",
		"":                               "[REDACTED]",
		"\u00e9\u00e8-multi-byte-\u00ea": "\u00e9\u00e8[REDACTED]\u00ea",
	} {
		if got := redactValue(in); got != want {
			t.Errorf("redactValue(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLogTraceCommandEnvRedacts(t *testing.T) {
	origLogger, origLevel := log.Logger, zerolog.GlobalLevel()
	t.Cleanup(func() { log.Logger = origLogger; zerolog.SetGlobalLevel(origLevel) })
	var buf strings.Builder
	log.Logger = zerolog.New(&buf).Level(zerolog.TraceLevel)
	zerolog.SetGlobalLevel(zerolog.TraceLevel)

	const secret = "s3cr3t-token"
	cmd := exec.Command("true")
	cmd.Env = []string{
		"ARGOCD_AUTH_TOKEN=" + secret,
		"GITHUB_TOKEN=" + secret,
		"ARGOCD_OPTS=--header 'Authorization: Bearer " + secret + "'",
		"ARGOCD_APP_DIFF_OPTS=--x=" + secret,
		"GITHUB_PERSONAL_ACCESS_TOKEN=" + secret,
		// multi-line value: no line of it may be logged
		"GITHUB_APP_PRIVATE_KEY=-----BEGIN FAKE KEY-----\n" + secret + "\nabc=" + secret + "\n-----END FAKE KEY-----\n",
		"GITHUB_WEBHOOK_SECRET=" + secret,
		"GITLAB_TOKEN=" + secret,
		"ARGOCD_OPTS_EXTRA=visible",
		"KUBECTL_EXTERNAL_DIFF=diff -u",
	}
	logTraceCommandEnv(cmd)

	out := buf.String()
	if strings.Contains(out, secret) || strings.Contains(out, "FAKE KEY") {
		t.Errorf("trace log leaks a redacted value:\n%s", out)
	}
	for _, want := range []string{"ARGOCD_AUTH_TOKEN=s3[REDACTED]n", "GITHUB_TOKEN=s3[REDACTED]n", "ARGOCD_OPTS=--[REDACTED]'", "ARGOCD_APP_DIFF_OPTS=--[REDACTED]n", "GITHUB_PERSONAL_ACCESS_TOKEN=s3[REDACTED]n", "GITHUB_APP_PRIVATE_KEY=--[REDACTED]-", "GITHUB_WEBHOOK_SECRET=s3[REDACTED]n", "GITLAB_TOKEN=s3[REDACTED]n", "ARGOCD_OPTS_EXTRA=visible", "KUBECTL_EXTERNAL_DIFF=diff -u"} {
		if !strings.Contains(out, want) {
			t.Errorf("trace log missing %q:\n%s", want, out)
		}
	}
}
