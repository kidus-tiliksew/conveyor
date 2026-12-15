package httpapi

import (
	"fmt"
	"math"
	"net/url"
	"strconv"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func workOrderFilters(stage, state string) (core.Stage, error) {
	if stage != "" && !core.ValidWorkOrderStage(core.Stage(stage)) {
		return "", fmt.Errorf("invalid stage")
	}
	if state != "" && state != "queued" && state != "claimed" && state != "timed_out" && state != "claimable" {
		return "", fmt.Errorf("invalid state")
	}
	return core.Stage(stage), nil
}

func restWorkOrderQuery(raw string) (store.LiveWorkOrderQuery, bool, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return store.LiveWorkOrderQuery{}, false, err
	}
	for key, v := range values {
		if key != "workspace_id" && key != "stage" && key != "state" && key != "limit" && key != "offset" {
			return store.LiveWorkOrderQuery{}, false, fmt.Errorf("unknown query parameter %q", key)
		}
		if len(v) != 1 {
			return store.LiveWorkOrderQuery{}, false, fmt.Errorf("%s must be supplied once", key)
		}
		if (key == "stage" || key == "state") && v[0] == "" {
			return store.LiveWorkOrderQuery{}, false, fmt.Errorf("%s must not be empty", key)
		}
	}
	stage, err := workOrderFilters(values.Get("stage"), values.Get("state"))
	if err != nil {
		return store.LiveWorkOrderQuery{}, false, err
	}
	paged := values.Has("stage") || values.Has("state") || values.Has("limit") || values.Has("offset")
	defaults := 0
	if paged {
		defaults = 50
	}
	page, err := parseListPage(values, defaults)
	return store.LiveWorkOrderQuery{Stage: stage, State: values.Get("state"), Limit: page.Limit, Offset: page.Offset}, paged, err
}

func mcpWorkOrderQuery(args map[string]any) (store.LiveWorkOrderQuery, bool, error) {
	q := store.LiveWorkOrderQuery{Limit: 25}
	paged := false
	for key, value := range args {
		switch key {
		case "workspace_id", "stage", "state":
			text, ok := value.(string)
			if !ok || (key != "workspace_id" && text == "") {
				return q, false, fmt.Errorf("%s must be a nonempty string", key)
			}
			if key == "stage" {
				q.Stage = core.Stage(text)
				paged = true
			}
			if key == "state" {
				q.State = text
				paged = true
			}
		case "limit", "offset":
			number, ok := value.(float64)
			if integer, isInt := value.(int); isInt {
				number, ok = float64(integer), true
			}
			if !ok || math.Trunc(number) != number || number < 0 || number > store.MaxTaskOperationsOffset {
				return q, false, fmt.Errorf("%s must be an integer in range", key)
			}
			if key == "limit" {
				if number < 1 || number > 100 {
					return q, false, fmt.Errorf("limit must be between 1 and 100")
				}
				q.Limit = int(number)
			} else {
				q.Offset = int(number)
			}
			paged = true
		default:
			return q, false, fmt.Errorf("unknown argument %q", key)
		}
	}
	_, err := workOrderFilters(string(q.Stage), q.State)
	return q, paged, err
}

func boundWorkOrderMCPPage(id []byte, page workorder.ListPage) (workorder.ListPage, error) {
	for {
		page.NextOffset = nil
		if len(page.Items) > 0 && int64(page.Offset)+int64(len(page.Items)) < int64(page.Total) {
			next := int64(page.Offset) + int64(len(page.Items))
			if next > store.MaxTaskOperationsOffset {
				return page, workorder.ErrPageContinuation
			}
			n := int(next)
			page.NextOffset = &n
		}
		if mcpToolCallBodyBytes(id, page) <= mcpResponseBound {
			return page, nil
		}
		if len(page.Items) <= 1 {
			return page, fmt.Errorf("work-order page exceeds output budget of %s bytes", strconv.Itoa(mcpResponseBound))
		}
		page.Items = page.Items[:len(page.Items)-1]
	}
}
