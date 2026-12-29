package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// planParentServer is the real API over the in-memory store. It counts posts
// and can lose the answer of the next one after the server applied it.
type planParentServer struct {
	t     *testing.T
	st    store.Store
	ctx   context.Context
	mu    sync.Mutex
	posts []string
	lose  bool
	// beforePost runs once, after the push's checks and before its next post.
	beforePost func()
	// dropNextPost loses the next lost post on its way, so nothing is stored.
	dropNextPost bool
}

func newPlanParentServer(t *testing.T) *planParentServer {
	t.Helper()
	s := &planParentServer{t: t, st: store.NewMemory(), ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")}
	server := httpapi.NewServer(s.st)
	server.Workspace, server.BearerToken = "demo", "plan-token"
	handler := server.Handler()
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		lose, drop := false, false
		if r.Method == http.MethodPost {
			s.posts = append(s.posts, r.URL.Path)
			lose, s.lose = s.lose, false
			drop, s.dropNextPost = s.dropNextPost, false
			if s.beforePost != nil {
				s.beforePost()
				s.beforePost = nil
			}
		}
		s.mu.Unlock()
		if !lose {
			handler.ServeHTTP(w, r)
			return
		}
		if !drop {
			handler.ServeHTTP(httptest.NewRecorder(), r)
		}
		connection, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = connection.Close()
	}))
	t.Cleanup(httpServer.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CONVEYOR_ADDR", httpServer.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "plan-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	return s
}

// takePosts returns the paths posted since the last call.
func (s *planParentServer) takePosts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	posts := s.posts
	s.posts = nil
	return posts
}

func (s *planParentServer) loseNextAnswer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lose = true
}

// seed stores a confirmed requirement with the text that planParentItem writes.
func (s *planParentServer) seed(id, parent string) {
	s.t.Helper()
	document, err := planRequirementContent(planParentText(id))
	if err != nil {
		s.t.Fatal(err)
	}
	if _, _, err = s.st.CreateRequirement(s.ctx, core.Requirement{ID: id, Title: "Tree " + id}, core.RequirementVersion{
		Content: document.Markdown, Statements: document.Statements, Origin: core.RequirementOriginOperator, ParentID: parent,
	}); err != nil {
		s.t.Fatal(err)
	}
	if _, _, err = s.st.ConfirmRequirementVersion(s.ctx, id, 1); err != nil {
		s.t.Fatal(err)
	}
}

// want checks the confirmed parent of id and the parent of each version.
func (s *planParentServer) want(id, current string, versions ...string) {
	s.t.Helper()
	requirement, err := s.st.GetRequirement(s.ctx, id)
	if err != nil {
		s.t.Fatal(err)
	}
	stored, err := s.st.ListRequirementVersions(s.ctx, id)
	if err != nil {
		s.t.Fatal(err)
	}
	var parents []string
	for _, version := range stored {
		parents = append(parents, version.ParentID)
	}
	if requirement.ParentID != current || !slices.Equal(parents, versions) {
		s.t.Fatalf("%s has parent %q and versions %q, want %q and %q", id, requirement.ParentID, parents, current, versions)
	}
}

func planParentText(id string) string { return planRequirementText("Tree "+id, "AC-1.1") }

// writePlanParentItem writes a requirement item. fields are extra front matter
// lines, such as "parent_id: req-root". A revision also gets its base copy.
func writePlanParentItem(t *testing.T, root, mode, id string, fields ...string) {
	t.Helper()
	front := append([]string{"mode: " + mode}, fields...)
	if mode == PlanModeRevise {
		front = append(front, "base_version: 1")
		writePlanFile(t, root, "requirements/"+id+planBaseSuffix, planParentText(id))
	}
	writePlanFile(t, root, "requirements/"+id+".md", "---\n"+strings.Join(front, "\n")+"\n---\n"+planParentText(id))
}

