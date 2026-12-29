package argocd

/*
 * Simple wrapper around argocd cli
 */

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"
	"sigs.k8s.io/yaml"

	"github.com/vince-riv/argo-diff/internal/config"
	"github.com/vince-riv/argo-diff/internal/shellquote"
)

// appNamespaceManifestsMinVersion is the minimum argocd CLI client version
// that accepts --app-namespace on `argocd app manifests`. `argocd app diff`
// has accepted it since v2.5.0 (below minVersion), so only `app manifests`
// needs gating.
const appNamespaceManifestsMinVersion = "3.5.0"

var (
	httpBearerToken       string
	commonCliArgv         []string
	envArgoCdOpts         string
	appDiffServerSideDiff string
	// appDiffOpts are extra args from ARGOCD_APP_DIFF_OPTS, appended to every
	// `argocd app diff` call; appDiffOptsErr is its parse/validation error,
	// surfaced at startup by ValidateConfig().
	appDiffOpts    []string
	appDiffOptsErr error
)

// rejectedAppDiffFlags are `argocd app diff` flags that ARGOCD_APP_DIFF_OPTS
// may not set, keyed by long name, with the reason they break argo-diff.
var rejectedAppDiffFlags = map[string]string{
	"revision":             "argo-diff sets it itself",
	"revisions":            "argo-diff sets it itself",
	"source-positions":     "argo-diff sets it itself",
	"source-names":         "argo-diff sets it itself",
	"app-namespace":        "argo-diff sets it itself",
	"server-side-diff":     "argo-diff sets it itself; use ARGOCD_APP_DIFF_SERVER_SIDE_DIFF",
	"exit-code":            "it changes the exit-code contract argo-diff relies on",
	"diff-exit-code":       "it changes the exit-code contract argo-diff relies on",
	"local":                "it diffs against something other than the PR revision",
	"local-repo-root":      "it diffs against something other than the PR revision",
	"server-side-generate": "it diffs against something other than the PR revision",
	"local-include":        "it diffs against something other than the PR revision",
	// global flags: execArgoCdCli puts commonCliArgv first, so a later value
	// would send `app diff` somewhere other than `app list`/`app manifests`.
	// User opts are also logged (execArgoCdCli) and put into error text
	// (diffApplication), which must never carry credentials.
	"server":             "it is a global flag argo-diff sets itself; use ARGOCD_SERVER_ADDR",
	"auth-token":         "it is a global flag argo-diff sets itself, and argo-diff logs these opts; use ARGOCD_AUTH_TOKEN",
	"insecure":           "it is a global flag argo-diff sets itself; use ARGOCD_SERVER_INSECURE",
	"plaintext":          "it is a global flag argo-diff sets itself; use ARGOCD_SERVER_PLAINTEXT",
	"grpc-web":           "it is a global flag argo-diff sets itself; use ARGOCD_GRPC_WEB",
	"grpc-web-root-path": "it is a global flag argo-diff sets itself; use ARGOCD_GRPC_WEB_ROOT_PATH",
	"header":             "it can carry credentials, and argo-diff logs these opts; use ARGOCD_OPTS",
}

// rejectedAppDiffShorthands maps the shorthand of a rejected flag to its long name.
var rejectedAppDiffShorthands = map[byte]string{
	'N': "app-namespace",
	'H': "header",
}

// parseAppDiffOpts splits ARGOCD_APP_DIFF_OPTS the way a shell would and
// rejects flags that would break argo-diff. Other flags pass through
// unchecked: the argocd CLI validates its own flags.
//
// It also rejects anything the CLI would take as a positional argument:
// `argocd app diff` takes exactly one (the app name, which argo-diff sets),
// so a stray word would fail every diff. A non-flag token is allowed only
// right after a flag that could take it as its value (`--flag`, not
// `--flag=value`; `-X`, not `-Xvalue`). A stray word after a boolean flag
// still gets through, since that needs the CLI's flag types.
//
// Errors never quote the env value or its tokens: a value may hold a secret.
func parseAppDiffOpts(env string) ([]string, error) {
	opts, err := shellquote.Split(env)
	if err != nil {
		return nil, fmt.Errorf("ARGOCD_APP_DIFF_OPTS: cannot parse: %w", err)
	}
	prevTakesValue := false
	for i, opt := range opts {
		var name, form string
		takesValue := false
		switch {
		case opt == "--":
			return nil, fmt.Errorf("ARGOCD_APP_DIFF_OPTS: a bare -- is not allowed: the CLI would take what follows as positional arguments")
		case strings.HasPrefix(opt, "--"):
			var hasValue bool
			name, _, hasValue = strings.Cut(opt[2:], "=")
			form = "--" + name
			takesValue = !hasValue
		case len(opt) > 1 && opt[0] == '-':
			// shorthand: -N, -Nvalue or -N=value
			name = rejectedAppDiffShorthands[opt[1]]
			form = opt[:2]
			takesValue = len(opt) == 2
		default:
			if !prevTakesValue {
				return nil, fmt.Errorf("ARGOCD_APP_DIFF_OPTS: argument %d is not a flag and does not follow a flag that takes a value; argocd app diff would take it as a positional argument (write flags as --flag=value)", i+1)
			}
		}
		if reason, ok := rejectedAppDiffFlags[name]; ok {
			return nil, fmt.Errorf("ARGOCD_APP_DIFF_OPTS: flag %s is not allowed: %s", form, reason)
		}
		prevTakesValue = takesValue
	}
	return opts, nil
}

