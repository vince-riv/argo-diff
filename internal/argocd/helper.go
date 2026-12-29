package argocd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"sigs.k8s.io/yaml"

	"github.com/vince-riv/argo-diff/internal/webhook"
)

const argoApplicationApiGroup = "argoproj.io"
const argoApplicationApiKind = "Application"
const minVersion = "2.12.0"

// versionAtLeast reports whether version is greater than or equal to required,
// comparing major, minor, and patch numerically. A leading 'v' on either
// input is ignored. A version string with fewer than 3 dot-separated,
// numeric components (or any non-numeric component) is treated as
// unparseable and returns false, rather than panicking on an out-of-range
// index.
func versionAtLeast(version, required string) bool {
	version = strings.TrimPrefix(version, "v")
	required = strings.TrimPrefix(required, "v")
	requiredParts := strings.Split(required, ".")
	versionParts := strings.Split(version, ".")
	if len(versionParts) < 3 || len(requiredParts) < 3 {
		return false
	}

	// Compare major, minor, and patch versions
	for i := 0; i < 3; i++ {
		v1, err1 := strconv.Atoi(versionParts[i])
		v2, err2 := strconv.Atoi(requiredParts[i])
		// Handle parsing errors
		if err1 != nil || err2 != nil {
			return false
		}
		if v1 > v2 {
			return true
		} else if v1 < v2 {
			return false
		}
	}
	// All parts are equal
	return true
}

func ConnectivityCheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	log.Info().Msg("Calling ArgoCD to check client and server versions")
	clientV, serverV, err := argocdVersion(ctx)
	if err != nil {
		return err
	}
	if versionAtLeast(clientV, minVersion) && versionAtLeast(serverV, minVersion) {
		return nil
	}
	return fmt.Errorf("client (%s) or Server (%s) version is not %s or greater", clientV, serverV, minVersion)
}

// appKey returns a namespace/name composite key for disambiguating
// Applications with the same name in different namespaces.
func appKey(namespace, name string) string {
	return namespace + "/" + name
}

func appListToMap(appList []Application) map[string]Application {
	argoAppMap := make(map[string]Application)
	for _, app := range appList {
		argoAppMap[appKey(app.Namespace, app.Name)] = app
	}
	return argoAppMap
}

func getApplicationChanges(ctx context.Context, app *Application, revision string, revs []string, pos []int) (ApplicationResourcesWithChanges, error) {
	var appResChanges ApplicationResourcesWithChanges
	var err error
	appResChanges.ArgoApp = app
	if revision != "" {
		appResChanges.ChangedResources, err = diffApplication(ctx, app.Name, app.Namespace, revision, nil, nil)
	} else {
		if len(revs) < 1 || len(revs) != len(pos) {
			return appResChanges, fmt.Errorf("getApplicationChanges() called as multi-src with bad revs/pos count [%d/%d]", len(revs), len(pos))
		}
		appResChanges.ChangedResources, err = diffApplication(ctx, app.Name, app.Namespace, "", revs, pos)
	}
	return appResChanges, err
}

// errUnsupportedSourceChange marks diffs getMultiSrcAppChanges() refuses on
// purpose. They are limitations, not failures, so they don't fail the run.
var errUnsupportedSourceChange = errors.New("unsupported source change")

// unsupportedSourceChangeError carries the reason for a refusal. Its message is
// the reason alone - the sentinel's own text would only repeat itself in the
// notice - while errors.Is still matches errUnsupportedSourceChange.
type unsupportedSourceChangeError struct{ reason string }

func (e *unsupportedSourceChangeError) Error() string { return e.reason }
func (e *unsupportedSourceChangeError) Unwrap() error { return errUnsupportedSourceChange }

func unsupportedSourceChange(format string, a ...any) error {
	return &unsupportedSourceChangeError{reason: fmt.Sprintf(format, a...)}
}

func getMultiSrcAppChanges(ctx context.Context, appCur *Application, appNew *Application, provider, repoOwner, repoName, revision string) (ApplicationResourcesWithChanges, error) {
	var appResChanges ApplicationResourcesWithChanges
	curSources := appCur.Spec.GetSources()
	newSources := appNew.Spec.GetSources()
	if len(curSources) != len(newSources) {
		return appResChanges, unsupportedSourceChange("number of sources changing: %d -> %d", len(curSources), len(newSources))
	}
	if len(curSources) < 1 {
		return appResChanges, unsupportedSourceChange("no sources configured")
	}
	revisions := []string{}
	positions := []int{}
	for i, curSrc := range curSources {
		newRevision := newSources[i].TargetRevision
		if curSrc.RepoURL != newSources[i].RepoURL {
			// position only: the message lands in a PR comment, and a repoURL
			// can carry credentials (https://user:token@host/...)
			return appResChanges, unsupportedSourceChange("source %d URL changing", i+1)
		}
		if gitRepoMatch(curSrc, provider, repoOwner, repoName) {
			newRevision = revision
		}
		revisions = append(revisions, newRevision)
		positions = append(positions, i+1)
	}
	return getApplicationChanges(ctx, appCur, "", revisions, positions)
}

