package process_event

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/vince-riv/argo-diff/internal/argocd"
	"github.com/vince-riv/argo-diff/internal/comment"
	"github.com/vince-riv/argo-diff/internal/config"
	"github.com/vince-riv/argo-diff/internal/ignorable"
	"github.com/vince-riv/argo-diff/internal/scm"
	"github.com/vince-riv/argo-diff/internal/webhook"
)

// joinNotice appends per-application warnings to an existing NoticeStr, one
// paragraph each.
func joinNotice(notice string, warnings []string) string {
	parts := make([]string, 0, len(warnings)+1)
	if notice != "" {
		parts = append(parts, notice)
	}
	parts = append(parts, warnings...)
	return strings.Join(parts, "\n\n")
}

// How long a single event gets to process before we give up. Configurable via
// ARGO_DIFF_TIMEOUT because the time needed scales with the number of ArgoCD
// applications matching the change: each one costs a round trip to the argocd
// server, so a shared chart in a monorepo can match dozens of apps.
const defaultProcessTimeout = 3 * time.Minute

// processTimeout returns the event processing deadline from ARGO_DIFF_TIMEOUT.
// The value is a Go duration string (eg: "5m", "90s"); a bare integer is
// treated as seconds. Invalid or non-positive values fall back to the default.
func processTimeout() time.Duration {
	envVal := strings.TrimSpace(os.Getenv("ARGO_DIFF_TIMEOUT"))
	if envVal == "" {
		return defaultProcessTimeout
	}
	if d, err := time.ParseDuration(envVal); err == nil && d > 0 {
		return d
	}
	if secs, err := strconv.Atoi(envVal); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	log.Warn().Msgf("Invalid value for ARGO_DIFF_TIMEOUT: %s; must be a positive duration (eg: '5m'); using %s", envVal, defaultProcessTimeout)
	return defaultProcessTimeout
}

// How long the closing GitHub calls (commit status and PR comment) get, so that
// running out of time still produces a partial diff comment naming what was
// missed, rather than no comment at all. Diffing tries to stop this far short of
// the deadline, but since reporting runs on a context of its own, a run can take
// up to this much longer than the timeout.
const defaultReportReserve = 30 * time.Second

// reportReserve returns the portion of timeout to hold back for reporting
// results to GitHub. Budgets too small to absorb the full reserve give up half
// their time, so there's always some left for diffing.
func reportReserve(timeout time.Duration) time.Duration {
	if timeout <= 2*defaultReportReserve {
		return timeout / 2
	}
	return defaultReportReserve
}

// RequireAppMatch returns true when the operator has opted into the
// ARGO_DIFF_REQUIRE_APP_MATCH flag, which gates commit status and comment
// posting behind a successful match check.
//
// The flag applies in webhook server mode and in -f event-file mode, but is
// inert under GitHub Actions - see the bypass in ProcessCodeChange(). It is
// exported so cmd/main.go can warn when it is set under Actions, where it does
// nothing.
func RequireAppMatch() bool {
	return strings.ToLower(strings.TrimSpace(os.Getenv("ARGO_DIFF_REQUIRE_APP_MATCH"))) == "true"
}

// timeoutMarkdown renders the PR comment warning about applications that
// weren't diffed. The list of names is capped so a change matching hundreds of
// applications can't crowd the diffs out of the comment.
func timeoutMarkdown(timeout time.Duration, notDiffed []string) string {
	const maxNames = 20
	names := strings.Join(notDiffed, ", ")
	if len(notDiffed) > maxNames {
		names = fmt.Sprintf("%s and %d more", strings.Join(notDiffed[:maxNames], ", "), len(notDiffed)-maxNames)
	}
	md := "\n> [!WARNING]\n"
	md += fmt.Sprintf("> argo-diff ran out of time, so %d application(s) were **not** diffed: %s\n", len(notDiffed), names)
	md += fmt.Sprintf(">\n> Raise the timeout (currently %s, set via `ARGO_DIFF_TIMEOUT` or the `timeout` input in GitHub Actions) to diff them.\n", timeout)
	return md
}

// Returns first 7 characters of a string (to produce a short commit sha)
/*
func shortSha(str string) string {
	v := []rune(str)
	if len(v) <= 7 {
		return str
	}
	return string(v[:7])
}
*/