// ValidateConfig returns the first invalid setting this package read from
// the environment at startup, or nil.
func ValidateConfig() error {
	return appDiffOptsErr
}

func init() {
	serverAddr := os.Getenv("ARGOCD_SERVER_ADDR")
	httpBearerToken = os.Getenv("ARGOCD_AUTH_TOKEN")
	envArgoCdOpts = os.Getenv("ARGOCD_OPTS")
	insecure := strings.ToLower(os.Getenv("ARGOCD_SERVER_INSECURE")) == "true"
	plaintext := strings.ToLower(os.Getenv("ARGOCD_SERVER_PLAINTEXT")) == "true"
	grpcWeb := strings.ToLower(os.Getenv("ARGOCD_GRPC_WEB")) == "true"
	grpcWebRoot := os.Getenv("ARGOCD_GRPC_WEB_ROOT_PATH")
	if serverAddr == "" || httpBearerToken == "" {
		log.Warn().Msg("Initialized with incomplete ArgoCD server config")
	}
	commonCliArgv = append(commonCliArgv, "--server", serverAddr)
	commonCliArgv = append(commonCliArgv, "--auth-token", httpBearerToken)
	if insecure {
		commonCliArgv = append(commonCliArgv, "--insecure")
	}
	if plaintext {
		commonCliArgv = append(commonCliArgv, "--plaintext")
	}
	if grpcWeb {
		commonCliArgv = append(commonCliArgv, "--grpc-web")
	}
	if grpcWebRoot != "" {
		commonCliArgv = append(commonCliArgv, "--grpc-web-root-path", grpcWebRoot)
	}
	// check to see if we need to enable/disable server-side diff for app diff commands
	envAppDiffServerSide := strings.ToLower(os.Getenv("ARGOCD_APP_DIFF_SERVER_SIDE_DIFF"))
	if envAppDiffServerSide == "true" || envAppDiffServerSide == "false" {
		appDiffServerSideDiff = envAppDiffServerSide
	} else if envAppDiffServerSide != "" {
		log.Warn().Msgf("Invalid value for ARGOCD_APP_DIFF_SERVER_SIDE_DIFF: %s; must be 'true' or 'false'", envAppDiffServerSide)
	}
	appDiffOpts, appDiffOptsErr = parseAppDiffOpts(os.Getenv("ARGOCD_APP_DIFF_OPTS"))
}

func argocdCmdFromEnv() string {
	cmdName := os.Getenv("ARGOCD_CLI_CMD_NAME")
	if cmdName != "" {
		return cmdName
	}
	return "argocd"
}

// redactedEnvVars are env vars logTraceCommandEnv never prints the full value of.
// The child inherits argo-diff's whole environment, so every credential argo-diff reads belongs here.
// ARGOCD_OPTS and ARGOCD_APP_DIFF_OPTS can carry credentials (eg: --header).
var redactedEnvVars = []string{
	"ARGOCD_AUTH_TOKEN",
	"ARGOCD_OPTS",
	"ARGOCD_APP_DIFF_OPTS",
	"GITHUB_TOKEN",
	"GITHUB_PERSONAL_ACCESS_TOKEN",
	"GITHUB_APP_PRIVATE_KEY",
	"GITHUB_WEBHOOK_SECRET",
	"GITLAB_TOKEN",
}

// minPartialRedactLen is the shortest value redactValue shows any characters of.
const minPartialRedactLen = 12

