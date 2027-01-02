package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"gopkg.in/yaml.v3"
)

// planFakeFactory is an httptest stand-in for the factory routes push uses
// (feature-local-planning-drafts LP-5). Its POST routes add a proposal or
// task on every call, as the real routes do. Any confirm, dismiss, or other
// unexpected request fails the test (AC-3.4).
type planFakeFactory struct {
	t      *testing.T
	mu     sync.Mutex
	server *httptest.Server

	requirements map[string]*planFakeRequirement
	designs      map[string]*planFakeDesign
	decisions    map[string]core.Decision
	tasks        map[string]core.Task
	taskKeys     map[string]string
	taskRequests map[string]string
	nextTask     int

	// seeded names fixtures confirmAll leaves alone.
	seeded map[string]bool

	posts []planFakePost
	// requests logs the method and path of every request, whatever its answer.
	requests []string
	// refuse answers a POST path with the status and message.
	refuse map[string]planFakeRefusal
	// refusePost refuses one POST by its body.
	refusePost func(path string, body map[string]any) (planFakeRefusal, bool)
	// dropAnswer applies a POST to path and then closes the connection
	// without an answer, once.
	dropAnswer map[string]bool
	// beforeDecisionPost runs before a decision POST is applied.
	beforeDecisionPost func(id string)
	// crates holds each crate's state by ID for GET /v1/crates/{id}, and
	// crateReads counts those reads. crateFailure answers every crate read
	// with that status when it is not 0.
	crates       map[string]string
	crateReads   int
	crateFailure int
	// readFailure answers a GET of this path as a server that cannot read its
	// database does.
	readFailure string

	// paged makes the document lists answer one page with the paging headers,
	// as a server with a default page does, and pageReads records each list
	// request. Unset, a list answers whole and without headers.
	paged     bool
	pageReads []string

	allowConfirmDismiss bool
	confirmCalls        []string
	dismissCalls        []string
	ifMatchHeaders      []string
}

type planFakeRequirement struct {
	doc      core.Requirement
	versions []core.RequirementVersion
}

type planFakeDesign struct {
	doc      core.SystemDesign
	versions []core.SystemDesignVersion
}

// onlyProposalDismissed reports whether a dismissal archives the document. As
// in the real stores, another pending version keeps it open.
func (r *planFakeRequirement) onlyProposalDismissed() bool {
	return r.doc.CurrentVersion == 0 && !slices.ContainsFunc(r.versions, func(v core.RequirementVersion) bool { return !v.Confirmed && !v.Retired })
}

func (d *planFakeDesign) onlyProposalDismissed() bool {
	return d.doc.CurrentVersion == 0 && !slices.ContainsFunc(d.versions, func(v core.SystemDesignVersion) bool { return !v.Confirmed && !v.Dismissed })
}

type planFakePost struct {
	Path      string
	Body      map[string]any
	FormNames []string
	Files     int
	IntakeKey string
}

type planFakeRefusal struct {
	status  int
	message string
}

func newPlanFakeFactory(t *testing.T) *planFakeFactory {
	t.Helper()
	f := &planFakeFactory{
		t:            t,
		requirements: map[string]*planFakeRequirement{},
		designs:      map[string]*planFakeDesign{},
		decisions:    map[string]core.Decision{},
		tasks:        map[string]core.Task{},
		taskKeys:     map[string]string{},
		taskRequests: map[string]string{},
		refuse:       map[string]planFakeRefusal{},
		dropAnswer:   map[string]bool{},
		seeded:       map[string]bool{},
		crates:       map[string]string{},
	}
	// The draft fixture creates this design.
	f.seedDismissedDesign("feature-demo", "Demo design")
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if planForbiddenRoute(r.URL.Path) {
			t.Errorf("push called a confirm or dismiss route: %s %s", r.Method, r.URL.Path)
		} else {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		http.Error(w, "unexpected request", http.StatusTeapot)
	})
	mux.HandleFunc("GET /v1/requirements", f.listRequirements)
	mux.HandleFunc("POST /v1/requirements", f.createRequirement)
	mux.HandleFunc("GET /v1/requirements/{id}", f.getRequirement)
	mux.HandleFunc("GET /v1/requirements/{id}/versions", f.listRequirementVersions)
	mux.HandleFunc("POST /v1/requirements/{id}/versions", f.proposeRequirementVersion)
	mux.HandleFunc("GET /v1/system-designs", f.listDesigns)
	mux.HandleFunc("POST /v1/system-designs", f.createDesign)
	mux.HandleFunc("GET /v1/system-designs/{id}", f.getDesign)
	mux.HandleFunc("GET /v1/system-designs/{id}/versions", f.listDesignVersions)
	mux.HandleFunc("POST /v1/system-designs/{id}/versions", f.proposeDesignVersion)
	mux.HandleFunc("GET /v1/decisions", f.listDecisions)
	mux.HandleFunc("POST /v1/decisions", f.proposeDecision)
	mux.HandleFunc("GET /v1/decisions/{id}", f.getDecision)
	mux.HandleFunc("POST /v1/tasks", f.createTask)
	mux.HandleFunc("GET /v1/tasks/{id}", f.getTask)
	mux.HandleFunc("GET /v1/crates/{id}", f.getCrate)
	mux.HandleFunc("POST /v1/requirements/{id}/versions/{version}/confirm", f.confirmRequirementVersion)
	mux.HandleFunc("POST /v1/requirements/{id}/versions/{version}/dismiss", f.dismissRequirementVersion)
	mux.HandleFunc("POST /v1/system-designs/{id}/versions/{version}/confirm", f.confirmDesignVersion)
	mux.HandleFunc("POST /v1/system-designs/{id}/versions/{version}/dismiss", f.dismissDesignVersion)
	mux.HandleFunc("POST /v1/decisions/{id}/confirm", f.confirmDecision)
	mux.HandleFunc("POST /v1/decisions/{id}/dismiss", f.dismissDecision)
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Workspace-ID") != "demo" || r.Header.Get("Authorization") != "Bearer plan-token" {
			t.Errorf("%s %s: workspace %q, authorization %q", r.Method, r.URL.Path, r.Header.Get("X-Workspace-ID"), r.Header.Get("Authorization"))
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodGet && r.URL.Path == f.readFailure {
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.server.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CONVEYOR_ADDR", f.server.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "plan-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	return f
}

func planFakeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// planFakeList answers a document list, one page at a time when f.paged is set.
func planFakeList[T any](f *planFakeFactory, w http.ResponseWriter, r *http.Request, rows []T) {
	if !f.paged {
		planFakeJSON(w, http.StatusOK, rows)
		return
	}
	f.pageReads = append(f.pageReads, r.URL.RequestURI())
	limit, offset := 100, 0
	if query := r.URL.Query(); query.Has("limit") {
		var limitErr, offsetErr error
		limit, limitErr = strconv.Atoi(query.Get("limit"))
		offset, offsetErr = strconv.Atoi(query.Get("offset"))
		if limitErr != nil || offsetErr != nil {
			f.t.Errorf("list page %s: %v %v", r.URL, limitErr, offsetErr)
		}
	}
	start := min(offset, len(rows))
	w.Header().Set("X-Conveyor-Total", strconv.Itoa(len(rows)))
	planFakeJSON(w, http.StatusOK, rows[start:min(start+limit, len(rows))])
}

// recordPost decodes a JSON POST body and records it. It reports false when
// the request was refused or its answer dropped by test configuration.
func (f *planFakeFactory) recordPost(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.t.Errorf("POST %s: decode body: %v", r.URL.Path, err)
	}
	f.posts = append(f.posts, planFakePost{Path: r.URL.Path, Body: body})
	if refusal, ok := f.refusal(r.URL.Path, body); ok {
		http.Error(w, refusal.message, refusal.status)
		return nil, false
	}
	return body, true
}

func (f *planFakeFactory) refusal(path string, body map[string]any) (planFakeRefusal, bool) {
	if refusal, ok := f.refuse[path]; ok {
		return refusal, true
	}
	if f.refusePost != nil {
		return f.refusePost(path, body)
	}
	return planFakeRefusal{}, false
}

// answer writes value, or applies the drop configured for the path.
func (f *planFakeFactory) answer(w http.ResponseWriter, r *http.Request, status int, value any) {
	if f.dropAnswer[r.URL.Path] {
		delete(f.dropAnswer, r.URL.Path)
		connection, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			f.t.Fatal(err)
		}
		_ = connection.Close()
		return
	}
	planFakeJSON(w, status, value)
}

func (f *planFakeFactory) listRequirements(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("include_archived") != "true" {
		f.t.Errorf("requirement listing omits archived documents: %s", r.URL)
	}
	type summary struct {
		Requirement core.Requirement `json:"requirement"`
	}
	result := []summary{}
	for _, id := range planSortedKeys(f.requirements) {
		result = append(result, summary{f.requirements[id].doc})
	}
	planFakeList(f, w, r, result)
}

func (f *planFakeFactory) getRequirement(w http.ResponseWriter, r *http.Request) {
	requirement, ok := f.requirements[r.PathValue("id")]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	planFakeJSON(w, http.StatusOK, map[string]any{"requirement": requirement.doc})
}

func (f *planFakeFactory) listRequirementVersions(w http.ResponseWriter, r *http.Request) {
	requirement, ok := f.requirements[r.PathValue("id")]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	planFakeList(f, w, r, requirement.versions)
}

func (f *planFakeFactory) newRequirementVersion(id string, number int, content string) (core.RequirementVersion, error) {
	document, err := pipeline.ParseRequirementDocument(content)
	if err != nil {
		return core.RequirementVersion{}, err
	}
	return core.RequirementVersion{RequirementID: id, Version: number, Content: document.Markdown, Statements: document.Statements, Origin: core.RequirementOriginOperator, Workspace: "demo"}, nil
}

func (f *planFakeFactory) createRequirement(w http.ResponseWriter, r *http.Request) {
	body, ok := f.recordPost(w, r)
	if !ok {
		return
	}
	id, _ := body["id"].(string)
	title, _ := body["title"].(string)
	content, _ := body["content"].(string)
	var history []core.RequirementVersion
	if existing, held := f.requirements[id]; held {
		if !existing.doc.DismissedDraft() {
			http.Error(w, "requirement "+id+" already exists", http.StatusConflict)
			return
		}
		history = existing.versions
	}
	version, err := f.newRequirementVersion(id, len(history)+1, content)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	doc := core.Requirement{ID: id, Title: title, Slug: core.RequirementSlug(title), StatementHighWaterMark: core.RequirementStatementHighWaterMark(version.Statements), Workspace: "demo"}
	f.requirements[id] = &planFakeRequirement{doc: doc, versions: append(history, version)}
	f.answer(w, r, http.StatusCreated, map[string]any{"requirement": doc, "version": version})
}

func (f *planFakeFactory) proposeRequirementVersion(w http.ResponseWriter, r *http.Request) {
	body, ok := f.recordPost(w, r)
	if !ok {
		return
	}
	requirement, held := f.requirements[r.PathValue("id")]
	if !held {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if requirement.doc.Archived {
		http.Error(w, "requirement is archived", http.StatusConflict)
		return
	}
	content, _ := body["content"].(string)
	version, err := f.newRequirementVersion(requirement.doc.ID, len(requirement.versions)+1, content)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	requirement.versions = append(requirement.versions, version)
	requirement.doc.StatementHighWaterMark = max(requirement.doc.StatementHighWaterMark, core.RequirementStatementHighWaterMark(version.Statements))
	f.answer(w, r, http.StatusCreated, version)
}

func (f *planFakeFactory) listDesigns(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("include_archived") != "true" {
		f.t.Errorf("system design listing omits archived documents: %s", r.URL)
	}
	type summary struct {
		Document core.SystemDesign `json:"document"`
	}
	result := []summary{}
	for _, id := range planSortedKeys(f.designs) {
		result = append(result, summary{f.designs[id].doc})
	}
	planFakeList(f, w, r, result)
}

func (f *planFakeFactory) getDesign(w http.ResponseWriter, r *http.Request) {
	design, ok := f.designs[r.PathValue("id")]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	planFakeJSON(w, http.StatusOK, map[string]any{"document": design.doc, "versions": design.versions})
}

func (f *planFakeFactory) listDesignVersions(w http.ResponseWriter, r *http.Request) {
	design, ok := f.designs[r.PathValue("id")]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	planFakeList(f, w, r, design.versions)
}

func (f *planFakeFactory) createDesign(w http.ResponseWriter, r *http.Request) {
	body, ok := f.recordPost(w, r)
	if !ok {
		return
	}
	id, _ := body["id"].(string)
	title, _ := body["title"].(string)
	category, _ := body["category"].(string)
	content, _ := body["content"].(string)
	var history []core.SystemDesignVersion
	if existing, held := f.designs[id]; held {
		if !existing.doc.DismissedDraft() {
			http.Error(w, "system design id conflict", http.StatusConflict)
			return
		}
		history = existing.versions
	}
	doc := core.SystemDesign{ID: id, Title: title, Slug: core.RequirementSlug(title), Category: category, Workspace: "demo"}
	version := core.SystemDesignVersion{DocumentID: id, Version: len(history) + 1, Content: core.NormalizeSystemDesignContent(content), Origin: core.SystemDesignOriginOperator, Workspace: "demo"}
	f.designs[id] = &planFakeDesign{doc: doc, versions: append(history, version)}
	f.answer(w, r, http.StatusCreated, map[string]any{"document": doc, "version": version})
}

func (f *planFakeFactory) proposeDesignVersion(w http.ResponseWriter, r *http.Request) {
	body, ok := f.recordPost(w, r)
	if !ok {
		return
	}
	design, held := f.designs[r.PathValue("id")]
	if !held {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	content, _ := body["content"].(string)
	if design.doc.DismissedDraft() {
		design.doc = design.doc.WithoutArchive()
		design.doc.Title, design.doc.Slug = core.ReopenedDraftIdentity(design.doc.ID, design.doc.Title, design.doc.Slug, content)
	}
	if design.doc.Archived {
		http.Error(w, "system design is archived", http.StatusConflict)
		return
	}
	version := core.SystemDesignVersion{DocumentID: design.doc.ID, Version: len(design.versions) + 1, Content: core.NormalizeSystemDesignContent(content), Origin: core.SystemDesignOriginOperator, Workspace: "demo"}
	design.versions = append(design.versions, version)
	f.answer(w, r, http.StatusCreated, version)
}

func (f *planFakeFactory) listDecisions(w http.ResponseWriter, r *http.Request) {
	result := []core.Decision{}
	for _, decision := range f.decisions {
		result = append(result, decision)
	}
	number := func(decision core.Decision) int {
		n, _ := strconv.Atoi(strings.TrimPrefix(decision.ID, "DEC-"))
		return n
	}
	sort.Slice(result, func(i, j int) bool { return number(result[i]) < number(result[j]) })
	planFakeList(f, w, r, result)
}

func (f *planFakeFactory) getDecision(w http.ResponseWriter, r *http.Request) {
	decision, ok := f.decisions[r.PathValue("id")]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	planFakeJSON(w, http.StatusOK, decision)
}

func (f *planFakeFactory) proposeDecision(w http.ResponseWriter, r *http.Request) {
	body, ok := f.recordPost(w, r)
	if !ok {
		return
	}
	id, _ := body["id"].(string)
	if f.beforeDecisionPost != nil {
		f.beforeDecisionPost(id)
	}
	if _, held := f.decisions[id]; held || id == "" {
		http.Error(w, "decision id conflict: "+id, http.StatusConflict)
		return
	}
	text := func(name string) string { value, _ := body[name].(string); return value }
	decision := core.Decision{ID: id, Statement: text("statement"), Context: text("context"), AlternativesRejected: text("alternatives_rejected"), Supersedes: text("supersedes"), Status: core.DecisionProposed, Origin: core.DecisionOriginOperator, Workspace: "demo"}
	// The real store keeps a decision's summary and links normalized. A body
	// without them keeps the record that older pushes produced.
	var links struct {
		Summary        string               `json:"summary"`
		RequirementIDs []string             `json:"requirement_ids"`
		Governs        []core.GovernedScope `json:"governs"`
	}
	raw, _ := json.Marshal(body)
	if err := json.Unmarshal(raw, &links); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if _, sent := body["summary"]; sent || links.RequirementIDs != nil || links.Governs != nil {
		scoped := decision
		scoped.Summary, scoped.RequirementIDs, scoped.Governs = links.Summary, links.RequirementIDs, links.Governs
		normalized, err := core.NormalizeDecision(scoped)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		decision.Summary, decision.RequirementIDs, decision.Governs = normalized.Summary, normalized.RequirementIDs, normalized.Governs
	}
	f.decisions[id] = decision
	f.answer(w, r, http.StatusCreated, decision)
}

func (f *planFakeFactory) createTask(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		f.t.Errorf("task posted as %q; push must use multipart intake", r.Header.Get("Content-Type"))
	}
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		f.t.Errorf("parse task form: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var names []string
	for name := range r.MultipartForm.Value {
		names = append(names, name)
	}
	sort.Strings(names)
	files := 0
	for _, headers := range r.MultipartForm.File {
		files += len(headers)
	}
	raw := r.FormValue("task")
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		f.t.Errorf("decode task part: %v", err)
	}
	key := r.FormValue("idempotency_key")
	f.posts = append(f.posts, planFakePost{Path: r.URL.Path, Body: body, FormNames: names, Files: files, IntakeKey: key})
	if refusal, ok := f.refusal(r.URL.Path, body); ok {
		http.Error(w, refusal.message, refusal.status)
		return
	}
	canonical, _ := json.Marshal(body)
	if id, ok := f.taskKeys[key]; ok {
		if f.taskRequests[id] != string(canonical) {
			http.Error(w, "idempotency_key is already used by a different task", http.StatusConflict)
			return
		}
		f.answer(w, r, http.StatusOK, planFakeTaskReply(f.tasks[id]))
		return
	}
	f.nextTask++
	text := func(name string) string { value, _ := body[name].(string); return value }
	task := core.Task{ID: fmt.Sprintf("261020-t%03d", f.nextTask), Body: text("body"), Repo: text("repo"), State: "queued", Workspace: "demo"}
	f.tasks[task.ID], f.taskKeys[key], f.taskRequests[task.ID] = task, task.ID, string(canonical)
	f.answer(w, r, http.StatusCreated, planFakeTaskReply(task))
}

// planFakeTaskReply answers as the server does: the flat task and the advice
// on its description.
func planFakeTaskReply(task core.Task) any {
	return struct {
		core.Task
		SizeWarnings []string `json:"size_warnings,omitempty"`
	}{task, core.TaskDescriptionWarnings(task.Body)}
}

// getCrate answers the crate read with the crate's ID and state, or 404 for
// a crate the fake does not hold.
func (f *planFakeFactory) getCrate(w http.ResponseWriter, r *http.Request) {
	f.crateReads++
	if f.crateFailure != 0 {
		http.Error(w, "crate read failed", f.crateFailure)
		return
	}
	state, ok := f.crates[r.PathValue("id")]
	if !ok {
		planFakeJSON(w, http.StatusNotFound, map[string]string{"error": "crate_not_found"})
		return
	}
	planFakeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "name": "Crate " + r.PathValue("id"), "state": state, "tasks": []any{}})
}

func (f *planFakeFactory) getTask(w http.ResponseWriter, r *http.Request) {
	task, ok := f.tasks[r.PathValue("id")]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	planFakeJSON(w, http.StatusOK, task)
}

// Operator acts, applied directly to the fake; push never sends them.

