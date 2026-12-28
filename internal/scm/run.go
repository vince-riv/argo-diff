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
	seq      uint64 // start order among the change request's overlapping runs
	state    *runState
}

type runKey struct {
	provider string
	repo     RepoRef
	num      int
}

// runState is shared by the overlapping runs of one change request.
type runState struct {
	refs    int    // runs between StartRun() and Done(); guarded by runsMu
	lastSeq uint64 // seq of the newest run; guarded by runsMu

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
func StartRun(p Provider, repo RepoRef, num int) *Run {
	key := runKey{provider: p.Name(), repo: repo, num: num}
	runsMu.Lock()
	defer runsMu.Unlock()
	st := runs[key]
	if st == nil {
		st = &runState{posting: make(chan struct{}, 1)}
		runs[key] = st
	}
	st.refs++
	st.lastSeq++
	return &Run{provider: p, key: key, seq: st.lastSeq, state: st}
}

// Done ends the run. The shared state is dropped with the last overlapping run.
func (r *Run) Done() {
	runsMu.Lock()
	defer runsMu.Unlock()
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
