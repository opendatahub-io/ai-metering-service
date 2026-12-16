package handler

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
	"github.com/opendatahub-io/ai-metering-service/internal/utils"
)

type UsageHandler struct {
	store store.Store
}

func NewUsageHandler(s store.Store) *UsageHandler {
	return &UsageHandler{store: s}
}

func (h *UsageHandler) Query(c *gin.Context) {
	query, qerr := buildUsageQuery(c)
	if qerr != nil {
		c.JSON(http.StatusBadRequest, qerr)
		return
	}
	if err := validateGranularity(query.Granularity); err != nil {
		c.JSON(http.StatusBadRequest, err)
		return
	}
	if err := validateGroupBy(query.GroupBy); err != nil {
		c.JSON(http.StatusBadRequest, err)
		return
	}
	if err := validateOrderBy(query.OrderBy, query.Direction); err != nil {
		c.JSON(http.StatusBadRequest, err)
		return
	}
	if err := validatePercentiles(query.Percentiles); err != nil {
		c.JSON(http.StatusBadRequest, err)
		return
	}
	result, err := h.store.QueryUsage(c.Request.Context(), getTenantID(c), query)
	if err != nil {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrCannotQueryUsage, err.Error()))
		return
	}
	c.JSON(http.StatusOK, result)
}

func (h *UsageHandler) QueryMe(c *gin.Context) {
	user := c.GetString("user")
	if user == "" {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrBadRequest,
			"missing forwarded identity: /my endpoints require the user identity header (config userHeader)"))
		return
	}

	query, qerr := buildUsageQuery(c)
	if qerr != nil {
		c.JSON(http.StatusBadRequest, qerr)
		return
	}
	// The scope is forced: without a user the query would silently widen
	// to the whole tenant — the one failure a self-scoped endpoint must
	// never have.
	query.User = user
	query.Group = ""
	query.Org = ""

	for _, dim := range query.GroupBy {
		if dim == "user" || dim == "group" || dim == "org" {
			c.JSON(http.StatusBadRequest, api.NewError(api.ErrInvalidGroupBy, "identity dimensions not allowed in /my/usage group_by"))
			return
		}
	}
	if err := validateGranularity(query.Granularity); err != nil {
		c.JSON(http.StatusBadRequest, err)
		return
	}
	if err := validateGroupBy(query.GroupBy); err != nil {
		c.JSON(http.StatusBadRequest, err)
		return
	}
	if err := validateOrderBy(query.OrderBy, query.Direction); err != nil {
		c.JSON(http.StatusBadRequest, err)
		return
	}
	if err := validatePercentiles(query.Percentiles); err != nil {
		c.JSON(http.StatusBadRequest, err)
		return
	}

	result, err := h.store.QueryUsage(c.Request.Context(), getTenantID(c), query)
	if err != nil {
		c.JSON(http.StatusBadRequest, api.NewError(api.ErrCannotQueryUsage, err.Error()))
		return
	}
	c.JSON(http.StatusOK, result)
}