// redactValue keeps the first 2 and last 1 characters of a secret, so an operator can tell which
// value is in use: "ABC_SOMETHING_XYZ" becomes "AB[REDACTED]Z". A shorter value is redacted whole,
// since three characters would be too much of it. Surrounding whitespace (eg: the newline that ends a
// PEM key) is ignored.
func redactValue(value string) string {
	r := []rune(strings.TrimSpace(value))
	if len(r) < minPartialRedactLen {
		return "[REDACTED]"
	}
	return string(r[:2]) + "[REDACTED]" + string(r[len(r)-1:])
}

// function that uses log.Trace to log all environment variables for debugging, with redactedEnvVars' values redacted
func logTraceCommandEnv(cmd *exec.Cmd) {
	for _, envVar := range cmd.Env {
		name, value, _ := strings.Cut(envVar, "=")
		if slices.Contains(redactedEnvVars, name) {
			log.Trace().Msgf("%s=%s", name, redactValue(value))
		} else {
			log.Trace().Msg(envVar)
		}
	}
}

// Wrapper around argocd cli; returns raw output in []bytes
// Set as variable so it can be mocked in tests
var execArgoCdCli = func(ctx context.Context, args []string) ([]byte, error) {
	argocdCmdName := argocdCmdFromEnv()
	log.Info().Msgf("Executing %s with args %s", argocdCmdName, strings.Join(args, " "))
	// slices.Concat always allocates a fresh backing array; a plain append(commonCliArgv, args...)
	// can write into commonCliArgv's spare capacity and corrupt other concurrent callers' argv.
	argv := slices.Concat(commonCliArgv, args)
	cmd := exec.CommandContext(ctx, argocdCmdName, argv...)
	cmd.Env = append(cmd.Environ(), "KUBECTL_EXTERNAL_DIFF=diff -u")
	if envArgoCdOpts != "" {
		cmd.Env = append(cmd.Env, fmt.Sprintf("ARGOCD_OPTS=%s", envArgoCdOpts))
	}
	logTraceCommandEnv(cmd)
	out, err := cmd.Output()
	if err != nil {
		// log.Error().Err(err).Msgf("Failed to execute: %s ... %s", argocdCmdName, strings.Join(argv, " "))
		return out, err
	}
	return out, nil
}

func listApplications(ctx context.Context) (*ApplicationList, error) {
	var appList []Application
	var apps ApplicationList
	log.Trace().Msg("listApplications() called")
	// argocd app list
	output, err := execArgoCdCli(ctx, []string{"app", "list", "-o", "json"})
	if err != nil {
		log.Error().Err(err).Msg("Application List failed")
		return nil, err
	}
	err = json.Unmarshal(output, &appList)
	if err != nil {
		log.Error().Err(err).Msg("Decoding Application List failed")
		return nil, err
	}
	apps.Items = appList
	return &apps, nil
}

// extractVersionField scans output for a line of the form "<prefix> <value>"
// (as printed by `argocd version`/`argocd version --client`, e.g.
// "argocd: v2.13.1+abcdef") and returns value with any "+build" suffix
// trimmed. ok is false if no such line is found.
func extractVersionField(output []byte, prefix string) (value string, ok bool) {
	lines := bytes.Split(output, []byte("\n"))
	for _, line := range lines {
		trimmed := strings.TrimSpace(string(line))
		if strings.HasPrefix(trimmed, prefix) {
			parts := strings.SplitN(trimmed, " ", 2)
			if len(parts) == 2 {
				value = strings.TrimSpace(parts[1])
				value = strings.Split(value, "+")[0]
				return value, true
			}
		}
	}
	return "", false
}

// ParseArgoCDVersion extracts the client and server version from the output of "argocd version".
// It trims everything after the '+' sign, including the sign itself.
func parseArgoCDVersion(output []byte) (clientVersion, serverVersion string, err error) {
	clientVersion, _ = extractVersionField(output, "argocd:")
	serverVersion, _ = extractVersionField(output, "argocd-server:")
	if clientVersion == "" || serverVersion == "" {
		return "", "", fmt.Errorf("failed to parse client or server version from output")
	}
	return clientVersion, serverVersion, nil
}

func argocdVersion(ctx context.Context) (string, string, error) {
	// argocd version
	output, err := execArgoCdCli(ctx, []string{"version"})
	if err != nil {
		log.Error().Err(err).Msg("argocd version failed")
		return "", "", err
	}
	return parseArgoCDVersion(output)
}

// parseArgoCDClientVersion extracts the client version from the output of
// "argocd version --client", which prints only the client block (no
// "argocd-server:" line).
func parseArgoCDClientVersion(output []byte) (string, error) {
	clientVersion, ok := extractVersionField(output, "argocd:")
	if !ok {
		return "", fmt.Errorf("failed to parse client version from output")
	}
	return clientVersion, nil
}