// nestedJob is a queued diff of an app-of-apps' nested Application, discovered
// while diffing its parent in wave 1 and executed in wave 2. parentIdx is the
// index into wave 1's apps slice of the parent that queued this job, so wave
// 2's results can be merged back next to their parent's entry in appResList.
type nestedJob struct {
	appCur    *Application
	appNew    *Application
	parentIdx int
}

// wave1Result is one top-level app's outcome from processTopLevelApp(). No
// field here is written by more than one goroutine: GetApplicationChanges()
// merges these sequentially, in original apps order, after the wave-1 pool
// drains.
type wave1Result struct {
	diffResult      *ApplicationResourcesWithChanges
	notDiffed       []string
	multiSrcAppKeys []string
	nestedJobs      []nestedJob
}

// diffJobResult is the shared shape for wave-2 (nested app) and wave-3
// (multi-source app) worker outcomes.
type diffJobResult struct {
	diffResult *ApplicationResourcesWithChanges
	notDiffed  []string
	// parentNotice is an advisory for the parent of a nested app (wave 2 only):
	// a child's own NoticeStr is dropped when it has no changed resources, so
	// "can't diff this child" has to ride on the parent's entry
	parentNotice string
}

// processTopLevelApp diffs one single-source top-level app and, if it has
// changes, enumerates any nested app-of-apps Applications it contains,
// queuing them as nestedJobs for wave 2 rather than diffing them inline. It
// takes only read-only inputs and returns a private result, so it's safe to
// run from any of runWithLimit's worker goroutines.
func processTopLevelApp(ctx context.Context, app Application, appLookup map[string]Application, eventInfo webhook.EventInfo) wave1Result {
	var res wave1Result
	if ctx.Err() != nil {
		res.notDiffed = append(res.notDiffed, app.Name)
		return res
	}
	log.Info().Msgf("Generating application diff for ArgoCD App '%s' w/ revision %s", app.Name, eventInfo.Sha)
	appResChanges, err := getApplicationChanges(ctx, &app, eventInfo.Sha, nil, nil)
	if err != nil {
		if ctx.Err() != nil {
			// the diff was interrupted by the deadline, so this isn't an
			// application-level failure worth reporting as one
			res.notDiffed = append(res.notDiffed, app.Name)
			return res
		}
		appResChanges.WarnStr = fmt.Sprintf("Failed to diff application %s: %s", app.Name, err.Error())
		res.diffResult = &appResChanges
		return res
	}
	if len(appResChanges.ChangedResources) == 0 {
		return res
	}
	res.diffResult = &appResChanges
	appsWithChanges, skippedApps, err := argoAppsWithChanges(ctx, app.Name, app.Namespace, app.Spec.Destination.Namespace, appResChanges.ChangedResources, eventInfo.Sha)
	if err != nil {
		if ctx.Err() != nil {
			// This app's diff turned up nested Applications but we ran out of
			// time enumerating them, so they can't be named individually. Record
			// one entry anyway: without it the run reports as complete while
			// every nested application diff is missing.
			res.notDiffed = append(res.notDiffed, fmt.Sprintf("nested apps of %s", app.Name))
		} else {
			// Not a deadline: this app's own diff is good and already in
			// res.diffResult, only its app-of-apps children are missing. That's
			// advisory, not fatal - notDiffed would report it as a timeout and
			// fail the run, and WarnStr would suppress the diff we do have.
			//
			// argoAppsWithChanges() only reaches an error after it has confirmed
			// this app's diff contains changed argoproj.io/Application
			// resources, so the children it couldn't enumerate are children
			// *with changes*. The notice has to say their diffs are absent -
			// "couldn't discover them" alone reads as "there were none".
			appResChanges.NoticeStr = fmt.Sprintf(
				"Unable to enumerate the app-of-apps children of %s, so their diffs are missing from this comment: %s",
				app.Name, err.Error())
		}
		log.Warn().Err(err).Msgf("Unable to determine if argo app %s has other argo apps with changes", app.Name)
		return res
	}
	if len(skippedApps) > 0 {
		// advisory, and exclusive with the enumeration-error notice above,
		// which returns early
		appResChanges.NoticeStr = fmt.Sprintf(
			"Could not resolve the namespace of rendered Application(s) named %s in %s (rendered without metadata.namespace), so their diffs are missing from this comment",
			strings.Join(skippedApps, ", "), app.Name)
	}
	// diff matching multi-source application
	log.Info().Msgf("Found %d nested ArgoCD Application(s) with changes within '%s'", len(appsWithChanges), app.Name)
	for _, subApp := range appsWithChanges {
		subAppCur, ok := appLookup[appKey(subApp.Namespace, subApp.Name)]
		if !ok {
			log.Warn().Msgf("Application %s/%s not found in current ArgoCD app list; skipping its nested diff", subApp.Namespace, subApp.Name)
			continue
		}
		res.multiSrcAppKeys = append(res.multiSrcAppKeys, appKey(subApp.Namespace, subApp.Name))
		if ctx.Err() != nil {
			res.notDiffed = append(res.notDiffed, subApp.Name)
			continue
		}
		res.nestedJobs = append(res.nestedJobs, nestedJob{appCur: &subAppCur, appNew: &subApp})
	}
	return res
}

