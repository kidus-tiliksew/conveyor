package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// The GitHub webhook receiver (component-http-api, GitHub webhook receiver;
// feature-quiet-idle-runtime; req-quiet-idle-runtime AC-3.1 to AC-3.3;
// DEC-99(5)). GitHub authenticates each delivery with an HMAC-SHA256
// signature over the raw body under the workspace's webhook secret, so the
// route reads no credential. The secret never reaches a log line, event, or
// response.

// GitHubWebhookApplier applies an accepted delivery asynchronously.
type GitHubWebhookApplier interface {
	Submit(github.WebhookDelivery)
}

// maxGitHubWebhookBody is GitHub's delivery size cap.
const maxGitHubWebhookBody = 25 << 20

// GitHubWebhookActor is the system actor deliveries are recorded and
// applied under.
const GitHubWebhookActor = "github-webhook"

// gitHubInstallationEvent is the event GitHub sends to every App about its own
// installations.
const gitHubInstallationEvent = "installation"

// installationFactsForgetTimeout bounds the removal of a receipt after a failed
// write, which must run even when GitHub has already closed the request.
const installationFactsForgetTimeout = 15 * time.Second

func (s *Server) receiveGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	workspace := strings.TrimSpace(chi.URLParam(r, "workspace"))
	if s.GitHubWebhooks == nil || s.GitHubWebhookApplier == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "github_webhook_unavailable"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxGitHubWebhookBody+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body"})
		return
	}
	if len(body) > maxGitHubWebhookBody {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body_too_large"})
		return
	}
	ctx := store.WithWorkspace(store.WithActor(r.Context(), store.SystemActor(GitHubWebhookActor)), workspace)
	event := strings.TrimSpace(r.Header.Get("X-GitHub-Event"))
	// The App connection is read before the secret. If the App is replaced in
	// between, the message then belongs to the earlier connection, and the write
	// below changes nothing. A failed read waits until the signature is checked,
	// so an unsigned caller learns nothing from it.
	var connection core.WorkspaceGitHubAppStatus
	var connectionErr error
	installationMessage := event == gitHubInstallationEvent && s.WorkspaceGitHubApps != nil
	if installationMessage && workspace != "" {
		connection, connectionErr = s.WorkspaceGitHubApps.GetWorkspaceGitHubAppStatus(ctx, workspace)
	}
	// The receipt time is taken before the secret is read. If the App is replaced
	// in between, its connection is then later than this receipt, and the
	// delivery does not count for the new App.
	received := time.Now().UTC()
	secret := ""
	// verified is the App connection that the secret belongs to.
	var verified time.Time
	if workspace != "" {
		secret, verified, err = s.GitHubWebhooks.GetWorkspaceGitHubWebhookSecretForUse(ctx, workspace)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.logGitHubWebhookFailure(ctx, r, workspace, "", "", "read webhook secret", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
			return
		}
	}
	// A missing workspace or secret answers like a wrong signature, so the
	// route is no workspace-existence oracle.
	if secret == "" || !validGitHubSignature(secret, body, r.Header.Get("X-Hub-Signature-256")) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_signature"})
		return
	}
	deliveryID := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	if deliveryID == "" || event == "" || len(deliveryID) > 255 || len(event) > 255 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "delivery_headers_required"})
		return
	}
	if connectionErr != nil {
		s.logGitHubWebhookFailure(ctx, r, workspace, deliveryID, event, "read App connection", connectionErr)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
		return
	}
	// The delivery belongs to the workspace's run before it is recorded. An
	// archive from here on ends its background work, also after a restore. An
	// installation message starts none.
	var run store.WorkspaceRun
	if event != gitHubInstallationEvent {
		var live bool
		if run, live, err = s.acceptWebhookRun(ctx, workspace); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
			return
		} else if !live {
			// As for every delivery of an archived workspace, nothing is
			// recorded, so GitHub can send it again after the restore.
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_signature"})
			return
		}
	}
	accepted, err := s.GitHubWebhooks.RecordGitHubWebhookDelivery(ctx, workspace, deliveryID, event, received, verified)
	if err != nil {
		s.logGitHubWebhookFailure(ctx, r, workspace, deliveryID, event, "record delivery", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
		return
	}
	if !accepted {
		// A redelivery of a recorded delivery applies nothing (AC-3.3).
		log.Printf("GitHub webhook: workspace=%s delivery=%s event=%s duplicate", workspace, deliveryID, event)
		writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate"})
		return
	}
	if event == gitHubInstallationEvent {
		if installationMessage && !s.recordInstallationMessage(ctx, r, workspace, deliveryID, connection, body) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
			return
		}
		log.Printf("GitHub webhook: workspace=%s delivery=%s event=%s accepted", workspace, deliveryID, event)
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
		return
	}
	s.GitHubWebhookApplier.Submit(github.WebhookDelivery{Workspace: workspace, ID: deliveryID, Event: event, Body: body, ReceivedAt: received, Carry: func(ctx context.Context) context.Context { return store.WithWorkspaceRun(ctx, run) }})
	log.Printf("GitHub webhook: workspace=%s delivery=%s event=%s accepted", workspace, deliveryID, event)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