func argocdClientVersion(ctx context.Context) (string, error) {
	// argocd version --client - inspects only the local CLI binary and makes
	// no network round-trip to the ArgoCD server, unlike argocdVersion()
	// above. This is not a substitute for ConnectivityCheck().
	output, err := execArgoCdCli(ctx, []string{"version", "--client"})
	if err != nil {
		log.Error().Err(err).Msg("argocd version --client failed")
		return "", err
	}
	return parseArgoCDClientVersion(output)
}

var (
	clientVersionMu                     sync.Mutex
	cachedSupportsManifestsAppNamespace *bool
)

// addNotice is a seam over config.AddNotice(), the same pattern execArgoCdCli
// uses over exec.Command: tests swap it to capture only the notices their own
// call raises, rather than reading config's process-wide, never-cleared list.
var addNotice = config.AddNotice

// supportsManifestsAppNamespace reports whether the pinned argocd CLI is new
// enough (>=3.5.0) to accept --app-namespace on `argocd app manifests`. An
// operator can pin an older CLI via ARGOCD_CLI_CMD_NAME; without this check,
// every `argocd app manifests` call would pass a flag the CLI doesn't
// understand.
//
// The result is cached process-wide after the first successful lookup,
// since the pinned CLI's version cannot change during the process lifetime.
// A failed lookup is not cached, so a transient error is retried on the next
// call rather than permanently disabling app-namespace support.
func supportsManifestsAppNamespace(ctx context.Context) bool {
	clientVersionMu.Lock()
	defer clientVersionMu.Unlock()
	if cachedSupportsManifestsAppNamespace != nil {
		return *cachedSupportsManifestsAppNamespace
	}
	v, err := argocdClientVersion(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("failed to determine argocd CLI client version; omitting --app-namespace from `argocd app manifests` (app-of-apps discovery will not find the nested apps of a parent outside the CLI's default namespace)")
		addNotice("argo-diff could not determine the `argocd` CLI version, so app-of-apps children are only enumerated for Applications in ArgoCD's own namespace.")
		return false
	}
	supported := versionAtLeast(v, appNamespaceManifestsMinVersion)
	if !supported {
		addNotice(fmt.Sprintf(
			"The pinned `argocd` CLI (%s) is older than %s, so app-of-apps children are only enumerated for Applications in ArgoCD's own namespace. Point `ARGOCD_CLI_CMD_NAME` at a newer CLI to diff the nested Applications of parents in other namespaces.",
			v, appNamespaceManifestsMinVersion))
	}
	cachedSupportsManifestsAppNamespace = &supported
	return supported
}

/*
func getApplication(ctx context.Context, appName string) (*Application, error) {
	var app Application
	// argocd app get argo-diff --refresh
	output, err := execArgoCdCli(ctx, []string{"app", "get", appName, "--refresh", "-o", "json"})
	if err != nil {
		log.Error().Err(err).Msgf("Get Argo application %s failed", appName)
		return nil, err
	}
	err = json.Unmarshal(output, &app)
	if err != nil {
		log.Error().Err(err).Msg("Decoding Application failed")
		return nil, err
	}
	return &app, nil
}
*/

func appManifestHelper(input []byte) ([]K8sManifest, error) {
	var manifests []K8sManifest
	yamlDocs := strings.Split(string(input), "\n---")
	for _, doc := range yamlDocs {
		if strings.TrimSpace(doc) == "" {
			continue // Skip empty documents
		}
		var manifest K8sManifest
		manifest.YamlSrc = []byte(doc)
		err := yaml.Unmarshal([]byte(doc), &manifest.Unstruct.Object)
		if err != nil {
			return manifests, err
		}
		manifests = append(manifests, manifest)
	}
	return manifests, nil
}

func getApplicationManifests(ctx context.Context, appName, appNamespace, revision string) ([]K8sManifest, error) {
	// argocd app manifests argo-diff --revision HEAD
	args := []string{"app", "manifests", appName, "--revision", revision}
	if supportsManifestsAppNamespace(ctx) {
		args = append(args, "--app-namespace", appNamespace)
	}
	output, err := execArgoCdCli(ctx, args)
	if err != nil {
		log.Error().Err(err).Msgf("Get Argo application manifests for %s failed", appName)
		return nil, err
	}
	manifests, err := appManifestHelper(output)
	if err != nil {
		log.Error().Err(err).Msgf("Decoding yaml output failed for %s at revision %s", appName, revision)
		return manifests, err
	}
	return manifests, nil
}