func (f *planFakeFactory) confirmAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, requirement := range f.requirements {
		if f.seeded[id] {
			continue
		}
		for index := range requirement.versions {
			if version := &requirement.versions[index]; !version.Confirmed && !version.Retired {
				version.Confirmed, requirement.doc.CurrentVersion = true, version.Version
			}
		}
	}
	for id, design := range f.designs {
		if f.seeded[id] {
			continue
		}
		for index := range design.versions {
			if version := &design.versions[index]; !version.Confirmed && !version.Dismissed {
				version.Confirmed, design.doc.CurrentVersion = true, version.Version
			}
		}
	}
	for id, decision := range f.decisions {
		if decision.Status == core.DecisionProposed && !f.seeded[id] {
			decision.Status = core.DecisionConfirmed
			f.decisions[id] = decision
		}
	}
}

func (f *planFakeFactory) dismissRequirement(id string, number int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	requirement := f.requirements[id]
	requirement.versions[number-1].Retired = true
	if requirement.onlyProposalDismissed() {
		requirement.doc.Archived, requirement.doc.ArchiveReason = true, core.ArchiveReasonOnlyProposalDismissed
	}
}

func (f *planFakeFactory) dismissDesign(id string, number int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	design := f.designs[id]
	design.versions[number-1].Dismissed = true
	if design.onlyProposalDismissed() {
		design.doc.Archived, design.doc.ArchiveReason = true, core.ArchiveReasonOnlyProposalDismissed
	}
}

func (f *planFakeFactory) setDecisionStatus(id string, status core.DecisionStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	decision, held := f.decisions[id]
	if !held {
		f.seeded[id] = true
	}
	decision.ID, decision.Status = id, status
	if decision.Statement == "" {
		decision.Statement, decision.Context, decision.AlternativesRejected = "Seeded "+id+".", "Seeded context.", "None."
	}
	f.decisions[id] = decision
}

// seedRequirement stores versions from contents; versions up to current are
// confirmed.
func (f *planFakeFactory) seedRequirement(t *testing.T, id, title string, current, highWater int, contents ...string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	requirement := &planFakeRequirement{doc: core.Requirement{ID: id, Title: title, Slug: core.RequirementSlug(title), CurrentVersion: current, StatementHighWaterMark: highWater, Workspace: "demo"}}
	for index, content := range contents {
		version, err := f.newRequirementVersion(id, index+1, content)
		if err != nil {
			t.Fatal(err)
		}
		version.Confirmed = index+1 <= current
		requirement.versions = append(requirement.versions, version)
	}
	f.requirements[id], f.seeded[id] = requirement, true
}

func (f *planFakeFactory) seedDesign(id, title string, current int, contents ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	design := &planFakeDesign{doc: core.SystemDesign{ID: id, Title: title, Slug: core.RequirementSlug(title), Category: "Feature design", CurrentVersion: current, Workspace: "demo"}}
	for index, content := range contents {
		design.versions = append(design.versions, core.SystemDesignVersion{DocumentID: id, Version: index + 1, Content: core.NormalizeSystemDesignContent(content), Confirmed: index+1 <= current, Workspace: "demo"})
	}
	f.designs[id], f.seeded[id] = design, true
}

// seedDismissedDesign gives the factory a design whose only proposal, version
// 1, was dismissed. A create item can still post to such a document, so the
// tests of a push that succeeds start from one.
func (f *planFakeFactory) seedDismissedDesign(id, title string) {
	f.seedDesign(id, title, 0, "# "+title+"\n\nThe dismissed text.\n")
	f.dismissDesign(id, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.seeded, id)
}

func (f *planFakeFactory) postsTo(prefix string) []planFakePost {
	f.mu.Lock()
	defer f.mu.Unlock()
	var found []planFakePost
	for _, post := range f.posts {
		if strings.HasPrefix(post.Path, prefix) {
			found = append(found, post)
		}
	}
	return found
}

func (f *planFakeFactory) postCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts)
}

func pushPlan(t *testing.T, root, layer string, extra ...string) (string, error) {
	t.Helper()
	return runPlanCommand(t, append([]string{"push", root, "--layer", layer}, extra...)...)
}

func mustPushPlan(t *testing.T, root, layer string) string {
	t.Helper()
	out, err := pushPlan(t, root, layer)
	if err != nil {
		t.Fatalf("push %s: %v\n%s", layer, err, out)
	}
	return out
}

// pushPlanThrough pushes and confirms every layer before layer.
func pushPlanThrough(t *testing.T, f *planFakeFactory, root, layer string) {
	t.Helper()
	for _, earlier := range PlanLayers[:planLayerRank(layer)] {
		mustPushPlan(t, root, earlier)
		f.confirmAll()
	}
}

func planPushRecord(t *testing.T, root, itemID string) PlanPushRecord {
	t.Helper()
	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatal(err)
	}
	return state.Pushes[itemID]
}

func readPlanStateBytes(t *testing.T, root string) []byte {
	t.Helper()
	data, err := os.ReadFile(planStatePath(root))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return data
}

// failPlanStateSaveAt fails the nth state replacement from now; the
// returned function restores the writer.
func failPlanStateSaveAt(t *testing.T, n int) func() {
	t.Helper()
	previous := planStateWriter.rename
	calls := 0
	planStateWriter.rename = func(oldPath, newPath string) error {
		calls++
		if calls == n {
			return errors.New("injected state write failure")
		}
		return previous(oldPath, newPath)
	}
	restore := func() { planStateWriter.rename = previous }
	t.Cleanup(restore)
	return restore
}

func expectPlanLine(t *testing.T, out, prefix string, fragments ...string) {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		matched := true
		for _, fragment := range fragments {
			if !strings.Contains(line, fragment) {
				matched = false
			}
		}
		if matched {
			return
		}
	}
	t.Fatalf("no line %q containing %q in:\n%s", prefix, fragments, out)
}

// expectPlanRefusal asserts the push failed, printed the refusal, and
// posted nothing.
func expectPlanRefusal(t *testing.T, f *planFakeFactory, root, layer, prefix string, fragments ...string) string {
	t.Helper()
	before := f.postCount()
	out, err := pushPlan(t, root, layer)
	if err == nil {
		t.Fatalf("push %s succeeded; want refusal %q\n%s", layer, prefix, out)
	}
	expectPlanLine(t, out, prefix, fragments...)
	if after := f.postCount(); after != before {
		t.Fatalf("refused push posted %d request(s)", after-before)
	}
	return out
}

// newPlanDraftDir returns an empty draft directory outside any git working
// tree.
func newPlanDraftDir(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	isolatePlanGit(t, base)
	return filepath.Join(base, "draft")
}

func planRequirementText(title string, criteria ...string) string {
	var body strings.Builder
	fmt.Fprintf(&body, "# %s\n\nThe %s keeps drafts local.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: The CLI shall check drafts.\n  acceptance_criteria:\n", title, strings.ToLower(title))
	for _, id := range criteria {
		fmt.Fprintf(&body, "    - id: %s\n      statement: When %s runs, the CLI shall pass.\n", id, id)
	}
	body.WriteString("```\n")
	return body.String()
}

const planDesignText = "# Revised design\n\nThe design text.\n\n```conveyor:governs\n- repo: elsewhere\n  paths:\n    - src/**\n```\n"

// REQ-3, AC-3.5, AC-3.7, AC-3.9: the layers post in order as unconfirmed
// proposals and tasks; each layer waits for the confirmation of the earlier
// ones; draft-local IDs become server IDs; cited items post first.
func TestPlanPushLayersInOrder(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.setDecisionStatus("DEC-80", core.DecisionConfirmed)
	root := newPlanFixture(t)
	writePlanFile(t, root, "decisions/a-follow.yaml", "statement: Follow draft:dec/use-cli for req-demo REQ-1.\ncontext: req-demo AC-1.1 needs it.\nalternatives_rejected: None.\n")
	writePlanFile(t, root, "tasks/a-docs.md", "---\nrepo: conveyor\ndepends_on: [draft:task/build]\n---\nDocument req-demo AC-1.1 after draft:task/build.\n")
	approveAllPlanItems(t, root)

	expectPlanRefusal(t, f, root, PlanLayerDecisions, "req-demo: AC-3.8:", "unpushed")
	out := mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "posted req-demo:", "req-demo v1 (pending)")
	expectPlanRefusal(t, f, root, PlanLayerDecisions, "req-demo: AC-3.8:", "req-demo v1 is pending")
	f.confirmAll()

	out = mustPushPlan(t, root, PlanLayerDecisions)
	decisions := f.postsTo("/v1/decisions")
	if len(decisions) != 2 || decisions[0].Body["id"] != "DEC-81" || decisions[1].Body["id"] != "DEC-82" {
		t.Fatalf("decision posts = %+v", decisions)
	}
	if !strings.Contains(decisions[1].Body["statement"].(string), "Follow DEC-81 for") {
		t.Fatalf("draft:dec/a-follow was posted before the decision it cites, or kept the draft-local ID: %v", decisions[1].Body)
	}
	expectPlanLine(t, out, "posted draft:dec/use-cli:", "DEC-81")
	expectPlanLine(t, out, "posted draft:dec/a-follow:", "DEC-82")
	expectPlanRefusal(t, f, root, PlanLayerSystemDesigns, "draft:dec/use-cli: AC-3.8:", "DEC-81 is pending")
	f.confirmAll()

	mustPushPlan(t, root, PlanLayerSystemDesigns)
	design := f.postsTo("/v1/system-designs")[0]
	if want := []string{"content"}; !reflect.DeepEqual(planSortedKeys(design.Body), want) {
		t.Fatalf("system design body keys = %v", planSortedKeys(design.Body))
	}
	if content := design.Body["content"].(string); !strings.Contains(content, "Links: req-demo REQ-1, DEC-81.") || strings.Contains(content, "draft:") {
		t.Fatalf("system design content = %q", content)
	}
	expectPlanRefusal(t, f, root, PlanLayerTasks, "feature-demo: AC-3.8:", "feature-demo v2 is pending")
	f.confirmAll()

	out = mustPushPlan(t, root, PlanLayerTasks)
	tasks := f.postsTo("/v1/tasks")
	if len(tasks) != 3 {
		t.Fatalf("task posts = %+v", tasks)
	}
	order := []string{}
	for _, post := range tasks {
		order = append(order, post.IntakeKey[strings.Index(post.IntakeKey, "draft:task/"):strings.LastIndex(post.IntakeKey, ":sha256")])
	}
	if strings.Join(order, ",") != "draft:task/build,draft:task/a-docs,draft:task/docs" {
		t.Fatalf("task post order = %v", order)
	}
	build := tasks[0].Body
	if build["repo"] != "conveyor" || !reflect.DeepEqual(build["requirement_ids"], []any{"req-demo"}) || !reflect.DeepEqual(build["system_design_ids"], []any{"feature-demo"}) {
		t.Fatalf("build task body = %v", build)
	}
	if !strings.Contains(build["body"].(string), "following DEC-81.") {
		t.Fatalf("build task body keeps draft-local IDs: %q", build["body"])
	}
	for _, gate := range []string{"plan_state", "spec_approval", "merge_approval", "plan", "plan_base_commit", "plan_approved"} {
		if _, ok := build[gate]; ok {
			t.Fatalf("task states no %s but the request carries %v", gate, build[gate])
		}
	}
	buildID := planPushRecord(t, root, "draft:task/build").ServerID
	for _, post := range tasks[1:] {
		if !reflect.DeepEqual(post.Body["depends_on"], []any{buildID}) {
			t.Fatalf("dependent task depends_on = %v, want [%s]", post.Body["depends_on"], buildID)
		}
		if !strings.Contains(post.Body["body"].(string), "after "+buildID+".") {
			t.Fatalf("dependent task body = %q", post.Body["body"])
		}
	}
	expectPlanLine(t, out, "posted draft:task/build:", "task "+buildID+" (queued)")
}

func planSorted(values []string) []string {
	sorted := append([]string(nil), values...)
	sort.Strings(sorted)
	return sorted
}

// AC-3.1, DEC-162(4): requirements, decisions, System Design documents, and
// tasks without an execution plan file push without a prior plan approve. A
// stale approval of an ordinary item does not block it either.
func TestPlanPushWithoutApproval(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	if _, err := os.Stat(filepath.Join(root, planStateDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture has a state directory before push: %v", err)
	}
	layers := []struct {
		layer, posts string
		items        []string
	}{
		{PlanLayerRequirements, "/v1/requirements", []string{"req-demo"}},
		{PlanLayerDecisions, "/v1/decisions", []string{"draft:dec/use-cli"}},
		{PlanLayerSystemDesigns, "/v1/system-designs", []string{"feature-demo"}},
		{PlanLayerTasks, "/v1/tasks", []string{"draft:task/build", "draft:task/docs"}},
	}
	draftID := ""
	for _, tc := range layers {
		out := mustPushPlan(t, root, tc.layer)
		for _, id := range tc.items {
			expectPlanLine(t, out, "posted "+id+":")
			if record := planPushRecord(t, root, id); record.Phase != PlanPushPosted || record.ServerID == "" {
				t.Fatalf("%s: record after a direct push = %+v", id, record)
			}
		}
		if posts := f.postsTo(tc.posts); len(posts) != len(tc.items) {
			t.Fatalf("%s: %d post(s), want %d", tc.layer, len(posts), len(tc.items))
		}
		state, err := LoadPlanState(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Approvals) != 0 {
			t.Fatalf("%s: push recorded approvals %v", tc.layer, state.Approvals)
		}
		if draftID == "" {
			draftID = state.DraftID
		}
		if state.DraftID == "" || state.DraftID != draftID {
			t.Fatalf("%s: draft_id %q, want the one saved by the first push %q", tc.layer, state.DraftID, draftID)
		}
		f.confirmAll()
	}
	for _, post := range f.postsTo("/v1/tasks") {
		if !strings.HasPrefix(post.IntakeKey, "plan:"+draftID+":draft:task/") {
			t.Fatalf("intake key %q does not use the saved draft_id %s", post.IntakeKey, draftID)
		}
	}

	// An approval recorded before an ordinary item changed does not stop
	// its push.
	f = newPlanFakeFactory(t)
	root = newPlanFixture(t)
	approveAllPlanItems(t, root)
	writePlanFile(t, root, "requirements/req-demo.md", strings.Replace(planFixtureRequirement, "keeps drafts local", "keeps every draft local", 1))
	if out, err := runPlanCommand(t, "status", root); err != nil || !strings.Contains(out, "changed since approval") {
		t.Fatalf("status after the change: %v\n%s", err, out)
	}
	out := mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "posted req-demo:", "req-demo v1 (pending)")
	if posts := f.postsTo("/v1/requirements"); len(posts) != 1 || !strings.Contains(posts[0].Body["content"].(string), "keeps every draft local") {
		t.Fatalf("requirement posts = %+v", posts)
	}
}

// Invariant 29 of component-cli-onboarding: a real push saves a missing
// draft_id once, before its first post and after every pre-check. A save
// failure posts nothing. An existing draft_id is never replaced.
func TestPlanPushDraftID(t *testing.T) {
	t.Run("saved before the first post", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		var atPost []string
		f.refusePost = func(path string, body map[string]any) (planFakeRefusal, bool) {
			state, err := LoadPlanState(root)
			if err != nil {
				t.Errorf("read state at post: %v", err)
			}
			atPost = append(atPost, state.DraftID)
			return planFakeRefusal{}, false
		}
		mustPushPlan(t, root, PlanLayerRequirements)
		saved := planDraftIDOf(t, root)
		if len(atPost) != 1 || atPost[0] == "" || atPost[0] != saved {
			t.Fatalf("draft_id at post = %q, saved %q", atPost, saved)
		}
		if saved == planDryRunDraftID {
			t.Fatal("a real push saved the dry-run placeholder")
		}
	})

	t.Run("refused pre-check writes nothing", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		expectPlanRefusal(t, f, root, PlanLayerDecisions, "req-demo: AC-3.8:", "unpushed")
		if _, err := os.Stat(filepath.Join(root, planStateDir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a refused push created the state directory: %v", err)
		}
	})

	t.Run("save failure posts nothing", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		restore := failPlanStateSaveAt(t, 1)
		out, err := pushPlan(t, root, PlanLayerRequirements)
		if err == nil || !strings.Contains(err.Error(), "nothing posted because the draft_id was not saved") {
			t.Fatalf("push with a failed draft_id save: %v\n%s", err, out)
		}
		if f.postCount() != 0 || strings.Contains(out, "posted") {
			t.Fatalf("a failed draft_id save posted %d request(s)\n%s", f.postCount(), out)
		}
		if data := readPlanStateBytes(t, root); data != nil {
			t.Fatalf("a failed draft_id save left state %s", data)
		}
		restore()
		mustPushPlan(t, root, PlanLayerRequirements)
		if planDraftIDOf(t, root) == "" || f.postCount() != 1 {
			t.Fatalf("retry after the failed save: draft_id %q, %d post(s)", planDraftIDOf(t, root), f.postCount())
		}
	})

	t.Run("existing draft_id kept", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		const existing = "11111111-2222-4333-8444-555555555555"
		if err := SavePlanState(root, PlanState{DraftID: existing}); err != nil {
			t.Fatal(err)
		}
		pushPlanThrough(t, f, root, PlanLayerTasks)
		mustPushPlan(t, root, PlanLayerTasks)
		if got := planDraftIDOf(t, root); got != existing {
			t.Fatalf("draft_id = %q, want %q", got, existing)
		}
		for _, post := range f.postsTo("/v1/tasks") {
			if !strings.HasPrefix(post.IntakeKey, "plan:"+existing+":") {
				t.Fatalf("intake key %q does not use the existing draft_id", post.IntakeKey)
			}
		}
	})

	t.Run("lost task answer recovers with the saved intake key", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		pushPlanThrough(t, f, root, PlanLayerTasks)
		f.dropAnswer["/v1/tasks"] = true
		out, err := pushPlan(t, root, PlanLayerTasks)
		if err == nil || !strings.Contains(out, "draft:task/build: the post got no factory answer") {
			t.Fatalf("push with a lost task answer: %v\n%s", err, out)
		}
		draftID := planDraftIDOf(t, root)
		record := planPushRecord(t, root, "draft:task/build")
		if record.Phase != PlanPushIntent || !strings.HasPrefix(record.IntakeKey, "plan:"+draftID+":draft:task/build:") {
			t.Fatalf("intent after the lost answer = %+v, draft_id %s", record, draftID)
		}
		out = mustPushPlan(t, root, PlanLayerTasks)
		expectPlanLine(t, out, "posted draft:task/build:", "task 261020-t001")
		if len(f.tasks) != 2 {
			t.Fatalf("retry created %d task(s), want build and docs once each", len(f.tasks))
		}
		posts := f.postsTo("/v1/tasks")
		if posts[0].IntakeKey != posts[1].IntakeKey || planDraftIDOf(t, root) != draftID {
			t.Fatalf("retry changed the intake key or draft_id: %q, %q", posts[0].IntakeKey, posts[1].IntakeKey)
		}
		out = mustPushPlan(t, root, PlanLayerTasks)
		expectPlanLine(t, out, "draft:task/build: unchanged since push;", "261020-t001")
		if len(f.tasks) != 2 {
			t.Fatalf("unchanged rerun created a task: %d", len(f.tasks))
		}
	})
}

func planDraftIDOf(t *testing.T, root string) string {
	t.Helper()
	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatal(err)
	}
	return state.DraftID
}

