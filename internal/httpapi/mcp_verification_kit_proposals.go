package httpapi

import (
	"context"
	"fmt"
	"slices"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const mcpProposeVerificationKit = "propose_verification_kit"

// callMCPProposeVerificationKit records a pending proposal in the workspace
// that the caller was admitted to. No tool decides one.
func (s *Server) callMCPProposeVerificationKit(ctx context.Context, args map[string]any) (any, error) {
	fields := map[string]string{}
	for name, value := range args {
		if name != "workspace_id" && !slices.Contains(kitProposalFields, name) {
			return nil, invalidToolArgument(fmt.Errorf("%s is not an argument of this tool", name))
		}
		text, ok := value.(string)
		if !ok {
			return nil, invalidToolArgument(fmt.Errorf("%s must be a string", name))
		}
		fields[name] = text
	}
	for _, name := range append([]string{"workspace_id"}, kitProposalFields...) {
		if fields[name] == "" {
			return nil, invalidToolArgument(fmt.Errorf("%s is required", name))
		}
	}
	proposal, created, err := s.proposeVerificationKit(ctx, kitProposalInput(fields))
	if err != nil {
		if refusal := kitProposalRefusalOf(err); refusal != nil {
			return nil, invalidToolArgument(refusal)
		}
		return nil, mcpReadFailure(err)
	}
	return struct {
		store.VerificationKitProposal
		Created bool `json:"created"`
	}{proposal, created}, nil
}

func mcpProposeVerificationKitTool() map[string]any {
	text := func(limit int, description string) map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": limit, "description": description}
	}
	return map[string]any{
		"name":        mcpProposeVerificationKit,
		"description": "Propose one verification kit of a pushed commit for a person's approval. Write scenario and expected_result in plain English for a person who has not read the kit. Conveyor reads the kit at source_sha, runs nothing, and refuses a kit that is invalid, has another digest, or pins a document or criterion that is not confirmed. The proposal stays pending until a person with permission to decide gates approves or rejects it outside a work-order session. No tool decides it. An identical call returns the stored proposal with its state. Approval never accepts a criterion or a task, and kit selection does not wait for it.",
		"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "required": append([]string{"workspace_id"}, kitProposalFields...), "properties": map[string]any{
			"workspace_id":    map[string]any{"type": "string", "minLength": 1, "maxLength": 256},
			"repository":      text(255, "The repository name in the workspace."),
			"source_sha":      map[string]any{"type": "string", "pattern": "^[0-9a-f]{40}$", "description": "The full commit ID that holds the kit."},
			"kit_id":          text(255, "The kit's ID in .conveyor/kits/manifest.yaml."),
			"kit_digest":      map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$", "description": "The digest that `conveyor kit validate` prints for the kit at this commit."},
			"scenario":        text(store.VerificationKitTextMax, "What the kit does, step by step, in plain English."),
			"expected_result": text(store.VerificationKitTextMax, "What a person sees when the check passes, in plain English."),
		}},
	}
}
