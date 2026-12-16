package api

type TimeRange string

const (
	Range24h    TimeRange = "24h"
	Range7d     TimeRange = "7d"
	Range30d    TimeRange = "30d"
	Range90d    TimeRange = "90d"
	Range180d   TimeRange = "180d"
	Range365d   TimeRange = "365d"
	RangeMTD    TimeRange = "mtd"
	RangeQTD    TimeRange = "qtd"
	RangeYTD    TimeRange = "ytd"
	RangeCustom TimeRange = "custom"
)
const (
	GranularityTotal  = "total"
	GranularityMinute = "minute"
	GranularityHour   = "hour"
	GranularityDay    = "day"
	GranularityWeek   = "week"
	GranularityMonth  = "month"
)

// AllowedGranularities is the closed set of granularity values the usage
// query accepts. The value is interpolated into the store's SQL
// (date_trunc), so anything not in this set is a rejection, not a query.
var AllowedGranularities = map[string]bool{
	GranularityTotal:  true,
	GranularityMinute: true,
	GranularityHour:   true,
	GranularityDay:    true,
	GranularityWeek:   true,
	GranularityMonth:  true,
}

type UsageQuery struct {
	Range       TimeRange
	From        string
	To          string
	GroupBy     []string
	Granularity string
	User        string
	Group       string
	Org         string
	Model       string
	Provider    string
	Budget      string
	OrderBy     string
	Direction   string
	Percentiles string
	// Attributes filters on the event's attribute map: key -> accepted
	// values. Repeats of the same key are a disjunction (IN) — an event
	// carries one value per attribute key, so a conjunction could never
	// match anything. Different keys conjoin.
	Attributes map[string][]string
	Limit      int
	Offset     int
}

type UsageResult struct {
	Range       UsageRange `json:"range"`
	Granularity string     `json:"granularity"`
	GroupBy     []string   `json:"group_by"`
	// Total is the number of groups the query produced, before the
	// limit truncated the rows. len(data) < total means the response is
	// a truncated view — page (offset) or raise limit to see the rest.
	// Zero with empty data means the query matched nothing.
	Total int64         `json:"total"`
	Data  []UsageBucket `json:"data"`
}

type UsageRange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type UsageBucket struct {
	Bucket     string            `json:"bucket,omitempty"`
	Dimensions map[string]string `json:"dimensions"`
	Requests   int64             `json:"requests"`
	Usage      map[string]int64  `json:"usage"`
	BUCost     int64             `json:"bu_cost"`
	// BUCostBreakdown is the bucket's spend decomposed per cost dimension
	// ({"input_tokens": 3000, "output_tokens": 2400}) — the per-dimension
	// partials frozen at each event's charge time, summed over the bucket.
	// The composition of bu_cost: exact across rate changes, unlike a
	// client-side rate × usage recomputation. Absent when nothing in the
	// bucket was charged.
	BUCostBreakdown map[string]int64 `json:"bu_cost_breakdown,omitempty"`
	// Percentiles of the per-request bu_cost distribution within this
	// bucket/group ({"p50": 20, "p95": 120}), present only when the query
	// asked for them. Computed from the same per-request values the
	// bucket's totals aggregate — with group_by=budget, the per-request
	// charge to that budget. Small buckets make noisy percentiles: a p95
	// over a handful of requests is an order statistic in a percentile
	// costume, not a distribution.
	Percentiles map[string]float64 `json:"percentiles,omitempty"`
}

// PercentileQuantiles is the closed set of percentile spellings the usage
// query accepts, mapped to their quantiles. The names are embedded in the
// store's SQL (as quoted identifiers), so anything not in this map is a
// rejection, not a query.
var PercentileQuantiles = map[string]float64{
	"p50": 0.5,
	"p90": 0.9,
	"p95": 0.95,
	"p99": 0.99,
}