// AC-3.8, AC-3.14: a pending or dismissed earlier-layer item refuses the
// layer; removing a dismissed item stops the block, and the offline check
// fails every remaining item that cites it.
func TestPlanPushEarlierLayerStates(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	origSD := readTestDraftFile(t, root, "system-designs/feature-demo.md")
	writePlanFile(t, root, "decisions/extra.yaml", "statement: Keep req-demo REQ-1 small.\ncontext: req-demo AC-1.1 is narrow.\nalternatives_rejected: None.\n")
	writePlanFile(t, root, "system-designs/feature-demo.md", origSD+"\nFollows draft:dec/extra.\n")
	approveAllPlanItems(t, root)
	pushPlanThrough(t, f, root, PlanLayerDecisions)
	mustPushPlan(t, root, PlanLayerDecisions)
	extra := planPushRecord(t, root, "draft:dec/extra").ServerID
	useCLI := planPushRecord(t, root, "draft:dec/use-cli").ServerID
	f.setDecisionStatus(useCLI, core.DecisionConfirmed)
	f.setDecisionStatus(extra, core.DecisionDismissed)
	expectPlanRefusal(t, f, root, PlanLayerSystemDesigns, "draft:dec/extra: AC-3.8:", extra+" is dismissed")

	writePlanFile(t, root, "system-designs/feature-demo.md", origSD)
	if err := os.Remove(filepath.Join(root, "decisions", "extra.yaml")); err != nil {
		t.Fatal(err)
	}
	out := mustPushPlan(t, root, PlanLayerSystemDesigns)
	expectPlanLine(t, out, "posted feature-demo:", "feature-demo v2")

	f.setDecisionStatus(useCLI, core.DecisionDismissed)
	if err := os.Remove(filepath.Join(root, "decisions", "use-cli.yaml")); err != nil {
		t.Fatal(err)
	}
	out = expectPlanRefusal(t, f, root, PlanLayerTasks, "draft:task/build: AC-1.6:", "draft:dec/use-cli")
	expectPlanLine(t, out, "feature-demo: AC-1.6:", "draft:dec/use-cli")
}

// AC-3.2, AC-3.15: unconfirmed citations outside the layer and an
// unconfirmed supersedes target refuse the layer; a confirmed supersedes
// target is carried.
func TestPlanPushCitationsConfirmed(t *testing.T) {
	cases := []struct {
		name, layer, rel, content, prefix string
		fragments                         []string
	}{
		{"unheld requirement", PlanLayerRequirements, "requirements/req-demo.md", strings.Replace(planFixtureRequirement, "keeps drafts local.", "keeps drafts local, as req-missing REQ-1 says.", 1), "req-demo: AC-3.2:", []string{"req-missing", "does not hold"}},
		{"proposed decision", PlanLayerDecisions, "decisions/use-cli.yaml", "statement: Check drafts as req-demo REQ-1 and DEC-7 require.\ncontext: req-demo AC-1.1.\nalternatives_rejected: None.\n", "draft:dec/use-cli: AC-3.2:", []string{"DEC-7", "proposed"}},
		{"superseded decision", PlanLayerDecisions, "decisions/use-cli.yaml", "statement: Check drafts as req-demo REQ-1 and DEC-6 require.\ncontext: req-demo AC-1.1.\nalternatives_rejected: None.\n", "draft:dec/use-cli: AC-3.2:", []string{"DEC-6", "superseded"}},
		{"unheld decision", PlanLayerDecisions, "decisions/use-cli.yaml", "statement: Check drafts as req-demo REQ-1 and DEC-99 require.\ncontext: req-demo AC-1.1.\nalternatives_rejected: None.\n", "draft:dec/use-cli: AC-3.2:", []string{"DEC-99", "does not hold"}},
		{"unconfirmed supersedes", PlanLayerDecisions, "decisions/use-cli.yaml", planFixtureDecision + "supersedes: DEC-7\n", "draft:dec/use-cli: AC-3.15:", []string{"DEC-7", "proposed"}},
		{"unheld design", PlanLayerTasks, "tasks/build.md", "---\nrepo: conveyor\nsystem_design_ids: [feature-demo, component-missing]\n---\nImplement req-demo AC-1.1 following draft:dec/use-cli.\n", "draft:task/build: AC-3.2:", []string{"component-missing", "does not hold"}},
		{"unconfirmed design", PlanLayerTasks, "tasks/build.md", "---\nrepo: conveyor\n---\nImplement req-demo AC-1.1 as component-pending and draft:dec/use-cli describe.\n", "draft:task/build: AC-3.2:", []string{"component-pending", "no confirmed version"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanFakeFactory(t)
			f.setDecisionStatus("DEC-6", core.DecisionSuperseded)
			f.setDecisionStatus("DEC-7", core.DecisionProposed)
			f.seedDesign("component-pending", "Pending component", 0, planDesignText)
			root := newPlanFixture(t)
			writePlanFile(t, root, tc.rel, tc.content)
			approveAllPlanItems(t, root)
			pushPlanThrough(t, f, root, tc.layer)
			expectPlanRefusal(t, f, root, tc.layer, tc.prefix, tc.fragments...)
		})
	}

	f := newPlanFakeFactory(t)
	f.setDecisionStatus("DEC-8", core.DecisionConfirmed)
	root := newPlanFixture(t)
	writePlanFile(t, root, "decisions/use-cli.yaml", planFixtureDecision+"supersedes: DEC-8\n")
	approveAllPlanItems(t, root)
	pushPlanThrough(t, f, root, PlanLayerDecisions)
	mustPushPlan(t, root, PlanLayerDecisions)
	if posted := f.postsTo("/v1/decisions")[0]; posted.Body["supersedes"] != "DEC-8" || posted.Body["id"] != "DEC-9" {
		t.Fatalf("superseding decision body = %v", posted.Body)
	}
}

// AC-3.11, AC-3.12: stale or unequal bases, reused identifiers across every
// version, held IDs and slugs, and missing or archived revised documents
// refuse the layer and post nothing.
func TestPlanPushRevisionRules(t *testing.T) {
	v1 := planRequirementText("Revised capability", "AC-1.1", "AC-1.3")
	v2 := planRequirementText("Revised capability", "AC-1.1")
	revise := func(base int, content string) string {
		return fmt.Sprintf("---\nmode: revise\nbase_version: %d\n---\n%s", base, content)
	}
	cases := []struct {
		name, rel, content, base, prefix string
		fragments                        []string
	}{
		{"stale base version", "requirements/req-rev.md", revise(1, planRequirementText("Revised capability", "AC-1.1", "AC-1.4")), v1, "req-rev: AC-3.11:", []string{"base version is v1", "current confirmed version is v2"}},
		{"base copy differs", "requirements/req-rev.md", revise(2, planRequirementText("Revised capability", "AC-1.1", "AC-1.4")), strings.Replace(v2, "keeps drafts", "keeps all drafts", 1), "req-rev: AC-3.11:", []string{"v2 differs from requirements/req-rev.base.md"}},
		{"criterion reused from an older version", "requirements/req-rev.md", revise(2, planRequirementText("Revised capability", "AC-1.1", "AC-1.2")), v2, "req-rev: AC-3.12:", []string{"AC-1.2 reuses a retired identifier", "AC-1.3"}},
		{"missing document", "requirements/req-none.md", revise(1, v2), v2, "req-none: AC-3.12:", []string{"does not hold"}},
		{"archived document", "requirements/req-arch.md", revise(1, v2), v2, "req-arch: AC-3.12:", []string{"is archived"}},
		{"held ID", "requirements/req-arch.md", "---\nmode: create\n---\n" + planRequirementText("Fresh capability", "AC-1.1"), "", "req-arch: AC-3.12:", []string{"already holds that ID"}},
		{"held slug", "requirements/req-fresh.md", "---\nmode: create\n---\n" + planRequirementText("Archived capability", "AC-1.1"), "", "req-fresh: AC-3.12:", []string{`"archived-capability"`, "req-arch"}},
		{"held design slug", "system-designs/feature-fresh.md", "---\nmode: create\ntitle: Pending component\ncategory: Feature design\n---\n" + planDesignText, "", "feature-fresh: AC-3.12:", []string{`"pending-component"`, "component-pending"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanFakeFactory(t)
			f.seedRequirement(t, "req-rev", "Revised capability", 2, 1, v1, v2)
			f.seedRequirement(t, "req-arch", "Archived capability", 1, 1, v2)
			f.mu.Lock()
			f.requirements["req-arch"].doc.Archived = true
			f.mu.Unlock()
			f.seedDesign("component-pending", "Pending component", 0, planDesignText)
			root := newPlanDraftDir(t)
			writePlanFile(t, root, tc.rel, tc.content)
			if tc.base != "" {
				writePlanFile(t, root, strings.TrimSuffix(tc.rel, ".md")+".base.md", tc.base)
			}
			approveAllPlanItems(t, root)
			layer := strings.Split(tc.rel, "/")[0]
			expectPlanRefusal(t, f, root, layer, tc.prefix, tc.fragments...)
		})
	}

	// A design that would be new is refused before the layer posts anything,
	// also against a server that still accepts it. The revision beside it is
	// valid, so only the new design holds the layer back.
	t.Run("new system design", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		f.allowConfirmDismiss = true
		f.seedDesign("component-rev", "Revised design", 1, planDesignText)
		root := newPlanDraftDir(t)
		writePlanFile(t, root, "system-designs/component-rev.md", revise(1, planDesignText+"\nMore.\n"))
		writePlanFile(t, root, "system-designs/component-rev.base.md", planDesignText)
		writePlanFile(t, root, "system-designs/feature-fresh.md", "---\nmode: create\ntitle: Fresh design\ncategory: Feature design\n---\n"+planDesignText)
		for _, flags := range [][]string{nil, {"--dry-run"}, {"--confirm"}} {
			out, err := pushPlan(t, root, PlanLayerSystemDesigns, flags...)
			if err == nil || !strings.Contains(err.Error(), "nothing posted") {
				t.Fatalf("push %v = %v, want a refusal\n%s", flags, err, out)
			}
			expectPlanLine(t, out, "feature-fresh: "+planRuleDesignCreation+":", "creates a new System Design document", "mode: revise")
			if state := readPlanStateBytes(t, root); f.postCount() != 0 || len(f.confirmCalls) != 0 || len(state) != 0 {
				t.Fatalf("push %v: posts %d, confirms %v, state %q; want none", flags, f.postCount(), f.confirmCalls, state)
			}
		}

		// An older CLI can leave an intent whose post never arrived. The
		// retry is still a creation, and it keeps the record.
		draft := readPlanFixture(t, root)
		intentAt := time.Now().UTC()
		draft.State.Pushes["feature-fresh"] = PlanPushRecord{Digest: planDigests(t, root)["feature-fresh"], Phase: PlanPushIntent, IntentAt: &intentAt}
		if err := SavePlanState(root, draft.State); err != nil {
			t.Fatal(err)
		}
		before := readPlanStateBytes(t, root)
		expectPlanRefusal(t, f, root, PlanLayerSystemDesigns, "feature-fresh: "+planRuleDesignCreation+":", "creates a new System Design document")
		if !bytes.Equal(before, readPlanStateBytes(t, root)) {
			t.Fatal("the refused retry changed the state")
		}

		// The same intent whose post did arrive is recovered without a post.
		f.seedDesign("feature-fresh", "Fresh design", 0, planDesignText)
		out := mustPushPlan(t, root, PlanLayerSystemDesigns)
		expectPlanLine(t, out, "recovered feature-fresh:", "feature-fresh v1")
		expectPlanLine(t, out, "posted component-rev:", "component-rev v2 (pending)")
	})

	// The version route carries text only, so a reopened design cannot take a
	// category, or a title that no heading states.
	t.Run("reopened system design with a new identity", func(t *testing.T) {
		for _, tc := range []struct{ title, category, content, want string }{
			{"Kept design", "Component design", planDesignText, `category "Feature design"`},
			{"Other design", "Feature design", strings.TrimPrefix(planDesignText, "# Revised design\n\n"), `title to "Other design"`},
		} {
			f := newPlanFakeFactory(t)
			f.seedDismissedDesign("feature-kept", "Kept design")
			root := newPlanDraftDir(t)
			writePlanFile(t, root, "system-designs/feature-kept.md", "---\nmode: create\ntitle: "+tc.title+"\ncategory: "+tc.category+"\n---\n"+tc.content)
			expectPlanRefusal(t, f, root, PlanLayerSystemDesigns, "feature-kept: "+planRuleDesignCreation+":", tc.want)
		}

		// The heading names the reopened design, also behind blank text that
		// the factory trims, so its slug is the one that must be free.
		f := newPlanFakeFactory(t)
		f.seedDismissedDesign("feature-kept", "Kept design")
		root := newPlanDraftDir(t)
		writePlanFile(t, root, "system-designs/feature-kept.md", "---\nmode: create\ntitle: Other design\ncategory: Feature design\n---\n \n "+planDesignText)
		f.seedDesign("component-held", "Revised design", 1, planDesignText)
		expectPlanRefusal(t, f, root, PlanLayerSystemDesigns, "feature-kept: AC-3.12:", `"revised-design"`, "component-held")
		f.mu.Lock()
		delete(f.designs, "component-held")
		f.mu.Unlock()
		// Another item of the layer that reopens under the same heading would
		// fail after the first one posted.
		f.seedDismissedDesign("feature-twin", "Twin design")
		twin := "system-designs/feature-twin.md"
		writePlanFile(t, root, twin, "---\nmode: create\ntitle: Twin design\ncategory: Feature design\n---\n"+planDesignText)
		expectPlanRefusal(t, f, root, PlanLayerSystemDesigns, "feature-twin: AC-3.12:", `"revised-design"`, "feature-kept")
		if err := os.Remove(filepath.Join(root, twin)); err != nil {
			t.Fatal(err)
		}
		expectPlanLine(t, mustPushPlan(t, root, PlanLayerSystemDesigns), "posted feature-kept:", "feature-kept v2 (pending)")

		// A heading that cites a draft decision is compared with the decision's
		// server ID in it, as push sends it.
		f = newPlanFakeFactory(t)
		root = newPlanFixture(t)
		writePlanFile(t, root, "system-designs/feature-demo.md", strings.Replace(planFixtureDesign, "\n# Demo design\n", "\n# Demo of draft:dec/use-cli\n", 1))
		pushPlanThrough(t, f, root, PlanLayerSystemDesigns)
		decision := planPushRecord(t, root, "draft:dec/use-cli").ServerID
		f.seedDesign("component-held", "Demo of "+decision, 1, planDesignText)
		expectPlanRefusal(t, f, root, PlanLayerSystemDesigns, "feature-demo: AC-3.12:", `"`+core.RequirementSlug("Demo of "+decision)+`"`, "component-held")
	})

	t.Run("statement under the high-water mark", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		f.seedRequirement(t, "req-rev", "Revised capability", 2, 3, v1, v2)
		root := newPlanDraftDir(t)
		writePlanFile(t, root, "requirements/req-rev.md", revise(2, planRequirementWithSecond()))
		writePlanFile(t, root, "requirements/req-rev.base.md", v2)
		approveAllPlanItems(t, root)
		expectPlanRefusal(t, f, root, PlanLayerRequirements, "req-rev: AC-3.12:", "REQ-2 reuses a retired identifier", "REQ-3")
	})

	t.Run("intent to create a held ID", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		f.seedRequirement(t, "req-demo", "Other capability", 0, 1, planRequirementText("Other capability", "AC-1.1"))
		root := newPlanFixture(t)
		approveAllPlanItems(t, root)
		draft := readPlanFixture(t, root)
		intentAt := time.Now().UTC()
		draft.State.Pushes["req-demo"] = PlanPushRecord{Digest: draft.State.Approvals["req-demo"], Phase: PlanPushIntent, IntentAt: &intentAt}
		if err := SavePlanState(root, draft.State); err != nil {
			t.Fatal(err)
		}
		out := expectPlanRefusal(t, f, root, PlanLayerRequirements, "req-demo: AC-3.12:", "earlier push recorded intent", "no version equals this item")
		if lines := planLinesWith(strings.Split(strings.TrimSpace(out), "\n"), "req-demo:"); len(lines) != 1 {
			t.Fatalf("refusal lines = %q", lines)
		}
	})

	t.Run("criterion reinstated from an older version", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		f.seedRequirement(t, "req-rev", "Revised capability", 2, 1, v1, v2)
		root := newPlanDraftDir(t)
		writePlanFile(t, root, "requirements/req-rev.md", revise(2, v1))
		writePlanFile(t, root, "requirements/req-rev.base.md", v2)
		approveAllPlanItems(t, root)
		out := mustPushPlan(t, root, PlanLayerRequirements)
		expectPlanLine(t, out, "posted req-rev:", "req-rev v3")
	})
}

func planRequirementWithSecond() string {
	return "# Revised capability\n\nThe revised capability keeps drafts local.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: The CLI shall check drafts.\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: When AC-1.1 runs, the CLI shall pass.\n- id: REQ-2\n  statement: The CLI shall stay small.\n  acceptance_criteria:\n    - id: AC-2.1\n      statement: When it grows, the CLI shall refuse.\n```\n"
}

