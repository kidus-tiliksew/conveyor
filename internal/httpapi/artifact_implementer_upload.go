package httpapi

import (
	"context"
	"encoding/base64"
	"math"
	"strings"
	"unicode"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// uploadImplementerEvidenceTool attaches one optional screenshot or recording
// to the caller's task under its live implement claim (DEC-268;
// component-artifacts). It never opens POST /v1/artifacts to an agent.
const uploadImplementerEvidenceTool = "upload_implementer_evidence"

// maxEvidenceNameBytes bounds the base name of an uploaded file.
const maxEvidenceNameBytes = 255

func implementerEvidenceMCPTool() map[string]any {
	str := map[string]any{"type": "string"}
	positive := func(description string) map[string]any {
		return map[string]any{"type": "integer", "minimum": 1, "description": description}
	}
	finalize := map[string]any{
		"type": "object", "additionalProperties": false,
		"description": "The final request, sent alone after the last chunk.",
		"properties": map[string]any{
			"name": str, "content_type": str,
			"size_bytes": positive("The size of the whole file."),
			"sha256":     map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$", "description": "The SHA-256 of the whole file."},
		},
		"required": []string{"name", "content_type", "size_bytes", "sha256"},
	}
	return map[string]any{
		"name": uploadImplementerEvidenceTool,
		"description": "Attach one optional screenshot or recording to the task as review evidence, under your own live implement claim. No submission needs one. " +
			"Send the file in chunks of at most 3 MiB, in order from index 0, with the same upload_id. Then send finalize alone. " +
			"The chunk at index 0 names content_type and can name size_bytes. Each chunk returns upload_id, next_index, and received_bytes. " +
			"Finalize returns the stored artifact. You can repeat a chunk or a finalize whose reply was lost. " +
			"Index 0 with a new upload_id discards the claim's unfinished upload. " +
			"Images are PNG, JPEG, or WebP of at most 10 MiB. Recordings are MP4 or WebM of at most 25 MiB." + refusalRelayGuidance,
		"inputSchema": map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"workspace_id": str, "work_order_id": str, "session_id": str,
				"upload_id":    map[string]any{"type": "string", "pattern": "^[A-Za-z0-9._:-]{1,64}$", "description": "A name you choose for this upload. Use a new one for each file."},
				"index":        map[string]any{"type": "integer", "minimum": 0, "description": "The position of this chunk, from 0."},
				"content":      map[string]any{"type": "string", "description": "The chunk as standard base64, 1 byte to 3 MiB decoded."},
				"content_type": map[string]any{"type": "string", "description": "The file type. Required at index 0 and refused at every other index."},
				"size_bytes":   positive("The size of the whole file. Optional at index 0 and refused at every other index."),
				"finalize":     finalize,
			},
			"required": []string{"workspace_id", "work_order_id", "session_id", "upload_id"},
		},
	}
}

// authorizeEvidenceSession is authorizeClaimantSession with the specific
// refusals of the evidence upload.
func (s *Server) authorizeEvidenceSession(ctx context.Context, workOrderID, sessionID string) error {
	claimant, _ := mcpCallerClaimant(ctx)
	order, err := store.ResolveEvidenceSession(ctx, s.Store, workOrderID, sessionID, claimant)
	if err != nil {
		return err
	}
	_, err = claimantOwnsOrder(ctx, order)
	return err
}

// implementerEvidenceChunkReply is the position after one chunk.
type implementerEvidenceChunkReply struct {
	UploadID      string `json:"upload_id"`
	NextIndex     int    `json:"next_index"`
	ReceivedBytes int64  `json:"received_bytes"`
}

func (s *Server) uploadImplementerEvidence(ctx context.Context, args map[string]any, workOrderID, session string) (any, error) {
	uploadID, _ := args["upload_id"].(string)
	result, err := s.WorkOrders.UploadImplementerEvidence(ctx, workOrderID, session, func() (workorder.ImplementerEvidenceUpload, error) {
		return implementerEvidenceArgs(args)
	})
	if err != nil {
		return nil, err
	}
	if result.Artifact != nil {
		return *result.Artifact, nil
	}
	return implementerEvidenceChunkReply{UploadID: uploadID, NextIndex: result.NextIndex, ReceivedBytes: result.ReceivedBytes}, nil
}

