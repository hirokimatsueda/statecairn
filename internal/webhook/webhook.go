// Package webhook receives GitHub's webhook deliveries.
// A delivery is processed only if
// its X-Hub-Signature-256 matches, compared in constant time; each
// delivery ID is taken once, so a redelivery does nothing; only the fields
// the processing needs are kept; and the answer comes at once,
// the processing later from a queue (Worker), since GitHub waits ten
// seconds at most.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// Path is where GitHub delivers, apart from the CLI's routes so that it
// can have an ingress of its own.
const Path = "/webhooks/github"

// AppsPath is where a project App delivers: AppsPath followed by the App's
// name. Each App has a
// path of its own, so its deliveries are checked with its secret without
// trusting anything in the request first.
const AppsPath = "/webhooks/github/apps/"

// AppsPattern is AppsPath as a pattern of net/http's ServeMux.
const AppsPattern = AppsPath + "{name}"

// MaxBody is the largest body read: GitHub caps payloads at 25 MB and
// does not deliver larger ones.
const MaxBody = 25 << 20

var deliveryPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// Verify reports whether signature, the X-Hub-Signature-256 header, is
// the HMAC-SHA256 of body under secret. Only the sha256= form is taken.
func Verify(secret, body []byte, signature string) bool {
	hexSum, ok := strings.CutPrefix(signature, "sha256=")
	if !ok {
		return false
	}
	got, err := hex.DecodeString(hexSum)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// Event is what is kept of a pull_request or push delivery.
type Event struct {
	InstallationID int64  `json:"installation_id"`
	RepoID         int64  `json:"repo_id"`
	RepoFullName   string `json:"repo_full_name"`
	SenderID       int64  `json:"sender_id"`
	SenderLogin    string `json:"sender_login"`

	// pull_request
	Action       string `json:"action,omitempty"`
	PRNumber     int    `json:"pr_number,omitempty"`
	HeadSHA      string `json:"head_sha,omitempty"`
	HeadRef      string `json:"head_ref,omitempty"`
	HeadRepoID   *int64 `json:"head_repo_id,omitempty"` // nil: head.repo was null
	HeadRepoFork bool   `json:"head_repo_fork,omitempty"`
	BaseRef      string `json:"base_ref,omitempty"`
	BaseRepoID   int64  `json:"base_repo_id,omitempty"`

	// push
	Ref     string `json:"ref,omitempty"`
	After   string `json:"after,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
	Forced  bool   `json:"forced,omitempty"`

	// DeliveryID is set by the worker from the event's delivery; it is not
	// stored in the payload.
	DeliveryID string `json:"-"`
}

// payload is the part of GitHub's payload that is read.
type payload struct {
	Action       string `json:"action"`
	Number       int    `json:"number"`
	Installation *struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Repository *struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	} `json:"repository"`
	Sender *struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	} `json:"sender"`
	PullRequest *struct {
		Head struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo *struct {
				ID   int64 `json:"id"`
				Fork bool  `json:"fork"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			Repo struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"base"`
	} `json:"pull_request"`
	Ref     string `json:"ref"`
	After   string `json:"after"`
	Deleted bool   `json:"deleted"`
	Forced  bool   `json:"forced"`
}

// prActions are the pull_request actions that lead to a plan. A
// merge reaches the tracked branch as a push.
var prActions = map[string]bool{"opened": true, "synchronize": true, "reopened": true, "ready_for_review": true}

// errSkip marks a delivery that is verified but not processed.
var errSkip = errors.New("webhook: not processed")

// extract reads the fields of event that are kept, or errSkip for an
// event that is not processed.
func extract(event string, body []byte) (Event, error) {
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return Event{}, err
	}
	if p.Installation == nil || p.Repository == nil || p.Sender == nil || p.Installation.ID <= 0 || p.Repository.ID <= 0 {
		return Event{}, errSkip
	}
	e := Event{InstallationID: p.Installation.ID, RepoID: p.Repository.ID, RepoFullName: p.Repository.FullName,
		SenderID: p.Sender.ID, SenderLogin: p.Sender.Login}
	switch event {
	case "pull_request":
		if !prActions[p.Action] || p.PullRequest == nil {
			return Event{}, errSkip
		}
		pr := p.PullRequest
		e.Action, e.PRNumber, e.HeadSHA, e.HeadRef = p.Action, p.Number, pr.Head.SHA, pr.Head.Ref
		e.BaseRef, e.BaseRepoID = pr.Base.Ref, pr.Base.Repo.ID
		if pr.Head.Repo != nil {
			id := pr.Head.Repo.ID
			e.HeadRepoID, e.HeadRepoFork = &id, pr.Head.Repo.Fork
		}
	case "push":
		// Only branches are tracked; a deleted branch has nothing to apply.
		if !strings.HasPrefix(p.Ref, "refs/heads/") || p.Deleted {
			return Event{}, errSkip
		}
		e.Ref, e.After, e.Deleted, e.Forced = p.Ref, p.After, p.Deleted, p.Forced
	default:
		return Event{}, errSkip
	}
	return e, nil
}

// Bodies are read before the signature can be checked, so that anyone can
// make the server read them: at most MaxReading at once, each within
// readWithin. GitHub gives up after ten seconds,
// so a slower body is not GitHub's.
const (
	MaxReading = 4
	readWithin = 10 * time.Second
)

// Handler serves Path for the main App (the one of sign-in), and
// AppsPattern for project Apps. A delivery verified with an App's secret
// queues events only for the links made through that App's installations.
type Handler struct {
	DB     db.Querier
	Secret []byte
	// Apps gives a project App's webhook secret by its name; nil serves no
	// project App.
	Apps   func(name string) (secret []byte, ok bool)
	Logger *slog.Logger

	once    sync.Once
	reading chan struct{}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	logger := h.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	ctx := r.Context()
	// The App is known from the path alone, before the body is read. An
	// unknown name is answered like any unserved path.
	secret, app := h.Secret, (*string)(nil)
	if name := r.PathValue("name"); name != "" {
		s, ok := []byte(nil), false
		if h.Apps != nil {
			s, ok = h.Apps(name)
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		secret, app = s, &name
		logger = logger.With("app", name)
	}
	h.once.Do(func() { h.reading = make(chan struct{}, MaxReading) })
	select {
	case h.reading <- struct{}{}:
	default:
		logger.WarnContext(ctx, "webhook: too many deliveries being read; refused")
		w.Header().Set("Retry-After", "10")
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	// A deadline that cannot be set (a test's recorder) leaves the server's
	// read timeout.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(readWithin))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	<-h.reading
	if err != nil {
		http.Error(w, "the body could not be read", http.StatusRequestEntityTooLarge)
		return
	}
	// Unauthenticated requests are logged, not audited: anyone can send
	// them (threat-model RR-11 is about authenticated principals).
	if len(secret) == 0 || !Verify(secret, body, r.Header.Get("X-Hub-Signature-256")) {
		logger.WarnContext(ctx, "webhook: signature mismatch or missing", "has_sha256", r.Header.Get("X-Hub-Signature-256") != "")
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	event, delivery := r.Header.Get("X-GitHub-Event"), r.Header.Get("X-GitHub-Delivery")
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if !deliveryPattern.MatchString(delivery) || event == "" || len(event) > 64 || mt != "application/json" {
		http.Error(w, "a JSON delivery with X-GitHub-Event and X-GitHub-Delivery is expected", http.StatusBadRequest)
		return
	}
	if event == "ping" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	e, err := extract(event, body)
	switch {
	case errors.Is(err, errSkip):
	case err != nil:
		http.Error(w, "the payload is not JSON", http.StatusBadRequest)
		return
	}
	status, err := h.record(ctx, delivery, event, e, err == nil, app)
	if err != nil {
		logger.ErrorContext(ctx, "webhook: recording a delivery failed", "delivery", delivery, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(status)
}

// record takes delivery once. An event of a repository mapped to a
// workspace through the same installation, of the App whose secret
// verified it (app; nil for the main App), is queued; anything else is
// ignored. It answers 202 for a queued event and 204
// otherwise, a redelivery included.
func (h *Handler) record(ctx context.Context, delivery, event string, e Event, processable bool, app *string) (int, error) {
	status := http.StatusNoContent
	err := pgx.BeginFunc(ctx, h.DB, func(tx pgx.Tx) error {
		var orgID *string
		if processable {
			// The installation must be the one the mapping was made through,
			// so that another installation cannot speak for the repository,
			// and it must be the verifying App's, so that one App's secret
			// cannot speak for another App.
			err := tx.QueryRow(ctx, `SELECT w.organization_id FROM workspace_vcs v JOIN workspaces w ON w.id = v.workspace_id
JOIN github_installations i ON i.installation_id = v.installation_id
WHERE v.repo_id = $1 AND v.installation_id = $2 AND i.app IS NOT DISTINCT FROM $3 ORDER BY w.organization_id LIMIT 1`,
				e.RepoID, e.InstallationID, app).Scan(&orgID)
			if errors.Is(err, pgx.ErrNoRows) {
				processable = false
			} else if err != nil {
				return err
			}
		}
		outcome := "ignored"
		if processable {
			outcome = "queued"
		}
		tag, err := tx.Exec(ctx, `INSERT INTO github_deliveries (delivery_id, event, outcome) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			delivery, event, outcome)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 || !processable {
			return nil // a redelivery, or nothing to do
		}
		doc, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO github_events (delivery_id, event, payload) VALUES ($1, $2, $3)`, delivery, event, doc); err != nil {
			return err
		}
		status = http.StatusAccepted
		org := ""
		if orgID != nil {
			org = *orgID
		}
		details := map[string]any{"event": event, "action": e.Action, "repo_id": e.RepoID, "sender_login": e.SenderLogin}
		if app != nil {
			details["app"] = *app
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: org, PrincipalID: audit.System, Action: "github.webhook",
			TargetType: "github_delivery", TargetID: delivery, Outcome: audit.Success, Details: details})
	})
	return status, err
}