// AC-3.13, DEC-162(2), DEC-162(3): a changed item is refused while its
// proposal is pending, after it was confirmed, or after its task was
// created; once its proposal is dismissed, the revised item posts as a new
// proposal without a new plan approve.
func TestPlanPushChangedItems(t *testing.T) {
	change := strings.Replace(planFixtureRequirement, "keeps drafts local", "keeps every draft local", 1)

	t.Run("pending and confirmed", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		mustPushPlan(t, root, PlanLayerRequirements)
		writePlanFile(t, root, "requirements/req-demo.md", change)
		out := mustPushPlan(t, root, PlanLayerRequirements)
		expectPlanLine(t, out, "posted req-demo:", "req-demo v2 (pending)")
		if rec := planPushRecord(t, root, "req-demo"); rec.Version != 2 || len(rec.PendingVersions) != 1 || rec.PendingVersions[0] != 1 {
			t.Fatalf("record after created-item pending amendment = %+v, want Version=2 PendingVersions=[1]", rec)
		}
		f.confirmAll()
		writePlanFile(t, root, "requirements/req-demo.md", strings.Replace(change, "keeps every draft local", "keeps all drafts local", 1))
		expectPlanRefusal(t, f, root, PlanLayerRequirements, "req-demo: AC-3.13:", "req-demo v2 was confirmed")
		if posts := f.postsTo("/v1/requirements"); len(posts) != 2 {
			t.Fatalf("requirement posts = %d, want create + v2 version post only", len(posts))
		}
		if vPosts := f.postsTo("/v1/requirements/req-demo/versions"); len(vPosts) != 1 {
			t.Fatalf("requirement version posts = %d, want 1", len(vPosts))
		}
	})

	t.Run("task created", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		pushPlanThrough(t, f, root, PlanLayerTasks)
		mustPushPlan(t, root, PlanLayerTasks)
		id := planPushRecord(t, root, "draft:task/build").ServerID
		writePlanFile(t, root, "tasks/build.md", planFixtureBuildTask+"Also log the result.\n")
		expectPlanRefusal(t, f, root, PlanLayerTasks, "draft:task/build: AC-3.13:", "task "+id)
	})

	t.Run("dismissed revision", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		v1 := planRequirementText("Revised capability", "AC-1.1")
		f.seedRequirement(t, "req-rev", "Revised capability", 1, 1, v1)
		root := newPlanDraftDir(t)
		revise := "---\nmode: revise\nbase_version: 1\n---\n"
		writePlanFile(t, root, "requirements/req-rev.md", revise+strings.Replace(v1, "keeps drafts", "keeps all drafts", 1))
		writePlanFile(t, root, "requirements/req-rev.base.md", v1)
		mustPushPlan(t, root, PlanLayerRequirements)
		f.dismissRequirement("req-rev", 2)
		posts := f.postCount()
		out := mustPushPlan(t, root, PlanLayerRequirements)
		expectPlanLine(t, out, "req-rev: unchanged since push;", "req-rev v2 is dismissed")
		if f.postCount() != posts {
			t.Fatal("an unchanged rerun of a dismissed revision posted")
		}
		writePlanFile(t, root, "requirements/req-rev.md", revise+strings.Replace(v1, "keeps drafts", "keeps most drafts", 1))
		out = mustPushPlan(t, root, PlanLayerRequirements)
		expectPlanLine(t, out, "posted req-rev:", "req-rev v3 (pending)")
		if posted := f.postsTo("/v1/requirements/req-rev/versions"); len(posted) != 2 {
			t.Fatalf("revision posts = %d, want v2 and v3", len(posted))
		}
		f.mu.Lock()
		versions := f.requirements["req-rev"].versions
		f.mu.Unlock()
		if len(versions) != 3 || !versions[0].Confirmed || !versions[1].Retired || versions[2].Confirmed || versions[2].Retired {
			t.Fatalf("versions = %+v, want a confirmed v1 and a pending v3", versions)
		}
		if record := planPushRecord(t, root, "req-rev"); record.Version != 3 || record.Phase != PlanPushPosted || record.ServerID != "req-rev" {
			t.Fatalf("record after re-push = %+v", record)
		}
		out = mustPushPlan(t, root, PlanLayerRequirements)
		expectPlanLine(t, out, "req-rev: unchanged since push;", "req-rev v3 is pending")
		if posted := f.postsTo("/v1/requirements/req-rev/versions"); len(posted) != 2 {
			t.Fatalf("an unchanged rerun posted again: %d revision posts", len(posted))
		}
	})

	t.Run("dismissed system design revision", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		f.seedDesign("feature-rev", "Revised design", 1, planDesignText)
		root := newPlanDraftDir(t)
		revise := "---\nmode: revise\nbase_version: 1\n---\n"
		writePlanFile(t, root, "system-designs/feature-rev.md", revise+strings.Replace(planDesignText, "The design text.", "The revised design text.", 1))
		writePlanFile(t, root, "system-designs/feature-rev.base.md", planDesignText)
		mustPushPlan(t, root, PlanLayerSystemDesigns)
		f.dismissDesign("feature-rev", 2)
		f.mu.Lock()
		archived := f.designs["feature-rev"].doc.Archived
		f.mu.Unlock()
		if archived {
			t.Fatal("dismissing a revision archived a document with a confirmed version")
		}
		posts := f.postCount()
		out := mustPushPlan(t, root, PlanLayerSystemDesigns)
		expectPlanLine(t, out, "feature-rev: unchanged since push;", "feature-rev v2 is dismissed")
		if f.postCount() != posts {
			t.Fatal("an unchanged rerun of a dismissed revision posted")
		}
		writePlanFile(t, root, "system-designs/feature-rev.md", revise+strings.Replace(planDesignText, "The design text.", "The twice revised design text.", 1))
		out = mustPushPlan(t, root, PlanLayerSystemDesigns)
		expectPlanLine(t, out, "posted feature-rev:", "feature-rev v3 (pending)")
		if posted := f.postsTo("/v1/system-designs/feature-rev/versions"); len(posted) != 2 {
			t.Fatalf("revision posts = %d, want v2 and v3", len(posted))
		}
		f.mu.Lock()
		versions := f.designs["feature-rev"].versions
		f.mu.Unlock()
		if len(versions) != 3 || !versions[0].Confirmed || versions[2].Confirmed || versions[2].Dismissed {
			t.Fatalf("versions = %+v, want a confirmed v1 and a pending v3", versions)
		}
		if record := planPushRecord(t, root, "feature-rev"); record.Phase != PlanPushPosted || record.ServerID != "feature-rev" || record.Version != 3 {
			t.Fatalf("record after re-push = %+v", record)
		}
	})

	// A created document whose only proposal was dismissed takes the revised
	// item under the same ID, as its next version. A design starts from a
	// dismissed v1, and its posts carry text only, so it states no title here.
	dismissedCreations := []struct {
		name, rel, first, changed, title string
		dismiss                          func(f *planFakeFactory, number int)
		posts                            string
	}{
		{"dismissed created requirement", "requirements/req-new.md",
			"---\nmode: create\n---\n" + planRequirementText("New capability", "AC-1.1"),
			"---\nmode: create\n---\n" + strings.Replace(planRequirementText("New capability", "AC-1.1"), "keeps drafts", "keeps all drafts", 1),
			"New capability",
			func(f *planFakeFactory, number int) { f.dismissRequirement("req-new", number) }, "/v1/requirements"},
		{"dismissed created system design", "system-designs/feature-new.md",
			"---\nmode: create\ntitle: New design\ncategory: Feature design\n---\n" + planDesignText,
			"---\nmode: create\ntitle: New design\ncategory: Feature design\n---\n" + strings.Replace(planDesignText, "The design text.", "The changed design text.", 1),
			"",
			func(f *planFakeFactory, number int) { f.dismissDesign("feature-new", number) }, "/v1/system-designs/feature-new/versions"},
		{"dismissed created system design with only a new title", "system-designs/feature-new.md",
			"---\nmode: create\ntitle: New design\ncategory: Feature design\n---\n" + planDesignText,
			"---\nmode: create\ntitle: Better design\ncategory: Feature design\n---\n" + planDesignText,
			"",
			func(f *planFakeFactory, number int) { f.dismissDesign("feature-new", number) }, "/v1/system-designs/feature-new/versions"},
	}
	for _, tc := range dismissedCreations {
		layer := strings.Split(tc.rel, "/")[0]
		itemID := strings.TrimSuffix(strings.Split(tc.rel, "/")[1], ".md")
		past := 0
		if tc.title == "" {
			past = 1
		}
		version := fmt.Sprintf("%s v%d", itemID, 2+past)
		start := func(t *testing.T) (*planFakeFactory, string) {
			f := newPlanFakeFactory(t)
			if past > 0 {
				f.seedDismissedDesign(itemID, "New design")
			}
			root := newPlanDraftDir(t)
			writePlanFile(t, root, tc.rel, tc.first)
			mustPushPlan(t, root, layer)
			tc.dismiss(f, 1+past)
			writePlanFile(t, root, tc.rel, tc.changed)
			return f, root
		}
		reopened := func(t *testing.T, f *planFakeFactory, root string, posts int) {
			t.Helper()
			if record := planPushRecord(t, root, itemID); record.Phase != PlanPushPosted || record.ServerID != itemID || record.Version != 2+past {
				t.Fatalf("record after the reopening = %+v", record)
			}
			sent := f.postsTo(tc.posts)
			if len(sent) != posts || tc.title != "" && (sent[len(sent)-1].Body["id"] != itemID || sent[len(sent)-1].Body["title"] != tc.title) {
				t.Fatalf("create posts = %+v, want %d with the last for %s titled %q", sent, posts, itemID, tc.title)
			}
			out := mustPushPlan(t, root, layer)
			expectPlanLine(t, out, itemID+": unchanged since push", version, "pending")
		}
		t.Run(tc.name, func(t *testing.T) {
			f, root := start(t)
			expectPlanLine(t, mustPushPlan(t, root, layer), "posted "+itemID+":", version+" (pending)")
			reopened(t, f, root, 2)
		})
		// The factory accepted the post and its answer was lost.
		t.Run(tc.name+" recovers a lost answer", func(t *testing.T) {
			f, root := start(t)
			f.dropAnswer[tc.posts] = true
			if out, err := pushPlan(t, root, layer); err == nil {
				t.Fatalf("push with a lost answer succeeded:\n%s", out)
			}
			delete(f.dropAnswer, tc.posts)
			expectPlanLine(t, mustPushPlan(t, root, layer), "recovered "+itemID+":", version)
			reopened(t, f, root, 2)
		})
		// The post never reached the factory, so the push sends it again.
		t.Run(tc.name+" sends a lost post again", func(t *testing.T) {
			f, root := start(t)
			f.refuse[tc.posts] = planFakeRefusal{http.StatusServiceUnavailable, "try again"}
			if out, err := pushPlan(t, root, layer); err == nil {
				t.Fatalf("refused push succeeded:\n%s", out)
			}
			delete(f.refuse, tc.posts)
			expectPlanLine(t, mustPushPlan(t, root, layer), "posted "+itemID+":", version+" (pending)")
			reopened(t, f, root, 3)
		})
	}

	// A new draft can meet a document that an earlier draft pushed. Its text can
	// equal the dismissed version, which must not pass for the lost post.
	t.Run("new draft reopens a dismissed document with the same text", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		earlier := newPlanDraftDir(t)
		text := "---\nmode: create\n---\n" + planRequirementText("New capability", "AC-1.1")
		writePlanFile(t, earlier, "requirements/req-new.md", text)
		mustPushPlan(t, earlier, PlanLayerRequirements)
		f.dismissRequirement("req-new", 1)

		root := newPlanDraftDir(t)
		writePlanFile(t, root, "requirements/req-new.md", text)
		f.refuse["/v1/requirements"] = planFakeRefusal{http.StatusServiceUnavailable, "try again"}
		if out, err := pushPlan(t, root, PlanLayerRequirements); err == nil {
			t.Fatalf("refused push succeeded:\n%s", out)
		}
		delete(f.refuse, "/v1/requirements")
		if record := planPushRecord(t, root, "req-new"); record.Phase != PlanPushIntent || record.Version != 1 {
			t.Fatalf("intent = %+v, want one that follows v1", record)
		}
		expectPlanLine(t, mustPushPlan(t, root, PlanLayerRequirements), "posted req-new:", "req-new v2 (pending)")
	})

	// Another item can take the title of a dismissed draft.
	t.Run("title of a dismissed draft under a new ID", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanDraftDir(t)
		text := "---\nmode: create\n---\n" + planRequirementText("New capability", "AC-1.1")
		writePlanFile(t, root, "requirements/req-new.md", text)
		mustPushPlan(t, root, PlanLayerRequirements)
		f.dismissRequirement("req-new", 1)
		if err := os.Remove(filepath.Join(root, "requirements", "req-new.md")); err != nil {
			t.Fatal(err)
		}
		writePlanFile(t, root, "requirements/req-other.md", text)
		expectPlanLine(t, mustPushPlan(t, root, PlanLayerRequirements), "posted req-other:", "req-other v1 (pending)")
	})

	t.Run("dismissed decision", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		pushPlanThrough(t, f, root, PlanLayerDecisions)
		mustPushPlan(t, root, PlanLayerDecisions)
		f.setDecisionStatus("DEC-1", core.DecisionDismissed)
		out := mustPushPlan(t, root, PlanLayerDecisions)
		expectPlanLine(t, out, "draft:dec/use-cli: unchanged since push;", "DEC-1 is dismissed")
		writePlanFile(t, root, "decisions/use-cli.yaml", strings.Replace(planFixtureDecision, "Check drafts", "Check every draft", 1))
		out = mustPushPlan(t, root, PlanLayerDecisions)
		expectPlanLine(t, out, "posted draft:dec/use-cli:", "DEC-2 (pending)")
		if posts := f.postsTo("/v1/decisions"); len(posts) != 2 || !strings.Contains(posts[1].Body["statement"].(string), "Check every draft") {
			t.Fatalf("decision posts = %+v", posts)
		}
		if record := planPushRecord(t, root, "draft:dec/use-cli"); record.Phase != PlanPushPosted || record.ServerID != "DEC-2" {
			t.Fatalf("record after re-push = %+v", record)
		}
	})
}

// AC-3.10: a refused item stops the layer, keeps earlier records, and names
// the item and the factory's reason.
func TestPlanPushStopsOnRefusal(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.seedRequirement(t, "req-demo", "Demo capability", 1, 1, strings.TrimPrefix(planFixtureRequirement, "---\nmode: create\n---\n"))
	root := newPlanDraftDir(t)
	for _, name := range []string{"a", "b", "c"} {
		writePlanFile(t, root, "decisions/"+name+".yaml", fmt.Sprintf("statement: Decide %s for req-demo REQ-1.\ncontext: req-demo AC-1.1.\nalternatives_rejected: None.\n", name))
	}
	approveAllPlanItems(t, root)
	f.refusePost = func(path string, body map[string]any) (planFakeRefusal, bool) {
		return planFakeRefusal{http.StatusBadRequest, "decision statement is too vague"}, strings.HasPrefix(body["statement"].(string), "Decide b ")
	}
	out, err := pushPlan(t, root, PlanLayerDecisions)
	if err == nil {
		t.Fatalf("push succeeded after a refusal\n%s", out)
	}
	expectPlanLine(t, out, "draft:dec/b: refused by the factory:", "400", "decision statement is too vague")
	if posts := f.postsTo("/v1/decisions"); len(posts) != 2 {
		t.Fatalf("posted %d decision(s); want a and b only", len(posts))
	}
	if record := planPushRecord(t, root, "draft:dec/a"); record.Phase != PlanPushPosted || record.ServerID != "DEC-1" {
		t.Fatalf("earlier record = %+v", record)
	}
	if _, ok := readPlanFixture(t, root).State.Pushes["draft:dec/c"]; ok {
		t.Fatal("an item after the refusal has a push record")
	}
	f.refusePost = nil
	out = mustPushPlan(t, root, PlanLayerDecisions)
	expectPlanLine(t, out, "draft:dec/a: unchanged since push;", "DEC-1 is pending")
	expectPlanLine(t, out, "posted draft:dec/b:", "DEC-2")
	expectPlanLine(t, out, "posted draft:dec/c:", "DEC-3")
}

// A server error on the read of one document is not a missing document: the push
// stops with the error and posts nothing. The same push goes through once the
// read works.
func TestPlanPushStopsOnAFailedDocumentRead(t *testing.T) {
	for _, document := range []struct {
		name, rel, content, base, read, posts string
		layer                                 string
	}{
		{"requirement", "requirements/req-rev", "---\nmode: revise\nbase_version: 1\n---\n" + planRequirementText("Revised capability", "AC-1.1", "AC-1.2"), planRequirementText("Revised capability", "AC-1.1"),
			"/v1/requirements/req-rev", "/v1/requirements/req-rev/versions", PlanLayerRequirements},
		{"design", "system-designs/component-rev", "---\nmode: revise\nbase_version: 1\n---\n" + planDesignText + "\nMore.\n", planDesignText,
			"/v1/system-designs/component-rev", "/v1/system-designs/component-rev/versions", PlanLayerSystemDesigns},
	} {
		t.Run(document.name, func(t *testing.T) {
			f := newPlanFakeFactory(t)
			f.seedRequirement(t, "req-rev", "Revised capability", 1, 1, planRequirementText("Revised capability", "AC-1.1"))
			f.seedDesign("component-rev", "Revised component", 1, planDesignText)
			root := newPlanDraftDir(t)
			writePlanFile(t, root, document.rel+".md", document.content)
			writePlanFile(t, root, document.rel+".base.md", document.base)
			approveAllPlanItems(t, root)
			f.mu.Lock()
			f.readFailure = document.read
			f.mu.Unlock()
			out, err := pushPlan(t, root, document.layer)
			if err == nil || !strings.Contains(err.Error(), "answered 500") || !slices.Contains(f.requests, "GET "+document.read) {
				t.Fatalf("err=%v requests=%q, want the 500 of the document read\n%s", err, f.requests, out)
			}
			if len(f.posts) != 0 {
				t.Fatalf("posts=%+v, want none", f.posts)
			}
			f.mu.Lock()
			f.readFailure = ""
			f.mu.Unlock()
			mustPushPlan(t, root, document.layer)
			if posts := f.postsTo(document.posts); len(posts) != 1 {
				t.Fatalf("control: posts=%d, want one", len(posts))
			}
		})
	}
}

// planDryRunPayloads maps each `would post` item to the JSON payload printed
// after its header.
func planDryRunPayloads(t *testing.T, out string) map[string]map[string]any {
	t.Helper()
	payloads := map[string]map[string]any{}
	offset := 0
	for _, line := range strings.SplitAfter(out, "\n") {
		start := offset
		offset += len(line)
		header, ok := strings.CutPrefix(line, "would post ")
		if !ok {
			continue
		}
		id := header[:strings.Index(header, ": POST ")]
		brace := start + strings.Index(out[start:], "{")
		var payload map[string]any
		if err := json.NewDecoder(strings.NewReader(out[brace:])).Decode(&payload); err != nil {
			t.Fatalf("decode dry-run payload for %s: %v\n%s", id, err, out)
		}
		payloads[id] = payload
	}
	return payloads
}

// req-short-documents REQ-3; DEC-188(1): push and its dry run print the
// same size warning, and the warning changes nothing that push posts.
func TestPlanPushSizeWarning(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	writePlanFile(t, root, "decisions/use-cli.yaml", planLongDecision)
	approveAllPlanItems(t, root)
	out := mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, planLongDecisionWarning)
	f.confirmAll()

	state, posts := readPlanStateBytes(t, root), f.postCount()
	dryOut, dryErr := pushPlan(t, root, PlanLayerDecisions, "--dry-run")
	if dryErr != nil || f.postCount() != posts || !bytes.Equal(state, readPlanStateBytes(t, root)) {
		t.Fatalf("dry run: %v, posts %d→%d\n%s", dryErr, posts, f.postCount(), dryOut)
	}
	expectPlanLine(t, dryOut, planLongDecisionWarning)
	expectPlanLine(t, dryOut, "plan push: decisions layer:", "would post 1")
	predicted := planDryRunPayloads(t, dryOut)

	out = mustPushPlan(t, root, PlanLayerDecisions)
	expectPlanLine(t, out, planLongDecisionWarning)
	if strings.Count(out, ": size: ") != 1 || strings.Count(dryOut, ": size: ") != 1 {
		t.Fatalf("want one size warning each:\ndry run:\n%s\npush:\n%s", dryOut, out)
	}
	sent := f.postsTo("/v1/decisions")
	if len(sent) != 1 || !reflect.DeepEqual(predicted["draft:dec/use-cli"], sent[0].Body) {
		t.Fatalf("dry run printed %v, push sent %+v", predicted["draft:dec/use-cli"], sent)
	}
	if context, _ := sent[0].Body["context"].(string); !strings.HasSuffix(context, "Short drafts stay easy reading.") || strings.Count(context, "Short drafts") != 54 {
		t.Fatalf("push changed the long context: %q", context)
	}
	if record := planPushRecord(t, root, "draft:dec/use-cli"); record.Phase != PlanPushPosted {
		t.Fatalf("record = %+v", record)
	}
}