// implementerEvidenceArgs decodes one chunk or one finalize. It refuses an
// unknown field, a mix of both shapes, and a value of the wrong type. No
// refusal repeats caller text.
func implementerEvidenceArgs(args map[string]any) (workorder.ImplementerEvidenceUpload, error) {
	refuse := func(code string) (workorder.ImplementerEvidenceUpload, error) {
		return workorder.ImplementerEvidenceUpload{}, store.ImplementerEvidenceInputRefusal(code, nil)
	}
	for name := range args {
		switch name {
		case "workspace_id", "work_order_id", "session_id", "upload_id", "index", "content", "content_type", "size_bytes", "finalize":
		default:
			return refuse(store.EvidenceCodeInput)
		}
	}
	workspace, _ := args["workspace_id"].(string)
	uploadID, _ := args["upload_id"].(string)
	if strings.TrimSpace(workspace) == "" || !store.ValidImplementerUploadID(uploadID) {
		return refuse(store.EvidenceCodeInput)
	}
	upload := workorder.ImplementerEvidenceUpload{UploadID: uploadID}
	if value, final := args["finalize"]; final {
		for _, name := range []string{"index", "content", "content_type", "size_bytes"} {
			if _, mixed := args[name]; mixed {
				return refuse(store.EvidenceCodeInput)
			}
		}
		fields, ok := value.(map[string]any)
		if !ok || len(fields) != 4 {
			return refuse(store.EvidenceCodeInput)
		}
		name, named := fields["name"].(string)
		contentType, typed := fields["content_type"].(string)
		size, sized := evidenceInteger(fields["size_bytes"])
		digest, hashed := fields["sha256"].(string)
		if !named || !typed || !sized || size < 1 || !hashed || !evidenceSHA256(digest) {
			return refuse(store.EvidenceCodeInput)
		}
		if name, ok = evidenceFilename(name); !ok {
			return refuse(store.EvidenceCodeInput)
		}
		upload.Finalize = &store.ImplementerEvidenceFinalize{Name: name, ContentType: contentType, SizeBytes: size, SHA256: digest}
		return upload, nil
	}
	index, indexed := evidenceInteger(args["index"])
	encoded, ok := args["content"].(string)
	if !indexed || index < 0 || !ok || encoded == "" {
		return refuse(store.EvidenceCodeInput)
	}
	chunk := &store.ImplementerEvidenceChunk{Index: int(index)}
	typeValue, typed := args["content_type"]
	sizeValue, sized := args["size_bytes"]
	if typed != (index == 0) || sized && index != 0 {
		return refuse(store.EvidenceCodeInput)
	}
	if typed {
		if chunk.ContentType, ok = typeValue.(string); !ok {
			return refuse(store.EvidenceCodeInput)
		}
	}
	if sized {
		if chunk.SizeBytes, ok = evidenceInteger(sizeValue); !ok || chunk.SizeBytes < 1 {
			return refuse(store.EvidenceCodeInput)
		}
	}
	if len(encoded) > base64.StdEncoding.EncodedLen(store.MaxImplementerEvidenceChunkBytes) {
		return refuse(store.EvidenceCodeChunk)
	}
	// The decoder skips line breaks, which canonical base64 does not have.
	content, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || strings.ContainsAny(encoded, "\r\n") {
		return refuse(store.EvidenceCodeBase64)
	}
	if len(content) > store.MaxImplementerEvidenceChunkBytes {
		return refuse(store.EvidenceCodeChunk)
	}
	chunk.Content = content
	upload.Chunk = chunk
	return upload, nil
}

// evidenceInteger reads a whole JSON number that a float64 holds exactly.
func evidenceInteger(value any) (int64, bool) {
	number, ok := value.(float64)
	if !ok || number != math.Trunc(number) || math.Abs(number) > 1<<53 {
		return 0, false
	}
	return int64(number), true
}

func evidenceSHA256(digest string) bool {
	return len(digest) == 64 && strings.Trim(digest, "0123456789abcdef") == ""
}

// evidenceFilename keeps the base name, as the operator upload does. It
// refuses a control character and a base name over 255 bytes.
func evidenceFilename(name string) (string, bool) {
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", false
	}
	name = strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	if name = strings.TrimSpace(name[strings.LastIndex(name, "/")+1:]); name == "" {
		name = "artifact"
	}
	return name, len(name) <= maxEvidenceNameBytes
}
