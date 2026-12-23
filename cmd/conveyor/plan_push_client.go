package main

// REST adapter for `conveyor plan push` (feature-local-planning-drafts LP-1,
// LP-5; req-local-planning REQ-3; DEC-69, DEC-83(1)). It reads and posts
// through existing factory routes with the credential resolveClientConfig
// resolves. It refuses every confirm and dismiss route, so push can create
// only unconfirmed proposals and tasks (AC-3.4).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// planAPIError is a non-2xx factory answer. Message is the response body
// with surrounding whitespace removed.
type planAPIError struct {
	Method  string
	Path    string
	Status  int
	Message string
}

func (e *planAPIError) Error() string {
	return fmt.Sprintf("%s %s answered %d %s: %s", e.Method, e.Path, e.Status, http.StatusText(e.Status), e.Message)
}

// planAPIStatus returns the HTTP status of a factory refusal, or 0 for a
// transport or decoding failure.
func planAPIStatus(err error) int {
	var apiErr *planAPIError
	if errors.As(err, &apiErr) {
		return apiErr.Status
	}
	return 0
}

type planAPI struct {
	base                string
	token               string
	workspace           string
	configErr           error
	httpClient          *http.Client
	credential          func() string
	allowConfirmDismiss bool
}

func newPlanAPI() *planAPI {
	c := newClient()
	return &planAPI{base: c.base, token: c.token, workspace: c.workspace, configErr: c.configErr, httpClient: http.DefaultClient, credential: c.credentialDiagnostic}
}

func newPlanConfirmAPI() *planAPI {
	api := newPlanAPI()
	api.allowConfirmDismiss = true
	return api
}

// planForbiddenRoute reports a confirm, dismiss, or planning-bundle
// approve/reject route. Default push never sends one (AC-3.4).
func planForbiddenRoute(path string) bool {
	clean := path
	if index := strings.IndexByte(clean, '?'); index >= 0 {
		clean = clean[:index]
	}
	segments := strings.Split(strings.Trim(clean, "/"), "/")
	for i, segment := range segments {
		if segment == "confirm" || segment == "dismiss" {
			return true
		}
		if segment == "planning-bundles" && i+2 < len(segments) && (segments[i+2] == "approve" || segments[i+2] == "reject") {
			return true
		}
	}
	return false
}

func (a *planAPI) send(ctx context.Context, method, path, contentType string, body []byte, out any) error {
	return a.sendWithHeaders(ctx, method, path, contentType, nil, body, out)
}

func (a *planAPI) sendWithHeaders(ctx context.Context, method, path, contentType string, headers map[string]string, body []byte, out any) error {
	_, err := a.exchange(ctx, method, path, contentType, headers, body, out)
	return err
}

// exchange sends one request, decodes the answer into out, and returns the
// answer's headers, which a paged read needs.
func (a *planAPI) exchange(ctx context.Context, method, path, contentType string, headers map[string]string, body []byte, out any) (http.Header, error) {
	if a.configErr != nil {
		return nil, a.configErr
	}
	if !a.allowConfirmDismiss && planForbiddenRoute(path) {
		return nil, fmt.Errorf("plan push refuses %s %s: push never calls a confirm or dismiss route", method, path)
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, a.base+path, reader)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		request.Header.Set(k, v)
	}
	if a.token != "" {
		request.Header.Set("Authorization", "Bearer "+a.token)
	}
	if a.workspace != "" {
		request.Header.Set("X-Workspace-ID", a.workspace)
	}
	response, err := a.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("%s %s: read answer: %w", method, path, err)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		message := strings.TrimSpace(string(data))
		if response.StatusCode == http.StatusUnauthorized && a.credential != nil {
			message = fmt.Sprintf("%s (%s)", message, a.credential())
		}
		return nil, &planAPIError{Method: method, Path: path, Status: response.StatusCode, Message: message}
	}
	if out == nil {
		return response.Header, nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return nil, fmt.Errorf("%s %s: decode answer: %w", method, path, err)
	}
	return response.Header, nil
}

func (a *planAPI) get(ctx context.Context, path string, out any) error {
	return a.send(ctx, http.MethodGet, path, "", nil, out)
}

const (
	planCorpusPageLimit    = 200
	planCorpusMaxOffset    = math.MaxInt32
	planCorpusRequestLimit = 10000
)

// planVersionKey identifies one version of one document. A version number
// alone repeats across documents.
type planVersionKey struct {
	document string
	version  int
}

func (k planVersionKey) String() string { return fmt.Sprintf("version %d", k.version) }

// readPlanCorpusPages reads every page of a document list, because the server
// answers a request without a page with the first 100 records (DEC-197 rule 5).
// key names each record.
func readPlanCorpusPages[T any, K comparable](ctx context.Context, a *planAPI, path string, key func(T) K) ([]T, error) {
	return readPlanCorpusPagesWithin(ctx, a, path, planCorpusRequestLimit, key)
}

