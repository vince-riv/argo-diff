package github

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-github/v93/github"

	"github.com/vince-riv/argo-diff/internal/scm"
	"github.com/vince-riv/argo-diff/internal/webhook"
)

// Webhook payload fixtures, under github_testdata/webhook/ (readFileToByteArray
// is in comment_test.go).
const payloadPrClose = "webhook/payload-pr-close.json"
const payloadPrOpen = "webhook/payload-pr-open.json"
const payloadPrSync = "webhook/payload-pr-sync.json"
const payloadPrEditedBase = "webhook/payload-pr-edited-base.json"
const payloadPrEditedTitle = "webhook/payload-pr-edited-title.json"
const payloadCommentCreated = "webhook/payload-comment-created.json"
const payloadCommentCreatedArgoDiff = "webhook/payload-comment-argodiff-created.json"

func TestLoadPullRequestEvents(t *testing.T) {
	var result webhook.EventInfo
	payloadFiles := []string{payloadPrClose, payloadPrOpen, payloadPrSync, payloadPrEditedBase, payloadPrEditedTitle}
	for _, payloadFile := range payloadFiles {
		payload, filePath, err := readFileToByteArray(payloadFile)
		if err != nil {
			t.Errorf("Failed to read %s: %v", payloadFile, err)
		}
		result, err = ProcessPullRequest(payload)
		if err != nil {
			t.Errorf("Failed to load payload from %s: %v", filePath, err)
		}
		if payloadFile == payloadPrClose || payloadFile == payloadPrEditedTitle {
			if !result.Ignore {
				t.Errorf("ProcessPullRequest() Expected to ignore this event. Payload %s", filePath)
			}
		} else {
			if result.Ignore {
				t.Errorf("ProcessPullRequest() Expected to NOT ignroe this event. Payload %s", filePath)
			}
			if result.RepoOwner == "" || result.RepoName == "" || result.RepoDefaultRef == "" || result.Sha == "" || result.PrNum < 1 || result.ChangeRef == "" || result.BaseRef == "" {
				t.Errorf("ProcessPullRequest() Result has at least one empty value: %+v; Payload %s", result, filePath)
			}
			if result.RepoDefaultRef == result.ChangeRef {
				t.Errorf("ProcessPullRequest() ChangeRef is the same as DefaultRef")
			}
			if result.Refresh {
				t.Errorf("ProcessPullRequest() Expected to NOT set refresh flag. Payload %s", filePath)
			}
		}
	}
}

// TestPullRequestBaseRetarget covers the case where GitHub retargets a PR onto a new
// base branch (an "edited" action with changes.base.ref.from set) after the PR's original base
// branch merges. TestLoadPullRequestEvents already checks Ignore/Refresh/non-empty fields for
// this fixture; this test adds the one assertion that is specific to a retarget: BaseRef must
// reflect the new base, not just be non-empty or merely different from the old one.
func TestPullRequestBaseRetarget(t *testing.T) {
	payload, filePath, err := readFileToByteArray(payloadPrEditedBase)
	if err != nil {
		t.Fatalf("Failed to read %s: %v", payloadPrEditedBase, err)
	}
	result, err := ProcessPullRequest(payload)
	if err != nil {
		t.Fatalf("Failed to load payload from %s: %v", filePath, err)
	}
	if result.BaseRef != "main" {
		t.Errorf("ProcessPullRequest() Expected BaseRef to be the new base 'main', got %q. Payload %s", result.BaseRef, filePath)
	}
}

