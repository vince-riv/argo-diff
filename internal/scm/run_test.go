package scm

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/vince-riv/argo-diff/internal/comment"
)

// storingCommenter keeps the comments it creates, so a later run can find them.
type storingCommenter struct {
	mu       sync.Mutex
	comments []Comment
	// listed runs after each ListComments() snapshot, to widen the window
	// between listing and creating
	listed func()
}

func (s *storingCommenter) GetChangeRequest(context.Context, RepoRef, int) (ChangeRequest, error) {
	return ChangeRequest{HeadSHA: headSha}, nil
}

func (s *storingCommenter) ListComments(context.Context, RepoRef, int) ([]Comment, error) {
	s.mu.Lock()
	res := append([]Comment(nil), s.comments...)
	s.mu.Unlock()
	if s.listed != nil {
		s.listed()
	}
	return res, nil
}

func (s *storingCommenter) CreateComment(_ context.Context, _ RepoRef, _ int, body string) (Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := Comment{ID: int64(len(s.comments) + 1), Body: body}
	s.comments = append(s.comments, c)
	return c, nil
}

func (s *storingCommenter) UpdateComment(_ context.Context, _ RepoRef, _ int, id int64, body string) (Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.comments[id-1].Body = body
	return s.comments[id-1], nil
}

func (s *storingCommenter) CurrentUser(context.Context) (string, error) { return "", nil }

func TestRunConcurrentPostsShareOneComment(t *testing.T) {
	c := &storingCommenter{listed: func() { time.Sleep(20 * time.Millisecond) }}
	var wg sync.WaitGroup
	for range 4 {
		r := StartRun("fake", repo, 1)
		wg.Go(func() {
			defer r.Done()
			if _, err := r.PostComments(context.Background(), c, headSha, []string{"diff"}); err != nil {
				t.Errorf("PostComments() err'd: %v", err)
			}
		})
	}
	wg.Wait()
	if len(c.comments) != 1 {
		t.Errorf("4 concurrent runs left %d comments, want 1", len(c.comments))
	}
	if len(runs) != 0 {
		t.Errorf("%d change requests still tracked after every run ended", len(runs))
	}
}

func TestRunOlderDoesNotOverwriteNewer(t *testing.T) {
	c := &storingCommenter{}
	older, newer := StartRun("fake", repo, 1), StartRun("fake", repo, 1)
	defer older.Done()
	defer newer.Done()
	if _, err := newer.PostComments(context.Background(), c, headSha, []string{"new"}); err != nil {
		t.Fatal(err)
	}
	// no bodies would outdate the newer run's comment
	if got, err := older.PostComments(context.Background(), c, headSha, nil); err != nil || got != nil {
		t.Errorf("older run: PostComments() = %v, %v; want a silent no-op", got, err)
	}
	if c.comments[0].Body != comment.Wrap("new") {
		t.Errorf("comment = %q, want the newer run's body", c.comments[0].Body)
	}
}

// A later event can be for an old commit (eg: a redelivered webhook). It posts
// nothing, so it must not suppress the run that is for the head.
func TestRunNotHeadDoesNotSuppressOlder(t *testing.T) {
	c := &storingCommenter{}
	older, newer := StartRun("fake", repo, 1), StartRun("fake", repo, 1)
	defer older.Done()
	defer newer.Done()
	_, _ = newer.PostComments(context.Background(), c, "1111111111111111111111111111111111111111", []string{"stale"})
	_, _ = older.PostComments(context.Background(), c, headSha, []string{"head"})
	if len(c.comments) != 1 || c.comments[0].Body != comment.Wrap("head") {
		t.Errorf("comments = %v, want the head run's only", c.comments)
	}
}

func TestRunWaitHonorsContext(t *testing.T) {
	c := &storingCommenter{}
	holder, waiter, other := StartRun("fake", repo, 1), StartRun("fake", repo, 1), StartRun("fake", repo, 2)
	defer holder.Done()
	defer waiter.Done()
	defer other.Done()
	holder.state.posting <- struct{}{}
	defer func() { <-holder.state.posting }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := waiter.PostComments(ctx, c, headSha, []string{"x"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("PostComments() = %v, want the deadline error", err)
	}
	// another change request is not blocked
	if _, err := other.PostComments(context.Background(), c, headSha, []string{"x"}); err != nil || len(c.comments) != 1 {
		t.Errorf("other change request: err=%v comments=%d, want 1 comment", err, len(c.comments))
	}
}