// readPlanCorpusPagesWithin keeps the first copy of each record in answer
// order. It stops when it holds as many records as the latest answer counts,
// when an answer adds no new record, or when an answer carries no count, which
// is the whole list of a server without pages. The next page starts after the
// rows received, not the rows asked for. A failed request, an unreadable
// count, or a list that needs more than requests requests fails the whole read.
//
// A record that two answers repeat moved between the requests. One answer that
// repeats a record is no valid list: plan drop must not choose between two
// rows of one version, so the read fails (DEC-252 rule 4).
func readPlanCorpusPagesWithin[T any, K comparable](ctx context.Context, a *planAPI, path string, requests int, key func(T) K) ([]T, error) {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	var records []T
	seen := map[K]bool{}
	offset := 0
	for range requests {
		pagePath := fmt.Sprintf("%s%slimit=%d&offset=%d", path, separator, planCorpusPageLimit, offset)
		var rows []T
		header, err := a.exchange(ctx, http.MethodGet, pagePath, "", nil, nil, &rows)
		if err != nil {
			return nil, err
		}
		held := len(records)
		answered := make(map[K]bool, len(rows))
		for _, row := range rows {
			id := key(row)
			if answered[id] {
				return nil, fmt.Errorf("the factory answered with %v more than once", id)
			}
			answered[id] = true
			if !seen[id] {
				seen[id] = true
				records = append(records, row)
			}
		}
		counts := header.Values("X-Conveyor-Total")
		if len(counts) == 0 {
			return records, nil
		}
		total, err := strconv.Atoi(counts[0])
		if err != nil || total < 0 {
			return nil, fmt.Errorf("GET %s: the answer's record count %q is not a whole number", pagePath, counts[0])
		}
		if len(records) == held || len(records) >= total {
			return records, nil
		}
		offset += len(rows)
		if offset > planCorpusMaxOffset {
			return nil, fmt.Errorf("GET %s: the list is longer than %d records", path, planCorpusMaxOffset)
		}
	}
	return nil, fmt.Errorf("GET %s: the list still grows after %d requests", path, requests)
}

func (a *planAPI) postJSON(ctx context.Context, path string, body map[string]any, out any) error {
	return a.postJSONWithHeaders(ctx, path, nil, body, out)
}

func (a *planAPI) postJSONWithHeaders(ctx context.Context, path string, headers map[string]string, body map[string]any, out any) error {
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
		return a.sendWithHeaders(ctx, http.MethodPost, path, "application/json", headers, data, out)
	}
	return a.sendWithHeaders(ctx, http.MethodPost, path, "", headers, nil, out)
}

// postTask sends the multipart form of `POST /v1/tasks` with a `task` JSON
// part and an `idempotency_key` part and no attachments (LP-5). JSON task
// intake ignores intake keys, so push never uses it.
func (a *planAPI) postTask(ctx context.Context, task map[string]any, intakeKey string, out any) error {
	data, err := planMultipartTask(task, intakeKey)
	if err != nil {
		return err
	}
	return a.send(ctx, http.MethodPost, "/v1/tasks", data.contentType, data.body, out)
}

type planMultipartBody struct {
	contentType string
	body        []byte
}

func planMultipartTask(task map[string]any, intakeKey string) (planMultipartBody, error) {
	metadata, err := json.Marshal(task)
	if err != nil {
		return planMultipartBody{}, err
	}
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	if err := writer.WriteField("task", string(metadata)); err != nil {
		return planMultipartBody{}, err
	}
	if err := writer.WriteField("idempotency_key", intakeKey); err != nil {
		return planMultipartBody{}, err
	}
	if err := writer.Close(); err != nil {
		return planMultipartBody{}, err
	}
	return planMultipartBody{contentType: writer.FormDataContentType(), body: buffer.Bytes()}, nil
}

func planEscape(id string) string { return url.PathEscape(id) }

// planFound turns a 404 into found=false.
func planFound(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	if planAPIStatus(err) == http.StatusNotFound {
		return false, nil
	}
	return false, err
}

func (a *planAPI) requirement(ctx context.Context, id string) (core.Requirement, bool, error) {
	var view struct {
		Requirement core.Requirement `json:"requirement"`
	}
	found, err := planFound(a.get(ctx, "/v1/requirements/"+planEscape(id), &view))
	return view.Requirement, found, err
}

// planCrate is the part of the crate read that the push pre-check uses.
type planCrate struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

// crate reads one crate through GET /v1/crates/{id}. found is false when the
// server answers 404, which it also answers for a crate of another
// workspace.
func (a *planAPI) crate(ctx context.Context, id string) (planCrate, bool, error) {
	var crate planCrate
	found, err := planFound(a.get(ctx, "/v1/crates/"+planEscape(id), &crate))
	return crate, found, err
}

func (a *planAPI) requirementVersions(ctx context.Context, id string) ([]core.RequirementVersion, error) {
	return readPlanCorpusPages(ctx, a, "/v1/requirements/"+planEscape(id)+"/versions", func(version core.RequirementVersion) planVersionKey {
		return planVersionKey{version.RequirementID, version.Version}
	})
}