// Seams for tests: the argocd entry points ProcessCodeChange calls, which
// otherwise shell out to the argocd CLI.
var (
	getApplicationChanges   = argocd.GetApplicationChanges
	hasMatchingApplications = argocd.HasMatchingApplications
)

// ProcessCodeChange processes one change request event: it diffs the matching
// ArgoCD applications, sets a commit status on the change's head commit, and
// posts the diffs as a comment. Every provider call goes through p.
// Designed to run within a goroutine to decouple from the webhook response
func ProcessCodeChange(p scm.Provider, eventInfo webhook.EventInfo, devMode bool, wg *sync.WaitGroup, callerErr *error) {
	defer wg.Done()
	// TODO figure out how to call p.SetStatus() with an error status when there's a timeout
	timeout := processTimeout()
	log.Debug().Msgf("Processing event with a %s timeout", timeout)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Validate this is a PR event (required for PR-only support)
	if eventInfo.PrNum <= 0 {
		log.Error().Msg("ProcessCodeChange called with non-PR event - this is not supported")
		*callerErr = fmt.Errorf("only pull request events are supported")
		return
	}

	// argocd matches application sources against this provider's hosts only;
	// an event that named no provider was looked up as the default one
	eventInfo.Provider = p.Name()
	repo := scm.RepoRef{Owner: eventInfo.RepoOwner, Name: eventInfo.RepoName}
	// registered before any slow call, so overlapping runs for one change
	// request rank in the order their events arrived
	sha := eventInfo.Sha
	if eventInfo.Refresh {
		sha = "" // asked for explicitly, so never dropped as a duplicate
	}
	run := scm.StartRun(p, repo, eventInfo.PrNum, sha, eventInfo.BaseRef)
	if run == nil {
		log.Info().Msgf("Skipping event; a run for %s#%d at %s against %s is already active", repo, eventInfo.PrNum, sha, eventInfo.BaseRef)
		return
	}
	defer run.Done()

	// Get PR details if this is a refresh event
	if eventInfo.Refresh {
		pull, err := p.GetChangeRequest(ctx, repo, eventInfo.PrNum)
		if err != nil {
			log.Error().Err(err).Msgf("%s GetChangeRequest(%s, %s, %d) failed", p.Name(), eventInfo.RepoOwner, eventInfo.RepoName, eventInfo.PrNum)
			*callerErr = err
			return
		}
		if pull.HeadSHA == "" || pull.HeadRef == "" || pull.BaseRef == "" {
			log.Error().Msgf("Empty branch information when refreshing %s/%s#%d", eventInfo.RepoOwner, eventInfo.RepoName, eventInfo.PrNum)
			*callerErr = fmt.Errorf("empty branch information when refreshing %s/%s#%d", eventInfo.RepoOwner, eventInfo.RepoName, eventInfo.PrNum)
			return
		}
		eventInfo.Sha = pull.HeadSHA
		eventInfo.ChangeRef = pull.HeadRef
		eventInfo.BaseRef = pull.BaseRef
	}

	// Get list of changed files in the PR
	changedFiles, err := p.ListChangedFiles(ctx, repo, eventInfo.PrNum)
	if err != nil {
		*callerErr = err
		log.Error().Err(err).Msgf("Failed to list pull request files for %s/%s#%d", eventInfo.RepoOwner, eventInfo.RepoName, eventInfo.PrNum)
	} else {
		eventInfo.ChangedFiles = changedFiles
	}

	// ARGO_DIFF_REQUIRE_APP_MATCH: check for a matching ArgoCD application before posting
	// commit status, and stay silent when nothing matches.
	//
	// The eventInfo.Refresh bypass covers two distinct cases, both of which want the check
	// skipped:
	//
	//  1. An explicit "argo diff" PR comment, so a human who asks for a diff always gets an
	//     answer - even on a repo ArgoCD doesn't track.
	//  2. GitHub Actions mode, which sets Refresh unconditionally (see
	//     github.Provider.EventFromCIEnv()). The flag exists to stop argo-diff commit statuses
	//     appearing on every PR of an org-wide webhook install; Actions mode skips commit
	//     statuses entirely and only runs in repos someone deliberately added the action to,
	//     so there is no chatter to suppress. cmd/main.go warns if the flag is set there.
	//
	// -f event-file mode is not a third case: it decodes Refresh from the event JSON, which
	// normally omits the key, so the check runs there as it does for webhook events.
	if RequireAppMatch() && !eventInfo.Refresh {
		matched, err := hasMatchingApplications(ctx, eventInfo)
		if err != nil {
			log.Error().Err(err).Msg("argocd.HasMatchingApplications() failed")
			statusCtx, statusCancel := context.WithTimeout(context.Background(), reportReserve(timeout))
			defer statusCancel()
			_ = p.SetStatus(statusCtx, repo, eventInfo.Sha, scm.StatusError, err.Error(), devMode)
			*callerErr = err
			return
		}
		if !matched {
			log.Info().Msgf("Skipping commit status; no ArgoCD application matches %s/%s#%d", eventInfo.RepoOwner, eventInfo.RepoName, eventInfo.PrNum)
			return
		}
	}

	// set commit status to PENDING
	err = p.SetStatus(ctx, repo, eventInfo.Sha, scm.StatusPending, "", devMode)
	if err != nil {
		log.Warn().Err(err).Msgf("Failed to set commit status %s for %s/%s@%s", scm.StatusPending, eventInfo.RepoOwner, eventInfo.RepoName, eventInfo.Sha)
	}

	// get a list of ArgoCD applications and their manifests whose git URLs match the webhook event
	// diffing aims to stop a reserve short of the deadline, so that reporting fits within the
	// budget. The parent context still caps it though: if the GitHub calls above have already
	// eaten the reserve, diffing gets whatever is left of the budget instead. Reporting survives
	// either way, because the context it uses below doesn't derive from this one.
	reserve := reportReserve(timeout)
	diffCtx, diffCancel := context.WithTimeout(ctx, timeout-reserve)
	defer diffCancel()
	appResList, notDiffed, err := getApplicationChanges(diffCtx, eventInfo)

	// report on a context of its own: the one above may be at or past its
	// deadline, and a partial comment is far more useful than no comment
	reportCtx, reportCancel := context.WithTimeout(context.Background(), reserve)
	defer reportCancel()

	if err != nil {
		log.Error().Err(err).Msg("argocd.GetApplicationChanges() failed")
		_ = p.SetStatus(reportCtx, repo, eventInfo.Sha, scm.StatusError, err.Error(), devMode)
		*callerErr = err
		return // we're done due to a processing error
	}
	log.Debug().Msgf("argocd.GetApplicationChanges() returned %d results", len(appResList))
	log.Trace().Msgf("argocd.GetApplicationChanges() returned: %+v", appResList)

	errorCount := 0  // keep track of the number of errors
	changeCount := 0 // how many apps have changes
	firstError := "" // string of the first error we receive - used in commit status message
	cMarkdown := comment.CommentMarkdown{Dialect: p.Dialect()}
	// parsed once per event, not per application. A broken global setting shows
	// up as a comment-level notice
	ignorableCfg := ignorable.LoadGlobal()
	for _, w := range ignorableCfg.Warnings {
		config.AddNotice(w)
	}
	for _, a := range appResList {
		appName := a.ArgoApp.Name
		appSyncStatus := a.ArgoApp.Status.Sync.Status
		appHealthStatus := a.ArgoApp.Status.Health.Status
		appHealthMsg := a.ArgoApp.Status.Health.Message
		appNs := a.ArgoApp.Namespace
		if a.WarnStr != "" {
			log.Trace().Msgf("%s has WarnStr %s", appName, a.WarnStr)
			errorCount++
			// fatal: ErrStr renders as a red [!CAUTION] alert and this app
			// contributes no diffs
			_ = cMarkdown.AppMarkdown(comment.AppMarkdownOpts{
				Name: appName, Namespace: appNs, ErrStr: a.WarnStr,
				SyncStatus: appSyncStatus, HealthStatus: appHealthStatus, HealthMsg: appHealthMsg,
			})
			if firstError == "" {
				firstError = a.WarnStr
			}
		} else {
			log.Trace().Msgf("%s has %d Changed Resources", appName, len(a.ChangedResources))
			if len(a.ChangedResources) > 0 {
				changeCount++
				// advisory: NoticeStr renders as a blue [!NOTE] alert above
				// this app's diffs, and leaves errorCount, firstError and the
				// commit status alone - unlike the fatal branch above
				// an invalid annotation is advisory too: it joins this app's notice
				policy, annotationWarnings := ignorableCfg.ForApp(a.ArgoApp.GetAnnotations())
				appMarkdown := cMarkdown.AppMarkdown(comment.AppMarkdownOpts{
					Name: appName, Namespace: appNs, NoticeStr: joinNotice(a.NoticeStr, annotationWarnings),
					SyncStatus: appSyncStatus, HealthStatus: appHealthStatus, HealthMsg: appHealthMsg,
				})
				for _, ar := range a.ChangedResources {
					if policy.Ignorable(ar.Group, ar.Kind, ar.DiffStr) {
						appMarkdown.AddIgnorableResourceDiff(ar.Group, ar.Kind, ar.Name, ar.Namespace, ar.DiffStr)
					} else {
						appMarkdown.AddResourceDiff(ar.Group, ar.Kind, ar.Name, ar.Namespace, ar.DiffStr)
					}
				}
			} else if a.NoticeStr != "" {
				// today processTopLevelApp() returns before it can set NoticeStr
				// on an app with no changed resources, so this is unreachable -
				// but that invariant lives in another package, and a future
				// producer breaking it would otherwise drop the advisory silently
				log.Warn().Msgf("%s has a NoticeStr but no changed resources - dropping it: %s", appName, a.NoticeStr)
			}
		}
	}

	// commit status is currently pending, newStatus will be the updated status (default to error)
	newStatus := scm.StatusError   //nolint:ineffassign
	statusDescription := "Unknown" //nolint:ineffassign
	changeCountStr := fmt.Sprintf("%d of %d apps with changes", changeCount, len(appResList))
	if len(notDiffed) > 0 {
		changeCountStr += fmt.Sprintf(" [%d apps not diffed]", len(notDiffed))
	}
	markdownStart := changeCountStr // markdownStart is the pre-amble of the github comment

	if errorCount > 0 {
		// if we had errors, commit status should be a failure
		newStatus = scm.StatusFailure
		statusDescription = fmt.Sprintf("%s; %d had an error; first error: %s", changeCountStr, errorCount, firstError)
		*callerErr = fmt.Errorf("%d application(s) failed to generate a diff; first error: %s", errorCount, firstError)
	} else if firstError != "" {
		// if we had a recoverable error, commit status can be a success (but let's give them the first error)
		newStatus = scm.StatusSuccess
		statusDescription = fmt.Sprintf("%s; diff generator failed; first error: %s", changeCountStr, firstError)
	} else {
		// else everything is happy - commit status success
		newStatus = scm.StatusSuccess
		statusDescription = fmt.Sprintf("%s - no errors", changeCountStr)
	}
	if len(notDiffed) > 0 {
		// results are incomplete - fail rather than report success on a partial diff
		newStatus = scm.StatusFailure
		statusDescription = fmt.Sprintf("%d app(s) not diffed (timed out); %s", len(notDiffed), statusDescription)
		if *callerErr == nil {
			*callerErr = fmt.Errorf("timed out (ARGO_DIFF_TIMEOUT is %s); %d application(s) were not diffed", timeout, len(notDiffed))
		}
	}
	// send the commit status
	_ = p.SetStatus(reportCtx, repo, eventInfo.Sha, newStatus, statusDescription, devMode)

	// Post PR comment when something has happened
	t := time.Now()
	tStr := t.Format("3:04PM MST, 2 Jan 2006")
	markdownStart = "**" + markdownStart + "** compared to live state\n"
	markdownStart += "<sub>" + tStr + "</sub>\n\n"
	if len(notDiffed) > 0 {
		markdownStart += timeoutMarkdown(timeout, notDiffed)
	}
	cMarkdown.Preamble = markdownStart
	// comment-level advisories: the operator's ARGO_DIFF_COMMENT_NOTICE plus
	// anything config.AddNotice() raised during the run
	cMarkdown.Notices = config.Notices()
	if changeCount == 0 && firstError == "" && len(notDiffed) == 0 {
		// if there are no changes or warnings, don't comment (but clear out any existing comments).
		// NoticeStr needs no term here: it's only ever set on an app that already
		// has changed resources, so it implies changeCount > 0.
		_, _ = run.PostComments(reserve, eventInfo.Sha, []string{})
	} else {
		_, _ = run.PostComments(reserve, eventInfo.Sha, cMarkdown.String())
	}
}