func TestLoadCommentEvent(t *testing.T) {
	var result webhook.EventInfo
	// const payloadCommentCreated = "payload-comment-created.json"
	// const payloadCommentCreatedArgoDiff = "payload-comment-argodiff-created.json"
	payloadFiles := []string{payloadCommentCreated, payloadCommentCreatedArgoDiff}
	for _, payloadFile := range payloadFiles {
		payload, filePath, err := readFileToByteArray(payloadFile)
		if err != nil {
			t.Errorf("Failed to read %s: %v", payloadFile, err)
		}
		if err != nil {
			t.Errorf("Failed to read %s: %v", payloadCommentCreated, err)
		}
		result, err = ProcessComment(payload)
		if err != nil {
			t.Errorf("Failed to load payload from %s: %v", filePath, err)
		}
		if result.RepoOwner == "" || result.RepoName == "" || result.RepoDefaultRef == "" || result.PrNum < 1 {
			t.Errorf("ProcessComment() Result has at least one empty value: %+v; Payload %s", result, filePath)
		}
		if payloadFile == payloadCommentCreated {
			if !result.Ignore {
				t.Errorf("ProcessComment() Expected to ignore this event. Payload %s", filePath)
			}
			if result.Refresh {
				t.Errorf("ProcessComment() Expected to NOT set refresh flag. Payload %s", filePath)
			}
		}
		if payloadFile == payloadCommentCreatedArgoDiff {
			if result.Ignore {
				t.Errorf("ProcessComment() Expected to NOT ignore this event. Payload %s", filePath)
			}
			if !result.Refresh {
				t.Errorf("ProcessComment() Expected to set refresh flag. Payload %s", filePath)
			}
		}
	}
}

func TestWebhookHandler(t *testing.T) {
	origSecret := webhookSecret
	t.Cleanup(func() { webhookSecret = origSecret })
	webhookSecret = testSecret
	h := WebhookHandler{}

	headers := http.Header{}
	headers.Set(eventHeader, "ping")
	headers.Set(signatureHeader, "sha256="+pingSig)
	if err := h.Verify(headers, []byte(pingPayload)); err != nil {
		t.Errorf("Verify() rejected a correctly signed ping: %v", err)
	}
	headers.Set(signatureHeader, "sha256="+strings.Repeat("f", 64))
	if err := h.Verify(headers, []byte(pingPayload)); err == nil {
		t.Error("Verify() accepted a bad signature")
	}
	if evt, err := h.Parse(headers, []byte(pingPayload)); err != nil || evt.Kind != scm.WebhookPing || evt.Name != "ping" {
		t.Errorf("Parse(ping) = %+v, %v; want a ping", evt, err)
	}

	headers.Set(eventHeader, "push")
	if evt, _ := h.Parse(headers, []byte("{}")); evt.Kind != scm.WebhookIgnored {
		t.Errorf("Parse(push) kind = %v, want WebhookIgnored", evt.Kind)
	}

	payload, _, err := readFileToByteArray(payloadPrOpen)
	if err != nil {
		t.Fatal(err)
	}
	headers.Set(eventHeader, "pull_request")
	evt, err := h.Parse(headers, payload)
	if err != nil || evt.Kind != scm.WebhookChange || evt.Info.Ignore || evt.Info.Provider != "github" {
		t.Errorf("Parse(pull_request opened) = %+v, %v; want an actionable github change", evt, err)
	}

	payload, _, err = readFileToByteArray(payloadCommentCreatedArgoDiff)
	if err != nil {
		t.Fatal(err)
	}
	headers.Set(eventHeader, "issue_comment")
	evt, err = h.Parse(headers, payload)
	if err != nil || evt.Kind != scm.WebhookChange || !evt.Info.Refresh || evt.Info.Provider != "github" {
		t.Errorf("Parse(issue_comment argo diff) = %+v, %v; want a github refresh", evt, err)
	}
}

