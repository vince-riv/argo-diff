package scm

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vince-riv/argo-diff/internal/comment"
)

// storingProvider keeps the comments it creates, so a later run can find them.
type storingProvider struct {
	Provider // nil: covers the methods a Run never calls
	mu       sync.Mutex
	comments []Comment
	updates  int
	// listDelay is how long ListComments() takes to return its snapshot
	listDelay time.Duration
	// createErrAfter fails CreateComment() once this many comments exist
	createErrAfter int
}

func (s *storingProvider) Name() string { return "fake" }

func (s *storingProvider) GetChangeRequest(context.Context, RepoRef, int) (ChangeRequest, error) {
	return ChangeRequest{HeadSHA: headSha}, nil
}

func (s *storingProvider) ListComments(ctx context.Context, _ RepoRef, _ int) ([]Comment, error) {
	s.mu.Lock()
	res := append([]Comment(nil), s.comments...)
	s.mu.Unlock()
	select {
	case <-time.After(s.listDelay):
		return res, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *storingProvider) CreateComment(_ context.Context, _ RepoRef, _ int, body string) (Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.createErrAfter > 0 && len(s.comments) >= s.createErrAfter {
		return Comment{}, errors.New("rate limited")
	}
	c := Comment{ID: int64(len(s.comments) + 1), Body: body}
	s.comments = append(s.comments, c)
	return c, nil
}

func (s *storingProvider) UpdateComment(_ context.Context, _ RepoRef, _ int, id int64, body string) (Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updates++
	s.comments[id-1].Body = body
	return s.comments[id-1], nil
}

func (s *storingProvider) CurrentUser(context.Context) (string, error) { return "", nil }

// The newer run arrives while the older one is between listing and creating,
// which is how duplicates came about. It must wait, then edit. The older run
// takes 25s of its 30s budget, and the newer one needs 25s as well: it only
// succeeds because its budget starts after the wait.
func TestRunWaitsThenEdits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &storingProvider{listDelay: 25 * time.Second}
		post := func(r *Run, body string) {
			defer r.Done()
			if _, err := r.PostComments(30*time.Second, headSha, []string{body}); err != nil {
				t.Errorf("%s run: PostComments() err'd: %v", body, err)
			}
		}
		older, newer := StartRun(p, repo, 1, "", ""), StartRun(p, repo, 1, "", "")
		var wg sync.WaitGroup
		wg.Go(func() { post(older, "old") })
		time.Sleep(time.Second)
		wg.Go(func() { post(newer, "new") })
		wg.Wait()

		if len(p.comments) != 1 || p.updates != 1 {
			t.Fatalf("%d comments and %d updates, want the newer run to edit the only comment", len(p.comments), p.updates)
		}
		if p.comments[0].Body != comment.Wrap("new") {
			t.Errorf("comment = %q, want the newer run's body", p.comments[0].Body)
		}
	})
	if len(runs) != 0 {
		t.Errorf("%d change requests still tracked after every run ended", len(runs))
	}
}

func TestRunOlderDoesNotOverwriteNewer(t *testing.T) {
	p := &storingProvider{}
	older, newer := StartRun(p, repo, 1, "", ""), StartRun(p, repo, 1, "", "")
	defer older.Done()
	defer newer.Done()
	if _, err := newer.PostComments(time.Minute, headSha, []string{"new"}); err != nil {
		t.Fatal(err)
	}
	// no bodies would outdate the newer run's comment
	if got, err := older.PostComments(time.Minute, headSha, nil); err != nil || got != nil {
		t.Errorf("older run: PostComments() = %v, %v; want a silent no-op", got, err)
	}
	if p.comments[0].Body != comment.Wrap("new") {
		t.Errorf("comment = %q, want the newer run's body", p.comments[0].Body)
	}
}

func TestRunOlderDoesNotOverwritePartialNewer(t *testing.T) {
	p := &storingProvider{createErrAfter: 1}
	older, newer := StartRun(p, repo, 1, "", ""), StartRun(p, repo, 1, "", "")
	defer older.Done()
	defer newer.Done()
	if _, err := newer.PostComments(time.Minute, headSha, []string{"new 1", "new 2"}); err == nil {
		t.Fatal("PostComments() swallowed a create error")
	}
	_, _ = older.PostComments(time.Minute, headSha, []string{"old"})
	if p.comments[0].Body != comment.Wrap("new 1") {
		t.Errorf("comment = %q, want the newer run's body", p.comments[0].Body)
	}
}

// A run that posted nothing must not suppress an older one: a later event can
// be for an old commit (eg: a redelivered webhook), or its API calls can fail.
func TestRunThatPostedNothingDoesNotSuppressOlder(t *testing.T) {
	p := &storingProvider{}
	older, stale, failed := StartRun(p, repo, 1, "", ""), StartRun(p, repo, 1, "", ""), StartRun(p, repo, 1, "", "")
	defer older.Done()
	defer stale.Done()
	defer failed.Done()
	_, _ = stale.PostComments(time.Minute, "1111111111111111111111111111111111111111", []string{"stale"})
	p.listDelay = time.Second
	if _, err := failed.PostComments(time.Millisecond, headSha, []string{"failed"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("PostComments() past its budget = %v, want the deadline error", err)
	}
	p.listDelay = 0
	_, _ = older.PostComments(time.Minute, headSha, []string{"head"})
	if len(p.comments) != 1 || p.comments[0].Body != comment.Wrap("head") {
		t.Errorf("comments = %v, want the older run's only", p.comments)
	}
}

func TestRunDoesNotBlockOtherChangeRequests(t *testing.T) {
	p := &storingProvider{}
	holder, other := StartRun(p, repo, 1, "", ""), StartRun(p, repo, 2, "", "")
	defer holder.Done()
	defer other.Done()
	holder.state.posting <- struct{}{}
	defer func() { <-holder.state.posting }()
	if _, err := other.PostComments(time.Minute, headSha, []string{"x"}); err != nil || len(p.comments) != 1 {
		t.Errorf("other change request: err=%v comments=%d, want 1 comment", err, len(p.comments))
	}
}

func TestStartRunDropsDuplicate(t *testing.T) {
	p := &storingProvider{}
	first := StartRun(p, repo, 1, headSha, "main")
	if first == nil {
		t.Fatal("StartRun() dropped the first run")
	}
	if StartRun(p, repo, 1, headSha, "main") != nil {
		t.Error("StartRun() started a second run for the same commit and base")
	}
	for name, r := range map[string]*Run{
		"another change request": StartRun(p, repo, 2, headSha, "main"),
		"another commit":         StartRun(p, repo, 1, "1111111111111111111111111111111111111111", "main"),
		"another base":           StartRun(p, repo, 1, headSha, "parent"),
		"no sha":                 StartRun(p, repo, 1, "", "main"),
		"no sha, again":          StartRun(p, repo, 1, "", "main"),
	} {
		if r == nil {
			t.Errorf("StartRun() dropped a run for %s", name)
			continue
		}
		r.Done()
	}
	first.Done()
	again := StartRun(p, repo, 1, headSha, "main")
	if again == nil {
		t.Fatal("StartRun() dropped a run although the earlier one had ended")
	}
	again.Done()
	if len(runs) != 0 {
		t.Errorf("%d change requests still tracked after every run ended", len(runs))
	}
}