// acceptWebhookRun reads the run that accepts a delivery. live is false for an
// archived workspace.
func (s *Server) acceptWebhookRun(ctx context.Context, workspace string) (run store.WorkspaceRun, live bool, err error) {
	archives, ok := s.workspaceArchives()
	if !ok {
		return store.WorkspaceRun{}, true, nil
	}
	run, open, err := store.AcceptWorkspaceRun(ctx, archives, workspace)
	switch refusal := workspaceOpenRefusal(open, err); {
	case errors.Is(refusal, errWorkspaceNotVisible):
		return store.WorkspaceRun{}, false, nil
	case refusal != nil:
		return store.WorkspaceRun{}, false, refusal
	}
	return run, true, nil
}

// recordInstallationMessage records the account name and the events of an
// accepted installation message, and acts on nothing else in it. It reports
// false when the write failed. The receipt is then removed, so that GitHub's
// redelivery of the same message is accepted and applied. A message this App or
// installation cannot use keeps its receipt and records nothing.
func (s *Server) recordInstallationMessage(ctx context.Context, r *http.Request, workspace, deliveryID string, connection core.WorkspaceGitHubAppStatus, body []byte) bool {
	var message struct {
		Installation struct {
			ID      int64 `json:"id"`
			AppID   int64 `json:"app_id"`
			Account struct {
				Login string `json:"login"`
			} `json:"account"`
			// A missing or null list stays nil, which means unknown.
			Events []string `json:"events"`
		} `json:"installation"`
	}
	if json.Unmarshal(body, &message) != nil {
		return true
	}
	installation := message.Installation
	if !connection.Connected || installation.ID <= 0 || installation.AppID != connection.AppID {
		return true
	}
	if connection.InstallationID != 0 && connection.InstallationID != installation.ID {
		return true
	}
	err := s.WorkspaceGitHubApps.RecordGitHubInstallationFacts(ctx, workspace, core.GitHubInstallationFacts{
		AppID: connection.AppID, ConnectedAt: connection.ConnectedAt, BeforeSetup: connection.InstallationID == 0,
		InstallationID: installation.ID, Account: installation.Account.Login, Events: installation.Events,
	})
	if err == nil {
		return true
	}
	s.logGitHubWebhookFailure(ctx, r, workspace, deliveryID, gitHubInstallationEvent, "record installation values", err)
	forgetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installationFactsForgetTimeout)
	defer cancel()
	if err = s.GitHubWebhooks.ForgetGitHubWebhookDelivery(forgetCtx, workspace, deliveryID); err != nil {
		s.logGitHubWebhookFailure(forgetCtx, r, workspace, deliveryID, gitHubInstallationEvent, "forget delivery", err)
	}
	return false
}

// logGitHubWebhookFailure logs one failed step of a delivery with the request
// ID. The cause passes the filter for stored secrets first, because a delivery
// is checked against one. The workspace comes from an unauthenticated path and
// the other values from headers, so the line keeps each only in the form that
// the value really has. That check reads no store, because the store may be
// what failed.
func (s *Server) logGitHubWebhookFailure(ctx context.Context, r *http.Request, workspace, deliveryID, event, step string, err error) {
	detail := s.redactedFailureDetail(ctx, err, "detail withheld because redaction is unavailable")
	log.Printf("GitHub webhook: request_id=%q workspace=%q delivery=%q event=%q step=%q error=%q", loggedRequestID(r),
		webhookLogValue(workspaceIDPattern, workspace), webhookLogValue(webhookDeliveryPattern, deliveryID), webhookLogValue(webhookEventPattern, event), step, redactedErrorLogText(errors.New(detail)))
}

// The forms of the values that GitHub sends with a delivery.
var (
	webhookDeliveryPattern = regexp.MustCompile(`^[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}$`)
	webhookEventPattern    = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
)

// webhookLogValue returns value when it has its form and the redactor finds
// nothing in it. A step that has no value yet logs it as empty.
func webhookLogValue(form *regexp.Regexp, value string) string {
	if value == "" || form.MatchString(value) && redactorKeeps(value) {
		return value
	}
	return "withheld"
}

// validGitHubSignature checks X-Hub-Signature-256, "sha256=" and the hex
// HMAC-SHA256 of body, in constant time.
func validGitHubSignature(secret string, body []byte, header string) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	got, err := hex.DecodeString(strings.TrimPrefix(header, prefix))
	if err != nil || len(got) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}
