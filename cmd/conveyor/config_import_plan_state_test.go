package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
)

// TestConfigImportSendsMergeApprovalForEitherPlanKeySpelling proves config
// import sends the merge_approval its YAML states, false or true, with either
// plan-state key spelling, and the stated plan key, to PUT
// /v1/workspace/config, which resolves both (DEC-125(1); component-runtime
// invariant 39).
func TestConfigImportSendsMergeApprovalForEitherPlanKeySpelling(t *testing.T) {
	for _, planKey := range []string{"default_plan_state: needed", "default_plan_state: not_required", "spec_approval: true", "spec_approval: false"} {
		for _, merge := range []bool{false, true} {
			var sent map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					_ = json.NewEncoder(w).Encode(config.VersionedDocument{Document: cliContextualWorkspaceDocument(), Version: 3})
				case http.MethodPut:
					var request struct {
						Document map[string]any `json:"document"`
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Fatal(err)
					}
					sent, _ = request.Document["execution"].(map[string]any)
					_ = json.NewEncoder(w).Encode(config.UpdateReceipt{VersionedDocument: config.VersionedDocument{Version: 4}, EventID: 5})
				}
			}))
			isolateConveyorEnv(t)
			t.Setenv("CONVEYOR_ADDR", srv.URL)
			t.Setenv("CONVEYOR_API_TOKEN", "secret-token")
			previousWorkspace := workspaceFlag
			workspaceFlag = "demo"
			body := "workspace: demo\nmax_bounces: 2\nexecution:\n  " + planKey + "\n  merge_approval: " + map[bool]string{false: "false", true: "true"}[merge] + "\n"
			command := configCmd()
			command.SetArgs([]string{"import", "-"})
			command.SetIn(strings.NewReader(body))
			command.SetOut(&bytes.Buffer{})
			err := command.Execute()
			workspaceFlag = previousWorkspace
			srv.Close()
			if err != nil {
				t.Fatalf("%s merge %t: %v", planKey, merge, err)
			}
			key, value, _ := strings.Cut(planKey, ": ")
			if sent["merge_approval"] != merge || sent[key] == nil || strings.Trim(strings.ToLower(jsonText(sent[key])), `"`) != value {
				t.Fatalf("%s merge %t: sent execution %+v", planKey, merge, sent)
			}
		}
	}
}

func jsonText(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// TestConfigExportImportKeepsEachModeApprovals proves config export writes the
// mixed plan and merge choices of Ask, Auto and Product-only, an absent key
// stays absent, and importing the export sends the same six choices back.
func TestConfigExportImportKeepsEachModeApprovals(t *testing.T) {
	for _, execution := range []config.ExecutionPolicy{
		{DefaultPlanState: "needed", MergeApproval: true},
		{DefaultPlanState: "not_required", MergeApproval: false, AutoPlanApproval: true},
		{DefaultPlanState: "needed", MergeApproval: false, AutoMergeApproval: true, ProductOnlyPlanApproval: true},
		{DefaultPlanState: "not_required", MergeApproval: true, AutoPlanApproval: true, AutoMergeApproval: true, ProductOnlyMergeApproval: true},
	} {
		document := cliContextualWorkspaceDocument()
		document.Execution = execution
		var sent map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(config.VersionedDocument{Document: document, Version: 3})
			case http.MethodPut:
				var request struct {
					Document map[string]any `json:"document"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				sent, _ = request.Document["execution"].(map[string]any)
				_ = json.NewEncoder(w).Encode(config.UpdateReceipt{VersionedDocument: config.VersionedDocument{Version: 4}, EventID: 5})
			}
		}))
		isolateConveyorEnv(t)
		t.Setenv("CONVEYOR_ADDR", srv.URL)
		t.Setenv("CONVEYOR_API_TOKEN", "secret-token")
		previousWorkspace := workspaceFlag
		workspaceFlag = "demo"
		var exported bytes.Buffer
		export := configCmd()
		export.SetArgs([]string{"export"})
		export.SetOut(&exported)
		exportErr := export.Execute()
		importCommand := configCmd()
		importCommand.SetArgs([]string{"import", "-"})
		importCommand.SetIn(strings.NewReader(exported.String()))
		importCommand.SetOut(&bytes.Buffer{})
		importErr := importCommand.Execute()
		workspaceFlag = previousWorkspace
		srv.Close()
		if exportErr != nil || importErr != nil {
			t.Fatalf("%+v: export %v, import %v", execution, exportErr, importErr)
		}
		for key, on := range map[string]bool{
			"auto_plan_approval": execution.AutoPlanApproval, "auto_merge_approval": execution.AutoMergeApproval,
			"product_only_plan_approval": execution.ProductOnlyPlanApproval, "product_only_merge_approval": execution.ProductOnlyMergeApproval,
		} {
			if strings.Contains(exported.String(), key+": true") != on {
				t.Errorf("%+v: export states %s wrongly:\n%s", execution, key, exported.String())
			}
			if value, present := sent[key]; present != on || (on && value != true) {
				t.Errorf("%+v: import sent %s as %v", execution, key, value)
			}
		}
		if sent["default_plan_state"] != execution.DefaultPlanState || sent["merge_approval"] != execution.MergeApproval {
			t.Errorf("%+v: import sent Ask's choices %v and %v", execution, sent["default_plan_state"], sent["merge_approval"])
		}
	}
}
