package scm

import (
	"context"
	"fmt"
	"sync"

	"github.com/rs/zerolog/log"
)

// Run is one argo-diff run for a change request. Webhook events are processed
// concurrently, and two for the same change request can arrive seconds apart
// (eg: when a whole GitHub stack is pushed), so runs coordinate their comments
// through it. Coordination is within this process only.
type Run struct {
	key   runKey
	seq   uint64 // start order among the change request's overlapping runs
	state *runState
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

	posting   chan struct{} // semaphore of one, held while posting comments
	postedSeq uint64        // newest run that posted; guarded by posting
}

var (
	runsMu sync.Mutex
	runs   = map[runKey]*runState{}
)

// StartRun registers a run for a change request. Call it when the run starts,
// since that order decides which result is newer, and call Done() at the end.
func StartRun(provider string, repo RepoRef, num int) *Run {
	key := runKey{provider: provider, repo: repo, num: num}
	runsMu.Lock()
	defer runsMu.Unlock()
	st := runs[key]
	if st == nil {
		st = &runState{posting: make(chan struct{}, 1)}
		runs[key] = st
	}
	st.refs++
	st.lastSeq++
	return &Run{key: key, seq: st.lastSeq, state: st}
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
func (r *Run) PostComments(ctx context.Context, c Commenter, sha string, bodies []string) ([]Comment, error) {
	select {
	case r.state.posting <- struct{}{}:
		defer func() { <-r.state.posting }()
	case <-ctx.Done():
		err := fmt.Errorf("gave up waiting for another run to comment on %s#%d: %w", r.key.repo, r.key.num, ctx.Err())
		log.Error().Err(err).Msg("Failed to post comments")
		return nil, err
	}
	if r.seq < r.state.postedSeq {
		log.Info().Msgf("A newer run has already commented on %s#%d - skipping comment", r.key.repo, r.key.num)
		return nil, nil
	}
	if !isHead(ctx, c, r.key.repo, r.key.num, sha) {
		log.Info().Msgf("%s is not HEAD for %s#%d - skipping comment", sha, r.key.repo, r.key.num)
		return nil, nil
	}
	res, err := postToHead(ctx, c, r.key.repo, r.key.num, bodies)
	if err == nil {
		r.state.postedSeq = r.seq
	}
	return res, err
}
