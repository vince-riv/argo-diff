package scm

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// Run is one argo-diff run for a change request. Webhook events are processed
// concurrently, and two for the same change request can arrive seconds apart
// (eg: when a whole GitHub stack is pushed), so runs coordinate their comments
// through it. Coordination is within this process only.
type Run struct {
	provider Provider
	key      runKey
	target   runTarget
	seq      uint64 // start order among the change request's overlapping runs
	state    *runState
}

type runKey struct {
	provider string
	repo     RepoRef
	num      int
}

// runTarget is what a run diffs. Two runs of one change request with the same
// target would produce the same result.
type runTarget struct {
	sha     string
	baseRef string
}

// runState is shared by the overlapping runs of one change request.
type runState struct {
	refs    int                // runs between StartRun() and Done(); guarded by runsMu
	lastSeq uint64             // seq of the newest run; guarded by runsMu
	active  map[runTarget]bool // targets being diffed; guarded by runsMu

	// posting is held (by a send) while posting comments. A channel rather than
	// a mutex, so tests can wait on it under testing/synctest's fake clock.
	posting   chan struct{}
	postedSeq uint64 // newest run that posted; guarded by posting
}

var (
	runsMu sync.Mutex
	runs   = map[runKey]*runState{}
)

// StartRun registers a run for a change request. Call it when the run starts,
// since that order decides which result is newer, and call Done() at the end.
//
// It returns nil when a run for the same sha and baseRef is still active: the
// caller must drop its event. GitHub can send two "synchronize" events for one
// commit, and diffing it twice at once is not just wasteful. ArgoCD's
// repo-server can fail one of the two (concurrent helm pulls into the same
// checkout), and that error could replace the good diff. An empty sha means
// the run must always start (eg: someone asked for it in a comment).
func StartRun(p Provider, repo RepoRef, num int, sha, baseRef string) *Run {
	key := runKey{provider: p.Name(), repo: repo, num: num}
	runsMu.Lock()
	defer runsMu.Unlock()
	st := runs[key]
	if st == nil {
		st = &runState{active: map[runTarget]bool{}, posting: make(chan struct{}, 1)}
		runs[key] = st
	}
	target := runTarget{sha: sha, baseRef: baseRef}
	if sha != "" {
		if st.active[target] {
			return nil
		}
		st.active[target] = true
	}
	st.refs++
	st.lastSeq++
	return &Run{provider: p, key: key, target: target, seq: st.lastSeq, state: st}
}

// Done ends the run. The shared state is dropped with the last overlapping run.
func (r *Run) Done() {
	runsMu.Lock()
	defer runsMu.Unlock()
	delete(r.state.active, r.target)
	r.state.refs--
	if r.state.refs == 0 {
		delete(runs, r.key)
	}
}

// PostComments is the package-level PostComments() for this run's change
// request, one run at a time: a run that waited finds the comments of the run
// before it and edits them, rather than creating duplicates. It does nothing
// when a run that started later has already posted, so a slow run can't
// overwrite a newer result.
//
// budget limits the API calls, not the wait: it starts once it is this run's
// turn, so a slow run ahead can't use up the time of a newer one. The wait is
// bounded because every run ahead has a budget too.
func (r *Run) PostComments(budget time.Duration, sha string, bodies []string) ([]Comment, error) {
	r.state.posting <- struct{}{}
	defer func() { <-r.state.posting }()
	if r.seq < r.state.postedSeq {
		log.Info().Msgf("A newer run has already commented on %s#%d - skipping comment", r.key.repo, r.key.num)
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	if !isHead(ctx, r.provider, r.key.repo, r.key.num, sha) {
		log.Info().Msgf("%s is not HEAD for %s#%d - skipping comment", sha, r.key.repo, r.key.num)
		return nil, nil
	}
	res, err := postToHead(ctx, r.provider, r.key.repo, r.key.num, bodies)
	// a run that failed partway has still written some comments, and an older
	// run must not replace those
	if err == nil || len(res) > 0 {
		r.state.postedSeq = r.seq
	}
	return res, err
}