// An architecture decision over its limit still posts, and the body that push
// sends holds every section and the diagram as written.
func TestPlanPushArchitectureDecision(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	item := strings.Replace(planPlaybookArchitecture(t), "  ## Target state\n", "  "+strings.Repeat("Short words stay easy. ", 200)+"\n\n  ## Target state\n", 1)
	writePlanFile(t, root, "decisions/use-cli.yaml", item)
	approveAllPlanItems(t, root)
	pushPlanThrough(t, f, root, PlanLayerDecisions)

	const warning = "warning: draft:dec/use-cli: size: This architecture decision has "
	dryOut, err := pushPlan(t, root, PlanLayerDecisions, "--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, dryOut)
	}
	expectPlanLine(t, dryOut, warning, "(guideline: 800)")
	predicted := planDryRunPayloads(t, dryOut)
	expectPlanLine(t, mustPushPlan(t, root, PlanLayerDecisions), warning, "(guideline: 800)")

	var fields struct {
		Statement    string `yaml:"statement"`
		Context      string `yaml:"context"`
		Alternatives string `yaml:"alternatives_rejected"`
	}
	if err := yaml.Unmarshal([]byte(item), &fields); err != nil {
		t.Fatal(err)
	}
	sent := f.postsTo("/v1/decisions")
	if len(sent) != 1 || !reflect.DeepEqual(predicted["draft:dec/use-cli"], sent[0].Body) {
		t.Fatalf("dry run printed %v, push sent %+v", predicted["draft:dec/use-cli"], sent)
	}
	for name, want := range map[string]string{"statement": fields.Statement, "context": fields.Context, "alternatives_rejected": fields.Alternatives} {
		if got := sent[0].Body[name]; got != strings.TrimSpace(want) {
			t.Errorf("%s = %q, want %q", name, got, strings.TrimSpace(want))
		}
	}
	posted, _ := sent[0].Body["context"].(string)
	for _, part := range []string{"\n## Target state\n", "\n```mermaid\n", "\n## Transition rules\n", "\n## Rollback plan\n"} {
		if strings.Count(posted, part) != 1 {
			t.Errorf("posted context lost %q: %q", part, posted)
		}
	}
}

// AC-3.3: a dry run applies every check, exits as push would, prints the
// payloads push sends, posts nothing, and changes no state.
func TestPlanPushDryRunParity(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	writePlanFile(t, root, "decisions/a-follow.yaml", "statement: Follow draft:dec/use-cli for req-demo REQ-1.\ncontext: req-demo AC-1.1 needs it.\nalternatives_rejected: None.\n")
	approveAllPlanItems(t, root)

	state := readPlanStateBytes(t, root)
	dryOut, dryErr := pushPlan(t, root, PlanLayerDecisions, "--dry-run")
	realOut, realErr := pushPlan(t, root, PlanLayerDecisions)
	if dryErr == nil || realErr == nil || dryErr.Error() != realErr.Error() || dryOut != realOut {
		t.Fatalf("refused layer: dry run %v\n%s\npush %v\n%s", dryErr, dryOut, realErr, realOut)
	}
	if f.postCount() != 0 || !bytes.Equal(state, readPlanStateBytes(t, root)) {
		t.Fatal("refused dry run posted or changed state")
	}

	mustPushPlan(t, root, PlanLayerRequirements)
	f.confirmAll()
	state, posts := readPlanStateBytes(t, root), f.postCount()
	dryOut, dryErr = pushPlan(t, root, PlanLayerDecisions, "--dry-run")
	if dryErr != nil || f.postCount() != posts || !bytes.Equal(state, readPlanStateBytes(t, root)) {
		t.Fatalf("dry run: %v, posts %d→%d, state changed %v\n%s", dryErr, posts, f.postCount(), !bytes.Equal(state, readPlanStateBytes(t, root)), dryOut)
	}
	expectPlanLine(t, dryOut, "plan push: decisions layer:", "would post 2")
	predicted := planDryRunPayloads(t, dryOut)
	mustPushPlan(t, root, PlanLayerDecisions)
	for index, id := range []string{"draft:dec/use-cli", "draft:dec/a-follow"} {
		if sent := f.postsTo("/v1/decisions")[index].Body; !reflect.DeepEqual(predicted[id], sent) {
			t.Fatalf("%s: dry run printed %v, push sent %v", id, predicted[id], sent)
		}
	}
	f.confirmAll()
	mustPushPlan(t, root, PlanLayerSystemDesigns)
	f.confirmAll()

	dryOut, dryErr = pushPlan(t, root, PlanLayerTasks, "--dry-run")
	if dryErr != nil {
		t.Fatalf("task dry run: %v\n%s", dryErr, dryOut)
	}
	expectPlanLine(t, dryOut, "would post draft:task/build: POST /v1/tasks", "multipart form, no attachments")
	expectPlanLine(t, dryOut, "unresolved: draft:task/build", "gets its server ID")
	predicted = planDryRunPayloads(t, dryOut)
	mustPushPlan(t, root, PlanLayerTasks)
	tasks := f.postsTo("/v1/tasks")
	if !reflect.DeepEqual(predicted["draft:task/build"], tasks[0].Body) {
		t.Fatalf("build: dry run printed %v, push sent %v", predicted["draft:task/build"], tasks[0].Body)
	}
	if got := predicted["draft:task/docs"]["depends_on"]; !reflect.DeepEqual(got, []any{"draft:task/build"}) {
		t.Fatalf("dry run hides the unresolved binding: depends_on %v", got)
	}

	// An intent that needs recovery is read back but neither adopted nor
	// written by a dry run.
	f = newPlanFakeFactory(t)
	root = newPlanFixture(t)
	approveAllPlanItems(t, root)
	restore := failPlanStateSaveAt(t, 2)
	if _, err := pushPlan(t, root, PlanLayerRequirements); err == nil {
		t.Fatal("push succeeded with a failed posted record")
	}
	restore()
	state, posts = readPlanStateBytes(t, root), f.postCount()
	dryOut, dryErr = pushPlan(t, root, PlanLayerRequirements, "--dry-run")
	if dryErr != nil || f.postCount() != posts || !bytes.Equal(state, readPlanStateBytes(t, root)) {
		t.Fatalf("recovery dry run: %v, posts %d→%d\n%s", dryErr, posts, f.postCount(), dryOut)
	}
	expectPlanLine(t, dryOut, "would recover req-demo:", "already holds it as req-demo v1")

	// Invariant 29 of component-cli-onboarding: a dry run of a draft with no
	// draft_id uses the placeholder in memory. It writes no state, so a
	// later real push saves a real draft_id.
	soloTask := "---\nrepo: conveyor\n---\nShip the solo change.\n"
	for _, tc := range []struct {
		name  string
		state []byte
	}{
		{"no state file", nil},
		{"empty draft_id", []byte("{\n  \"approvals\": {},\n  \"pushes\": {}\n}\n")},
	} {
		f = newPlanFakeFactory(t)
		root = newPlanDraftDir(t)
		writePlanFile(t, root, "tasks/solo.md", soloTask)
		if tc.state != nil {
			writePlanFile(t, root, filepath.Join(planStateDir, planStateFile), string(tc.state))
		}
		first, err := pushPlan(t, root, PlanLayerTasks, "--dry-run")
		if err != nil {
			t.Fatalf("%s: dry run: %v\n%s", tc.name, err, first)
		}
		second, err := pushPlan(t, root, PlanLayerTasks, "--dry-run")
		if err != nil || second != first {
			t.Fatalf("%s: a second dry run printed other payloads: %v\n%s\n%s", tc.name, err, first, second)
		}
		expectPlanLine(t, first, "idempotency_key: plan:"+planDryRunDraftID+":draft:task/solo:sha256:")
		if f.postCount() != 0 || !bytes.Equal(readPlanStateBytes(t, root), tc.state) {
			t.Fatalf("%s: dry run posted %d request(s) or changed state to %q", tc.name, f.postCount(), readPlanStateBytes(t, root))
		}
		if _, err := os.Stat(filepath.Join(root, planStateDir)); tc.state == nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: dry run created the state directory: %v", tc.name, err)
		}
		mustPushPlan(t, root, PlanLayerTasks)
		saved := planDraftIDOf(t, root)
		posts := f.postsTo("/v1/tasks")
		if saved == "" || saved == planDryRunDraftID || len(posts) != 1 || !strings.HasPrefix(posts[0].IntakeKey, "plan:"+saved+":draft:task/solo:") {
			t.Fatalf("%s: real push after the dry run: draft_id %q, posts %+v", tc.name, saved, posts)
		}
	}
}

// AC-3.7, AC-3.9, LP-5: a task posts as a multipart form with a task part,
// an intake key, and no attachments; stated gates are carried, unstated
// gates are omitted; an intake key over 200 characters is refused.
func TestPlanPushTaskRequests(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	writePlanFile(t, root, "tasks/gated.md", "---\nrepo: conveyor\nbase_branch: release\nplan_approval: false\nmerge_approval: true\n---\nShip req-demo AC-1.1.\n")
	digests := approveAllPlanItems(t, root)
	pushPlanThrough(t, f, root, PlanLayerTasks)
	mustPushPlan(t, root, PlanLayerTasks)
	draftID := readPlanFixture(t, root).State.DraftID
	for _, post := range f.postsTo("/v1/tasks") {
		if !reflect.DeepEqual(post.FormNames, []string{"idempotency_key", "task"}) || post.Files != 0 {
			t.Fatalf("task form parts %v with %d file(s)", post.FormNames, post.Files)
		}
	}
	var gated planFakePost
	for _, post := range f.postsTo("/v1/tasks") {
		if strings.Contains(post.IntakeKey, ":draft:task/gated:") {
			gated = post
		}
	}
	if want := planIntakeKey(draftID, "draft:task/gated", digests["draft:task/gated"]); gated.IntakeKey != want {
		t.Fatalf("intake key = %q, want %q", gated.IntakeKey, want)
	}
	if _, legacy := gated.Body["spec_approval"]; legacy || gated.Body["plan_state"] != "not_required" || gated.Body["merge_approval"] != true || gated.Body["base_branch"] != "release" {
		t.Fatalf("gated task body = %v", gated.Body)
	}
	if record := planPushRecord(t, root, "draft:task/gated"); record.IntakeKey != gated.IntakeKey || record.Phase != PlanPushPosted {
		t.Fatalf("gated record = %+v", record)
	}

	f = newPlanFakeFactory(t)
	root = newPlanFixture(t)
	long := strings.Repeat("x", 80)
	writePlanFile(t, root, "tasks/"+long+".md", "---\nrepo: conveyor\n---\nShip req-demo AC-1.1.\n")
	approveAllPlanItems(t, root)
	pushPlanThrough(t, f, root, PlanLayerTasks)
	expectPlanRefusal(t, f, root, PlanLayerTasks, "draft:task/"+long+": LP-5:", "at most 200")
}

// AC-3.6, DEC-83(1): for every kind, a rerun after the factory accepted a
// post but before the CLI recorded it creates no second proposal or task.
func TestPlanPushRecoversAcceptedPosts(t *testing.T) {
	v1 := planRequirementText("Revised capability", "AC-1.1")
	cases := []struct {
		name, layer, itemID string
		setup               func(t *testing.T, f *planFakeFactory) string
		count               func(f *planFakeFactory) int
		want                string
	}{
		{"requirement create", PlanLayerRequirements, "req-demo", func(t *testing.T, f *planFakeFactory) string {
			root := newPlanFixture(t)
			approveAllPlanItems(t, root)
			return root
		}, func(f *planFakeFactory) int { return len(f.requirements["req-demo"].versions) }, "req-demo v1"},
		{"requirement revise", PlanLayerRequirements, "req-rev", func(t *testing.T, f *planFakeFactory) string {
			f.seedRequirement(t, "req-rev", "Revised capability", 1, 1, v1)
			root := newPlanDraftDir(t)
			writePlanFile(t, root, "requirements/req-rev.md", "---\nmode: revise\nbase_version: 1\n---\n"+strings.Replace(v1, "keeps drafts", "keeps all drafts", 1))
			writePlanFile(t, root, "requirements/req-rev.base.md", v1)
			approveAllPlanItems(t, root)
			return root
		}, func(f *planFakeFactory) int { return len(f.requirements["req-rev"].versions) }, "req-rev v2"},
		{"system design reopened", PlanLayerSystemDesigns, "feature-demo", func(t *testing.T, f *planFakeFactory) string {
			root := newPlanFixture(t)
			approveAllPlanItems(t, root)
			pushPlanThrough(t, f, root, PlanLayerSystemDesigns)
			return root
		}, func(f *planFakeFactory) int { return len(f.designs["feature-demo"].versions) }, "feature-demo v2"},
		{"system design revise", PlanLayerSystemDesigns, "feature-rev", func(t *testing.T, f *planFakeFactory) string {
			f.seedDesign("feature-rev", "Revised design", 1, planDesignText)
			root := newPlanDraftDir(t)
			writePlanFile(t, root, "system-designs/feature-rev.md", "---\nmode: revise\nbase_version: 1\n---\n"+strings.Replace(planDesignText, "The design text.", "The revised design text.", 1))
			writePlanFile(t, root, "system-designs/feature-rev.base.md", planDesignText)
			approveAllPlanItems(t, root)
			return root
		}, func(f *planFakeFactory) int { return len(f.designs["feature-rev"].versions) }, "feature-rev v2"},
		{"decision", PlanLayerDecisions, "draft:dec/use-cli", func(t *testing.T, f *planFakeFactory) string {
			root := newPlanFixture(t)
			approveAllPlanItems(t, root)
			pushPlanThrough(t, f, root, PlanLayerDecisions)
			return root
		}, func(f *planFakeFactory) int { return len(f.decisions) }, "DEC-1"},
		{"task", PlanLayerTasks, "draft:task/build", func(t *testing.T, f *planFakeFactory) string {
			root := newPlanFixture(t)
			approveAllPlanItems(t, root)
			pushPlanThrough(t, f, root, PlanLayerTasks)
			return root
		}, func(f *planFakeFactory) int {
			built := 0
			for _, task := range f.tasks {
				if strings.HasPrefix(task.Body, "Implement req-demo AC-1.1") {
					built++
				}
			}
			return built
		}, "261020-t001"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanFakeFactory(t)
			root := tc.setup(t, f)
			restore := failPlanStateSaveAt(t, 2)
			out, err := pushPlan(t, root, tc.layer)
			if err == nil || !strings.Contains(err.Error(), "rerun push to recover") {
				t.Fatalf("push with a failed posted record: %v\n%s", err, out)
			}
			restore()
			record := planPushRecord(t, root, tc.itemID)
			if record.Phase != PlanPushIntent || record.IntentAt == nil {
				t.Fatalf("record after the failed save = %+v", record)
			}
			created := tc.count(f)
			out = mustPushPlan(t, root, tc.layer)
			if after := tc.count(f); after != created {
				t.Fatalf("rerun created a second proposal or task: %d → %d\n%s", created, after, out)
			}
			record = planPushRecord(t, root, tc.itemID)
			if record.Phase != PlanPushPosted || !strings.HasPrefix(tc.want, record.ServerID) {
				t.Fatalf("record after recovery = %+v, want %s", record, tc.want)
			}
			if tc.layer == PlanLayerTasks {
				posts := f.postsTo("/v1/tasks")
				if posts[0].IntakeKey != posts[1].IntakeKey || record.IntakeKey != posts[0].IntakeKey {
					t.Fatalf("task re-post changed its intake key: %q, %q, record %q", posts[0].IntakeKey, posts[1].IntakeKey, record.IntakeKey)
				}
			}
			out = mustPushPlan(t, root, tc.layer)
			expectPlanLine(t, out, tc.itemID+": unchanged since push;", tc.want)
		})
	}
}

// AC-3.6, AC-3.10: a post whose answer is lost and a failed intent write.
func TestPlanPushLostAnswerAndIntentFailure(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)
	f.dropAnswer["/v1/requirements"] = true
	out, err := pushPlan(t, root, PlanLayerRequirements)
	if err == nil || !strings.Contains(out, "req-demo: the post got no factory answer") {
		t.Fatalf("push with a lost answer: %v\n%s", err, out)
	}
	// Read-back compares factory-normalized content, so line endings and
	// edge whitespace in the stored copy do not hide the accepted post.
	f.mu.Lock()
	stored := &f.requirements["req-demo"].versions[0]
	stored.Content = "\n" + strings.ReplaceAll(stored.Content, "\n", "\r\n") + "\r\n\r\n"
	f.mu.Unlock()
	out = mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "recovered req-demo:", "req-demo v1")
	if len(f.postsTo("/v1/requirements")) != 1 || len(f.requirements["req-demo"].versions) != 1 {
		t.Fatal("recovery posted the requirement again")
	}

	f = newPlanFakeFactory(t)
	root = newPlanFixture(t)
	approveAllPlanItems(t, root)
	pushPlanThrough(t, f, root, PlanLayerDecisions)
	posts := f.postCount()
	failPlanStateSaveAt(t, 1)
	out, err = pushPlan(t, root, PlanLayerDecisions)
	if err == nil || !strings.Contains(err.Error(), "record intent") || f.postCount() != posts {
		t.Fatalf("push with a failed intent write: %v, posts %d→%d\n%s", err, posts, f.postCount(), out)
	}

	// Without an approval, the first push saves the draft_id and then the
	// intent. A failed intent write still posts nothing and keeps the saved
	// draft_id, and the retry posts once with it.
	f = newPlanFakeFactory(t)
	root = newPlanFixture(t)
	restore := failPlanStateSaveAt(t, 2)
	out, err = pushPlan(t, root, PlanLayerRequirements)
	if err == nil || !strings.Contains(err.Error(), "record intent") || f.postCount() != 0 {
		t.Fatalf("first push with a failed intent write: %v, posts %d\n%s", err, f.postCount(), out)
	}
	restore()
	draftID := planDraftIDOf(t, root)
	if draftID == "" {
		t.Fatal("the draft_id saved before the failed intent write is missing")
	}
	if _, ok := readPlanFixture(t, root).State.Pushes["req-demo"]; ok {
		t.Fatal("a failed intent write left a push record")
	}
	mustPushPlan(t, root, PlanLayerRequirements)
	if f.postCount() != 1 || planDraftIDOf(t, root) != draftID {
		t.Fatalf("retry: posts %d, draft_id %q, want 1 and %q", f.postCount(), planDraftIDOf(t, root), draftID)
	}
}

// b275eeRequests runs one command and returns its output, its error, and the
// requests that reached the factory while it ran, failed attempts included.
func b275eeRequests(f *planFakeFactory, run func() (string, error)) (string, []string, error) {
	logged := func() []string {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Clone(f.requests)
	}
	before := len(logged())
	out, err := run()
	return out, logged()[before:], err
}

func b275eePosts(requests []string) []string {
	posts := []string{}
	for _, request := range requests {
		if strings.HasPrefix(request, http.MethodPost+" ") {
			posts = append(posts, request)
		}
	}
	return posts
}

// b275eeHasLine is expectPlanLine as a report, for checks that must not stop
// the test.
func b275eeHasLine(out, prefix string, fragments ...string) bool {
	return slices.ContainsFunc(strings.Split(out, "\n"), func(line string) bool {
		return strings.HasPrefix(line, prefix) && !slices.ContainsFunc(fragments, func(fragment string) bool {
			return !strings.Contains(line, fragment)
		})
	})
}

// b275eeVersion is one document version the factory holds. full is a deep copy
// of all its fields.
type b275eeVersion struct {
	number             int
	pending, dismissed bool
	full               string
}

func b275eeVersions(t *testing.T, f *planFakeFactory, kind PlanItemKind, id string) []b275eeVersion {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var held []b275eeVersion
	add := func(number int, confirmed, dismissed bool, value any) {
		full, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, b275eeVersion{number, !confirmed && !dismissed, dismissed, string(full)})
	}
	switch kind {
	case PlanKindRequirement:
		if requirement := f.requirements[id]; requirement != nil {
			for _, version := range requirement.versions {
				add(version.Version, version.Confirmed, version.Retired, version)
			}
		}
	case PlanKindSystemDesign:
		if design := f.designs[id]; design != nil {
			for _, version := range design.versions {
				add(version.Version, version.Confirmed, version.Dismissed, version)
			}
		}
	}
	return held
}

