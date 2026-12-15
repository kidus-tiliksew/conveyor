package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type onceFlag struct {
	pflag.Value
	seen bool
}

func (v *onceFlag) IsBoolFlag() bool {
	flag, ok := v.Value.(interface{ IsBoolFlag() bool })
	return ok && flag.IsBoolFlag()
}
func (v *onceFlag) Set(s string) error {
	if v.seen {
		return fmt.Errorf("flag must be supplied once")
	}
	v.seen = true
	return v.Value.Set(s)
}

func orderListCmd() *cobra.Command {
	var stage, state string
	var limit, offset int
	var asJSON bool
	cmd := &cobra.Command{Use: "list", Short: "List live work orders", Args: cobra.NoArgs,
		Long:    "List live work orders in pages. Repeat the same filters and limit with the next offset. Each page reads current data, so restart at zero and deduplicate by order ID on each poll.",
		Example: "  conveyor order list --stage verify --state claimable --json"}
	cmd.Flags().StringVar(&stage, "stage", "", "filter by stage")
	cmd.Flags().StringVar(&state, "state", "", "filter by state or claimable")
	cmd.Flags().IntVar(&limit, "limit", 50, "page size (1 to 200)")
	cmd.Flags().IntVar(&offset, "offset", 0, "page offset (requires --limit)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the page as JSON")
	for _, name := range []string{"stage", "state", "limit", "offset", "json"} {
		f := cmd.Flags().Lookup(name)
		f.Value = &onceFlag{Value: f.Value}
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		flags := cmd.Flags()
		if flags.Changed("stage") && (stage == "" || !core.ValidWorkOrderStage(core.Stage(stage))) {
			return fmt.Errorf("invalid --stage")
		}
		if flags.Changed("state") && state != "queued" && state != "claimed" && state != "timed_out" && state != "claimable" {
			return fmt.Errorf("invalid --state")
		}
		if limit < 1 || limit > store.MaxTaskOperationsLimit {
			return fmt.Errorf("--limit must be between 1 and %d", store.MaxTaskOperationsLimit)
		}
		if offset < 0 || offset > store.MaxTaskOperationsOffset {
			return fmt.Errorf("--offset is out of range")
		}
		if flags.Changed("offset") && !flags.Changed("limit") {
			return fmt.Errorf("--offset requires --limit")
		}
		query := url.Values{"limit": {strconv.Itoa(limit)}}
		if flags.Changed("offset") {
			query.Set("offset", strconv.Itoa(offset))
		}
		if flags.Changed("stage") {
			query.Set("stage", stage)
		}
		if flags.Changed("state") {
			query.Set("state", state)
		}
		return runOrderList(newClient(), cmd.OutOrStdout(), query, asJSON)
	}
	return cmd
}

func runOrderList(c *client, w io.Writer, query url.Values, asJSON bool) error {
	body, _, err := c.getRawWithHeader("/v1/work-orders?" + query.Encode())
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return fmt.Errorf("server did not return a work-order page")
	}
	for _, key := range []string{"items", "total", "limit", "offset"} {
		if value, ok := fields[key]; !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return fmt.Errorf("work-order page missing %s", key)
		}
	}
	var page workorder.ListPage
	if err := json.Unmarshal(body, &page); err != nil || page.Items == nil || page.Limit < 1 || page.Limit > store.MaxTaskOperationsLimit || page.Offset < 0 || page.Offset > store.MaxTaskOperationsOffset || page.Total < 0 || len(page.Items) > page.Limit || page.NextOffset != nil && (*page.NextOffset <= page.Offset || *page.NextOffset > store.MaxTaskOperationsOffset) {
		return fmt.Errorf("invalid work-order page")
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(fields["items"], &rows); err != nil {
		return fmt.Errorf("invalid work-order page items")
	}
	for i, row := range rows {
		for _, key := range []string{"id", "task_id", "stage", "state", "claimable"} {
			if value, ok := row[key]; !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return fmt.Errorf("work-order page item missing %s", key)
			}
		}
		item := page.Items[i]
		if item.ID == "" || item.TaskID == "" || !core.ValidWorkOrderStage(item.Stage) || (item.State != core.WorkOrderQueued && item.State != core.WorkOrderClaimed && item.State != core.WorkOrderTimedOut) {
			return fmt.Errorf("invalid work-order page item")
		}
	}
	if raw, ok := fields["next_offset"]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return fmt.Errorf("invalid work-order continuation")
	}
	end := int64(page.Offset) + int64(len(page.Items))
	if len(page.Items) > 0 && end > int64(page.Total) || page.NextOffset != nil && (len(page.Items) == 0 || int64(*page.NextOffset) != end || end >= int64(page.Total)) || page.NextOffset == nil && len(page.Items) > 0 && end < int64(page.Total) {
		return fmt.Errorf("invalid work-order continuation")
	}
	if asJSON {
		_, err = fmt.Fprintf(w, "%s\n", bytes.TrimSpace(body))
		return err
	}
	for _, item := range page.Items {
		if _, err = fmt.Fprintf(w, "%s  %s  %s  %s  claimable=%t\n", item.ID, item.TaskID, item.Stage, item.State, item.Claimable); err != nil {
			return err
		}
	}
	if _, err = fmt.Fprintf(w, "%d shown, %d total (offset %d)\n", len(page.Items), page.Total, page.Offset); err != nil {
		return err
	}
	if page.NextOffset != nil {
		filters := ""
		for _, name := range []string{"stage", "state"} {
			if value := query.Get(name); value != "" {
				filters += " --" + name + " " + value
			}
		}
		_, err = fmt.Fprintf(w, "Next page:%s --limit %d --offset %d\n", filters, page.Limit, *page.NextOffset)
	}
	return err
}
