package core

import (
	"encoding/json"
	"math/big"
)

// UsageTotal is the token and cost total of one usage source. Every count is
// on the wire, a zero included. CostUSD is set only when the cost of every job
// of the source is known, so a partial cost never reads as the whole cost.
// Each total is a JSON number in text form, because the sum of values that
// each fit an int64 or a float64 can fit neither.
type UsageTotal struct {
	TokensIn         json.Number `json:"tokens_in"`
	TokensOut        json.Number `json:"tokens_out"`
	CacheReadTokens  json.Number `json:"cache_read_tokens"`
	CacheWriteTokens json.Number `json:"cache_write_tokens"`
	CostUSD          json.Number `json:"cost_usd,omitempty"`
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
	tokensIn, tokensOut, cacheRead, cacheWrite big.Int
	// cost is the plain sum. exactCost holds the same sum without a range
	// limit, for the case where the plain sum is not finite.
	cost        float64
	exactCost   big.Rat
	costKnown   bool
	costMissing bool
}

func (s *usageSum) add(job Job) {
	s.tokensIn.Add(&s.tokensIn, big.NewInt(job.TokensIn))
	s.tokensOut.Add(&s.tokensOut, big.NewInt(job.TokensOut))
	s.cacheRead.Add(&s.cacheRead, big.NewInt(job.CacheReadTokens))
	s.cacheWrite.Add(&s.cacheWrite, big.NewInt(job.CacheWriteTokens))
	// SetFloat64 refuses a value that is not finite, which is no known cost.
	exact := new(big.Rat)
	if job.CostUSD == nil || exact.SetFloat64(*job.CostUSD) == nil {
		s.costMissing = true
		return
	}
	s.costKnown = true
	s.cost += *job.CostUSD
	s.exactCost.Add(&s.exactCost, exact)
}

// total returns nil when the source has neither a nonzero count nor a known
// cost, so a task that used nothing shows no source at all.
func (s *usageSum) total() *UsageTotal {
	if s.tokensIn.Sign() == 0 && s.tokensOut.Sign() == 0 && s.cacheRead.Sign() == 0 && s.cacheWrite.Sign() == 0 && !s.costKnown {
		return nil
	}
	total := &UsageTotal{
		TokensIn:         json.Number(s.tokensIn.String()),
		TokensOut:        json.Number(s.tokensOut.String()),
		CacheReadTokens:  json.Number(s.cacheRead.String()),
		CacheWriteTokens: json.Number(s.cacheWrite.String()),
	}
	if !s.costMissing {
		total.CostUSD = s.costNumber()
	}
	return total
}

// costNumber writes a finite sum as encoding/json writes any float64. Only a
// sum past the largest float64 makes that fail, and then the exact sum is
// written with the precision of a float64 but without its range limit.
func (s *usageSum) costNumber() json.Number {
	if text, err := json.Marshal(s.cost); err == nil {
		return json.Number(text)
	}
	return json.Number(new(big.Float).SetPrec(53).SetRat(&s.exactCost).Text('e', -1))
}