// processNestedJob diffs one nested app-of-apps Application queued by wave 1.
// A non-timeout diff failure is reported via WarnStr, like waves 1 and 3. An
// errUnsupportedSourceChange is advisory instead: parentNotice, no WarnStr.
func processNestedJob(ctx context.Context, job nestedJob, eventInfo webhook.EventInfo) diffJobResult {
	var res diffJobResult
	if ctx.Err() != nil {
		res.notDiffed = append(res.notDiffed, job.appNew.Name)
		return res
	}
	subAppResChanges, err := getMultiSrcAppChanges(ctx, job.appCur, job.appNew, eventInfo.Provider, eventInfo.RepoOwner, eventInfo.RepoName, eventInfo.Sha)
	if err != nil {
		if ctx.Err() != nil {
			res.notDiffed = append(res.notDiffed, job.appNew.Name)
			return res
		}
		if errors.Is(err, errUnsupportedSourceChange) {
			log.Info().Msgf("Not diffing nested ArgoCD App '%s': %s", job.appNew.Name, err.Error())
			res.parentNotice = fmt.Sprintf("argo-diff can't diff %s: %s", job.appNew.Name, err.Error())
			return res
		}
		log.Warn().Err(err).Msgf("Failed to diff nested ArgoCD App '%s'", job.appNew.Name)
		if subAppResChanges.ArgoApp == nil {
			// defensive: every error path left sets ArgoApp first (in
			// getApplicationChanges()), but process_event dereferences it to
			// render the app by name
			subAppResChanges.ArgoApp = job.appCur
		}
		subAppResChanges.WarnStr = fmt.Sprintf("Failed to diff application %s: %s", job.appNew.Name, err.Error())
		res.diffResult = &subAppResChanges
		return res
	}
	if len(subAppResChanges.ChangedResources) > 0 {
		res.diffResult = &subAppResChanges
	}
	return res
}

// processMultiSrcApp diffs one wave-3 multi-source app.
func processMultiSrcApp(ctx context.Context, app Application, eventInfo webhook.EventInfo) diffJobResult {
	var res diffJobResult
	if ctx.Err() != nil {
		res.notDiffed = append(res.notDiffed, app.Name)
		return res
	}
	log.Info().Msgf("Generating application diff for multi-source ArgoCD App '%s' w/ revision %s", app.Name, eventInfo.Sha)
	revList := []string{}
	srcPos := []int{}
	for i, appSrc := range app.Spec.GetSources() {
		if gitRepoMatch(appSrc, eventInfo.Provider, eventInfo.RepoOwner, eventInfo.RepoName) {
			revList = append(revList, eventInfo.Sha)
			srcPos = append(srcPos, i+1)
		}
	}
	appResChanges, err := getApplicationChanges(ctx, &app, "", revList, srcPos)
	if err != nil {
		if ctx.Err() != nil {
			res.notDiffed = append(res.notDiffed, app.Name)
			return res
		}
		appResChanges.WarnStr = fmt.Sprintf("Failed to diff application %s: %s", app.Name, err.Error())
		res.diffResult = &appResChanges
		return res
	}
	if len(appResChanges.ChangedResources) > 0 {
		res.diffResult = &appResChanges
	}
	return res
}

