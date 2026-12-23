package core

// UsageTotal is the token and cost total of one usage source. Every count is
// on the wire, a zero included. CostUSD is set only when the cost of every job
// of the source is known, so a partial cost never reads as the whole cost.
type UsageTotal struct {
	TokensIn         int64    `json:"tokens_in"`
	TokensOut        int64    `json:"tokens_out"`
	CacheReadTokens  int64    `json:"cache_read_tokens"`
	CacheWriteTokens int64    `json:"cache_write_tokens"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
}

// TaskJobUsage keeps the counts of a model provider apart from the counts that
// agents report about themselves. A source with no usage is absent.
type TaskJobUsage struct {
	Provider     *UsageTotal `json:"provider,omitempty"`
	SelfReported *UsageTotal `json:"self_reported,omitempty"`
}

// JobUsageNeedsOrder reports whether only the job's work order can name the
// source of the job's figures. An external runner alone is no proof: retired
// workers stored fallback counts on external jobs. A job without a figure has
// nothing to attribute, so its order is not worth a read.
func JobUsageNeedsOrder(job Job) bool {
	return job.Runner == "external" &&
		(job.TokensIn != 0 || job.TokensOut != 0 || job.CacheReadTokens != 0 || job.CacheWriteTokens != 0 || job.CostUSD != nil)
}

// SumTaskJobUsage totals the figures of a task's jobs by source. An order only
// names a source: the figures always come from the job, because a report can
// arrive between the two reads. The figures of a job with no known source stay
// out of both totals. An external job without a figure still counts as a job of
// unknown cost, because a missing cost is better than one that is too low.
func SumTaskJobUsage(jobs []Job, orders []WorkOrder) TaskJobUsage {
	type jobKey struct{ taskID, jobID string }
	selfReported := make(map[jobKey]bool, len(orders))
	for _, order := range orders {
		if order.ID == order.JobID {
			selfReported[jobKey{order.TaskID, order.JobID}] = order.SelfReported
		}
	}
	var provider, reported usageSum
	for _, job := range jobs {
		switch job.Runner {
		case "in-process":
			provider.add(job)
		case "external":
			if !JobUsageNeedsOrder(job) || selfReported[jobKey{job.TaskID, job.ID}] {
				reported.add(job)
			}
		}
	}
	return TaskJobUsage{Provider: provider.total(), SelfReported: reported.total()}
}

type usageSum struct {
	counts      UsageTotal
	cost        float64
	costKnown   bool
	costMissing bool
}

func (s *usageSum) add(job Job) {
	s.counts.TokensIn += job.TokensIn
	s.counts.TokensOut += job.TokensOut
	s.counts.CacheReadTokens += job.CacheReadTokens
	s.counts.CacheWriteTokens += job.CacheWriteTokens
	if job.CostUSD == nil {
		s.costMissing = true
		return
	}
	s.costKnown = true
	s.cost += *job.CostUSD
}

// total returns nil when the source has neither a nonzero count nor a known
// cost, so a task that used nothing shows no source at all.
func (s usageSum) total() *UsageTotal {
	if s.counts == (UsageTotal{}) && !s.costKnown {
		return nil
	}
	if !s.costMissing {
		s.counts.CostUSD = &s.cost
	}
	return &s.counts
}