func diffApplication(ctx context.Context, appName string, appNamespace string, revision string, revisions []string, srcPos []int) ([]AppResource, error) {
	var appResList []AppResource
	log.Trace().Msg("diffApplication() called")
	// argocd app diff argo-diff --revision XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX [--refresh]
	// argocd app diff argo-diff --revisions XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX --source-positions 1 --revisions a.b.c --source-positions 2
	args := []string{"app", "diff", appName, "--app-namespace", appNamespace, "--revision", revision}
	if len(revisions) > 0 {
		args = []string{"app", "diff", appName, "--app-namespace", appNamespace}
		for _, rev := range revisions {
			args = append(args, "--revisions")
			args = append(args, rev)
		}
		for _, pos := range srcPos {
			args = append(args, "--source-positions")
			args = append(args, strconv.Itoa(pos))
		}
	}
	if appDiffServerSideDiff != "" {
		args = append(args, fmt.Sprintf("--server-side-diff=%s", appDiffServerSideDiff))
	}
	// user-supplied opts go last, after every arg argo-diff sets itself
	args = append(args, appDiffOpts...)
	output, err := execArgoCdCli(ctx, args)
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			if exitErr.ExitCode() == 1 && len(output) > 0 {
				log.Trace().Msgf("Application %s revision %s has changes: %s", appName, revision, output)
				for _, diffStr := range diffBytesToStr(output) {
					var appRes AppResource
					hdrStr, diffStr := extractFirstLine(diffStr)
					appRes.DiffStr = diffStr
					appRes.Group, appRes.Kind, appRes.Namespace, appRes.Name = extractKubernetesFields(hdrStr)
					appResList = append(appResList, appRes)
				}
				return appResList, nil
			} else {
				execError := fmt.Errorf("%s: %s: %s", strings.Join(args, " "), err.Error(), exitErr.Stderr)
				log.Error().Err(err).Msgf("Application diff for %s, revision %s, failed", appName, revision)
				return nil, execError
			}
		} else {
			log.Error().Err(err).Msgf("Application diff for %s, revision %s, had an unknown failure", appName, revision)
			execError := fmt.Errorf("%s: %s", strings.Join(args, " "), err.Error())
			return nil, execError
		}
	}
	log.Trace().Msgf("Application %s revision %s has no changes", appName, revision)
	return appResList, nil
}

func diffBytesToStr(input []byte) []string {
	// each resource diff has a header that looks like this:
	// ===== rbac.authorization.k8s.io/ClusterRoleBinding /loki-clusterrolebinding ======
	delimiter := []byte("\n\n=====")
	// Split the byte slice into parts
	parts := bytes.Split(input, delimiter)
	// Rebuild the strings with specific rules for first and last elements
	result := make([]string, len(parts))
	// If there's one element, don't re-construct
	if len(parts) == 1 {
		result[0] = string(parts[0])
	} else {
		for i, part := range parts {
			switch i {
			case 0:
				// First element only has "\n\n" re-appended
				result[i] = string(part) + "\n\n"
			case len(parts) - 1:
				// Last element only has "=====" re-prepended
				result[i] = "=====" + string(part)
			default:
				// Middle elements have "=====" prepended and "\n\n" appended
				result[i] = "=====" + string(part) + "\n\n"
			}
		}
	}
	return result
}

func extractFirstLine(input string) (firstLine string, remaining string) {
	input = strings.TrimLeft(input, "\n")
	// Split the string into lines
	lines := strings.SplitN(input, "\n", 2)
	if len(lines) > 0 {
		firstLine = lines[0]
	}
	if len(lines) > 1 {
		remaining = lines[1]
	}
	return
}

func extractKubernetesFields(input string) (group, kind, namespace, name string) {
	// Remove the "=====" wrapper
	trimmed := strings.TrimSpace(strings.Trim(input, "="))

	// Split the remaining string into parts
	parts := strings.Fields(trimmed)
	if len(parts) == 2 {
		// Extract group/kind and namespace/name
		groupKind := parts[0]
		namespaceName := parts[1]

		// Further split group/kind
		groupKindParts := strings.SplitN(groupKind, "/", 2)
		if len(groupKindParts) == 2 {
			group, kind = groupKindParts[0], groupKindParts[1]
		} else if len(groupKindParts) == 1 {
			kind = groupKindParts[0]
		}

		// Further split namespace/name
		namespaceNameParts := strings.SplitN(namespaceName, "/", 2)
		if len(namespaceNameParts) == 2 {
			namespace, name = namespaceNameParts[0], namespaceNameParts[1]
		} else if len(namespaceNameParts) == 1 {
			name = namespaceNameParts[0]
		}
	}
	return
}
