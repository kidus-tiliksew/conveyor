package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"gopkg.in/yaml.v3"
)

type WorkspaceConfigStore interface {
	WorkspaceConfig(context.Context) (config.VersionedDocument, error)
	UpdateWorkspaceConfig(context.Context, int64, *config.Config) (config.UpdateReceipt, error)
}

func (s *Server) getWorkspaceConfig(w http.ResponseWriter, r *http.Request) {
	if s.ConfigStore == nil {
		http.Error(w, "workspace config unavailable", http.StatusNotFound)
		return
	}
	record, err := s.ConfigStore.WorkspaceConfig(r.Context())
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "workspace config unavailable", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("get workspace config: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if s.Deployment != nil {
		data, marshalErr := yaml.Marshal(record.Document)
		if marshalErr != nil {
			http.Error(w, marshalErr.Error(), http.StatusInternalServerError)
			return
		}
		base := *s.Deployment
		if workspace, ok := store.WorkspaceFromContext(r.Context()); ok {
			base.Workspace = workspace
		}
		normalized, parseErr := config.ParseWorkspaceDocument(data, &base, "workspace config API")
		if parseErr != nil {
			http.Error(w, parseErr.Error(), http.StatusInternalServerError)
			return
		}
		record.Document = normalized.PolicyDocument()
	}
	// The install opt-in is never read back, even from a legacy stored
	// document or a read that skips normalization (component-http-api
	// invariant 31). The copy leaves the store's value unchanged.
	record.Document.Repos = append([]config.Repo{}, record.Document.Repos...)
	config.StoredRepositoryDefaults(record.Document.Repos)
	if err := s.attachRepositoryInstallTasks(r.Context(), record.Document.Repos); err != nil {
		log.Printf("get repository install tasks: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	warnings, err := s.riskPolicyWarnings(r.Context(), record.Document.RiskPolicy)
	if err != nil {
		log.Printf("get workspace config risk policy warning: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("ETag", fmt.Sprintf("\"%d\"", record.Version))
	writeJSON(w, http.StatusOK, workspaceConfigReadResponse{VersionedDocument: record, Warnings: warnings})
}

// configWarning is advice returned beside a saved or read configuration. It
// never refuses the save.
type configWarning struct {
	Code      string `json:"code"`
	Field     string `json:"field"`
	Message   string `json:"message"`
	Required  int    `json:"required"`
	Available int    `json:"available"`
}

type workspaceConfigReadResponse struct {
	config.VersionedDocument
	Warnings []configWarning `json:"warnings,omitempty"`
}

type workspaceConfigUpdateResponse struct {
	config.UpdateReceipt
	Warnings []configWarning `json:"warnings,omitempty"`
}

// riskPolicyWarnings returns the req-risk-based-review AC-1.4 warning when the
// risk policy's table requires more human approvals than the workspace has
// people who hold operate_gates. It counts each member once by user ID through
// the role-to-capability table; credentials and sessions are not people
// (component-identity-membership). A policy that is absent, off, or invalid
// warns nothing; validation refuses an invalid one separately.
func (s *Server) riskPolicyWarnings(ctx context.Context, settings *riskpolicy.Settings) ([]configWarning, error) {
	if settings == nil {
		return nil, nil
	}
	policy, err := settings.Resolve()
	if err != nil || !policy.Enabled() {
		return nil, nil
	}
	available := 0
	if s.Memberships != nil {
		credential, _ := store.CredentialFromContext(ctx)
		workspaceID, _ := store.WorkspaceFromContext(ctx)
		members, err := s.Memberships.ListWorkspaceMembers(ctx, credential.OwnerUserID, workspaceID)
		if err != nil {
			return nil, err
		}
		people := map[string]bool{}
		for _, member := range members {
			if member.UserID != "" && core.RoleAllows(member.Role, core.CapabilityOperateGates) {
				people[member.UserID] = true
			}
		}
		available = len(people)
	}
	warning := riskpolicy.CheckHumanApprovals(&policy, available)
	if warning == nil {
		return nil, nil
	}
	return []configWarning{{
		Code: "risk_policy_human_approvals_unavailable", Field: "risk_policy",
		Message:  fmt.Sprintf("The risk policy can require %d human approvals. People in this workspace who hold operate_gates: %d.", warning.Required, warning.Available),
		Required: warning.Required, Available: warning.Available,
	}}, nil
}

type workspaceConfigRequest struct {
	Document config.WorkspaceDocument `json:"document"`
}

type configFieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (s *Server) putWorkspaceConfig(w http.ResponseWriter, r *http.Request) {
	err := s.Store.WithTaskSideEffectLock(r.Context(), repositoryInstallLockKey, func(ctx context.Context) error {
		s.putWorkspaceConfigLocked(w, r.WithContext(ctx))
		return nil
	})
	if err != nil {
		log.Printf("lock repository registration: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}

func (s *Server) putWorkspaceConfigLocked(w http.ResponseWriter, r *http.Request) {
	if s.ConfigStore == nil || s.Deployment == nil {
		http.Error(w, "workspace config unavailable", http.StatusNotFound)
		return
	}
	expected, err := parseIfMatch(r.Header.Get("If-Match"))
	if err != nil {
		writeJSON(w, http.StatusPreconditionRequired, map[string]any{"error": "if_match_required", "message": err.Error()})
		return
	}
	body, readErr := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if readErr != nil {
		writeValidationError(w, "document", readErr)
		return
	}
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		writeValidationError(w, "document", err)
		return
	}
	if field := forbiddenExecutionField(raw); field != "" {
		writeValidationError(w, field, fmt.Errorf("%s is retired execution detail and must not be supplied", field))
		return
	}
	// JSON decoding leaves a bool unchanged for null, so a null
	// auto_crate_branch is refused here as non-boolean, in every key
	// spelling the decoder accepts (req-crates AC-7.5; component-runtime).
	if invalidAutoCrateBranchIn(body) {
		writeValidationError(w, "auto_crate_branch", errors.New("auto_crate_branch must be true or false"))
		return
	}
	var request workspaceConfigRequest
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		field := "document"
		for _, named := range []string{"risk_policy", "delete_merged_task_branch", "auto_crate_branch", "verification_auto_grant"} {
			if strings.Contains(err.Error(), named) {
				field = named
			}
		}
		writeValidationError(w, field, err)
		return
	}
	if request.Document.Review.Seats != nil && len(request.Document.Review.Seats) == 0 {
		writeValidationError(w, "review", errors.New("review.seats must contain at least one seat"))
		return
	}
	// The install opt-in is read from the typed request, so it follows the
	// decoder's case folding and repeated-key order exactly as persistence
	// does. Only this request's explicit true files a task, never a saved
	// value (req-repository-onboarding AC-3.1; component-http-api invariants
	// 31 and 33).
	workspace, _ := store.WorkspaceFromContext(r.Context())
	optedIn := map[string]bool{}
	for i := range request.Document.Repos {
		repo := &request.Document.Repos[i]
		derived := gitx.GitHubSlug(repo.URL)
		if derived != "" && repo.GitHub != "" && repo.GitHub != derived {
			writeValidationError(w, fmt.Sprintf("repos[%d].github", i), fmt.Errorf("supplied GitHub slug %q differs from derived slug %q", repo.GitHub, derived))
			return
		}
		repo.GitHub = derived
		if repo.InstallEnabled() && !optedIn[repo.Name] {
			attempt, err := s.inspectRepositoryInstall(r.Context(), repo.Name)
			if err != nil {
				writeStoreFailure(w, r, err)
				return
			}
			if attempt.blocking == nil && !repositoryInstallKeyFits(workspace, repo.Name, attempt.next) {
				writeValidationError(w, fmt.Sprintf("repos[%d].name", i), errors.New(repositoryInstallKeyTooLong))
				return
			}
			optedIn[repo.Name] = true
		}
		repo.InstallConveyor = nil
		repo.InstallTask = nil
	}
	data, err := yaml.Marshal(request.Document)
	if err != nil {
		writeValidationError(w, "document", err)
		return
	}
	base := *s.Deployment
	base.Workspace, _ = store.WorkspaceFromContext(r.Context())
	next, err := config.ParseWorkspaceDocument(data, &base, "workspace config API")
	if err != nil {
		writeValidationError(w, validationField(err), err)
		return
	}
	// The AC-1.4 count is read before the write, so a failed read saves
	// nothing.
	warnings, err := s.riskPolicyWarnings(r.Context(), next.RiskPolicy)
	if err != nil {
		log.Printf("update workspace config risk policy warning: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	receipt, err := s.ConfigStore.UpdateWorkspaceConfig(r.Context(), expected, next)
	if errors.Is(err, config.ErrVersionConflict) {
		writeJSON(w, http.StatusPreconditionFailed, map[string]any{
			"error": "version_conflict", "message": "workspace config changed; reload and retry",
		})
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "workspace config unavailable", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("update workspace config: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	var install []config.Repo
	for _, repo := range next.Repos {
		if optedIn[repo.Name] {
			install = append(install, repo)
		}
	}
	if err := s.fileRepositoryInstallTasks(r.Context(), install); err != nil {
		log.Printf("file repository install task: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "repository_install_pending", "message": repositoryInstallPendingMessage, "version": receipt.Version})
		return
	}
	receipt.Document.Repos = append([]config.Repo{}, receipt.Document.Repos...)
	config.StoredRepositoryDefaults(receipt.Document.Repos)
	if err := s.attachRepositoryInstallTasks(r.Context(), receipt.Document.Repos); err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("ETag", fmt.Sprintf("\"%d\"", receipt.Version))
	writeJSON(w, http.StatusOK, workspaceConfigUpdateResponse{UpdateReceipt: receipt, Warnings: warnings})
}

func forbiddenExecutionField(value any) string {
	forbidden := map[string]struct{}{
		"verify_concurrency": {}, "execution_settings": {}, "routing": {}, "harnesses": {}, "setups": {}, "default_setup": {},
		"planning_models": {}, "model": {}, "model_policy": {}, "harness": {}, "effort": {}, "argv": {},
		"command": {}, "model_args": {}, "effort_args": {}, "probe_command": {}, "mcp_transport": {},
	}
	var walk func(any) string
	walk = func(node any) string {
		switch typed := node.(type) {
		case map[string]any:
			for key, child := range typed {
				if _, blocked := forbidden[strings.ToLower(key)]; blocked {
					return key
				}
				if found := walk(child); found != "" {
					return found
				}
			}
		case []any:
			for _, child := range typed {
				if found := walk(child); found != "" {
					return found
				}
			}
		}
		return ""
	}
	return walk(value)
}

func parseIfMatch(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, fmt.Errorf("If-Match with the current config version is required")
	}
	value = strings.TrimPrefix(value, "W/")
	value = strings.Trim(value, "\"")
	version, err := strconv.ParseInt(value, 10, 64)
	if err != nil || version < 1 {
		return 0, fmt.Errorf("If-Match must contain a positive config version")
	}
	return version, nil
}

// invalidAutoCrateBranchIn reports whether a request body holds an
// auto_crate_branch value that is null or not a boolean in any member that
// encoding/json would decode into the document's AutoCrateBranch field. The
// decoder matches field names case-insensitively and takes every repeated
// key, so the check visits every member of the body whose key folds to
// "document" and, inside each, every member whose key folds to
// "auto_crate_branch". strings.EqualFold folds these two ASCII names as the
// decoder does. A body that is not an object is left to the decoder
// (req-crates AC-7.5; component-runtime).
func invalidAutoCrateBranchIn(body []byte) bool {
	invalid := false
	eachJSONMember(body, func(key string, document json.RawMessage) {
		if !strings.EqualFold(key, "document") {
			return
		}
		eachJSONMember(document, func(key string, value json.RawMessage) {
			if strings.EqualFold(key, "auto_crate_branch") {
				trimmed := string(bytes.TrimSpace(value))
				if trimmed != "true" && trimmed != "false" {
					invalid = true
				}
			}
		})
	})
	return invalid
}

// eachJSONMember calls fn for every member of a JSON object in order,
// repeated keys included. It stops at the first syntax error and visits
// nothing for a value that is not an object.
func eachJSONMember(raw []byte, fn func(key string, value json.RawMessage)) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return
		}
		key, ok := token.(string)
		if !ok {
			return
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return
		}
		fn(key, value)
	}
}

func writeValidationError(w http.ResponseWriter, field string, err error) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"error":  "validation_failed",
		"fields": []configFieldError{{Field: field, Message: err.Error()}},
	})
}

func validationField(err error) string {
	message := err.Error()
	// verification_auto_grant comes first because a repository or kit name in
	// its message can contain an earlier field name such as "review".
	// execution.progress_report_interval comes before "repo", which its own
	// name contains (req-delegated-execution AC-6.2).
	for _, field := range []string{"verification_auto_grant", "delete_merged_task_branch", "auto_crate_branch", "later_round_review", "refresh_review", "risk_policy", "execution.default_plan_state", "execution.progress_report_interval", "recovery.automatic_recoveries", "recovery.window", "recovery", "execution_settings.control_plane.triage.effort", "execution_settings.spec.effort", "execution_settings.implementation.effort", "default_setup", "setups", "max_bounces", "work_order_queue_timeout", "execution_settings", "routing", "harnesses", "review", "repo", "workspace"} {
		if strings.Contains(message, field) {
			if field == "repo" {
				return "repos"
			}
			return field
		}
	}
	return "document"
}