// listAndMatchApplications calls listApplications and runs both filterApplications passes
// (single-source, then multi-source), returning the raw item slice alongside the two
// filtered sets. Returning the raw items lets callers that need them (e.g. for
// appListToMap) avoid a second listApplications call.
// An empty list is not an error here — callers decide what it means for them.
func listAndMatchApplications(ctx context.Context, eventInfo webhook.EventInfo) (items []Application, singleSrc []Application, multiSrc []Application, err error) {
	argoApps, err := listApplications(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	log.Trace().Msgf("listApplications() returned %d items", len(argoApps.Items))
	items = argoApps.Items
	if len(items) == 0 {
		return items, nil, nil, nil
	}
	singleSrc, err = filterApplications(items, eventInfo, false)
	if err != nil {
		return items, nil, nil, err
	}
	multiSrc, err = filterApplications(items, eventInfo, true)
	if err != nil {
		return items, singleSrc, nil, err
	}
	return items, singleSrc, multiSrc, nil
}

// Called by processEvent() in main.go to fetch matching ArgoCD applications (based on repo owner & name)
// and return their manifests.
//
// The second return value holds the names of matching applications that weren't
// diffed because ctx ran out of time. Diffing stops at that point rather than
// firing calls that are guaranteed to fail, and the partial results collected so
// far are returned so the caller can still report them.
//
// Diffing runs in three sequential, bounded waves (top-level single-source
// apps, then their nested app-of-apps children, then multi-source apps),
// each capped at maxWorkers() concurrent `argocd` CLI calls. Each wave runs
// to completion before the next starts, so at most maxWorkers() diffs are
// ever in flight for one event; overlapping events each get their own
// limit. Wave 2 (nested apps) runs as one flattened, pool-bounded batch across all parents rather than per-parent, but results
// are merged back next to their parent's entry afterward, so both
// appResList and notDiffed still read "parent, its nested apps, next
// parent, ..." — the same order this produced when the loop ran
// sequentially.
func GetApplicationChanges(ctx context.Context, eventInfo webhook.EventInfo) ([]ApplicationResourcesWithChanges, []string, error) {
	log.Trace().Msgf("GetApplicationChanges(%+v)", eventInfo)
	var appResList []ApplicationResourcesWithChanges
	var notDiffed []string
	items, apps, multiSrcApps, err := listAndMatchApplications(ctx, eventInfo)
	if err != nil {
		return appResList, notDiffed, err
	}
	if len(items) == 0 {
		return appResList, notDiffed, fmt.Errorf("empty ArgoCD app list")
	}
	appLookup := appListToMap(items)
	log.Debug().Msgf("Matching apps: %s", func() (s string) {
		for _, app := range apps {
			if s != "" {
				s += ", " + app.Name
			} else {
				s += app.Name
			}
		}
		return
	}())

	limit := maxWorkers()

	// Wave 1: top-level single-source apps.
	wave1Results := make([]wave1Result, len(apps))
	runWithLimit(len(apps), limit, func(i int) {
		res := processTopLevelApp(ctx, apps[i], appLookup, eventInfo)
		for j := range res.nestedJobs {
			res.nestedJobs[j].parentIdx = i
		}
		wave1Results[i] = res
	})
	multiSrcAppKeysDiffed := []string{}
	// nestedJobs accumulates in wave1Results order, so it comes out grouped
	// by parentIdx (ascending, contiguous per parent) without extra sorting.
	var nestedJobs []nestedJob
	for _, r := range wave1Results {
		multiSrcAppKeysDiffed = append(multiSrcAppKeysDiffed, r.multiSrcAppKeys...)
		nestedJobs = append(nestedJobs, r.nestedJobs...)
	}

	// Wave 2: nested app-of-apps children queued by wave 1, flattened across
	// all parents.
	wave2Results := make([]diffJobResult, len(nestedJobs))
	runWithLimit(len(nestedJobs), limit, func(i int) {
		wave2Results[i] = processNestedJob(ctx, nestedJobs[i], eventInfo)
	})

	// Merge wave 1 and wave 2 results so each parent's entry (in both
	// appResList and notDiffed) is immediately followed by its own nested
	// apps' entries, matching the pre-parallelization "parent, its children,
	// next parent" order that app-of-apps users see in the PR comment.
	nestedIdx := 0
	for i, r := range wave1Results {
		// Fold children's advisories into the parent before it is copied into
		// appResList. This runs after both pools drained, so it is sequential;
		// r.diffResult is a pointer, so the edit reaches the copy below.
		for k := nestedIdx; k < len(nestedJobs) && nestedJobs[k].parentIdx == i; k++ {
			if n := wave2Results[k].parentNotice; n != "" && r.diffResult != nil {
				if r.diffResult.NoticeStr != "" {
					r.diffResult.NoticeStr += "\n\n"
				}
				r.diffResult.NoticeStr += n
			}
		}
		if r.diffResult != nil {
			appResList = append(appResList, *r.diffResult)
		}
		notDiffed = append(notDiffed, r.notDiffed...)
		for nestedIdx < len(nestedJobs) && nestedJobs[nestedIdx].parentIdx == i {
			if wave2Results[nestedIdx].diffResult != nil {
				appResList = append(appResList, *wave2Results[nestedIdx].diffResult)
			}
			notDiffed = append(notDiffed, wave2Results[nestedIdx].notDiffed...)
			nestedIdx++
		}
	}

	log.Debug().Msgf("Matching multi-source apps: %s", func() (s string) {
		for _, app := range multiSrcApps {
			if s != "" {
				s += ", " + app.Name
			} else {
				s += app.Name
			}
		}
		return
	}())
	var wave3Apps []Application
	for _, app := range multiSrcApps {
		if slices.Contains(multiSrcAppKeysDiffed, appKey(app.Namespace, app.Name)) {
			log.Debug().Msgf("Skipping multi-source %s, we already diff'ed it", app.Name)
			continue
		}
		wave3Apps = append(wave3Apps, app)
	}

	// Wave 3: multi-source apps not already covered by wave 1/2.
	wave3Results := make([]diffJobResult, len(wave3Apps))
	runWithLimit(len(wave3Apps), limit, func(i int) {
		wave3Results[i] = processMultiSrcApp(ctx, wave3Apps[i], eventInfo)
	})
	for _, r := range wave3Results {
		if r.diffResult != nil {
			appResList = append(appResList, *r.diffResult)
		}
		notDiffed = append(notDiffed, r.notDiffed...)
	}

	if len(notDiffed) > 0 {
		log.Error().Err(ctx.Err()).Msgf("Ran out of time; %d application(s) were not diffed: %s", len(notDiffed), strings.Join(notDiffed, ", "))
	}
	return appResList, notDiffed, nil
}

// HasMatchingApplications reports whether any ArgoCD application matches eventInfo, without
// diffing anything. It shares listAndMatchApplications with GetApplicationChanges, so the
// matching logic (listing + single-source filter + multi-source filter) is defined in one
// place and cannot drift between the two entry points. A false result here guarantees
// GetApplicationChanges would return an empty appResList and no error, since nested
// app-of-apps children (the only matches this doesn't see directly) are only ever queued
// by an already-matching parent app, which this function would already have found.
func HasMatchingApplications(ctx context.Context, eventInfo webhook.EventInfo) (bool, error) {
	items, singleSrc, multiSrc, err := listAndMatchApplications(ctx, eventInfo)
	if err != nil {
		return false, err
	}
	if len(items) == 0 {
		log.Warn().Msg("HasMatchingApplications: empty ArgoCD app list; treating event as unmatched")
		return false, nil
	}
	return len(singleSrc) > 0 || len(multiSrc) > 0, nil
}

// Returns a list of Applications whose git URLs match repo owner & name
// eventInfo.RepoOwner, eventInfo.RepoName, eventInfo.RepoDefaultRef, eventInfo.ChangeRef, eventInfo.BaseRef string
func filterApplications(a []Application, eventInfo webhook.EventInfo, multiSource bool) ([]Application, error) {
	log.Trace().Msgf("filterApplications([%d apps], %+v)", len(a), eventInfo)
	var appList []Application
	for _, app := range a {
		var sources []ApplicationSource
		singleSrc := app.Spec.GetSource()
		pluralSrc := app.Spec.GetSources()
		// GetSources() helper always returns a source, so check length of Sources slice
		if multiSource && len(app.Spec.Sources) > 0 {
			sources = pluralSrc
		}
		// GetSource() helper always returns a source, so check Source pointer
		if !multiSource && app.Spec.Source != nil {
			sources = []ApplicationSource{singleSrc}
		}
		for _, appSpecSource := range sources {
			if checkSource(appSpecSource, app.Name, eventInfo, app.Spec.SyncPolicy != nil && app.Spec.SyncPolicy.Automated != nil) {
				// Stop at the first matching source: an app is only diffed once, no
				// matter how many of its sources point at the changed repo. A
				// multi-source app in a monorepo commonly matches twice (eg: a chart
				// source and a values source), and every matching source position is
				// passed to a single `argocd app diff` call by the caller.
				appList = append(appList, app)
				break
			}
		}
	}
	if len(eventInfo.ChangedFiles) > 0 {
		log.Debug().Msg("Attempting to filter applications based on manifest-generate-paths annotation")
		return FilterApplicationsByPath(appList, eventInfo.ChangedFiles), nil
	}
	log.Debug().Msg("No changed files in event info; skipping check for manifest-generate-paths")
	return appList, nil
}

// defaultRepoProvider mirrors scm.DefaultProvider: an event that names no
// provider is GitHub's.
const defaultRepoProvider = "github"

// repoHosts are the hosts of each enabled scm provider, by provider name.
// gitRepoMatch() tries only the event's provider's hosts before its
// host-agnostic fallback, so a GitHub PR never matches a gitlab.com source
// exactly (and vice versa). cmd/main.go sets them at startup, before any event
// is processed; the default covers tests and GitHub.
var repoHosts = map[string][]string{defaultRepoProvider: {"github.com"}}

// SetRepoHosts replaces the hosts gitRepoMatch() matches exactly for events of
// provider. Call it at startup, before processing any event; it is not safe
// for concurrent use.
func SetRepoHosts(provider string, hosts []string) {
	if len(hosts) == 0 {
		return
	}
	repoHosts[provider] = hosts
}

// hostsFor returns the hosts of provider; "" means defaultRepoProvider.
func hostsFor(provider string) []string {
	if provider == "" {
		provider = defaultRepoProvider
	}
	return repoHosts[provider]
}

func gitRepoMatch(appSrc ApplicationSource, provider, repoOwner, repoName string) bool {
	if appSrc.Chart != "" {
		// Chart/OCI registry sources aren't git remotes, so RepoURL isn't a git
		// remote URL here (e.g. "oci://registry.example.com/acme/widgets" for a
		// Helm chart). Never treat them as matching a changed git repo, since
		// the host-agnostic fallback below would otherwise be prone to
		// coincidental owner/repo path collisions with unrelated charts.
		return false
	}
	repoUrl := appSrc.RepoURL
	var candidates []string
	for _, host := range hostsFor(provider) {
		candidates = append(candidates,
			fmt.Sprintf("%s/%s/%s.git", host, repoOwner, repoName),
			fmt.Sprintf("%s:%s/%s.git", host, repoOwner, repoName),
			fmt.Sprintf("%s/%s/%s", host, repoOwner, repoName),
			fmt.Sprintf("%s:%s/%s", host, repoOwner, repoName),
		)
	}
	log.Debug().Msgf("gitRepoMatch() - matching candidates: %v", candidates)
	for _, candidate := range candidates {
		if strings.HasSuffix(repoUrl, candidate) {
			return true
		}
	}
	if strings.ToLower(os.Getenv("ARGO_DIFF_DISABLE_NON_GITHUB_REPO_MATCH")) == "true" {
		log.Debug().Msg("gitRepoMatch() - host-agnostic fallback disabled via ARGO_DIFF_DISABLE_NON_GITHUB_REPO_MATCH")
		return false
	}
	// Fallback for hosts no enabled provider names (GitHub Enterprise, AWS
	// CodeConnections, mirrors, etc.): match the owner/repo path suffix
	// regardless of host. The
	// leading separator ('/' for HTTP(S) paths, ':' for scp-style SSH) anchors
	// the owner boundary so a URL ending in "…/otherowner/repo" is not matched
	// for owner "owner". Comparison is case-insensitive since git hosting
	// providers treat owner and repo names case-insensitively.
	repoUrlLower := strings.ToLower(repoUrl)
	for _, sep := range []string{"/", ":"} {
		fallbacks := []string{
			fmt.Sprintf("%s%s/%s.git", sep, repoOwner, repoName),
			fmt.Sprintf("%s%s/%s", sep, repoOwner, repoName),
		}
		for _, fallback := range fallbacks {
			if strings.HasSuffix(repoUrlLower, strings.ToLower(fallback)) {
				log.Debug().Msgf("gitRepoMatch() - non-github host suffix match: %q ends with %q", repoUrl, fallback)
				return true
			}
		}
	}
	return false
}

// normalizeBranchRef strips the fully-qualified refs/heads/ prefix so a
// fully-qualified targetRevision (refs/heads/main) — ArgoCD's recommended
// form per its high-availability guide — compares equal to the short
// branch names GitHub supplies in webhook events (main). Tag refs
// (refs/tags/...) and non-branch refs are left untouched, since PR base
// refs are always branches and would never match a tag.
func normalizeBranchRef(ref string) string {
	return strings.TrimPrefix(ref, "refs/heads/")
}

func checkSource(appSpecSource ApplicationSource, appName string, eventInfo webhook.EventInfo, automatedSync bool) bool {
	baseRef := eventInfo.BaseRef
	changeRef := eventInfo.ChangeRef
	repoDefaultRef := eventInfo.RepoDefaultRef
	targetRevision := normalizeBranchRef(appSpecSource.TargetRevision)
	log.Trace().Msgf("checkSource() - appname: %s (autosync %t)", appName, automatedSync)
	log.Trace().Msgf("checkSource() - appSpecSource: %+v", appSpecSource)
	log.Trace().Msgf("checkSource() - eventInfo: %+v", eventInfo)
	if !gitRepoMatch(appSpecSource, eventInfo.Provider, eventInfo.RepoOwner, eventInfo.RepoName) {
		log.Debug().Msgf("Filtering application %s: RepoURL %s doesn't mach owner/repo %s/%s", appName, appSpecSource.RepoURL, eventInfo.RepoOwner, eventInfo.RepoName)
		return false
	}
	if strings.ToLower(os.Getenv("ARGO_DIFF_SKIP_REF_CHECK")) == "true" {
		log.Info().Msgf("checkSource() - ARGO_DIFF_SKIP_REF_CHECK is true, proceeding with application %s (changeRef %s = Target Rev %s)", appName, changeRef, appSpecSource.TargetRevision)
		return true
	}
	if baseRef != "" {
		// Processing a PR ...
		if targetRevision == "HEAD" && baseRef != repoDefaultRef {
			// filter application if argo targets repo default (eg: main) and PR is not targetting main
			log.Debug().Msgf("Filtering application %s: Target Rev is HEAD; baseRef %s != repoDefaultRef %s", appName, baseRef, repoDefaultRef)
			return false
		}
		if targetRevision != "HEAD" && baseRef != targetRevision {
			// filter application if argo doesn't target repo default (eg: main)  and PR is not targetting that branch
			log.Debug().Msgf("Filtering application %s: baseRef %s != Target Rev %s", appName, baseRef, appSpecSource.TargetRevision)
			return false
		}
	} else {
		// processing a push
		// eg: refs/heads/main -> main
		changeRef = normalizeBranchRef(changeRef)
		// filter out apps where auto-sync is enabled for the branch of the push
		if targetRevision == "HEAD" && changeRef == repoDefaultRef && automatedSync {
			log.Debug().Msgf("Filtering auto-sync application %s: Target Rev is HEAD; changeRef %s == repoDefaultRef %s", appName, changeRef, repoDefaultRef)
			return false
		}
		if targetRevision != "HEAD" && changeRef == targetRevision && automatedSync {
			log.Debug().Msgf("checkSource() - Filtering auto-sync application %s: changeRef %s = Target Rev %s", appName, changeRef, appSpecSource.TargetRevision)
			return false
		}
	}
	log.Debug().Msgf("checkSource() MATCH! application %s: changeRef %s = Target Rev %s", appName, changeRef, appSpecSource.TargetRevision)
	return true
}

func manifestIsArgoApplication(manifest K8sManifest) bool {
	name := manifest.Unstruct.GetName()
	kind := manifest.Unstruct.GetKind()
	apiVersion := manifest.Unstruct.GetAPIVersion()
	log.Trace().Msgf("manifestIsArgoApplication() called - %s/%s %s: %+v", apiVersion, kind, name, manifest.Unstruct)
	if kind == argoApplicationApiKind {
		log.Trace().Msgf("manifestIsArgoApplication() - found a %s", argoApplicationApiKind)
		apiVersionSplit := strings.Split(apiVersion, "/")
		if apiVersionSplit[0] == argoApplicationApiGroup {
			log.Debug().Msgf("manifestIsArgoApplication() - found a %s/%s in manifest", argoApplicationApiGroup, argoApplicationApiKind)
			return true
		}
	}
	return false
}

func genericManifestToArgoApplication(manifest K8sManifest) (Application, error) {
	log.Trace().Msgf("genericManifestToArgoApplication() converting generic manifest: %+v", manifest.Unstruct)
	log.Trace().Msgf("genericManifestToArgoApplication() converting yaml: %s", manifest.YamlSrc)
	var app Application
	err := yaml.Unmarshal(manifest.YamlSrc, &app)
	if err != nil {
		return app, err
	}
	log.Trace().Msgf("genericManifestToArgoApplication() returning Application: %+v", app)
	return app, nil
}

// argoAppsWithChanges returns the Applications rendered by the named app that
// have changed and have at least one source (GetSources() wraps spec.source).
// parentDestNamespace is the parent's spec.destination.namespace, used to
// resolve rendered children that omit metadata.namespace. skipped names
// rendered children whose namespace could not be resolved, so their diffs are
// missing.
func argoAppsWithChanges(ctx context.Context, appName string, appNamespace string, parentDestNamespace string, appResources []AppResource, revision string) (apps []Application, skipped []string, err error) {
	log.Trace().Msgf("argoAppsWithChanges() scanning %s at %s for argo apps", appName, revision)
	argoAppKeysFound := []string{}
	// namespaces of the changed Applications, by name: lets a rendered child
	// that omits metadata.namespace be matched to the one the diff resolved
	argoAppNamespacesByName := map[string][]string{}
	// look through app resource changes for argoproj.io Applications
	for _, appRes := range appResources {
		log.Trace().Msgf("argoAppsWithChanges(%s) - checking changed resource +++ %s/%s %s +++", appName, appRes.Group, appRes.Kind, appRes.Name)
		if appRes.Group == argoApplicationApiGroup && appRes.Kind == argoApplicationApiKind {
			log.Debug().Msgf("argoAppsWithChanges(%s) %s is an argo app (%s/%s)", appName, appRes.Name, argoApplicationApiGroup, argoApplicationApiKind)
			argoAppKeysFound = append(argoAppKeysFound, appKey(appRes.Namespace, appRes.Name))
			argoAppNamespacesByName[appRes.Name] = append(argoAppNamespacesByName[appRes.Name], appRes.Namespace)
		}
	}
	if len(argoAppKeysFound) == 0 {
		// bail out if no applications have been found
		log.Debug().Msgf("argoAppsWithChanges() not argo apps found in %s", appName)
		return apps, skipped, nil
	}
	// generate full manifests for our application at the specified revision
	log.Debug().Msgf("argoAppsWithChanges(%s) - getting manifests at revision %s", appName, revision)
	manifests, err := getApplicationManifests(ctx, appName, appNamespace, revision)
	if err != nil {
		log.Debug().Err(err).Msgf("argoAppsWithChanges() - getApplicationManifests(%s, %s) failed", appName, revision)
		return apps, skipped, err
	}
	// look through resulting manifests for the argo apps found above
	for i, manifest := range manifests {
		if !manifestIsArgoApplication(manifest) {
			log.Trace().Msgf("argoAppsWithChanges(%s) - manifest at index %d is not an argo app", appName, i)
			continue
		}
		log.Debug().Msgf("argoAppsWithChanges(%s) - converting manifest at index %d to an Application", appName, i)
		app, err := genericManifestToArgoApplication(manifest)
		if err != nil {
			log.Error().Err(err).Msg("Detected an argo application, but Unable to convert")
		} else {
			numSrcs := len(app.Spec.GetSources())
			log.Trace().Msgf("argoAppsWithChanges(%s): argoApp %s w/ %d sources", appName, app.Name, numSrcs)
			if app.Namespace == "" {
				// Charts commonly render child Applications without
				// metadata.namespace; ArgoCD places them in the parent's
				// destination namespace at sync time. The diff header's
				// namespace is the fallback, when the parent has no destination
				// namespace or it matches no changed Application of this name -
				// usable only when exactly one changed Application has the name.
				app.Namespace = parentDestNamespace
				if !slices.Contains(argoAppKeysFound, appKey(app.Namespace, app.Name)) {
					switch namespaces := argoAppNamespacesByName[app.Name]; len(namespaces) {
					case 0:
						// no changed Application has this name: unchanged
					case 1:
						app.Namespace = namespaces[0]
					default:
						log.Warn().Msgf("argoAppsWithChanges(%s) - rendered Application %s has no namespace and %d changed Applications share that name (%v); skipping it", appName, app.Name, len(namespaces), namespaces)
						if numSrcs > 0 {
							skipped = append(skipped, app.Name)
						}
						continue
					}
				}
			}
			if slices.Contains(argoAppKeysFound, appKey(app.Namespace, app.Name)) && numSrcs > 0 {
				// only return apps with sources that have changes
				apps = append(apps, app)
			}
		}
	}
	return apps, skipped, nil
}