// stackedPayload derives a pull_request payload from the synchronize fixture: the given action and
// PR base, plus a pull_request.stack object when stackBase is not empty.
func stackedPayload(t *testing.T, action, base, stackBase string) []byte {
	t.Helper()
	payload, _, err := readFileToByteArray(payloadPrSync)
	if err != nil {
		t.Fatalf("Failed to read %s: %v", payloadPrSync, err)
	}
	var evt map[string]any
	if err := json.Unmarshal(payload, &evt); err != nil {
		t.Fatal(err)
	}
	evt["action"] = action
	pr := evt["pull_request"].(map[string]any)
	pr["base"].(map[string]any)["ref"] = base
	pr["stack"] = nil
	if stackBase != "" {
		pr["stack"] = map[string]any{
			"id": 1, "number": 4, "position": 2, "size": 2,
			"base": map[string]any{"ref": stackBase, "sha": "762466c0ad1c0ad4f91929a38152199ef9523037"},
		}
	}
	out, err := json.Marshal(evt)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPullRequestStack(t *testing.T) {
	tests := []struct {
		name, action, base, stackBase string
		wantIgnore                    bool
		wantBaseRef                   string
	}{
		{"upper PR added to stack", "stacked", "parent", "main", false, "main"},
		{"upper PR synchronized", "synchronize", "parent", "main", false, "main"},
		{"upper PR opened in stack", "opened", "parent", "main", false, "main"},
		{"stack on a non-default branch", "stacked", "parent", "release", false, "release"},
		{"bottom PR added to stack", "stacked", "main", "main", true, ""},
		{"stacked without stack object", "stacked", "parent", "", true, ""},
		{"upper PR closed", "closed", "parent", "main", true, ""},
		{"non-default base outside a stack", "synchronize", "parent", "", false, "parent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ProcessPullRequest(stackedPayload(t, tt.action, tt.base, tt.stackBase))
			if err != nil {
				t.Fatal(err)
			}
			if got.Ignore != tt.wantIgnore || got.BaseRef != tt.wantBaseRef {
				t.Errorf("got Ignore=%t BaseRef=%q, want Ignore=%t BaseRef=%q", got.Ignore, got.BaseRef, tt.wantIgnore, tt.wantBaseRef)
			}
		})
	}
}

// A retarget inside a stack leaves the effective base unchanged, but it still runs: the merge that
// caused it may change the live state.
func TestPullRequestStackRetarget(t *testing.T) {
	var evt map[string]any
	if err := json.Unmarshal(stackedPayload(t, "edited", "main", "main"), &evt); err != nil {
		t.Fatal(err)
	}
	evt["changes"] = map[string]any{"base": map[string]any{"ref": map[string]any{"from": "parent"}}}
	payload, err := json.Marshal(evt)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ProcessPullRequest(payload)
	if err != nil || got.Ignore || got.BaseRef != "main" {
		t.Errorf("Ignore=%t BaseRef=%q err=%v, want a run against main", got.Ignore, got.BaseRef, err)
	}
}

func TestPullRequestStackDisabled(t *testing.T) {
	for _, val := range []string{"true", " TRUE "} {
		t.Setenv("ARGO_DIFF_DISABLE_GITHUB_STACKS", val)
		got, err := ProcessPullRequest(stackedPayload(t, "stacked", "parent", "main"))
		if err != nil || !got.Ignore {
			t.Errorf("%q: stacked event: Ignore=%t err=%v, want it ignored", val, got.Ignore, err)
		}
		got, err = ProcessPullRequest(stackedPayload(t, "synchronize", "parent", "main"))
		if err != nil || got.Ignore || got.BaseRef != "parent" {
			t.Errorf("%q: synchronize event: Ignore=%t BaseRef=%q err=%v, want base parent", val, got.Ignore, got.BaseRef, err)
		}
	}
	t.Setenv("ARGO_DIFF_DISABLE_GITHUB_STACKS", "false")
	if got, _ := ProcessPullRequest(stackedPayload(t, "stacked", "parent", "main")); got.Ignore || got.BaseRef != "main" {
		t.Errorf("false: Ignore=%t BaseRef=%q, want base main", got.Ignore, got.BaseRef)
	}
}

// A refresh (an "argo diff" comment, or GitHub Actions) resolves the base from the API instead.
func TestChangeRequestFromPullStack(t *testing.T) {
	pr := &github.PullRequest{Base: &github.PullRequestBranch{Ref: new("parent")}}
	if got := changeRequestFromPull(pr, 2).BaseRef; got != "parent" {
		t.Errorf("outside a stack: BaseRef = %q, want parent", got)
	}
	pr.Stack = &github.PullRequestStack{Base: &github.PullRequestStackBase{Ref: "main"}}
	if got := changeRequestFromPull(pr, 2).BaseRef; got != "main" {
		t.Errorf("in a stack: BaseRef = %q, want main", got)
	}
	t.Setenv("ARGO_DIFF_DISABLE_GITHUB_STACKS", "true")
	if got := changeRequestFromPull(pr, 2).BaseRef; got != "parent" {
		t.Errorf("stack support disabled: BaseRef = %q, want parent", got)
	}
}
