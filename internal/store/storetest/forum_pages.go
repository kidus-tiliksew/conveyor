package storetest

import (
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runForumSearch proves that q is a literal, case-sensitive substring of a
// title or body with no folding, normalization, or wildcard on every
// backend: mixed case, accents, multibyte text, percent, underscore, and
// backslash (component-forum invariant 9).
func runForumSearch(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	titles := map[string]string{
		"mixed":      "Mixed Case Title",
		"accent":     "café notes",
		"multibyte":  "日本語のスレッド",
		"percent":    "100% done",
		"underscore": "snake_case name",
		"backslash":  `path\to\file`,
		"plain":      "abc xyz",
	}
	ids := map[string]string{}
	for key, title := range titles {
		ids[key] = f.thread(t, ctx, title, store.ForumThreadInput{Body: "body " + key}).Thread.ID
	}
	bodyOnly := f.thread(t, ctx, "untitled", store.ForumThreadInput{Body: "the Needle sits in the body"}).Thread.ID
	for _, c := range []struct {
		q    string
		want []string
	}{
		{"Mixed Case", []string{ids["mixed"]}},
		{"mixed case", nil},
		{"MIXED", nil},
		{"café", []string{ids["accent"]}},
		{"cafe", nil},
		{"CAFÉ", nil},
		{"本語", []string{ids["multibyte"]}},
		{"%", []string{ids["percent"]}},
		{"0% d", []string{ids["percent"]}},
		{"_", []string{ids["underscore"]}},
		{"e_c", []string{ids["underscore"]}},
		{`\`, []string{ids["backslash"]}},
		{`h\t`, []string{ids["backslash"]}},
		{"a%c", nil},
		{"a_c", nil},
		{"b_c", nil},
		{"Needle", []string{bodyOnly}},
		{"needle", nil},
		{"body underscore", []string{ids["underscore"]}},
	} {
		page, err := st.ListForumThreads(ctx, store.ForumThreadQuery{Q: c.q})
		requireOK(t, err)
		var got []string
		for _, thread := range page.Threads {
			got = append(got, thread.ID)
		}
		slices.Sort(got)
		want := slices.Clone(c.want)
		slices.Sort(want)
		if !slices.Equal(got, want) || page.Total != len(want) {
			t.Fatalf("q %q selected %v (total %d), want %v", c.q, got, page.Total, want)
		}
	}
	// The bound counts characters: 200 multibyte characters pass, 201
	// printable ones do not.
	if _, err := st.ListForumThreads(ctx, store.ForumThreadQuery{Q: strings.Repeat("\u00e9", 200)}); err != nil {
		t.Fatalf("a 200-character q: %v", err)
	}
	for name, q := range map[string]string{"long": strings.Repeat("q", 201), "invalid UTF-8": "\xff"} {
		_, err := st.ListForumThreads(ctx, store.ForumThreadQuery{Q: q})
		requireForumErr(t, name, err, store.ErrForumValidation)
	}
}

// runForumPages proves the orders, filters, and pages of every list read:
// threads by last activity descending then ID, the state and sub-forum
// filters combined before the total, a page past the end with its total,
// and refused page bounds (component-forum, Public surfaces;
// component-http-api invariant 19).
func runForumPages(t *testing.T, f forumFixture) {
	st, ctx := f.Backend, f.person
	product := store.ForumDefaultSubforumIDs["product"]
	var made []string
	for i := range 5 {
		input := store.ForumThreadInput{}
		if i%2 == 0 {
			input.SubforumID = product
		}
		made = append(made, f.thread(t, ctx, "page", input).Thread.ID)
	}
	// A reply moves the oldest thread to the front.
	f.comment(t, ctx, made[0], "", "bump")
	all, err := st.ListForumThreads(ctx, store.ForumThreadQuery{})
	requireOK(t, err)
	if all.Total != 5 || all.Threads[0].ID != made[0] {
		t.Fatalf("threads = %d, first %s", all.Total, all.Threads[0].ID)
	}
	for i := 1; i < len(all.Threads); i++ {
		a, b := all.Threads[i-1], all.Threads[i]
		if a.LastActivityAt.Before(b.LastActivityAt) || a.LastActivityAt.Equal(b.LastActivityAt) && a.ID > b.ID {
			t.Fatalf("threads are not by last activity, then ID")
		}
	}
	resolved := store.ForumThreadResolved
	_, err = st.UpdateForumThread(ctx, made[2], store.ForumThreadPatch{State: &resolved})
	requireOK(t, err)
	filtered, err := st.ListForumThreads(ctx, store.ForumThreadQuery{SubforumID: product, State: store.ForumThreadOpen})
	requireOK(t, err)
	if filtered.Total != 2 {
		t.Fatalf("open product threads = %d, want 2", filtered.Total)
	}
	for _, thread := range filtered.Threads {
		if thread.SubforumID != product || thread.State != store.ForumThreadOpen {
			t.Fatalf("a filtered row = %+v", thread)
		}
	}
	unknown, err := st.ListForumThreads(ctx, store.ForumThreadQuery{SubforumID: "no-such-subforum"})
	requireOK(t, err)
	if unknown.Total != 0 || len(unknown.Threads) != 0 {
		t.Fatalf("an unknown sub-forum filter selected %d", unknown.Total)
	}
	page, err := st.ListForumThreads(ctx, store.ForumThreadQuery{Page: &store.PageQuery{Limit: 2, Offset: 2}})
	requireOK(t, err)
	if page.Total != 5 || len(page.Threads) != 2 || page.Threads[0].ID != all.Threads[2].ID || page.Threads[1].ID != all.Threads[3].ID {
		t.Fatalf("page = %+v", page)
	}
	past, err := st.ListForumThreads(ctx, store.ForumThreadQuery{Page: &store.PageQuery{Limit: 2, Offset: 50}})
	requireOK(t, err)
	if past.Total != 5 || len(past.Threads) != 0 {
		t.Fatalf("a page past the end = %+v", past)
	}
	for name, query := range map[string]store.ForumThreadQuery{
		"zero limit":     {Page: &store.PageQuery{Limit: 0}},
		"limit 201":      {Page: &store.PageQuery{Limit: 201}},
		"negative":       {Page: &store.PageQuery{Limit: 1, Offset: -1}},
		"bad state":      {State: "closed"},
		"long sub-forum": {SubforumID: strings.Repeat("x", 129)},
	} {
		_, err := st.ListForumThreads(ctx, query)
		requireForumErr(t, name, err, store.ErrForumValidation)
	}
	// Sub-forums page in creation order, then ID; the four seeds share one
	// creation time and order by ID.
	subforums, err := st.ListForumSubforums(ctx, store.ForumSubforumQuery{Page: &store.PageQuery{Limit: 2, Offset: 1}})
	requireOK(t, err)
	if subforums.Total != 4 || len(subforums.Subforums) != 2 || subforums.Subforums[0].ID != store.ForumDefaultSubforumIDs["general"] {
		t.Fatalf("sub-forum page = %+v", subforums)
	}
	comments, err := st.ListForumComments(ctx, made[0], &store.PageQuery{Limit: 10, Offset: 1})
	requireOK(t, err)
	if comments.Total != 1 || len(comments.Comments) != 0 {
		t.Fatalf("a comment page past the end = %+v", comments)
	}
}