func planParentDigest(t *testing.T, root, id string) string {
	t.Helper()
	draft, _, err := ReadPlanDraft(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	items := draft.Item(id)
	if len(items) != 1 {
		t.Fatalf("draft holds %d items %s", len(items), id)
	}
	digest, err := PlanItemDigest(items[0])
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestPlanCheckRequirementParents(t *testing.T) {
	for name, tc := range map[string]struct {
		items map[string]string
		// failures maps an item to a part of its failure. An empty map passes.
		failures map[string]string
	}{
		"a tree with a parent outside the draft": {map[string]string{"req-a": "parent_id: req-elsewhere", "req-b": "parent_id: req-a", "req-c": "parent_id: req-a"}, nil},
		"stated roots":                           {map[string]string{"req-a": `parent_id: ""`, "req-b": "parent_id:"}, nil},
		"the item itself":                        {map[string]string{"req-a": "parent_id: req-a"}, map[string]string{"req-a": "parent: parent_id names the requirement itself"}},
		"a cycle in the draft":                   {map[string]string{"req-a": "parent_id: req-c", "req-b": "parent_id: req-a", "req-c": "parent_id: req-b"}, map[string]string{"req-a": "parent: parent_id req-c makes a cycle among req-a, req-b, req-c", "req-c": "parent: parent_id req-b makes"}},
		"an ID without the usual prefix":         {map[string]string{"req-a": "parent_id: legacy-parent"}, nil},
		"a draft-local ID":                       {map[string]string{"req-a": "parent_id: draft:dec/a"}, map[string]string{"req-a": `parent: parent_id "draft:dec/a" is not one requirement ID`}},
		"several IDs in one text":                {map[string]string{"req-a": "parent_id: req-b req-c"}, map[string]string{"req-a": "is not one requirement ID"}},
		"a list":                                 {map[string]string{"req-a": "parent_id: [req-b]"}, map[string]string{"req-a": "parent_id must be one requirement ID"}},
		"a number":                               {map[string]string{"req-a": "parent_id: 7"}, map[string]string{"req-a": "parent_id must be one requirement ID"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := newPlanDraftDir(t)
			for id, field := range tc.items {
				writePlanParentItem(t, root, PlanModeCreate, id, field)
			}
			lines, err := checkPlanLines(t, root)
			if (err == nil) != (len(tc.failures) == 0) {
				t.Fatalf("check err=%v:\n%s", err, strings.Join(lines, "\n"))
			}
			for id, reason := range tc.failures {
				expectPlanLine(t, strings.Join(lines, "\n"), id+": ", reason)
			}
		})
	}
	t.Run("another tier", func(t *testing.T) {
		root := newPlanDraftDir(t)
		writePlanFile(t, root, "system-designs/component-a.md", "---\nmode: revise\nbase_version: 1\nparent_id: req-a\n---\n"+planDesignText)
		writePlanFile(t, root, "system-designs/component-a"+planBaseSuffix, planDesignText)
		expectPlanFailure(t, root, "component-a: ", "parent_id applies only to a requirement")
	})
}

// An item without parent_id sends the request it always sent, and each stated
// parent, also an empty one, is another digest.
func TestPlanParentRequestAndDigest(t *testing.T) {
	for _, mode := range []string{PlanModeCreate, PlanModeRevise} {
		root := newPlanDraftDir(t)
		digests := map[string]string{}
		for _, field := range []string{"", "parent_id: req-one", "parent_id: req-two", "parent_id:"} {
			var fields []string
			if field != "" {
				fields = append(fields, field)
			}
			writePlanParentItem(t, root, mode, "req-item", fields...)
			draft, _, err := ReadPlanDraft(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			request, err := BuildPlanItemRequest(draft.Item("req-item")[0])
			if err != nil {
				t.Fatal(err)
			}
			parent, stated := request.Body["parent_id"]
			if want := strings.TrimSpace(strings.TrimPrefix(field, "parent_id:")); stated != (field != "") || stated && parent != want {
				t.Fatalf("%s %q sends parent %v (stated %t)", mode, field, parent, stated)
			}
			digest := planParentDigest(t, root, "req-item")
			if other, held := digests[digest]; held {
				t.Fatalf("%s: %q and %q share a digest", mode, field, other)
			}
			digests[digest] = field
		}
	}
}

func TestPlanPushRequirementParents(t *testing.T) {
	s := newPlanParentServer(t)
	s.seed("req-root", "")
	root := newPlanDraftDir(t)
	// The names sort the children before their parents.
	writePlanParentItem(t, root, PlanModeCreate, "req-a-leaf", "parent_id: req-m-area")
	writePlanParentItem(t, root, PlanModeCreate, "req-m-area", "parent_id: req-root")
	writePlanParentItem(t, root, PlanModeCreate, "req-z-flat")

	out := mustPushPlan(t, root, PlanLayerRequirements)
	if at := strings.Index(out, "posted req-m-area"); at < 0 || at > strings.Index(out, "posted req-a-leaf") {
		t.Fatalf("the parent was not posted first:\n%s", out)
	}
	s.want("req-a-leaf", "", "req-m-area")
	s.takePosts()
	mustPushPlan(t, root, PlanLayerRequirements)
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("an unchanged draft posted %v", posts)
	}

	// Only the parent changes, so the pending proposal gets a new version.
	writePlanParentItem(t, root, PlanModeCreate, "req-a-leaf", "parent_id: req-root")
	mustPushPlan(t, root, PlanLayerRequirements)
	if posts := s.takePosts(); !slices.Equal(posts, []string{"/v1/requirements/req-a-leaf/versions"}) {
		t.Fatalf("a changed parent posted %v", posts)
	}
	s.want("req-a-leaf", "", "req-m-area", "req-root")

	writePlanParentItem(t, root, PlanModeCreate, "req-a-leaf", "parent_id: req-m-area")
	if out, err := pushPlan(t, root, PlanLayerRequirements, "--confirm"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	s.want("req-m-area", "req-root", "req-root")
	s.want("req-a-leaf", "req-m-area", "req-m-area", "req-root", "req-m-area")
	s.want("req-z-flat", "", "")
}

func TestPlanPushRevisesRequirementParents(t *testing.T) {
	s := newPlanParentServer(t)
	s.seed("req-root", "")
	s.seed("req-other", "")
	for _, id := range []string{"req-kept", "req-moved", "req-detached"} {
		s.seed(id, "req-root")
	}
	root := newPlanDraftDir(t)
	writePlanParentItem(t, root, PlanModeRevise, "req-kept")
	writePlanParentItem(t, root, PlanModeRevise, "req-moved", "parent_id: req-other")
	writePlanParentItem(t, root, PlanModeRevise, "req-detached", `parent_id: ""`)
	mustPushPlan(t, root, PlanLayerRequirements)
	s.want("req-kept", "req-root", "req-root", "req-root")
	s.want("req-moved", "req-root", "req-root", "req-other")
	s.want("req-detached", "req-root", "req-root", "")
}

// Each refusal comes before the first post of the layer.
func TestPlanPushRefusesParentsBeforePosting(t *testing.T) {
	s := newPlanParentServer(t)
	s.seed("req-top", "")
	s.seed("req-low", "req-top")
	s.seed("req-gone", "")
	if err := s.st.ArchiveRequirement(s.ctx, "req-gone", "operator", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.st.CreateRequirement(s.ctx, core.Requirement{ID: "req-draft", Title: "Draft"}, core.RequirementVersion{
		Content: "# Draft", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Waits."}},
	}); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		mode, id, parent, want string
		flags                  []string
	}{
		"missing":                       {PlanModeCreate, "req-new", "req-absent", "names parent req-absent, which the server does not hold", nil},
		"archived":                      {PlanModeCreate, "req-new", "req-gone", "names parent req-gone, which is archived", nil},
		"unconfirmed with confirmation": {PlanModeCreate, "req-new", "req-draft", "names parent req-draft, which has no confirmed version", []string{"--confirm"}},
		"cycle through the server":      {PlanModeRevise, "req-top", "req-low", "names parent req-low, which makes a cycle", nil},
	} {
		t.Run(name, func(t *testing.T) {
			root := newPlanDraftDir(t)
			writePlanParentItem(t, root, PlanModeCreate, "req-early")
			writePlanParentItem(t, root, tc.mode, tc.id, "parent_id: "+tc.parent)
			out, err := pushPlan(t, root, PlanLayerRequirements, tc.flags...)
			if err == nil {
				t.Fatalf("push succeeded:\n%s", out)
			}
			expectPlanLine(t, out, tc.id+": parent: ", tc.want)
			if posts := s.takePosts(); len(posts) != 0 {
				t.Fatalf("a refused layer posted %v", posts)
			}
		})
	}
	t.Run("an exchange of places", func(t *testing.T) {
		root := newPlanDraftDir(t)
		writePlanParentItem(t, root, PlanModeRevise, "req-top", "parent_id: req-low")
		writePlanParentItem(t, root, PlanModeRevise, "req-low", "parent_id:")
		// Proposals alone leave req-low below req-top. With confirmation it is a
		// root by the time req-top moves.
		if out, err := pushPlan(t, root, PlanLayerRequirements); err == nil || len(s.takePosts()) != 0 {
			t.Fatalf("err=%v\n%s", err, out)
		}
		if out, err := pushPlan(t, root, PlanLayerRequirements, "--confirm"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		s.want("req-top", "req-low", "", "req-low")
		s.want("req-low", "", "req-top", "")
	})
}

// A lost answer leaves only the intent record. The next push must find its own
// version, and must not take one that has the same text in another place.
func TestPlanPushRecoversRequirementParents(t *testing.T) {
	start := func(t *testing.T, mode string, fields ...string) (*planParentServer, string) {
		t.Helper()
		s := newPlanParentServer(t)
		s.seed("req-one", "")
		s.seed("req-two", "")
		if mode == PlanModeRevise {
			s.seed("req-item", "req-one")
		}
		root := newPlanDraftDir(t)
		writePlanParentItem(t, root, mode, "req-item", fields...)
		s.loseNextAnswer()
		if out, err := pushPlan(t, root, PlanLayerRequirements); err == nil || !strings.Contains(err.Error(), "outcome of posting req-item is unknown") {
			t.Fatalf("err=%v\n%s", err, out)
		}
		s.takePosts()
		return s, root
	}
	for name, tc := range map[string]struct {
		mode    string
		fields  []string
		version string
	}{
		"create":           {PlanModeCreate, []string{"parent_id: req-one"}, "req-item v1"},
		"create a root":    {PlanModeCreate, nil, "req-item v1"},
		"move":             {PlanModeRevise, []string{"parent_id: req-two"}, "req-item v2"},
		"detach":           {PlanModeRevise, []string{"parent_id:"}, "req-item v2"},
		"keep by omission": {PlanModeRevise, nil, "req-item v2"},
	} {
		t.Run(name, func(t *testing.T) {
			s, root := start(t, tc.mode, tc.fields...)
			expectPlanLine(t, mustPushPlan(t, root, PlanLayerRequirements), "recovered req-item:", tc.version)
			if posts := s.takePosts(); len(posts) != 0 {
				t.Fatalf("recovery posted %v", posts)
			}
		})
	}
	for name, tc := range map[string]struct {
		mode          string
		before, after []string
		want          string
	}{
		"created and then moved":   {PlanModeCreate, []string{"parent_id: req-one"}, []string{"parent_id: req-two"}, "pending req-item v1 has its text but has parent req-one"},
		"moved and then detached":  {PlanModeRevise, []string{"parent_id: req-two"}, []string{"parent_id:"}, "pending req-item v2 has its text but has parent req-two"},
		"detached and then unsaid": {PlanModeRevise, []string{"parent_id:"}, nil, "pending req-item v2 has its text but has no parent"},
	} {
		t.Run(name, func(t *testing.T) {
			s, root := start(t, tc.mode, tc.before...)
			writePlanParentItem(t, root, tc.mode, "req-item", tc.after...)
			out, err := pushPlan(t, root, PlanLayerRequirements)
			if err == nil {
				t.Fatalf("push adopted another place:\n%s", out)
			}
			expectPlanLine(t, out, "req-item: AC-3.13: ", tc.want)
			if posts := s.takePosts(); len(posts) != 0 {
				t.Fatalf("a refused recovery posted %v", posts)
			}
		})
	}
}

// The fake factory ignores parent_id, as a server from before it does.
func TestPlanPushReportsAServerThatDropsTheParent(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.seedRequirement(t, "req-root", "Tree req-root", 1, 1, planParentText("req-root"))
	root := newPlanDraftDir(t)
	writePlanParentItem(t, root, PlanModeCreate, "req-child", "parent_id: req-root")
	out, err := pushPlan(t, root, PlanLayerRequirements)
	if err == nil || !strings.Contains(err.Error(), "stored req-child v1, but it has no parent instead of parent req-root") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if record := planPushRecord(t, root, "req-child"); record.Phase != PlanPushIntent {
		t.Fatalf("record=%+v, want the intent alone", record)
	}
	expectPlanRefusal(t, f, root, PlanLayerRequirements, "req-child: AC-3.13: ", "v1 has its text but has no parent")
}

// Whole-draft confirmation takes the parents first, whatever their names.
func TestConfirmDraftRequirementParentsFirst(t *testing.T) {
	s := newPlanParentServer(t)
	root := newPlanDraftDir(t)
	writePlanParentItem(t, root, PlanModeCreate, "req-a-leaf", "parent_id: req-m-area")
	writePlanParentItem(t, root, PlanModeCreate, "req-m-area", "parent_id: req-z-root")
	writePlanParentItem(t, root, PlanModeCreate, "req-z-root")
	mustPushPlan(t, root, PlanLayerRequirements)
	if out, err := runConfirmCommand(t, "confirm", "--draft", root); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	s.want("req-a-leaf", "req-m-area", "req-m-area")
	s.want("req-m-area", "req-z-root", "req-z-root")
}

// A drafted parent that the push does not post again is no usable parent after
// its archive or its dismissal.
func TestPlanPushChecksADraftedParent(t *testing.T) {
	start := func(t *testing.T) (*planParentServer, string) {
		t.Helper()
		s := newPlanParentServer(t)
		root := newPlanDraftDir(t)
		writePlanParentItem(t, root, PlanModeCreate, "req-parent")
		mustPushPlan(t, root, PlanLayerRequirements)
		return s, root
	}
	dismiss := func(s *planParentServer) error {
		_, _, err := s.st.DismissRequirementVersion(s.ctx, "req-parent", 1)
		return err
	}
	for name, end := range map[string]func(s *planParentServer) error{
		"archived": func(s *planParentServer) error {
			if _, _, err := s.st.ConfirmRequirementVersion(s.ctx, "req-parent", 1); err != nil {
				return err
			}
			return s.st.ArchiveRequirement(s.ctx, "req-parent", "operator", nil)
		},
		"dismissed": dismiss,
	} {
		t.Run(name, func(t *testing.T) {
			s, root := start(t)
			if err := end(s); err != nil {
				t.Fatal(err)
			}
			s.takePosts()
			writePlanParentItem(t, root, PlanModeCreate, "req-aaa")
			writePlanParentItem(t, root, PlanModeCreate, "req-child", "parent_id: req-parent")
			out, err := pushPlan(t, root, PlanLayerRequirements)
			if err == nil {
				t.Fatalf("push succeeded:\n%s", out)
			}
			expectPlanLine(t, out, "req-child: parent: ", "names parent req-parent, which is archived")
			if posts := s.takePosts(); len(posts) != 0 {
				t.Fatalf("a refused layer posted %v", posts)
			}
		})
	}
	t.Run("reopened by the same push", func(t *testing.T) {
		s, root := start(t)
		if err := dismiss(s); err != nil {
			t.Fatal(err)
		}
		writePlanParentItem(t, root, PlanModeCreate, "req-parent", "parent_id:")
		writePlanParentItem(t, root, PlanModeCreate, "req-child", "parent_id: req-parent")
		mustPushPlan(t, root, PlanLayerRequirements)
		s.want("req-child", "", "req-parent")
	})
}

// Another person moves the requirement between the push's checks and its post.
// The post keeps the new parent, and its lost answer is still found. A proposal
// of the same text in another place is never taken for it, because a
// confirmation would then undo the move.
func TestPlanPushRecoversAParentInheritedAfterTheCheck(t *testing.T) {
	document, err := planRequirementContent(planParentText("req-item"))
	if err != nil {
		t.Fatal(err)
	}
	propose := func(s *planParentServer, parent string) int {
		version, err := s.st.ProposeRequirementVersion(s.ctx, core.RequirementVersion{RequirementID: "req-item", Content: document.Markdown,
			Statements: document.Statements, Origin: core.RequirementOriginOperator, ParentID: parent})
		if err != nil {
			t.Error(err)
		}
		return version.Version
	}
	for name, tc := range map[string]struct {
		// rival proposes the text under the old parent after the lost post.
		rival bool
		// unsent loses the post before the server gets it.
		unsent   bool
		versions []string
		want     []string
	}{
		"alone":                  {versions: []string{"req-one", "req-two", "req-two"}},
		"beside another place":   {rival: true, versions: []string{"req-one", "req-two", "req-two", "req-one"}, want: []string{"v3 (pending, has parent req-two)", "v4 (pending, has parent req-one)"}},
		"only the other's place": {rival: true, unsent: true, versions: []string{"req-one", "req-two", "req-one"}, want: []string{"pending req-item v3 has its text but has parent req-one"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPlanParentServer(t)
			s.seed("req-one", "")
			s.seed("req-two", "")
			s.seed("req-item", "req-one")
			root := newPlanDraftDir(t)
			writePlanParentItem(t, root, PlanModeRevise, "req-item")
			s.beforePost = func() {
				if _, _, err := s.st.ConfirmRequirementVersion(s.ctx, "req-item", propose(s, "req-two")); err != nil {
					t.Error(err)
				}
			}
			s.dropNextPost = tc.unsent
			s.loseNextAnswer()
			if out, err := pushPlan(t, root, PlanLayerRequirements); err == nil {
				t.Fatalf("the lost answer went unnoticed:\n%s", out)
			}
			if tc.rival {
				propose(s, "req-one")
			}
			s.want("req-item", "req-two", tc.versions...)
			s.takePosts()
			if tc.want == nil {
				expectPlanLine(t, mustPushPlan(t, root, PlanLayerRequirements), "recovered req-item:", "req-item v3")
			} else {
				for _, flags := range [][]string{nil, {"--confirm"}} {
					out, err := pushPlan(t, root, PlanLayerRequirements, flags...)
					if err == nil {
						t.Fatalf("push %v took another person's place:\n%s", flags, out)
					}
					expectPlanLine(t, out, "req-item: AC-3.13: ", tc.want...)
					if record := planPushRecord(t, root, "req-item"); record.Phase != PlanPushIntent {
						t.Fatalf("push %v adopted %+v", flags, record)
					}
				}
				s.want("req-item", "req-two", tc.versions...)
			}
			if posts := s.takePosts(); len(posts) != 0 {
				t.Fatalf("recovery posted %v", posts)
			}
		})
	}
}

// A version with a recorded answer is not the lost post, so its other parent
// does not stop the recovery of the post that followed it.
func TestPlanPushRecoversBesideAnAnsweredMove(t *testing.T) {
	s := newPlanParentServer(t)
	s.seed("req-one", "")
	s.seed("req-two", "")
	s.seed("req-item", "req-one")
	root := newPlanDraftDir(t)
	writePlanParentItem(t, root, PlanModeRevise, "req-item", "parent_id: req-two")
	mustPushPlan(t, root, PlanLayerRequirements)
	writePlanParentItem(t, root, PlanModeRevise, "req-item", "parent_id: req-one")
	s.loseNextAnswer()
	if out, err := pushPlan(t, root, PlanLayerRequirements); err == nil {
		t.Fatalf("the lost answer went unnoticed:\n%s", out)
	}
	s.want("req-item", "req-one", "req-one", "req-two", "req-one")
	s.takePosts()
	writePlanParentItem(t, root, PlanModeRevise, "req-item")
	expectPlanLine(t, mustPushPlan(t, root, PlanLayerRequirements), "recovered req-item:", "req-item v3")
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("recovery posted %v", posts)
	}
}
