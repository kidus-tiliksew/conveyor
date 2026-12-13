package forum

import (
	"slices"
	"testing"
)

// TestMentionTokens proves the mention grammar of component-forum invariant
// 10 as one table: an '@' at the start, after whitespace, or after '(';
// the longest run of A-Z, a-z, 0-9, '_', and '-'; first-occurrence order
// without repeats; and every other '@' as text.
func TestMentionTokens(t *testing.T) {
	for _, c := range []struct {
		text string
		want []string
	}{
		{"@usr_1 hi", []string{"usr_1"}},
		{"hi @scout.", []string{"scout"}},
		{"(@scout) and\t@reviewer-2\n@x", []string{"scout", "reviewer-2", "x"}},
		{"mail a@scout or @ alone or @@double", nil},
		{"@Scout @scout @Scout", []string{"Scout", "scout"}},
		{"@é @a_b-c!", []string{"a_b-c"}},
		{"", nil},
		{"trailing @", nil},
		{"(@(@inner", []string{"inner"}},
		{"x @nbsp", []string{"nbsp"}},
	} {
		got := MentionTokens(c.text)
		if len(got) == 0 && len(c.want) == 0 {
			continue
		}
		if !slices.Equal(got, c.want) {
			t.Fatalf("MentionTokens(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}