func (h *UsageHandler) DeleteAll(c *gin.Context) {
	deleted, err := h.store.DeleteAllUsage(c.Request.Context(), getTenantID(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.NewError(api.ErrCannotDeleteUsage, err.Error()))
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": deleted})
}

// groupByDimPattern bounds group_by dimensions to word characters, dashes
// and underscores: the dimension is embedded in the store's SQL (both as a
// string literal and as a quoted identifier), so anything else is a
// rejection, not a query. Attribute dimensions carry the attrDimPrefix and
// their name is held to the same pattern.
var groupByDimPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// attrDimPrefix namespaces an event-attribute dimension in group_by:
// group_by=attr:subscription groups by the event's
// attributes.subscription, where a bare "subscription" keeps meaning
// resource.subscription. The two maps are different domains — the prefix
// keeps a name present in both unambiguous.
const attrDimPrefix = "attr:"

// validateGroupBy rejects dimensions that cannot be safely embedded in the
// store's SQL. Returns nil when every dimension is well-formed.
func validateGroupBy(groupBy []string) *api.Error {
	for _, dim := range groupBy {
		name := strings.TrimPrefix(dim, attrDimPrefix)
		if !groupByDimPattern.MatchString(name) {
			return api.NewError(api.ErrInvalidGroupBy,
				fmt.Sprintf("invalid group_by dimension %q: dimensions must be word characters, dashes or underscores, optionally prefixed with %q for event attributes", dim, attrDimPrefix))
		}
	}
	return nil
}

// parseAttributeFilters reads the repeatable attribute query parameter —
// attribute=subscription==gold — into key -> values. Each entry splits on
// the FIRST == only (values may contain equals signs); the key must match
// groupByDimPattern because the store embeds it in SQL, while the value is
// always a bind parameter. Repeats of the same key collect into one list
// and become a disjunction; different keys conjoin.
func parseAttributeFilters(entries []string) (map[string][]string, *api.Error) {
	if len(entries) == 0 {
		return nil, nil
	}
	attributes := make(map[string][]string, len(entries))
	for _, entry := range entries {
		key, value, ok := strings.Cut(entry, "==")
		if !ok || !groupByDimPattern.MatchString(key) {
			return nil, api.NewError(api.ErrBadRequest,
				fmt.Sprintf("invalid attribute filter %q: expected <name>==<value> with a word-character name", entry))
		}
		attributes[key] = append(attributes[key], value)
	}
	return attributes, nil
}

// validatePercentiles rejects any percentile spelling outside the closed
// set — the names are embedded in the store's SQL as quoted identifiers.
func validatePercentiles(spec string) *api.Error {
	if spec == "" {
		return nil
	}
	for _, name := range strings.Split(spec, ",") {
		if _, ok := api.PercentileQuantiles[name]; !ok {
			return api.NewError(api.ErrBadRequest,
				fmt.Sprintf("invalid percentile %q: must be one of p50, p90, p95, p99", name))
		}
	}
	return nil
}

// orderMetrics are the aggregate metrics order_by accepts — an allowlist,
// because the value is embedded in the store's SQL.
var orderMetrics = map[string]bool{"bu_cost": true, "requests": true}

// validateOrderBy rejects any order_by/direction pair that is not exactly
// one of the supported spellings. Direction defaults to descending: the
// top-N leaderboard is the point of ordering by a metric.
func validateOrderBy(orderBy, direction string) *api.Error {
	if orderBy == "" {
		if direction != "" {
			return api.NewError(api.ErrBadRequest, "direction requires order_by")
		}
		return nil
	}
	if !orderMetrics[orderBy] {
		return api.NewError(api.ErrBadRequest,
			fmt.Sprintf("invalid order_by %q: must be one of bu_cost, requests", orderBy))
	}
	switch direction {
	case "", "asc", "desc":
		return nil
	default:
		return api.NewError(api.ErrBadRequest,
			fmt.Sprintf("invalid direction %q: must be asc or desc", direction))
	}
}

func validateGranularity(granularity string) *api.Error {
	if granularity == "" {
		return nil
	}
	if !api.AllowedGranularities[granularity] {
		return api.NewError(api.ErrInvalidGranularity,
			fmt.Sprintf("invalid granularity %q: must be one of total, minute, hour, day, week, month", granularity))
	}
	return nil
}

func buildUsageQuery(c *gin.Context) (*api.UsageQuery, *api.Error) {
	pg := utils.ParsePagination(c)

	var groupBy []string
	if g := c.Query("group_by"); g != "" {
		groupBy = strings.Split(g, ",")
	}

	attributes, err := parseAttributeFilters(c.QueryArray("attribute"))
	if err != nil {
		return nil, err
	}

	return &api.UsageQuery{
		Range:       api.TimeRange(c.Query("range")),
		From:        c.Query("from"),
		To:          c.Query("to"),
		GroupBy:     groupBy,
		Granularity: c.Query("granularity"),
		User:        c.Query("user"),
		Group:       c.Query("group"),
		Org:         c.Query("org"),
		Model:       c.Query("model"),
		Provider:    c.Query("provider"),
		Budget:      c.Query("budget"),
		Attributes:  attributes,
		OrderBy:     c.Query("order_by"),
		Direction:   c.Query("direction"),
		Percentiles: c.Query("percentiles"),
		Limit:       pg.Limit,
		Offset:      pg.Offset,
	}, nil
}
