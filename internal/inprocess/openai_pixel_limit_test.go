package inprocess

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
)

func TestPixelClaimProvider(t *testing.T) {
	for _, tc := range []struct {
		name, media string
		content     []byte
		words       []string
		limit       bool
	}{
		{"a valid GIF", "image/gif", testimage.GIF("pixel claim provider"), nil, false},
		{"a GIF over the limit", "image/gif", testimage.GIFClaim(8000, 8000), []string{"8000 x 8000 pixels", "25,600,000 pixels"}, true},
		{"a PNG over the limit", "image/png", testimage.PNGClaim(8000, 8000, 8, 0, 0), []string{"8000 x 8000 pixels", "25,600,000 pixels"}, true},
		{"a corrupt GIF", "image/gif", testimage.GIFClaim(8, 8), []string{"corrupt image"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}`)
			}))
			defer server.Close()
			result, err := (&OpenAI{APIKey: "sk-test", BaseURL: server.URL, Client: server.Client()}).Run(context.Background(), "gpt-5.6-terra", Input{
				Prompt: "analyze", Attachments: []Attachment{{ID: "image", Name: "image", ContentType: tc.media, Kind: AttachmentImage, Content: tc.content}},
			})
			if tc.words == nil {
				if err != nil || calls != 1 || result.Output != "done" {
					t.Fatalf("err=%v calls=%d output=%q, want one request", err, calls, result.Output)
				}
				return
			}
			var limit *core.ArtifactImageLimitError
			if err == nil || errors.As(err, &limit) != tc.limit || calls != 0 {
				t.Fatalf("err=%v calls=%d, want a refusal before any request", err, calls)
			}
			for _, word := range tc.words {
				if !strings.Contains(err.Error(), word) {
					t.Fatalf("err=%v does not name %q", err, word)
				}
			}
			if result.Diagnostic == nil || result.Diagnostic.Phase != "attachment_validation" {
				t.Fatalf("diagnostic=%+v, want attachment validation", result.Diagnostic)
			}
		})
	}
}