// REQ-3, DEC-252(2): after a lost answer, a retry adopts the created design only
// when the factory's version equals the item after content normalization. An
// unequal version refuses the item. Neither retry posts.
func TestPushDesignIntentContent(t *testing.T) {
	const itemID = "feature-demo"
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	pushPlanThrough(t, f, root, PlanLayerSystemDesigns)
	digest := planDigests(t, root)[itemID]
	f.mu.Lock()
	f.dropAnswer["/v1/system-designs/feature-demo/versions"] = true
	f.mu.Unlock()
	pushDesigns := func() (string, error) { return pushPlan(t, root, PlanLayerSystemDesigns) }

	out, requests, err := b275eeRequests(f, pushDesigns)
	if err == nil || !b275eeHasLine(out, itemID+": the post got no factory answer") {
		t.Fatalf("push with a lost answer: %v\n%s", err, out)
	}
	if posts := b275eePosts(requests); !slices.Equal(posts, []string{"POST /v1/system-designs/feature-demo/versions"}) {
		t.Fatalf("POSTs of the lost post = %q, want one design version", posts)
	}
	if record := planPushRecord(t, root, itemID); record.Phase != PlanPushIntent || record.Digest != digest {
		t.Fatalf("record after the lost answer = %+v, want an intent with digest %s", record, digest)
	}
	if held := b275eeVersions(t, f, PlanKindSystemDesign, itemID); len(held) != 2 || held[1].number != 2 || !held[1].pending {
		t.Fatalf("factory versions after the lost answer = %+v, want pending v2", held)
	}
	intent := readPlanStateBytes(t, root)
	created := f.postsTo("/v1/system-designs")
	sent, _ := created[len(created)-1].Body["content"].(string)
	hold := func(content string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.designs[itemID].versions[1].Content = content
	}

	unequal := strings.Replace(sent, "Keeps drafts local.", "Sends drafts away.", 1)
	if core.NormalizeSystemDesignContent(unequal) == core.NormalizeSystemDesignContent(sent) {
		t.Fatalf("unequal content normalizes to the sent content:\n%s", sent)
	}
	hold(unequal)
	before := b275eeVersions(t, f, PlanKindSystemDesign, itemID)
	out, requests, err = b275eeRequests(f, pushDesigns)
	if err == nil || !b275eeHasLine(out, itemID+":", "no version equals this item") {
		t.Errorf("unequal design: want no version equals this item, got error %v\n%s", err, out)
	}
	if posts := b275eePosts(requests); len(posts) != 0 {
		t.Errorf("unequal design posted: %q", posts)
	}
	if after := b275eeVersions(t, f, PlanKindSystemDesign, itemID); !slices.Equal(after, before) {
		t.Errorf("unequal retry changed the factory versions:\n%+v\nwant\n%+v", after, before)
	}
	if state := readPlanStateBytes(t, root); !bytes.Equal(state, intent) {
		t.Errorf("unequal retry changed state file:\n%s\nwant\n%s", state, intent)
		// The equal retry below starts from the same intent in every case.
		if err := os.WriteFile(planStatePath(root), intent, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	equal := " \r\n" + strings.ReplaceAll(sent, "\n", "\r\n") + "\r\n\t\r\n"
	if equal == sent || core.NormalizeSystemDesignContent(equal) != core.NormalizeSystemDesignContent(sent) {
		t.Fatalf("equal content %q must differ from %q only before normalization", equal, sent)
	}
	hold(equal)
	before = b275eeVersions(t, f, PlanKindSystemDesign, itemID)
	out, requests, err = b275eeRequests(f, pushDesigns)
	if err != nil || !b275eeHasLine(out, "recovered "+itemID+":", itemID+" v2") {
		t.Errorf("normalized match not recovered as v2: error %v\n%s", err, out)
	}
	if posts := b275eePosts(requests); len(posts) != 0 {
		t.Errorf("equal design posted again: %q", posts)
	}
	if record := planPushRecord(t, root, itemID); record.Phase != PlanPushPosted || record.Digest != digest || record.ServerID != itemID || record.Version != 2 {
		t.Errorf("record after the equal retry = %+v, want posted %s v2 with digest %s", record, itemID, digest)
	}
	if after := b275eeVersions(t, f, PlanKindSystemDesign, itemID); len(after) != 2 || !slices.Equal(after, before) {
		t.Errorf("equal retry changed the factory versions:\n%+v\nwant\n%+v", after, before)
	}
}

// LP-5 decision row: an intent whose chosen ID holds different fields, and a
// 409 on post, choose a new ID and record a new intent.
func TestPlanPushDecisionCollisions(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)
	pushPlanThrough(t, f, root, PlanLayerDecisions)
	draft := readPlanFixture(t, root)
	intentAt := time.Now().UTC()
	draft.State.Pushes["draft:dec/use-cli"] = PlanPushRecord{Digest: draft.State.Approvals["draft:dec/use-cli"], Phase: PlanPushIntent, IntentAt: &intentAt, ChosenID: "DEC-5"}
	if err := SavePlanState(root, draft.State); err != nil {
		t.Fatal(err)
	}
	f.setDecisionStatus("DEC-5", core.DecisionProposed)
	f.beforeDecisionPost = func(id string) {
		if id == "DEC-6" {
			f.decisions["DEC-6"] = core.Decision{ID: "DEC-6", Statement: "Taken concurrently.", Status: core.DecisionProposed}
		}
	}
	out := mustPushPlan(t, root, PlanLayerDecisions)
	posts := f.postsTo("/v1/decisions")
	if len(posts) != 2 || posts[0].Body["id"] != "DEC-6" || posts[1].Body["id"] != "DEC-7" {
		t.Fatalf("decision posts = %+v", posts)
	}
	expectPlanLine(t, out, "posted draft:dec/use-cli:", "DEC-7 (pending)")
	if record := planPushRecord(t, root, "draft:dec/use-cli"); record.ChosenID != "DEC-7" || record.ServerID != "DEC-7" {
		t.Fatalf("record = %+v", record)
	}
}

// AC-3.6: a rerun with only posted records reports each state and posts
// nothing.
func TestPlanPushReportsPostedStates(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)
	mustPushPlan(t, root, PlanLayerRequirements)
	posts := f.postCount()
	out := mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "req-demo: unchanged since push;", "req-demo v1 is pending")
	expectPlanLine(t, out, "plan push: requirements layer:", "posted 0, recovered 0, unchanged 1")
	f.confirmAll()
	out = mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "req-demo: unchanged since push;", "req-demo v1 is confirmed")
	if f.postCount() != posts {
		t.Fatal("a rerun of a posted layer posted again")
	}
}

// AC-3.4: default push sends no confirm, dismiss, or bundle approve/reject
// request, and planAPI refuses them unless allowConfirmDismiss is enabled.
func TestPlanPushNeverConfirmsOrDismisses(t *testing.T) {
	api := &planAPI{base: "http://127.0.0.1:1", httpClient: http.DefaultClient}
	for _, path := range []string{
		"/v1/requirements/req-demo/versions/1/confirm",
		"/v1/decisions/DEC-1/dismiss",
		"/v1/planning-bundles/b-1/approve",
		"/v1/planning-bundles/b-1/reject",
	} {
		if err := api.postJSON(t.Context(), path, map[string]any{}, nil); err == nil || !strings.Contains(err.Error(), "never calls a confirm or dismiss route") {
			t.Fatalf("POST %s: %v", path, err)
		}
	}
}

// AC-3.3, AC-3.5: a citation or dependency cycle within the layer, a
// self-citation included, refuses the layer in both dry run and push before
// any post, even when an independent item would post first.
func TestPlanPushRefusesSameLayerCycles(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		lines [][]string
	}{
		{"citation and dependency cycle", map[string]string{
			"tasks/build.md": planFixtureBuildTask + "See draft:task/docs.\n",
		}, [][]string{{"draft:task/build: AC-3.5:", "cites or depends on draft:task/docs", "cycle among draft:task/build, draft:task/docs"}, {"draft:task/docs: AC-3.5:", "cites or depends on draft:task/build"}}},
		{"independent item sorts first", map[string]string{
			"tasks/build.md":    planFixtureBuildTask + "See draft:task/docs.\n",
			"tasks/aaa-solo.md": "---\nrepo: conveyor\n---\nShip req-demo AC-1.1 alone.\n",
		}, [][]string{{"draft:task/build: AC-3.5:"}, {"draft:task/docs: AC-3.5:"}}},
		{"self-citation", map[string]string{
			"tasks/build.md": planFixtureBuildTask + "Track it as draft:task/build.\n",
		}, [][]string{{"draft:task/build: AC-3.5:", "cites or depends on draft:task/build", "cycle among draft:task/build"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanFakeFactory(t)
			root := newPlanFixture(t)
			for rel, content := range tc.files {
				writePlanFile(t, root, rel, content)
			}
			if _, err := runPlanCommand(t, "check", root); err != nil {
				t.Fatalf("offline check refused the draft: %v", err)
			}
			approveAllPlanItems(t, root)
			pushPlanThrough(t, f, root, PlanLayerTasks)
			posts, state := f.postCount(), readPlanStateBytes(t, root)
			dryOut, dryErr := pushPlan(t, root, PlanLayerTasks, "--dry-run")
			realOut, realErr := pushPlan(t, root, PlanLayerTasks)
			if dryErr == nil || realErr == nil || dryErr.Error() != realErr.Error() || dryOut != realOut {
				t.Fatalf("dry run %v\n%s\npush %v\n%s", dryErr, dryOut, realErr, realOut)
			}
			for _, line := range tc.lines {
				expectPlanLine(t, realOut, line[0], line[1:]...)
			}
			if f.postCount() != posts || !bytes.Equal(state, readPlanStateBytes(t, root)) {
				t.Fatalf("a refused layer posted %d request(s) or changed state", f.postCount()-posts)
			}
		})
	}
}

// req-task-authority-boundary AC-1.3: retiring the work-order proposal tools
// leaves `conveyor plan push` proposing through the real routes. The fake
// factory above cannot show this, so the layers post to a real server here, and
// each stays pending until the operator's confirmation.
func TestPlanPushProposesThroughRealRoutes(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	server := httpapi.NewServer(st)
	server.Workspace, server.BearerToken = "demo", "plan-token"
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CONVEYOR_ADDR", httpServer.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "plan-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")

	// The fixture's create item reopens this design, because its only proposal
	// was dismissed.
	if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "feature-demo", Title: "Demo design", Category: "Feature design"}, core.SystemDesignVersion{Content: planDesignText, Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DismissSystemDesignVersion(ctx, "feature-demo", 1); err != nil {
		t.Fatal(err)
	}
	root := newPlanFixture(t)
	// The real route accepts a linked decision only with a summary, and the
	// store keeps its links.
	writePlanFile(t, root, "decisions/linked.yaml", planFixtureDecision+"requirement_ids: [req-demo, req-demo]\n")
	approveAllPlanItems(t, root)

	out := mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "posted req-demo:", "req-demo v1 (pending)")
	requirement, err := st.GetRequirement(ctx, "req-demo")
	if err != nil {
		t.Fatal(err)
	}
	if requirement.CurrentVersion != 0 {
		t.Fatalf("push confirmed the requirement: %+v", requirement)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, "req-demo", 1); err != nil {
		t.Fatal(err)
	}

	mustPushPlan(t, root, PlanLayerDecisions)
	decisions, err := st.ListDecisions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(decisions) != 2 {
		t.Fatalf("pushed decisions = %+v", decisions)
	}
	linked := 0
	for _, decision := range decisions {
		if decision.Status != core.DecisionProposed {
			t.Fatalf("pushed decision = %+v", decision)
		}
		if decision.Linked() {
			linked++
			if !reflect.DeepEqual(decision.RequirementIDs, []string{"req-demo"}) || decision.Summary != "Check drafts in the CLI, as req-demo REQ-1 requires." {
				t.Fatalf("linked decision = %+v", decision)
			}
		}
		if _, err = st.ConfirmDecision(ctx, decision.ID); err != nil {
			t.Fatal(err)
		}
	}
	if linked != 1 {
		t.Fatalf("pushed %d linked decisions, want 1: %+v", linked, decisions)
	}

	mustPushPlan(t, root, PlanLayerSystemDesigns)
	versions, err := st.ListSystemDesignVersions(ctx, "feature-demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 2 || versions[1].Confirmed || versions[1].Dismissed {
		t.Fatalf("pushed design versions = %+v", versions)
	}
}

func (f *planFakeFactory) requireConfirmAllowed(w http.ResponseWriter, r *http.Request) bool {
	if !f.allowConfirmDismiss {
		f.t.Errorf("unexpected confirm/dismiss route when allowConfirmDismiss=false: %s %s", r.Method, r.URL.Path)
		http.Error(w, "confirm/dismiss disabled", http.StatusTeapot)
		return false
	}
	return true
}

func (f *planFakeFactory) confirmRequirementVersion(w http.ResponseWriter, r *http.Request) {
	if !f.requireConfirmAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	version, _ := strconv.Atoi(r.PathValue("version"))
	f.confirmCalls = append(f.confirmCalls, fmt.Sprintf("requirement:%s:v%d", id, version))
	f.ifMatchHeaders = append(f.ifMatchHeaders, r.Header.Get("If-Match"))
	req, ok := f.requirements[id]
	if !ok || version < 1 || version > len(req.versions) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if ifMatch := r.Header.Get("If-Match"); ifMatch != "" {
		want, _ := strconv.Atoi(ifMatch)
		if want != req.doc.CurrentVersion {
			planFakeJSON(w, http.StatusConflict, map[string]any{"error": "requirement_current_version_mismatch"})
			return
		}
	}
	for i := range req.versions {
		if req.versions[i].Version == version {
			req.versions[i].Confirmed = true
			req.doc.CurrentVersion = version
		} else if !req.versions[i].Confirmed && !req.versions[i].Retired {
			req.versions[i].Retired = true
			req.versions[i].RetiredByVersion = version
		}
	}
	planFakeJSON(w, http.StatusOK, map[string]any{"requirement": req.doc, "version": req.versions[version-1]})
}

func (f *planFakeFactory) dismissRequirementVersion(w http.ResponseWriter, r *http.Request) {
	if !f.requireConfirmAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	version, _ := strconv.Atoi(r.PathValue("version"))
	f.dismissCalls = append(f.dismissCalls, fmt.Sprintf("requirement:%s:v%d", id, version))
	req, ok := f.requirements[id]
	if !ok || version < 1 || version > len(req.versions) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	v := &req.versions[version-1]
	if v.Confirmed {
		planFakeJSON(w, http.StatusConflict, map[string]any{"error": "requirement_version_confirmed", "message": "already confirmed"})
		return
	}
	if v.Retired {
		planFakeJSON(w, http.StatusConflict, map[string]any{"error": "requirement_version_retired", "message": "already retired"})
		return
	}
	v.Retired = true
	if req.onlyProposalDismissed() {
		req.doc.Archived, req.doc.ArchiveReason = true, core.ArchiveReasonOnlyProposalDismissed
	}
	planFakeJSON(w, http.StatusOK, map[string]any{"requirement": req.doc, "version": *v})
}

func (f *planFakeFactory) confirmDesignVersion(w http.ResponseWriter, r *http.Request) {
	if !f.requireConfirmAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	version, _ := strconv.Atoi(r.PathValue("version"))
	f.confirmCalls = append(f.confirmCalls, fmt.Sprintf("system-design:%s:v%d", id, version))
	f.ifMatchHeaders = append(f.ifMatchHeaders, r.Header.Get("If-Match"))
	design, ok := f.designs[id]
	if !ok || version < 1 || version > len(design.versions) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if ifMatch := r.Header.Get("If-Match"); ifMatch != "" {
		want, _ := strconv.Atoi(ifMatch)
		if want != design.doc.CurrentVersion {
			planFakeJSON(w, http.StatusConflict, map[string]any{"error": "system_design_version_conflict"})
			return
		}
	}
	for i := range design.versions {
		if design.versions[i].Version == version {
			design.versions[i].Confirmed = true
			design.doc.CurrentVersion = version
		} else if !design.versions[i].Confirmed && !design.versions[i].Dismissed {
			design.versions[i].Dismissed = true
		}
	}
	planFakeJSON(w, http.StatusOK, map[string]any{"document": design.doc, "version": design.versions[version-1]})
}

func (f *planFakeFactory) dismissDesignVersion(w http.ResponseWriter, r *http.Request) {
	if !f.requireConfirmAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	version, _ := strconv.Atoi(r.PathValue("version"))
	f.dismissCalls = append(f.dismissCalls, fmt.Sprintf("system-design:%s:v%d", id, version))
	design, ok := f.designs[id]
	if !ok || version < 1 || version > len(design.versions) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	v := &design.versions[version-1]
	if v.Confirmed {
		planFakeJSON(w, http.StatusConflict, map[string]any{"error": "system_design_version_confirmed", "message": "already confirmed"})
		return
	}
	if v.Dismissed {
		planFakeJSON(w, http.StatusConflict, map[string]any{"error": "system_design_version_dismissed", "message": "already dismissed"})
		return
	}
	v.Dismissed = true
	if design.onlyProposalDismissed() {
		design.doc.Archived, design.doc.ArchiveReason = true, core.ArchiveReasonOnlyProposalDismissed
	}
	planFakeJSON(w, http.StatusOK, map[string]any{"document": design.doc, "version": *v})
}

func (f *planFakeFactory) confirmDecision(w http.ResponseWriter, r *http.Request) {
	if !f.requireConfirmAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	f.confirmCalls = append(f.confirmCalls, "decision:"+id)
	dec, ok := f.decisions[id]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	dec.Status = core.DecisionConfirmed
	f.decisions[id] = dec
	planFakeJSON(w, http.StatusOK, dec)
}

func (f *planFakeFactory) dismissDecision(w http.ResponseWriter, r *http.Request) {
	if !f.requireConfirmAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	f.dismissCalls = append(f.dismissCalls, "decision:"+id)
	dec, ok := f.decisions[id]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if dec.Status == core.DecisionConfirmed {
		planFakeJSON(w, http.StatusConflict, map[string]any{"error": "decision_confirmed", "message": "already confirmed"})
		return
	}
	if dec.Status == core.DecisionDismissed {
		planFakeJSON(w, http.StatusConflict, map[string]any{"error": "decision_dismissed", "message": "already dismissed"})
		return
	}
	dec.Status = core.DecisionDismissed
	f.decisions[id] = dec
	planFakeJSON(w, http.StatusOK, dec)
}

// AC-3.8: uncited unpushed/pending earlier-layer items do not block later layers,
// while cited earlier-layer items still block until posted and confirmed.
func TestPlanPushCitationBasedReadiness(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	writePlanFile(t, root, "decisions/unrelated.yaml", "statement: Keep unrelated choice separate.\ncontext: req-demo AC-1.1.\nalternatives_rejected: None.\n")
	approveAllPlanItems(t, root)
	mustPushPlan(t, root, PlanLayerRequirements)
	f.confirmAll()
	// Push only draft:dec/use-cli? Wait: pushing decisions posts both.
	// Instead, confirm req-demo and DEC-1, leave decisions/unrelated.yaml unpushed?
	// Even simpler: reset decisions/unrelated.yaml by writing it AFTER pushing decisions!
	mustPushPlan(t, root, PlanLayerDecisions)
	f.confirmAll()
	writePlanFile(t, root, "decisions/extra-uncited.yaml", "statement: Extra uncited decision.\ncontext: req-demo AC-1.1.\nalternatives_rejected: None.\n")

	// draft:dec/extra-uncited is unpushed, yet feature-demo cites only req-demo and draft:dec/use-cli.
	out := mustPushPlan(t, root, PlanLayerSystemDesigns)
	expectPlanLine(t, out, "posted feature-demo:", "feature-demo v2")
}

