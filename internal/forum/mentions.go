package forum

import (
	"context"
	"fmt"
	"unicode"
	"unicode/utf8"
)

// MentionTokens returns the distinct mention tokens of text in first
// occurrence order (component-forum invariant 10; req-forum AC-3.2): an '@'
// that starts the text or follows whitespace or '(' and the longest run of
// A-Z, a-z, 0-9, '_', and '-' after it. An '@' with no token after it is
// plain text.
func MentionTokens(text string) []string {
	var tokens []string
	seen := map[string]bool{}
	previous := rune(-1)
	for index := 0; index < len(text); {
		r, size := utf8.DecodeRuneInString(text[index:])
		if r == '@' && (previous == -1 || unicode.IsSpace(previous) || previous == '(') {
			end := index + size
			for end < len(text) && mentionByte(text[end]) {
				end++
			}
			if token := text[index+size : end]; token != "" {
				if !seen[token] {
					seen[token] = true
					tokens = append(tokens, token)
				}
				previous = rune(text[end-1])
				index = end
				continue
			}
		}
		previous = r
		index += size
	}
	return tokens
}

func mentionByte(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_' || b == '-'
}

// resolveMentions resolves the mention tokens of a redacted body: a token
// equal to the user ID of an active workspace member mentions that person,
// else a token equal to an active registered agent handle of the workspace
// mentions that agent. Comparison is exact and case-sensitive; any other
// token is text. It reads nothing when the body has no token.
func (s *Service) resolveMentions(ctx context.Context, workspaceID, body string) ([]string, []string, error) {
	tokens := MentionTokens(body)
	users, handles := []string{}, []string{}
	if len(tokens) == 0 {
		return users, handles, nil
	}
	members, err := s.Store.ListForumMembers(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("read forum members for mentions: %w", err)
	}
	active := make(map[string]bool, len(members.Members))
	for _, member := range members.Members {
		active[member.UserID] = true
	}
	registered := map[string]bool{}
	if s.Companions != nil {
		agents, err := s.Companions.ListCompanionAgents(ctx, workspaceID)
		if err != nil {
			return nil, nil, fmt.Errorf("read companion agents for mentions: %w", err)
		}
		for _, agent := range agents {
			registered[agent.Handle] = true
		}
	}
	for _, token := range tokens {
		switch {
		case active[token]:
			users = append(users, token)
		case registered[token]:
			handles = append(handles, token)
		}
	}
	return users, handles, nil
}