func (a *planAPI) requirements(ctx context.Context) ([]core.Requirement, error) {
	type requirementSummary struct {
		Requirement core.Requirement `json:"requirement"`
	}
	summaries, err := readPlanCorpusPages(ctx, a, "/v1/requirements?include_archived=true", func(summary requirementSummary) string {
		return summary.Requirement.ID
	})
	if err != nil {
		return nil, err
	}
	result := make([]core.Requirement, 0, len(summaries))
	for _, summary := range summaries {
		result = append(result, summary.Requirement)
	}
	return result, nil
}

func (a *planAPI) systemDesign(ctx context.Context, id string) (core.SystemDesign, bool, error) {
	var view struct {
		Document core.SystemDesign `json:"document"`
	}
	found, err := planFound(a.get(ctx, "/v1/system-designs/"+planEscape(id), &view))
	return view.Document, found, err
}

func (a *planAPI) systemDesignVersions(ctx context.Context, id string) ([]core.SystemDesignVersion, error) {
	return readPlanCorpusPages(ctx, a, "/v1/system-designs/"+planEscape(id)+"/versions", func(version core.SystemDesignVersion) planVersionKey {
		return planVersionKey{version.DocumentID, version.Version}
	})
}

func (a *planAPI) systemDesigns(ctx context.Context) ([]core.SystemDesign, error) {
	type systemDesignSummary struct {
		Document core.SystemDesign `json:"document"`
	}
	summaries, err := readPlanCorpusPages(ctx, a, "/v1/system-designs?include_archived=true", func(summary systemDesignSummary) string {
		return summary.Document.ID
	})
	if err != nil {
		return nil, err
	}
	result := make([]core.SystemDesign, 0, len(summaries))
	for _, summary := range summaries {
		result = append(result, summary.Document)
	}
	return result, nil
}

func (a *planAPI) decision(ctx context.Context, id string) (core.Decision, bool, error) {
	var decision core.Decision
	found, err := planFound(a.get(ctx, "/v1/decisions/"+planEscape(id), &decision))
	return decision, found, err
}

func (a *planAPI) decisions(ctx context.Context) ([]core.Decision, error) {
	return readPlanCorpusPages(ctx, a, "/v1/decisions", func(decision core.Decision) string { return decision.ID })
}

func (a *planAPI) task(ctx context.Context, id string) (core.Task, bool, error) {
	var task core.Task
	found, err := planFound(a.get(ctx, "/v1/tasks/"+planEscape(id), &task))
	return task, found, err
}

func (a *planAPI) confirmRequirementVersion(ctx context.Context, id string, version, currentVersion int) error {
	headers := map[string]string{"If-Match": strconv.Itoa(currentVersion)}
	path := fmt.Sprintf("/v1/requirements/%s/versions/%d/confirm", planEscape(id), version)
	return a.postJSONWithHeaders(ctx, path, headers, nil, nil)
}

func (a *planAPI) dismissRequirementVersion(ctx context.Context, id string, version int) error {
	path := fmt.Sprintf("/v1/requirements/%s/versions/%d/dismiss", planEscape(id), version)
	return a.postJSON(ctx, path, nil, nil)
}

func (a *planAPI) confirmSystemDesignVersion(ctx context.Context, id string, version, currentVersion int) error {
	headers := map[string]string{"If-Match": strconv.Itoa(currentVersion)}
	path := fmt.Sprintf("/v1/system-designs/%s/versions/%d/confirm", planEscape(id), version)
	return a.postJSONWithHeaders(ctx, path, headers, nil, nil)
}

func (a *planAPI) dismissSystemDesignVersion(ctx context.Context, id string, version int) error {
	path := fmt.Sprintf("/v1/system-designs/%s/versions/%d/dismiss", planEscape(id), version)
	return a.postJSON(ctx, path, nil, nil)
}

func (a *planAPI) confirmDecision(ctx context.Context, id string) error {
	return a.postJSON(ctx, "/v1/decisions/"+planEscape(id)+"/confirm", nil, nil)
}

func (a *planAPI) dismissDecision(ctx context.Context, id string) error {
	return a.postJSON(ctx, "/v1/decisions/"+planEscape(id)+"/dismiss", nil, nil)
}

func (a *planAPI) planningBundle(ctx context.Context, id string) (core.PlanningBundle, bool, error) {
	var bundle core.PlanningBundle
	found, err := planFound(a.get(ctx, "/v1/planning-bundles/"+planEscape(id), &bundle))
	return bundle, found, err
}

func (a *planAPI) approvePlanningBundle(ctx context.Context, id string) (core.PlanningBundle, error) {
	var bundle core.PlanningBundle
	err := a.postJSON(ctx, "/v1/planning-bundles/"+planEscape(id)+"/approve", nil, &bundle)
	return bundle, err
}

func (a *planAPI) rejectPlanningBundle(ctx context.Context, id string) (core.PlanningBundle, error) {
	var bundle core.PlanningBundle
	err := a.postJSON(ctx, "/v1/planning-bundles/"+planEscape(id)+"/reject", nil, &bundle)
	return bundle, err
}