// REQ-3: a posted decision that is still pending blocks the design layer only
// when a design of the layer cites it.
func TestPushDesignPendingCitation(t *testing.T) {
	const cited, uncited = "draft:dec/use-cli", "draft:dec/unrelated"
	for _, tc := range []struct {
		name, confirmed, pending string
	}{
		{"uncited decision pending", cited, uncited},
		{"cited decision pending", uncited, cited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanFakeFactory(t)
			root := newPlanFixture(t)
			writePlanFile(t, root, "decisions/unrelated.yaml", "statement: Keep unrelated choice separate.\ncontext: req-demo AC-1.1.\nalternatives_rejected: None.\n")
			pushPlanThrough(t, f, root, PlanLayerDecisions)
			mustPushPlan(t, root, PlanLayerDecisions)
			serverIDs := map[string]string{}
			for _, id := range []string{cited, uncited} {
				record := planPushRecord(t, root, id)
				if record.Phase != PlanPushPosted || record.ServerID == "" {
					t.Fatalf("%s record = %+v, want posted", id, record)
				}
				serverIDs[id] = record.ServerID
			}
			if serverIDs[cited] == serverIDs[uncited] {
				t.Fatalf("both decisions posted as %s", serverIDs[cited])
			}
			for _, item := range readPlanFixture(t, root).Items {
				if item.Kind != PlanKindSystemDesign {
					continue
				}
				if citations := planDraftLocalCitations(planCitationText(item)); !slices.Equal(citations, []string{cited}) {
					t.Fatalf("%s cites %q, want only %s", item.ID, citations, cited)
				}
			}
			status := func(id string) core.DecisionStatus {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.decisions[serverIDs[id]].Status
			}

			f.setDecisionStatus(serverIDs[tc.confirmed], core.DecisionConfirmed)
			if got, other := status(tc.confirmed), status(tc.pending); got != core.DecisionConfirmed || other != core.DecisionProposed {
				t.Fatalf("before the design push %s is %s and %s is %s, want confirmed and proposed", tc.confirmed, got, tc.pending, other)
			}
			out, requests, err := b275eeRequests(f, func() (string, error) { return pushPlan(t, root, PlanLayerSystemDesigns) })
			posts := b275eePosts(requests)
			if tc.pending == uncited {
				if err != nil {
					t.Errorf("uncited pending decision blocked design: %v\n%s", err, out)
				}
				if !slices.Equal(posts, []string{"POST /v1/system-designs/feature-demo/versions"}) {
					t.Errorf("design push POSTs = %q, want one design version", posts)
				}
				for _, post := range f.postsTo("/v1/system-designs") {
					content, _ := post.Body["content"].(string)
					if !strings.Contains(content, "Links: req-demo REQ-1, "+serverIDs[cited]+".") {
						t.Errorf("posted design does not cite %s:\n%s", serverIDs[cited], content)
					}
				}
			} else if err == nil || len(posts) != 0 || !b275eeHasLine(out, cited+":", serverIDs[cited]+" is pending") {
				t.Errorf("want cited pending refusal and no POST, got error %v, POSTs %q\n%s", err, posts, out)
			}
			if got := status(tc.pending); got != core.DecisionProposed {
				t.Errorf("after the design push %s is %s, want proposed", tc.pending, got)
			}
		})
	}
}

// AC-3.4, DEC-178: `plan push --confirm` confirms posted proposals in the layer,
// and `--dry-run --confirm` prints `would confirm` without mutating.
func TestPlanPushConfirmAndDryRun(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)

	dryOut, err := pushPlan(t, root, PlanLayerRequirements, "--dry-run", "--confirm")
	if err != nil {
		t.Fatalf("dry-run --confirm failed: %v\n%s", err, dryOut)
	}
	expectPlanLine(t, dryOut, "would confirm req-demo")
	if f.postCount() != 0 || len(f.confirmCalls) != 0 {
		t.Fatalf("dry-run mutated server: posts=%d confirms=%v", f.postCount(), f.confirmCalls)
	}

	reqOut, err := pushPlan(t, root, PlanLayerRequirements, "--confirm")
	if err != nil {
		t.Fatalf("push requirements --confirm: %v\n%s", err, reqOut)
	}
	expectPlanLine(t, reqOut, "confirmed req-demo:", "req-demo v1")
	if len(f.confirmCalls) != 1 || f.confirmCalls[0] != "requirement:req-demo:v1" {
		t.Fatalf("confirmCalls = %v", f.confirmCalls)
	}
	if len(f.ifMatchHeaders) != 1 || f.ifMatchHeaders[0] != "0" {
		t.Fatalf("ifMatchHeaders = %v, want [0]", f.ifMatchHeaders)
	}

	decOut, err := pushPlan(t, root, PlanLayerDecisions, "--confirm")
	if err != nil {
		t.Fatalf("push decisions --confirm: %v\n%s", err, decOut)
	}
	expectPlanLine(t, decOut, "confirmed draft:dec/use-cli:")
	sdOut, err := pushPlan(t, root, PlanLayerSystemDesigns, "--confirm")
	if err != nil {
		t.Fatalf("push system-designs --confirm: %v\n%s", err, sdOut)
	}
	expectPlanLine(t, sdOut, "confirmed feature-demo:", "feature-demo v2")
	taskOut, err := pushPlan(t, root, PlanLayerTasks, "--confirm")
	if err != nil {
		t.Fatalf("push tasks --confirm: %v\n%s", err, taskOut)
	}
	expectPlanLine(t, taskOut, "posted draft:task/build:")
}

// DEC-178(1): on a crash rerun after posting succeeded (PlanPushIntent adopted
// or PlanPushPosted still pending), `plan push --confirm` adopts/reads the
// matching pending proposal and confirms it at its exact (server_id, version, digest).
func TestPlanPushConfirmCrashRerunAdoption(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)

	// Simulate an interrupted POST /v1/requirements where the server created v1
	// pending, but the client crashed with an intent record.
	f.dropAnswer["/v1/requirements"] = true
	if _, err := pushPlan(t, root, PlanLayerRequirements, "--confirm"); err == nil {
		t.Fatal("expected dropped answer error")
	}
	if len(f.confirmCalls) != 0 {
		t.Fatalf("expected no confirm on interrupted post, got %v", f.confirmCalls)
	}

	// Rerun with --confirm: recovers v1 and confirms it.
	out, err := pushPlan(t, root, PlanLayerRequirements, "--confirm")
	if err != nil {
		t.Fatalf("rerun requirements --confirm: %v\n%s", err, out)
	}
	expectPlanLine(t, out, "recovered req-demo:", "req-demo v1")
	expectPlanLine(t, out, "confirmed req-demo:", "req-demo v1")

	// Also verify rerun when a proposal was already posted (PlanPushPosted) and still pending.
	mustPushPlan(t, root, PlanLayerDecisions) // posted without --confirm
	if len(f.confirmCalls) != 1 {
		t.Fatalf("expected still 1 confirm call, got %v", f.confirmCalls)
	}
	decOut, err := pushPlan(t, root, PlanLayerDecisions, "--confirm")
	if err != nil {
		t.Fatalf("rerun decisions --confirm: %v\n%s", err, decOut)
	}
	expectPlanLine(t, decOut, "draft:dec/use-cli: unchanged since push;")
	expectPlanLine(t, decOut, "confirmed draft:dec/use-cli:")
	if len(f.confirmCalls) != 2 {
		t.Fatalf("expected 2 confirm calls, got %v", f.confirmCalls)
	}
}

func TestPlanPushShortDocWarningNonBlocking(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	design := "---\nmode: create\ntitle: Demo design\ncategory: Feature design\n---\n# Demo design\n\n" +
		"Follows REQ-1 directly in prose.\n\n" +
		"Links: req-demo REQ-1, draft:dec/use-cli.\n\n" +
		"```conveyor:governs\n- repo: elsewhere\n  paths:\n    - src/**\n```\n"
	writePlanFile(t, root, "system-designs/feature-demo.md", design)
	approveAllPlanItems(t, root)

	out := mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "warning: feature-demo: short-docs: inline citation(s) outside Links: REQ-1")
	if record := planPushRecord(t, root, "req-demo"); record.Phase != PlanPushPosted {
		t.Fatalf("expected requirement pushed despite short-docs warning, got %+v", record)
	}
	f.confirmAll()
	if f.postCount() == 0 {
		t.Fatal("expected push to post requirement despite short-docs warning")
	}
}

// planCorpusRow stands for one record of a list. State tells two copies of one
// record apart.
type planCorpusRow struct {
	Document string `json:"document"`
	Version  int    `json:"version"`
	State    string `json:"state"`
}

// planCorpusAnswer is one scripted list answer. total is the X-Conveyor-Total
// header, or empty for none.
type planCorpusAnswer struct {
	rows  []planCorpusRow
	total string
	fail  int
	body  string
}

// TestPlanCorpusWindow proves that the plan reads fetch every page of a
// document list, keep each record once, and stop
// (req-local-planning REQ-3; DEC-197 rule 5).
func TestPlanCorpusWindow(t *testing.T) {
	letters := func(names string) []planCorpusRow {
		rows := []planCorpusRow{}
		for _, name := range names {
			rows = append(rows, planCorpusRow{Document: string(name), Version: 1})
		}
		return rows
	}
	versions := func(from, to int) []planCorpusRow {
		rows := []planCorpusRow{}
		for n := from; n <= to; n++ {
			rows = append(rows, planCorpusRow{Document: "req-window", Version: n})
		}
		return rows
	}
	const wide = planCorpusRequestLimit
	for _, row := range []struct {
		name     string
		answers  []planCorpusAnswer
		requests int // the request budget
		offsets  []int
		want     []planCorpusRow
		refusal  string
	}{
		{"two full pages", []planCorpusAnswer{{rows: versions(1, 200), total: "201"}, {rows: versions(201, 201), total: "201"}}, wide, []int{0, 200}, versions(1, 201), ""},
		{"no count, short", []planCorpusAnswer{{rows: letters("ab")}}, wide, []int{0}, letters("ab"), ""},
		{"no count, above the page limit", []planCorpusAnswer{{rows: versions(1, 201)}}, wide, []int{0}, versions(1, 201), ""},
		{"no count, exactly one page", []planCorpusAnswer{{rows: versions(1, 200)}}, wide, []int{0}, versions(1, 200), ""},
		{"no count on a later page", []planCorpusAnswer{{rows: letters("ab"), total: "9"}, {rows: letters("bc")}}, wide, []int{0, 2}, letters("abc"), ""},
		{"server ignores the page", []planCorpusAnswer{{rows: versions(1, 201), total: "201"}}, wide, []int{0}, versions(1, 201), ""},
		{"smaller pages with a repeat", []planCorpusAnswer{{rows: letters("ab"), total: "4"}, {rows: letters("bc"), total: "4"}, {rows: letters("d"), total: "4"}}, wide, []int{0, 2, 4}, letters("abcd"), ""},
		{"only repeats", []planCorpusAnswer{{rows: letters("ab"), total: "4"}, {rows: letters("ab"), total: "4"}}, wide, []int{0, 2}, letters("ab"), ""},
		{"empty page before the count", []planCorpusAnswer{{rows: letters("ab"), total: "4"}, {rows: letters(""), total: "4"}}, wide, []int{0, 2}, letters("ab"), ""},
		{"empty list", []planCorpusAnswer{{rows: letters(""), total: "0"}}, wide, []int{0}, nil, ""},
		{"list shrinks to an empty page", []planCorpusAnswer{{rows: versions(1, 200), total: "201"}, {rows: letters(""), total: "150"}}, wide, []int{0, 200}, versions(1, 200), ""},
		{"list shrinks below the records held", []planCorpusAnswer{{rows: letters("a"), total: "4"}, {rows: letters("b"), total: "2"}}, wide, []int{0, 1}, letters("ab"), ""},
		{"list grows", []planCorpusAnswer{{rows: letters("a"), total: "2"}, {rows: letters("b"), total: "3"}, {rows: letters("c"), total: "3"}}, wide, []int{0, 1, 2}, letters("abc"), ""},
		{"later page fails", []planCorpusAnswer{{rows: letters("a"), total: "2"}, {fail: http.StatusInternalServerError}}, wide, []int{0, 1}, nil, "answered 500"},
		{"later page is no JSON", []planCorpusAnswer{{rows: letters("a"), total: "2"}, {body: "[{", total: "2"}}, wide, []int{0, 1}, nil, "decode answer"},
		{"later page succeeds", []planCorpusAnswer{{rows: letters("a"), total: "2"}, {rows: letters("b"), total: "2"}}, wide, []int{0, 1}, letters("ab"), ""},
		{"count is no number", []planCorpusAnswer{{rows: letters("a"), total: "many"}}, wide, []int{0}, nil, "is not a whole number"},
		{"count is negative", []planCorpusAnswer{{rows: letters("a"), total: "-1"}}, wide, []int{0}, nil, "is not a whole number"},
		{"growth at the request limit", []planCorpusAnswer{{rows: letters("a"), total: "2"}, {rows: letters("b"), total: "3"}, {rows: letters("c"), total: "4"}}, 3, []int{0, 1, 2}, nil, "still grows after 3 requests"},
		{"end at the request limit", []planCorpusAnswer{{rows: letters("a"), total: "2"}, {rows: letters("b"), total: "3"}, {rows: letters("c"), total: "3"}}, 3, []int{0, 1, 2}, letters("abc"), ""},
		// One version number under two documents is two records.
		{"equal version numbers", []planCorpusAnswer{{rows: []planCorpusRow{{"req-a", 1, ""}, {"req-b", 1, ""}}, total: "3"}, {rows: []planCorpusRow{{"req-a", 2, ""}}, total: "3"}}, wide, []int{0, 2}, []planCorpusRow{{"req-a", 1, ""}, {"req-b", 1, ""}, {"req-a", 2, ""}}, ""},
		// Two answers can hold one record in two states. The first copy stays.
		{"record changes between pages", []planCorpusAnswer{{rows: []planCorpusRow{{"req-a", 1, "pending"}}, total: "2"}, {rows: []planCorpusRow{{"req-a", 1, "closed"}, {"req-a", 2, ""}}, total: "2"}}, wide, []int{0, 1}, []planCorpusRow{{"req-a", 1, "pending"}, {"req-a", 2, ""}}, ""},
		// One answer that holds a record twice is no valid list.
		{"record twice in one page", []planCorpusAnswer{{rows: []planCorpusRow{{"req-a", 2, "pending"}, {"req-a", 2, "closed"}}, total: "2"}}, wide, []int{0}, nil, "answered with version 2 more than once"},
	} {
		t.Run(row.name, func(t *testing.T) {
			var offsets []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/rows" || r.URL.Query().Get("include_archived") != "true" || r.URL.Query().Get("limit") != "200" || r.Header.Get("X-Workspace-ID") != "demo" || r.Header.Get("Authorization") != "Bearer plan-token" {
					t.Errorf("unexpected request %s with headers %v", r.URL, r.Header)
				}
				offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
				if err != nil {
					t.Error(err)
				}
				offsets = append(offsets, offset)
				if len(offsets) > len(row.answers) {
					t.Errorf("request %d has no scripted answer", len(offsets))
					http.Error(w, "unexpected request", http.StatusTeapot)
					return
				}
				answer := row.answers[len(offsets)-1]
				if answer.total != "" {
					w.Header().Set("X-Conveyor-Total", answer.total)
				}
				switch {
				case answer.fail != 0:
					http.Error(w, "internal server error", answer.fail)
				case answer.body != "":
					fmt.Fprint(w, answer.body)
				default:
					planFakeJSON(w, http.StatusOK, answer.rows)
				}
			}))
			defer server.Close()
			api := &planAPI{base: server.URL, token: "plan-token", workspace: "demo", httpClient: server.Client()}
			got, err := readPlanCorpusPagesWithin(t.Context(), api, "/v1/rows?include_archived=true", row.requests, func(row planCorpusRow) planVersionKey {
				return planVersionKey{row.Document, row.Version}
			})
			if !reflect.DeepEqual(offsets, row.offsets) {
				t.Fatalf("offsets %v, want %v", offsets, row.offsets)
			}
			if row.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), row.refusal) || got != nil {
					t.Fatalf("records %v, err %v, want only an error with %q", got, err, row.refusal)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, row.want) {
				t.Fatalf("%d records, err %v, want %d: %v", len(got), err, len(row.want), got)
			}
		})
	}

	t.Run("cancelled read", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		f.setDecisionStatus("DEC-1", core.DecisionConfirmed)
		ctx, cancel := context.WithCancel(t.Context())
		if decisions, err := newPlanAPI().decisions(ctx); err != nil || len(decisions) != 1 {
			t.Fatalf("decisions %v, err %v", decisions, err)
		}
		cancel()
		if decisions, err := newPlanAPI().decisions(ctx); !errors.Is(err, context.Canceled) || decisions != nil {
			t.Fatalf("cancelled read returned %v, err %v", decisions, err)
		}
	})

	// Each plan read of a factory that holds 201 records of its kind.
	t.Run("every plan read", func(t *testing.T) {
		const count = 201
		f := newPlanFakeFactory(t)
		f.paged = true
		delete(f.designs, "feature-demo")
		contents, designs := make([]string, count), make([]string, count)
		var wantRequirements, wantDesigns, wantDecisions, wantRequirementVersions, wantDesignVersions []string
		for i := range contents {
			n := i + 1
			contents[i], designs[i] = planRequirementText("Window", "AC-1.1"), planDesignText
			id := fmt.Sprintf("%03d", n)
			if n < count {
				f.seedRequirement(t, "req-"+id, "Requirement "+id, 0, 0, planRequirementText("Requirement "+id, "AC-1.1"))
				f.seedDesign("component-"+id, "Component "+id, 0, planDesignText)
				wantRequirements, wantDesigns = append(wantRequirements, "req-"+id), append(wantDesigns, "component-"+id)
			}
			f.setDecisionStatus("DEC-"+strconv.Itoa(n), core.DecisionConfirmed)
			wantDecisions = append(wantDecisions, "DEC-"+strconv.Itoa(n))
			wantRequirementVersions = append(wantRequirementVersions, "req-window v"+strconv.Itoa(n))
			wantDesignVersions = append(wantDesignVersions, "component-window v"+strconv.Itoa(n))
		}
		f.seedRequirement(t, "req-window", "Window", 0, 0, contents...)
		f.seedDesign("component-window", "Window component", 0, designs...)
		wantRequirements, wantDesigns = append(wantRequirements, "req-window"), append(wantDesigns, "component-window")
		// A row of another document shares its number with the first version.
		// The reader keeps both, and plan drop refuses such a list itself.
		f.requirements["req-window"].versions = append(f.requirements["req-window"].versions, core.RequirementVersion{RequirementID: "req-other", Version: 1})
		f.designs["component-window"].versions = append(f.designs["component-window"].versions, core.SystemDesignVersion{DocumentID: "component-other", Version: 1})
		wantRequirementVersions, wantDesignVersions = append(wantRequirementVersions, "req-other v1"), append(wantDesignVersions, "component-other v1")
		api, ctx := newPlanAPI(), t.Context()
		for _, read := range []struct {
			name, path string
			read       func() ([]string, error)
			want       []string
		}{
			{"decisions", "/v1/decisions?", func() ([]string, error) {
				rows, err := api.decisions(ctx)
				return planCorpusKeys(rows, func(row core.Decision) string { return row.ID }), err
			}, wantDecisions},
			{"requirements", "/v1/requirements?include_archived=true&", func() ([]string, error) {
				rows, err := api.requirements(ctx)
				return planCorpusKeys(rows, func(row core.Requirement) string { return row.ID }), err
			}, wantRequirements},
			{"system designs", "/v1/system-designs?include_archived=true&", func() ([]string, error) {
				rows, err := api.systemDesigns(ctx)
				return planCorpusKeys(rows, func(row core.SystemDesign) string { return row.ID }), err
			}, wantDesigns},
			{"requirement versions", "/v1/requirements/req-window/versions?", func() ([]string, error) {
				rows, err := api.requirementVersions(ctx, "req-window")
				return planCorpusKeys(rows, func(row core.RequirementVersion) string {
					return fmt.Sprintf("%s v%d", row.RequirementID, row.Version)
				}), err
			}, wantRequirementVersions},
			{"system design versions", "/v1/system-designs/component-window/versions?", func() ([]string, error) {
				rows, err := api.systemDesignVersions(ctx, "component-window")
				return planCorpusKeys(rows, func(row core.SystemDesignVersion) string {
					return fmt.Sprintf("%s v%d", row.DocumentID, row.Version)
				}), err
			}, wantDesignVersions},
		} {
			f.pageReads = nil
			got, err := read.read()
			if err != nil || !reflect.DeepEqual(got, read.want) {
				t.Fatalf("%s: %d records, err %v, want %d: %v", read.name, len(got), err, len(read.want), got)
			}
			if want := []string{read.path + "limit=200&offset=0", read.path + "limit=200&offset=200"}; !reflect.DeepEqual(f.pageReads, want) {
				t.Fatalf("%s: requests %v, want %v", read.name, f.pageReads, want)
			}
		}
	})

	// A push that supersedes the decision on the second page finds it, and the
	// next free number follows it.
	t.Run("push against a second page", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		f.paged = true
		for n := 1; n <= 201; n++ {
			f.setDecisionStatus("DEC-"+strconv.Itoa(n), core.DecisionConfirmed)
		}
		root := newPlanFixture(t)
		writePlanFile(t, root, "decisions/use-cli.yaml", planFixtureDecision+"supersedes: DEC-201\n")
		approveAllPlanItems(t, root)
		pushPlanThrough(t, f, root, PlanLayerDecisions)
		mustPushPlan(t, root, PlanLayerDecisions)
		if posted := f.postsTo("/v1/decisions"); len(posted) != 1 || posted[0].Body["supersedes"] != "DEC-201" || posted[0].Body["id"] != "DEC-202" {
			t.Fatalf("superseding decision posts = %+v", posted)
		}
	})
}

