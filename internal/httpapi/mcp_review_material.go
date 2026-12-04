package httpapi

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// mcpResponseBound is the whole tools/call JSON bound
// (component-mcp-protocol invariant 19).
const mcpResponseBound = 65536

// boundMCPResult keeps a get_work_order tools/call body within the response
// bound. The handler marshals the context, embeds that JSON as the result
// text, and encodes the envelope, so a diff under 32 KiB can still overflow
// the body. Clearing diff and recording diff_inline false is the first
// remedy; a summary that still does not fit fails with no contract, because
// the summary is never cut (component-work-orders invariant 27;
// component-mcp-protocol invariant 19; DEC-157(1)).
func boundMCPResult(id json.RawMessage, name string, result any) (any, error) {
	contract, ok := result.(workorder.Context)
	if name != "get_work_order" || !ok {
		return result, nil
	}
	if mcpToolCallBodyBytes(id, contract) <= mcpResponseBound {
		return contract, nil
	}
	if contract.Diff != "" {
		contract.Diff = ""
		if contract.ChangeSummary != nil {
			summary := *contract.ChangeSummary
			summary.DiffInline = false
			contract.ChangeSummary = &summary
		}
	}
	if mcpToolCallBodyBytes(id, contract) > mcpResponseBound {
		return nil, fmt.Errorf("get_work_order response exceeds the %d-byte response limit", mcpResponseBound)
	}
	return contract, nil
}

// mcpToolCallBodyBytes measures the tools/call body handleMCP encodes.
func mcpToolCallBodyBytes(id json.RawMessage, result any) int {
	if len(id) == 0 {
		id = json.RawMessage("1")
	}
	data, err := json.Marshal(result)
	if err != nil {
		return 1 << 30
	}
	body, err := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: id, Result: map[string]any{"content": []map[string]string{{"type": "text", "text": string(data)}}}})
	if err != nil {
		return 1 << 30
	}
	return len(body) + 1 // writeRPC's encoder adds a trailing newline.
}

// reviewMaterialDigestPattern is the whole-description digest a description
// page binds to (component-work-orders invariant 68; DEC-157(4)).
var reviewMaterialDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// validateReadReviewMaterialArgs types every refusal as an invalid argument.
// It refuses unknown keys, a wrong type, an empty or unknown part, a negative
// or fractional byte_offset, a blank path, a malformed digest, a path on the
// description part, and a missing digest on the description part. It does not
// cap path length: invariant 68 selects by path or previous path, and a
// nested relative path can exceed 256 bytes.
func validateReadReviewMaterialArgs(args map[string]any) error {
	allowed := map[string]bool{
		"workspace_id": true, "work_order_id": true, "session_id": true,
		"part": true, "path": true, "byte_offset": true,
		"pull_request_description_sha256": true,
	}
	for key := range args {
		if !allowed[key] {
			return invalidToolArgument(fmt.Errorf("unknown read_review_material field %q", key))
		}
	}
	rawPart, present := args["part"]
	if !present {
		return invalidToolArgument(fmt.Errorf("part is required"))
	}
	part, ok := rawPart.(string)
	if !ok || (part != "diff" && part != "pull_request_description") {
		return invalidToolArgument(fmt.Errorf("part must be diff or pull_request_description"))
	}
	if raw, present := args["path"]; present {
		path, ok := raw.(string)
		if !ok {
			return invalidToolArgument(fmt.Errorf("path must be a string"))
		}
		if strings.TrimSpace(path) == "" {
			return invalidToolArgument(fmt.Errorf("path must not be blank"))
		}
		if part == "pull_request_description" {
			return invalidToolArgument(fmt.Errorf("path is not accepted for a pull request description read"))
		}
	}
	if raw, present := args["byte_offset"]; present {
		offset, ok := raw.(float64)
		if !ok || offset < 0 || offset != math.Trunc(offset) {
			return invalidToolArgument(fmt.Errorf("byte_offset must be a non-negative integer"))
		}
	}
	if raw, present := args["pull_request_description_sha256"]; present {
		digest, ok := raw.(string)
		if !ok || !reviewMaterialDigestPattern.MatchString(digest) {
			return invalidToolArgument(fmt.Errorf("pull_request_description_sha256 must be 64 lowercase hexadecimal characters"))
		}
	}
	if part == "pull_request_description" {
		if _, present := args["pull_request_description_sha256"]; !present {
			return invalidToolArgument(fmt.Errorf("pull_request_description_sha256 is required for a description read"))
		}
	}
	return nil
}