func planCorpusKeys[T any](rows []T, key func(T) string) []string {
	keys := make([]string, len(rows))
	for i, row := range rows {
		keys[i] = key(row)
	}
	return keys
}

// Push shows the advice on a task before it posts, once, and posts anyway. The
// server repeats the advice in its reply, and push does not print it again.
func TestPlanPushTaskWarnings(t *testing.T) {
	const prefix = "warning: draft:task/build: short-docs: "
	want := []string{
		prefix + "The task description has 227 words. The limit is 200.",
		prefix + "1 sentence is longer than 25 words. The longest has 26.",
		prefix + "The task description holds implementation detail, such as a file path, a route list or a code value. Move it to the execution plan.",
	}
	warnings := func(out string) []string {
		var lines []string
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "short-docs") || strings.Contains(line, "size_warnings") {
				lines = append(lines, line)
			}
		}
		return lines
	}
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	writePlanFile(t, root, "tasks/build.md", strings.TrimSpace(planFixtureBuildTask)+" "+
		strings.Repeat("Short task detail stays readable. ", 38)+strings.TrimSpace(strings.Repeat("word ", 26))+". See docs/tasks.md first.\n")
	approveAllPlanItems(t, root)
	pushPlanThrough(t, f, root, PlanLayerTasks)

	state, posts := readPlanStateBytes(t, root), f.postCount()
	dryOut, dryErr := pushPlan(t, root, PlanLayerTasks, "--dry-run")
	if dryErr != nil || f.postCount() != posts || !bytes.Equal(state, readPlanStateBytes(t, root)) {
		t.Fatalf("dry run: %v, posts %d→%d, state changed %v\n%s", dryErr, posts, f.postCount(), !bytes.Equal(state, readPlanStateBytes(t, root)), dryOut)
	}
	if got := warnings(dryOut); !reflect.DeepEqual(got, want) {
		t.Fatalf("dry run warnings:\n got %q\nwant %q", got, want)
	}
	predicted := planDryRunPayloads(t, dryOut)

	out, err := pushPlan(t, root, PlanLayerTasks)
	if err != nil {
		t.Fatalf("a warning stopped the push: %v\n%s", err, out)
	}
	if got := warnings(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("push warnings:\n got %q\nwant %q", got, want)
	}
	sent := f.postsTo("/v1/tasks")
	if len(sent) != 2 || f.postCount() != posts+2 || bytes.Equal(state, readPlanStateBytes(t, root)) {
		t.Fatalf("push sent %d task posts and changed state %v, want 2 and a new state", len(sent), !bytes.Equal(state, readPlanStateBytes(t, root)))
	}
	if !reflect.DeepEqual(predicted["draft:task/build"], sent[0].Body) {
		t.Fatalf("dry run printed %v, push sent %v", predicted["draft:task/build"], sent[0].Body)
	}
	record := planPushRecord(t, root, "draft:task/build")
	posted, ok := f.tasks[record.ServerID]
	if record.Phase != PlanPushPosted || !ok || len(core.TaskDescriptionWarnings(posted.Body)) != 3 {
		t.Fatalf("record = %+v, posted task = %+v; the reply must hold the advice too", record, posted)
	}
}

// planLinkedDecision is a decision item that links a confirmed requirement
// and one path. Its prose cites the same requirement, so the offline check
// passes.
const planLinkedDecision = "statement: Check drafts in the CLI, as req-seeded REQ-1 requires.\ncontext: req-seeded AC-1.1 needs an offline check.\nalternatives_rejected: A server-side check was rejected.\n"

func newPlanLinkedDecisionFactory(t *testing.T, links string) (*planFakeFactory, string) {
	t.Helper()
	f := newPlanFakeFactory(t)
	f.seedRequirement(t, "req-seeded", "Seeded capability", 1, 1, planRequirementText("Seeded capability", "AC-1.1"))
	root := newPlanDraftDir(t)
	writePlanFile(t, root, "decisions/linked.yaml", planLinkedDecision+links)
	return f, root
}

// A linked decision posts its summary and normalized links as a pending
// proposal, the dry run prints the same body, and push confirms nothing.
// Push refuses a linked requirement that is not confirmed before any post,
// also when only the link names it.
func TestPlanPushDecisionLinks(t *testing.T) {
	const links = "requirement_ids: [req-seeded, req-seeded]\ngoverns:\n  - repository: conveyor\n    paths: [internal/**, cmd/**]\n"
	f, root := newPlanLinkedDecisionFactory(t, links)
	dryOut, err := pushPlan(t, root, PlanLayerDecisions, "--dry-run")
	if err != nil || f.postCount() != 0 {
		t.Fatalf("dry run: %v, posts %d\n%s", err, f.postCount(), dryOut)
	}
	predicted := planDryRunPayloads(t, dryOut)["draft:dec/linked"]
	out := mustPushPlan(t, root, PlanLayerDecisions)
	expectPlanLine(t, out, "posted draft:dec/linked:", "DEC-1 (pending)")
	sent := f.postsTo("/v1/decisions")
	if len(sent) != 1 || !reflect.DeepEqual(predicted, sent[0].Body) {
		t.Fatalf("dry run printed %v, push sent %+v", predicted, sent)
	}
	wantGoverns := []any{map[string]any{"repository": "conveyor", "paths": []any{"cmd/**", "internal/**"}}}
	if body := sent[0].Body; body["summary"] != "Check drafts in the CLI, as req-seeded REQ-1 requires." ||
		!reflect.DeepEqual(body["requirement_ids"], []any{"req-seeded"}) || !reflect.DeepEqual(body["governs"], wantGoverns) {
		t.Fatalf("sent body = %#v", body)
	}
	stored := f.decisions["DEC-1"]
	if stored.Status != core.DecisionProposed || !reflect.DeepEqual(stored.RequirementIDs, []string{"req-seeded"}) ||
		!reflect.DeepEqual(stored.Governs, []core.GovernedScope{{Repository: "conveyor", Paths: []string{"cmd/**", "internal/**"}}}) {
		t.Fatalf("stored decision = %+v", stored)
	}
	for _, request := range f.requests {
		if planForbiddenRoute(strings.TrimPrefix(request, "POST ")) {
			t.Fatalf("push sent %s", request)
		}
	}

	for _, tc := range []struct {
		name, requirement, prefix string
		seed                      func(f *planFakeFactory)
		fragments                 []string
	}{
		{"absent", "req-absent", "draft:dec/linked: AC-3.2:", func(*planFakeFactory) {}, []string{"cites requirement req-absent, which the server does not hold"}},
		{"unconfirmed", "req-pending", "draft:dec/linked: AC-3.2:", func(f *planFakeFactory) {
			f.seedRequirement(t, "req-pending", "Pending capability", 0, 1, planRequirementText("Pending capability", "AC-1.1"))
		}, []string{"cites requirement req-pending, which has no confirmed version"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, root := newPlanLinkedDecisionFactory(t, "requirement_ids: [req-seeded, "+tc.requirement+"]\n")
			tc.seed(f)
			expectPlanRefusal(t, f, root, PlanLayerDecisions, tc.prefix, tc.fragments...)
		})
	}

	// A linked ID that a draft System Design holds is no requirement. Plan
	// check refuses it, and the push pre-check also asks the server for it,
	// so no decision of the layer posts.
	t.Run("draft design with the linked ID", func(t *testing.T) {
		f, root := newPlanLinkedDecisionFactory(t, "requirement_ids: [component-demo]\n")
		writePlanFile(t, root, "decisions/a-first.yaml", planLinkedDecision)
		writePlanFile(t, root, "system-designs/component-demo.md", "---\nmode: create\ntitle: Component demo\ncategory: Component design\n---\n# Component demo\n\nKeeps drafts local, as req-seeded REQ-1 requires.\n\n```conveyor:governs\n- repo: elsewhere\n  paths:\n    - src/**\n```\n")
		out := expectPlanRefusal(t, f, root, PlanLayerDecisions, "draft:dec/linked: LP-3:", "requirement_ids names component-demo, which is a system-designs item of this draft, not a requirement")
		if f.postCount() != 0 {
			t.Fatalf("the refused layer posted %d item(s)\n%s", f.postCount(), out)
		}
		p := &planPusher{api: newPlanAPI(), draft: readPlanFixture(t, root), opts: planPushOptions{Layer: PlanLayerDecisions}, out: io.Discard, simulated: map[string]string{}}
		if _, err := p.prepare(t.Context(), planLayerRank(PlanLayerDecisions)); err != nil {
			t.Fatal(err)
		}
		var refusals []string
		for _, refusal := range p.refusals {
			refusals = append(refusals, refusal.String())
		}
		if !slices.Contains(refusals, "draft:dec/linked: AC-3.2: cites requirement component-demo, which the server does not hold") || f.postCount() != 0 {
			t.Fatalf("pre-check refusals = %q, posts %d", refusals, f.postCount())
		}
	})

	t.Run("earlier draft item", func(t *testing.T) {
		f, root := newPlanLinkedDecisionFactory(t, "requirement_ids: [req-demo]\n")
		writePlanFile(t, root, "requirements/req-demo.md", planFixtureRequirement)
		mustPushPlan(t, root, PlanLayerRequirements)
		expectPlanRefusal(t, f, root, PlanLayerDecisions, "req-demo: AC-3.8:", "req-demo v1 is pending")
		f.confirmAll()
		expectPlanLine(t, mustPushPlan(t, root, PlanLayerDecisions), "posted draft:dec/linked:", "(pending)")
	})
}

// After a lost answer, a retry adopts the factory's decision only when its
// links equal the links push sent. Any other scope, in either direction,
// posts again under a new ID, and a missing chosen ID posts with that ID.
func TestPlanPushDecisionLinkRecovery(t *testing.T) {
	const links = "requirement_ids: [req-seeded]\ngoverns:\n  - repository: conveyor\n    paths: [cmd/**]\n"
	for _, tc := range []struct {
		name, links string
		change      func(decision *core.Decision) (keep bool)
		adopted     bool
		wantIDs     []string
	}{
		{"equal links", links, func(d *core.Decision) bool {
			// The factory may answer with its collections in another order.
			d.Governs = []core.GovernedScope{{Repository: "conveyor", Paths: []string{"cmd/**", "cmd/**"}}}
			return true
		}, true, []string{"DEC-1"}},
		{"changed repository", links, func(d *core.Decision) bool { d.Governs[0].Repository = "other"; return true }, false, []string{"DEC-1", "DEC-2"}},
		{"changed path", links, func(d *core.Decision) bool { d.Governs[0].Paths = []string{"internal/**"}; return true }, false, []string{"DEC-1", "DEC-2"}},
		{"extra path", links, func(d *core.Decision) bool {
			d.Governs = append(d.Governs, core.GovernedScope{Repository: "other", Paths: []string{"cmd/**"}})
			return true
		}, false, []string{"DEC-1", "DEC-2"}},
		{"changed requirement", links, func(d *core.Decision) bool { d.RequirementIDs = []string{"req-other"}; return true }, false, []string{"DEC-1", "DEC-2"}},
		{"changed summary", links, func(d *core.Decision) bool { d.Summary = "Another summary."; return true }, false, []string{"DEC-1", "DEC-2"}},
		{"held decision has no links", links, func(d *core.Decision) bool { d.RequirementIDs, d.Governs, d.Summary = nil, nil, ""; return true }, false, []string{"DEC-1", "DEC-2"}},
		{"sent decision has no links", "", func(d *core.Decision) bool {
			d.RequirementIDs, d.Governs = []string{"req-seeded"}, []core.GovernedScope{{Repository: "conveyor", Paths: []string{"cmd/**"}}}
			return true
		}, false, []string{"DEC-1", "DEC-2"}},
		{"unlinked on both sides", "", func(d *core.Decision) bool {
			d.RequirementIDs, d.Governs = []string{}, []core.GovernedScope{}
			return true
		}, true, []string{"DEC-1"}},
		{"missing chosen ID", links, func(*core.Decision) bool { return false }, false, []string{"DEC-1", "DEC-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, root := newPlanLinkedDecisionFactory(t, tc.links)
			f.dropAnswer["/v1/decisions"] = true
			out, err := pushPlan(t, root, PlanLayerDecisions)
			if err == nil || !strings.Contains(out, "draft:dec/linked: the post got no factory answer") {
				t.Fatalf("push with a lost answer: %v\n%s", err, out)
			}
			if record := planPushRecord(t, root, "draft:dec/linked"); record.Phase != PlanPushIntent || record.ChosenID != "DEC-1" {
				t.Fatalf("record after the lost answer = %+v", record)
			}
			f.mu.Lock()
			held := f.decisions["DEC-1"].Clone()
			if tc.change(&held) {
				f.decisions["DEC-1"] = held
			} else {
				delete(f.decisions, "DEC-1")
			}
			f.mu.Unlock()

			out = mustPushPlan(t, root, PlanLayerDecisions)
			want := tc.wantIDs[len(tc.wantIDs)-1]
			if tc.adopted {
				expectPlanLine(t, out, "recovered draft:dec/linked:", want)
			} else {
				expectPlanLine(t, out, "posted draft:dec/linked:", want+" (pending)")
			}
			var ids []string
			for _, post := range f.postsTo("/v1/decisions") {
				id, _ := post.Body["id"].(string)
				ids = append(ids, id)
			}
			if !slices.Equal(ids, tc.wantIDs) {
				t.Fatalf("decision posts = %q, want %q\n%s", ids, tc.wantIDs, out)
			}
			if record := planPushRecord(t, root, "draft:dec/linked"); record.Phase != PlanPushPosted || record.ServerID != want {
				t.Fatalf("record after the retry = %+v, want %s", record, want)
			}
			posts := f.postCount()
			expectPlanLine(t, mustPushPlan(t, root, PlanLayerDecisions), "draft:dec/linked: unchanged since push;", want)
			if f.postCount() != posts {
				t.Fatal("an unchanged retry posted again")
			}
		})
	}
}

// A linked decision's summary is its statement cut to the summary limit. Push
// derives the sent summary from the statement after draft-local IDs become
// server IDs, so a cut never splits an ID. The local request and digest keep
// the summary of the local statement, and recovery compares the sent one.
func TestPlanPushDecisionSummaryAfterDraftIDs(t *testing.T) {
	lead := "Follow the local check, as req-seeded REQ-1 requires. "
	statement := lead + strings.Repeat("x", 223-len(lead)) + " draft:dec/use-cli keeps every check in the CLI."
	if index := strings.Index(statement, "draft:dec/use-cli"); index != 224 {
		t.Fatalf("the draft-local ID starts at byte %d, want 224", index)
	}
	f, root := newPlanLinkedDecisionFactory(t, "")
	writePlanFile(t, root, "decisions/linked.yaml", fmt.Sprintf("statement: %q\ncontext: req-seeded AC-1.1 needs it.\nalternatives_rejected: None.\nrequirement_ids: [req-seeded]\n", statement))
	writePlanFile(t, root, "decisions/use-cli.yaml", planLinkedDecision)
	// A draft decision named by the cut ID shows a summary that names the
	// wrong decision, not only one that fails.
	writePlanFile(t, root, "decisions/use.yaml", planLinkedDecision)

	local, err := BuildPlanItemRequest(readPlanFixture(t, root).Item("draft:dec/linked")[0])
	if err != nil {
		t.Fatal(err)
	}
	if want := core.DecisionSummary(statement); local.Body["summary"] != want || !strings.HasSuffix(want, "draft:dec/use…") {
		t.Fatalf("local summary = %q, want %q ending in the cut ID", local.Body["summary"], want)
	}

	sentSummary := func(body map[string]any) string {
		t.Helper()
		sent, _ := body["statement"].(string)
		summary, _ := body["summary"].(string)
		if strings.Contains(sent, "draft:") || strings.Contains(summary, "draft:") || summary != core.DecisionSummary(sent) {
			t.Fatalf("sent statement %q with summary %q", sent, summary)
		}
		return summary
	}
	dryOut, err := pushPlan(t, root, PlanLayerDecisions, "--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, dryOut)
	}
	predicted := planDryRunPayloads(t, dryOut)["draft:dec/linked"]
	sentSummary(predicted)
	chosen, _ := predicted["id"].(string)

	// The answer to the linked decision's post is lost, and a retry adopts
	// the decision that the factory holds.
	f.beforeDecisionPost = func(id string) {
		if id == chosen {
			f.dropAnswer["/v1/decisions"] = true
		}
	}
	out, err := pushPlan(t, root, PlanLayerDecisions)
	if err == nil || !strings.Contains(out, "draft:dec/linked: the post got no factory answer") {
		t.Fatalf("push with a lost answer: %v\n%s", err, out)
	}
	var linked []planFakePost
	for _, post := range f.postsTo("/v1/decisions") {
		if post.Body["id"] == chosen {
			linked = append(linked, post)
		}
	}
	if len(linked) != 1 || !reflect.DeepEqual(linked[0].Body, predicted) {
		t.Fatalf("dry run printed %v, push sent %+v", predicted, linked)
	}
	if held := f.decisions[chosen]; held.Summary != sentSummary(linked[0].Body) {
		t.Fatalf("held summary %q", held.Summary)
	}
	f.beforeDecisionPost = nil
	posts := f.postCount()
	out = mustPushPlan(t, root, PlanLayerDecisions)
	expectPlanLine(t, out, "recovered draft:dec/linked:", chosen)
	if f.postCount() != posts {
		t.Fatalf("recovery posted again\n%s", out)
	}
}
