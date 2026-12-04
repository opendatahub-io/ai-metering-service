package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestEvents_Ingest100(t *testing.T) {
	cleanup()

	// Create a rate covering all models
	rate := map[string]any{
		"name": "e2e-events-rate",
		"items": []map[string]any{
			{
				"resource": map[string]string{},
				"costs":    map[string]int64{"input_tokens": 3, "output_tokens": 15, "cache_read_tokens": 1, "cache_write_tokens": 4, "reasoning_tokens": 15},
			},
		},
	}
	resp := doRequest(t, "POST", "/api/v1/rates", rate)
	requireStatus(t, resp, http.StatusCreated)
	var rateCreated map[string]any
	json.Unmarshal(readBody(t, resp), &rateCreated)
	rateID := rateCreated["metadata"].(map[string]any)["id"].(string)
	t.Logf("created rate id=%s", rateID)

	// Create a budget
	budget := map[string]any{
		"name":            "e2e-events-budget",
		"limit":           10000000,
		"period_start":    "2026-11-01T00:00:00Z",
		"period_duration": "P1M",
		"renewal_type":    "drain",
	}
	resp = doRequest(t, "POST", "/api/v1/budgets", budget)
	requireStatus(t, resp, http.StatusCreated)
	var budgetCreated map[string]any
	json.Unmarshal(readBody(t, resp), &budgetCreated)
	budgetID := budgetCreated["metadata"].(map[string]any)["id"].(string)
	t.Logf("created budget id=%s", budgetID)

	// Create a tenant-level policy so all events match
	policy := map[string]any{
		"budget_ref":     budgetID,
		"rate_ref":       rateID,
		"deduct_overage": false,
		"subjects": []map[string]string{
			{"kind": "tenant", "name": tenant},
		},
	}
	resp = doRequest(t, "POST", "/api/v1/budget_policies", policy)
	requireStatus(t, resp, http.StatusCreated)
	var policyCreated map[string]any
	json.Unmarshal(readBody(t, resp), &policyCreated)
	policyID := policyCreated["metadata"].(map[string]any)["id"].(string)
	t.Logf("created budget policy id=%s", policyID)

	// Ingest 100 events distributed across the past 14 days
	users := []string{"alice", "bob", "charlie", "diana", "eve"}
	groups := [][]string{
		{"engineering", "ml-team"},
		{"engineering"},
		{"data-science"},
		{"data-science", "ml-team"},
		{"platform"},
	}
	orgs := []string{"research", "research", "product", "product", "infra"}
	models := []struct {
		model    string
		provider string
	}{
		{"claude-sonnet-5-5", "anthropic"},
		{"granite-3.3-8b", "ibm"},
		{"llama-3.1-70b", "meta"},
	}

	now := time.Now().UTC()
	base := now.AddDate(0, 0, -2)
	eventCount := 100
	days := 14

	for i := 0; i < eventCount; i++ {
		user := users[i%len(users)]
		model := models[i%len(models)]
		userIdx := i % len(users)

		// Spread events across 14 days ending 2 days ago, so even with
		// hour overflow no event lands in the future.
		daysAgo := days - 1 - (i % days)
		hourOffset := (i / days) * 3
		eventTime := time.Date(base.Year(), base.Month(), base.Day()-daysAgo, 8+hourOffset, i%60, 0, 0, time.UTC)

		event := map[string]any{
			"specversion":     "1.0",
			"id":              fmt.Sprintf("evt-e2e-%04d", i),
			"source":          "praxis/praxis-pod-e2e-0",
			"type":            "io.opendatahub.aigateway.usage.v1",
			"time":            eventTime.Format(time.RFC3339),
			"datacontenttype": "application/json",
			"data": map[string]any{
				"request_id": fmt.Sprintf("req-e2e-%04d", i),
				"identity": map[string]any{
					"user":         user,
					"groups":       groups[userIdx],
					"organization": orgs[userIdx],
					"tenant":       tenant,
				},
				"resource": map[string]string{
					"model":    model.model,
					"provider": model.provider,
				},
				"usage": map[string]int64{
					"input_tokens":       int64(200 + i*10),
					"output_tokens":      int64(50 + i*5),
					"cache_read_tokens":  int64(10 + i*2),
					"cache_write_tokens": int64(2 + i),
					"reasoning_tokens":   int64(5 + i*3),
				},
			},
		}

		resp := doRequest(t, "POST", "/api/v1/events", event)
		requireStatus(t, resp, http.StatusNoContent)
		resp.Body.Close()
	}

	t.Logf("ingested %d CloudEvents across %d days for %d users and %d models",
		eventCount, days, len(users), len(models))

	// Precompute expected totals from the event generation logic above.
	// Rate costs: input_tokens=3, output_tokens=15, cache_read_tokens=1,
	//             cache_write_tokens=4, reasoning_tokens=15
	var expectedRequests int64
	var expectedInputTokens, expectedOutputTokens int64
	var expectedCacheRead, expectedCacheWrite, expectedReasoning int64
	var expectedBUCost int64

	sevenDaysAgo := now.AddDate(0, 0, -7)
	var expected7dRequests int64
	var expected7dBUCost int64

	for i := 0; i < eventCount; i++ {
		input := int64(200 + i*10)
		output := int64(50 + i*5)
		cacheRead := int64(10 + i*2)
		cacheWrite := int64(2 + i)
		reasoning := int64(5 + i*3)
		buCost := input*3 + output*15 + cacheRead*1 + cacheWrite*4 + reasoning*15

		daysAgo := days - 1 - (i % days)
		hourOffset := (i / days) * 3
		eventTime := time.Date(base.Year(), base.Month(), base.Day()-daysAgo, 8+hourOffset, i%60, 0, 0, time.UTC)

		expectedRequests++
		expectedInputTokens += input
		expectedOutputTokens += output
		expectedCacheRead += cacheRead
		expectedCacheWrite += cacheWrite
		expectedReasoning += reasoning
		expectedBUCost += buCost

		if !eventTime.Before(sevenDaysAgo) && !eventTime.After(now) {
			expected7dRequests++
			expected7dBUCost += buCost
		}
	}
	t.Logf("expected 30d: %d requests, %d BU; 7d: %d requests, %d BU",
		expectedRequests, expectedBUCost, expected7dRequests, expected7dBUCost)

	// --- Query: total usage over 30d (covers all 14 days) ---
	t.Run("total_30d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) != 1 {
			t.Fatalf("expected 1 total row, got %d", len(data))
		}
		row := data[0].(map[string]any)
		requests := int64(row["requests"].(float64))
		buCost := int64(row["bu_cost"].(float64))
		usage := row["usage"].(map[string]any)

		if requests != expectedRequests {
			t.Errorf("requests: expected %d, got %d", expectedRequests, requests)
		}
		if buCost != expectedBUCost {
			t.Errorf("bu_cost: expected %d, got %d", expectedBUCost, buCost)
		}
		if int64(usage["input_tokens"].(float64)) != expectedInputTokens {
			t.Errorf("input_tokens: expected %d, got %v", expectedInputTokens, usage["input_tokens"])
		}
		if int64(usage["output_tokens"].(float64)) != expectedOutputTokens {
			t.Errorf("output_tokens: expected %d, got %v", expectedOutputTokens, usage["output_tokens"])
		}
		t.Logf("total 30d: %d requests, %d BU cost", requests, buCost)
	})

	// --- Query: total usage over 7d ---
	t.Run("total_7d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=7d", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) != 1 {
			t.Fatalf("expected 1 total row, got %d", len(data))
		}
		row := data[0].(map[string]any)
		requests := int64(row["requests"].(float64))
		buCost := int64(row["bu_cost"].(float64))

		if requests != expected7dRequests {
			t.Errorf("requests: expected %d, got %d", expected7dRequests, requests)
		}
		if buCost != expected7dBUCost {
			t.Errorf("bu_cost: expected %d, got %d", expected7dBUCost, buCost)
		}
		t.Logf("total 7d: %d requests, %d BU cost", requests, buCost)
	})

	// --- Query: daily granularity over 7d ---
	t.Run("daily_7d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=7d&granularity=day", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) == 0 {
			t.Fatal("expected at least 1 daily bucket")
		}

		var totalRequests, totalBUCost int64
		for _, item := range data {
			row := item.(map[string]any)
			totalRequests += int64(row["requests"].(float64))
			totalBUCost += int64(row["bu_cost"].(float64))
		}

		if totalRequests != expected7dRequests {
			t.Errorf("sum of daily requests: expected %d, got %d", expected7dRequests, totalRequests)
		}
		if totalBUCost != expected7dBUCost {
			t.Errorf("sum of daily bu_cost: expected %d, got %d", expected7dBUCost, totalBUCost)
		}
		t.Logf("daily 7d: %d buckets, %d total requests, %d total BU cost", len(data), totalRequests, totalBUCost)
	})

	// --- Query: daily granularity over 30d — sum of daily buckets must equal total ---
	t.Run("daily_30d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&granularity=day", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) == 0 {
			t.Fatal("expected at least 1 daily bucket")
		}

		var totalRequests, totalBUCost int64
		for _, item := range data {
			row := item.(map[string]any)
			totalRequests += int64(row["requests"].(float64))
			totalBUCost += int64(row["bu_cost"].(float64))
		}

		if totalRequests != expectedRequests {
			t.Errorf("sum of daily requests: expected %d, got %d", expectedRequests, totalRequests)
		}
		if totalBUCost != expectedBUCost {
			t.Errorf("sum of daily bu_cost: expected %d, got %d", expectedBUCost, totalBUCost)
		}
		t.Logf("daily 30d: %d buckets, %d total requests, %d total BU cost", len(data), totalRequests, totalBUCost)
	})

	// --- Query: grouped by model — sum across models must equal total ---
	t.Run("by_model_30d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=model", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) != len(models) {
			t.Fatalf("expected %d model groups, got %d", len(models), len(data))
		}

		if got := int64(result["total"].(float64)); got != int64(len(models)) {
			t.Errorf("total groups: expected %d, got %d", len(models), got)
		}

		var totalRequests, totalBUCost int64
		for _, item := range data {
			row := item.(map[string]any)
			dims := row["dimensions"].(map[string]any)
			reqs := int64(row["requests"].(float64))
			cost := int64(row["bu_cost"].(float64))
			totalRequests += reqs
			totalBUCost += cost
			t.Logf("  model=%s: %d requests, %d BU cost", dims["model"], reqs, cost)
		}

		if totalRequests != expectedRequests {
			t.Errorf("sum of model requests: expected %d, got %d", expectedRequests, totalRequests)
		}
		if totalBUCost != expectedBUCost {
			t.Errorf("sum of model bu_cost: expected %d, got %d", expectedBUCost, totalBUCost)
		}
	})

	// --- Query: grouped by user — sum across users must equal total ---
	t.Run("by_user_30d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=user", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) != len(users) {
			t.Fatalf("expected %d user groups, got %d", len(users), len(data))
		}

		var totalRequests int64
		for _, item := range data {
			row := item.(map[string]any)
			dims := row["dimensions"].(map[string]any)
			reqs := int64(row["requests"].(float64))
			totalRequests += reqs
			t.Logf("  user=%s: %d requests", dims["user"], reqs)
		}

		if totalRequests != expectedRequests {
			t.Errorf("sum of user requests: expected %d, got %d", expectedRequests, totalRequests)
		}
	})

	// --- Query: daily + grouped by model — cross-check ---
	t.Run("daily_by_model_30d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&granularity=day&group_by=model", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) == 0 {
			t.Fatal("expected at least 1 row")
		}

		var totalRequests, totalBUCost int64
		for _, item := range data {
			row := item.(map[string]any)
			totalRequests += int64(row["requests"].(float64))
			totalBUCost += int64(row["bu_cost"].(float64))
		}

		if totalRequests != expectedRequests {
			t.Errorf("sum of daily×model requests: expected %d, got %d", expectedRequests, totalRequests)
		}
		if totalBUCost != expectedBUCost {
			t.Errorf("sum of daily×model bu_cost: expected %d, got %d", expectedBUCost, totalBUCost)
		}
		t.Logf("daily×model 30d: %d rows, %d total requests", len(data), totalRequests)
	})

	// --- Query: filter by single user ---
	t.Run("filter_user_alice", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&user=alice", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) != 1 {
			t.Fatalf("expected 1 row for alice, got %d", len(data))
		}
		row := data[0].(map[string]any)
		requests := int64(row["requests"].(float64))

		// alice is users[0], gets events where i%5==0: i=0,5,10,...,95 → 20 events
		expectedAlice := int64(eventCount / len(users))
		if requests != expectedAlice {
			t.Errorf("alice requests: expected %d, got %d", expectedAlice, requests)
		}
		t.Logf("alice: %d requests", requests)
	})

	// --- Query: grouped by budget — the per-charge view. Every event in
	// this fixture charges the one budget, so the single group's requests
	// and bu_cost must equal the event-level totals.
	t.Run("by_budget_30d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=budget", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) != 1 {
			t.Fatalf("expected 1 budget group, got %d", len(data))
		}
		row := data[0].(map[string]any)
		dims := row["dimensions"].(map[string]any)
		if dims["budget"] != budgetID {
			t.Errorf("budget group = %v, want %s", dims["budget"], budgetID)
		}
		requests := int64(row["requests"].(float64))
		cost := int64(row["bu_cost"].(float64))
		if requests != expectedRequests {
			t.Errorf("budget requests: expected %d, got %d", expectedRequests, requests)
		}
		if cost != expectedBUCost {
			t.Errorf("budget bu_cost: expected %d, got %d", expectedBUCost, cost)
		}
		t.Logf("budget %s: %d requests, %d BU cost", budgetID, requests, cost)
	})

	// --- Query: order_by with a time granularity — the bucket leads, so
	// the series stays chronological and the metric ranks the groups
	// within each bucket.
	t.Run("daily_by_model_order_by_cost", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&granularity=day&group_by=model&order_by=bu_cost", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) < 2 {
			t.Fatalf("expected multiple day/model cells, got %d", len(data))
		}
		var lastBucket string
		var lastCost float64
		for i, item := range data {
			row := item.(map[string]any)
			bucket := row["bucket"].(string)
			cost := row["bu_cost"].(float64)
			if i > 0 {
				if bucket < lastBucket {
					t.Fatalf("buckets out of chronological order at row %d: %s after %s", i, bucket, lastBucket)
				}
				if bucket == lastBucket && cost > lastCost {
					t.Fatalf("within bucket %s, bu_cost increased: %v after %v", bucket, cost, lastCost)
				}
			}
			lastBucket, lastCost = bucket, cost
		}
		t.Logf("daily ordered cells: %d, chronology and per-bucket ranking hold", len(data))
	})

	// --- Query: /usage/me scopes to the forwarded identity — alice sees
	// only her own 20 events, and identity dimensions in group_by are
	// rejected. The same events queried unscoped show all 100.
	expectedAlice := int64(eventCount / len(users))
	t.Run("usage_me_scopes_to_caller", func(t *testing.T) {
		resp := doRequestWithHeaders(t, "GET", "/api/v1/my/usage?range=30d", nil,
			map[string]string{"X-MaaS-Username": "alice"})
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) != 1 {
			t.Fatalf("expected 1 flat row, got %d", len(data))
		}
		row := data[0].(map[string]any)
		if got := int64(row["requests"].(float64)); got != expectedAlice {
			t.Errorf("/my/usage requests = %d, want %d (only alice's events)", got, expectedAlice)
		}

		// The scope is forced: an explicit user filter is ignored.
		resp = doRequestWithHeaders(t, "GET", "/api/v1/my/usage?range=30d&user=bob", nil,
			map[string]string{"X-MaaS-Username": "alice"})
		requireStatus(t, resp, http.StatusOK)
		json.Unmarshal(readBody(t, resp), &result)
		if got := int64(result["data"].([]any)[0].(map[string]any)["requests"].(float64)); got != expectedAlice {
			t.Errorf("/my/usage with user filter = %d, want %d (filter must be ignored)", got, expectedAlice)
		}

		// Identity dimensions in group_by are rejected.
		resp = doRequestWithHeaders(t, "GET", "/api/v1/my/usage?range=30d&group_by=user", nil,
			map[string]string{"X-MaaS-Username": "alice"})
		requireStatus(t, resp, http.StatusBadRequest)
		resp.Body.Close()
	})

	// --- Query: percentiles of the per-request cost distribution. Every
	// event's cost is 1443 + 156*i (deterministic fixture), so the flat
	// window's percentiles are exactly computable.
	t.Run("percentiles_total_30d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&percentiles=p50,p95,p99", nil)
		requireStatus(t, resp, http.StatusOK)
		var result struct {
			Data []struct {
				Requests   int64              `json:"requests"`
				Percentile map[string]float64 `json:"percentiles"`
			} `json:"data"`
		}
		json.Unmarshal(readBody(t, resp), &result)

		if len(result.Data) != 1 {
			t.Fatalf("expected 1 flat row, got %d", len(result.Data))
		}
		row := result.Data[0]
		if row.Requests != int64(eventCount) {
			t.Fatalf("flat requests = %d, want %d", row.Requests, eventCount)
		}
		// percentile_cont interpolates between order statistics; assert
		// with tolerance for float8 rounding.
		expected := map[string]float64{"p50": 9165, "p95": 16114.8, "p99": 16732.56}
		for name, want := range expected {
			got, ok := row.Percentile[name]
			if !ok {
				t.Fatalf("percentile %s missing: %v", name, row.Percentile)
			}
			if diff := got - want; diff < -1 || diff > 1 {
				t.Errorf("flat %s = %v, want ~%v", name, got, want)
			}
		}
		// Monotone by construction.
		if !(row.Percentile["p50"] <= row.Percentile["p95"] && row.Percentile["p95"] <= row.Percentile["p99"]) {
			t.Errorf("percentiles not monotone: %v", row.Percentile)
		}
	})

	// --- Query: percentiles per group — each model gets its own
	// distribution, absent percentiles stay absent.
	t.Run("percentiles_by_model_30d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=model&percentiles=p50,p95", nil)
		requireStatus(t, resp, http.StatusOK)
		var result struct {
			Data []struct {
				Dimensions map[string]string  `json:"dimensions"`
				Percentile map[string]float64 `json:"percentiles"`
			} `json:"data"`
		}
		json.Unmarshal(readBody(t, resp), &result)

		if len(result.Data) != len(models) {
			t.Fatalf("expected %d model groups, got %d", len(models), len(result.Data))
		}
		for _, row := range result.Data {
			if row.Percentile["p50"] <= 0 || row.Percentile["p95"] <= row.Percentile["p50"] {
				t.Errorf("model %s: bad percentiles %v", row.Dimensions["model"], row.Percentile)
			}
		}
	})

	// --- Query: percentiles compose with the budget dimension — the
	// per-request charges to the single budget.
	t.Run("percentiles_by_budget_30d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=budget&percentiles=p50,p95", nil)
		requireStatus(t, resp, http.StatusOK)
		var result struct {
			Data []struct {
				Percentile map[string]float64 `json:"percentiles"`
			} `json:"data"`
		}
		json.Unmarshal(readBody(t, resp), &result)
		if len(result.Data) != 1 {
			t.Fatalf("expected 1 budget group, got %d", len(result.Data))
		}
		// Same distribution as the flat window: every event charges only
		// this budget.
		got := result.Data[0].Percentile["p50"]
		if diff := got - 9165; diff < -1 || diff > 1 {
			t.Errorf("budget p50 = %v, want ~9165", got)
		}
	})

	// --- Invalid percentile spellings are rejected (the names are
	// embedded in SQL).
	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&percentiles=p50,bogus", nil)
	requireStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()

	// --- A flat query over an empty window returns zero rows, not SQL's
	// one-row aggregate artifact with NULL sums (which the scanner cannot
	// decode). Empty collections are [] never null: data is an empty
	// array, group_by an empty array, total 0.
	resp = doRequest(t, "GET", "/api/v1/usage?range=custom&from=2026-01-01&to=2026-01-02&percentiles=p50,p95", nil)
	requireStatus(t, resp, http.StatusOK)
	var emptyResult map[string]any
	json.Unmarshal(readBody(t, resp), &emptyResult)
	if data, ok := emptyResult["data"].([]any); !ok || len(data) != 0 {
		t.Errorf("empty flat window: data = %v, want empty array", emptyResult["data"])
	}
	if gb, ok := emptyResult["group_by"].([]any); !ok || len(gb) != 0 {
		t.Errorf("empty flat window: group_by = %v, want empty array", emptyResult["group_by"])
	}
	if got := int64(emptyResult["total"].(float64)); got != 0 {
		t.Errorf("empty flat window: total = %d, want 0", got)
	}
	resp.Body.Close()

	// --- Query: filtered by budget — flat totals for that budget's charges.
	t.Run("filter_budget_30d", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=30d&budget="+budgetID, nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) != 1 {
			t.Fatalf("expected 1 row, got %d", len(data))
		}
		row := data[0].(map[string]any)
		requests := int64(row["requests"].(float64))
		cost := int64(row["bu_cost"].(float64))
		if requests != expectedRequests {
			t.Errorf("budget-filtered requests: expected %d, got %d", expectedRequests, requests)
		}
		if cost != expectedBUCost {
			t.Errorf("budget-filtered bu_cost: expected %d, got %d", expectedBUCost, cost)
		}
	})
}

// Events that resolve no charges — no policy matches the resource — stay
// in the ledger (one row per CloudEvent) and surface in the usage queries:
// the empty-budget group in group_by=budget is the unmetered-traffic view.
// A group_by dimension the events do not carry groups under the empty
// string instead of failing.
func TestUsage_UnmeteredEvents(t *testing.T) {
	cleanup()

	// A rate covering exactly one model: events for any other model match
	// the policy but no rate item, so they meter at nothing.
	rate := map[string]any{
		"name": "e2e-unmetered-rate",
		"items": []map[string]any{
			{
				"resource": map[string]string{"model": "e2e-covered-model"},
				"costs":    map[string]int64{"input_tokens": 2},
			},
		},
	}
	resp := doRequest(t, "POST", "/api/v1/rates", rate)
	requireStatus(t, resp, http.StatusCreated)
	var rateCreated map[string]any
	json.Unmarshal(readBody(t, resp), &rateCreated)
	rateID := rateCreated["metadata"].(map[string]any)["id"].(string)

	budget := map[string]any{
		"name":            "e2e-unmetered-budget",
		"limit":           1000000,
		"period_start":    "2026-11-01T00:00:00Z",
		"period_duration": "P1M",
		"renewal_type":    "drain",
	}
	resp = doRequest(t, "POST", "/api/v1/budgets", budget)
	requireStatus(t, resp, http.StatusCreated)
	var budgetCreated map[string]any
	json.Unmarshal(readBody(t, resp), &budgetCreated)
	budgetID := budgetCreated["metadata"].(map[string]any)["id"].(string)

	policy := map[string]any{
		"budget_ref": budgetID,
		"rate_ref":   rateID,
		"subjects":   []map[string]string{{"kind": "tenant", "name": tenant}},
	}
	resp = doRequest(t, "POST", "/api/v1/budget_policies", policy)
	requireStatus(t, resp, http.StatusCreated)

	ingest := func(id, model string, tokens int64) {
		event := map[string]any{
			"specversion": "1.0",
			"id":          id,
			"source":      "praxis/praxis-pod-e2e-0",
			"type":        "io.opendatahub.aigateway.usage.v1",
			"time":        time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339),
			"data": map[string]any{
				"request_id": id,
				"identity":   map[string]any{"user": "alice", "tenant": tenant},
				"resource":   map[string]string{"model": model},
				"usage":      map[string]int64{"input_tokens": tokens},
			},
		}
		resp := doRequest(t, "POST", "/api/v1/events", event)
		requireStatus(t, resp, http.StatusNoContent)
		resp.Body.Close()
	}
	ingest("evt-unmetered-1", "e2e-covered-model", 50)   // charged: 50 * 2 = 100 BU
	ingest("evt-unmetered-2", "e2e-covered-model", 50)   // charged: 100 BU
	ingest("evt-unmetered-3", "e2e-uncovered-model", 50) // no rate item: unmetered

	// --- group_by=budget: the budget's group plus the empty unmetered group
	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=budget", nil)
	requireStatus(t, resp, http.StatusOK)
	var result map[string]any
	json.Unmarshal(readBody(t, resp), &result)
	data := result["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("expected 2 budget groups (budget + unmetered), got %d: %v", len(data), data)
	}
	groups := map[string]map[string]any{}
	for _, item := range data {
		row := item.(map[string]any)
		groups[row["dimensions"].(map[string]any)["budget"].(string)] = row
	}
	budgetRow, ok := groups[budgetID]
	if !ok {
		t.Fatalf("budget group %s missing: %v", budgetID, groups)
	}
	if got := int64(budgetRow["requests"].(float64)); got != 2 {
		t.Errorf("budget requests = %d, want 2", got)
	}
	if got := int64(budgetRow["bu_cost"].(float64)); got != 200 {
		t.Errorf("budget bu_cost = %d, want 200", got)
	}
	unmetered, ok := groups[""]
	if !ok {
		t.Fatalf("unmetered (empty budget) group missing: %v", groups)
	}
	if got := int64(unmetered["requests"].(float64)); got != 1 {
		t.Errorf("unmetered requests = %d, want 1", got)
	}
	if got := int64(unmetered["bu_cost"].(float64)); got != 0 {
		t.Errorf("unmetered bu_cost = %d, want 0", got)
	}

	// --- group_by=model: the uncovered model is visible, metered at zero
	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=model", nil)
	requireStatus(t, resp, http.StatusOK)
	json.Unmarshal(readBody(t, resp), &result)
	models := map[string]int64{}
	for _, item := range result["data"].([]any) {
		row := item.(map[string]any)
		models[row["dimensions"].(map[string]any)["model"].(string)] = int64(row["bu_cost"].(float64))
	}
	if models["e2e-covered-model"] != 200 || models["e2e-uncovered-model"] != 0 {
		t.Errorf("model costs = %v, want covered=200 uncovered=0", models)
	}

	// --- group_by on a dimension no event carries: one empty group, no error
	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=region", nil)
	requireStatus(t, resp, http.StatusOK)
	json.Unmarshal(readBody(t, resp), &result)
	data = result["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("expected 1 region group, got %d", len(data))
	}
	if dims := data[0].(map[string]any)["dimensions"].(map[string]any); dims["region"] != "" {
		t.Errorf("missing dimension should group under empty string, got %v", dims)
	}

	// --- a dimension that cannot be embedded in SQL is rejected
	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=model'--", nil)
	requireStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()

	// --- order_by: the top-N leaderboard. The covered model cost 200 BU
	// across 2 requests; the uncovered model 0 across 1. Descending by
	// cost puts the covered model first; limit=1 yields the top group.
	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=model&order_by=bu_cost", nil)
	requireStatus(t, resp, http.StatusOK)
	json.Unmarshal(readBody(t, resp), &result)
	data = result["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("expected 2 model groups, got %d", len(data))
	}
	first := data[0].(map[string]any)
	if first["dimensions"].(map[string]any)["model"] != "e2e-covered-model" {
		t.Errorf("order_by=bu_cost desc: first group = %v, want e2e-covered-model", first["dimensions"])
	}
	if got := int64(first["bu_cost"].(float64)); got != 200 {
		t.Errorf("top group bu_cost = %d, want 200", got)
	}

	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=model&order_by=bu_cost&direction=asc", nil)
	requireStatus(t, resp, http.StatusOK)
	json.Unmarshal(readBody(t, resp), &result)
	data = result["data"].([]any)
	if data[0].(map[string]any)["dimensions"].(map[string]any)["model"] != "e2e-uncovered-model" {
		t.Errorf("order_by=bu_cost asc: first group = %v, want e2e-uncovered-model", data[0].(map[string]any)["dimensions"])
	}

	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=model&order_by=bu_cost&limit=1", nil)
	requireStatus(t, resp, http.StatusOK)
	json.Unmarshal(readBody(t, resp), &result)
	data = result["data"].([]any)
	if len(data) != 1 || data[0].(map[string]any)["dimensions"].(map[string]any)["model"] != "e2e-covered-model" {
		t.Errorf("order_by + limit=1: expected only the top group, got %v", data)
	}
	// Truncation is detectable: total reports the full group count even
	// though limit returned one row.
	if got := int64(result["total"].(float64)); got != 2 {
		t.Errorf("total groups with limit=1: expected 2, got %d", got)
	}

	// --- invalid order_by / direction are rejected
	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=model&order_by=foo", nil)
	requireStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=model&order_by=bu_cost&direction=down", nil)
	requireStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
	resp = doRequest(t, "GET", "/api/v1/usage?range=30d&group_by=model&direction=desc", nil)
	requireStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
}

// The utilization endpoint reports the current-period spend against the
// opening balance — the ledger-derived mirror of the enforcement balance
// — with the previous period's overage accounting and the burn-rate
// projection.
func TestBudgetUtilization(t *testing.T) {
	cleanup()

	rate := map[string]any{
		"name":  "e2e-utilization-rate",
		"items": []map[string]any{{"resource": map[string]string{}, "costs": map[string]int64{"input_tokens": 2}}},
	}
	resp := doRequest(t, "POST", "/api/v1/rates", rate)
	requireStatus(t, resp, http.StatusCreated)
	var rateCreated map[string]any
	json.Unmarshal(readBody(t, resp), &rateCreated)
	rateID := rateCreated["metadata"].(map[string]any)["id"].(string)

	now := time.Now().UTC()
	ingest := func(id string, at time.Time, tokens int64) {
		event := map[string]any{
			"specversion": "1.0",
			"id":          id,
			"source":      "praxis/praxis-pod-e2e-0",
			"type":        "io.opendatahub.aigateway.usage.v1",
			"time":        at.Format(time.RFC3339),
			"data": map[string]any{
				"request_id": id,
				"identity":   map[string]any{"user": "alice", "tenant": tenant},
				"resource":   map[string]string{"model": "e2e-utilization-model"},
				"usage":      map[string]int64{"input_tokens": tokens},
			},
		}
		resp := doRequest(t, "POST", "/api/v1/events", event)
		requireStatus(t, resp, http.StatusNoContent)
		resp.Body.Close()
	}
	budgetIDFor := func(t *testing.T, name string) string {
		resp := doRequest(t, "GET", "/api/v1/budgets?limit=1000", nil)
		requireStatus(t, resp, http.StatusOK)
		var listing map[string]any
		json.Unmarshal(readBody(t, resp), &listing)
		for _, item := range listing["items"].([]any) {
			b := item.(map[string]any)
			if b["spec"].(map[string]any)["name"] == name {
				return b["metadata"].(map[string]any)["id"].(string)
			}
		}
		t.Fatalf("budget %q not found", name)
		return ""
	}
	utilizationOf := func(t *testing.T, id string) map[string]any {
		resp := doRequest(t, "GET", "/api/v1/budgets/"+id+"/utilization", nil)
		requireStatus(t, resp, http.StatusOK)
		var u map[string]any
		json.Unmarshal(readBody(t, resp), &u)
		return u
	}
	policyFor := func(t *testing.T, budgetName string, extra map[string]any) {
		body := map[string]any{
			"budget_ref": budgetIDFor(t, budgetName),
			"rate_ref":   rateID,
			"subjects":   []map[string]string{{"kind": "tenant", "name": tenant}},
		}
		for k, v := range extra {
			body[k] = v
		}
		resp := doRequest(t, "POST", "/api/v1/budget_policies", body)
		requireStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
	}

	// All three budgets and their policies exist BEFORE any event is
	// ingested: charges flow through the policies present at ingest time,
	// so a budget whose policy arrives after the events sees none of
	// them. Healthy and over anchor 10 days ago (their first period);
	// deduct anchors 70 days ago so a completed period exists.
	for _, b := range []struct {
		name   string
		limit  int64
		anchor time.Time
	}{
		{"e2e-utilization-healthy", 1000, now.AddDate(0, 0, -10)},
		{"e2e-utilization-over", 100, now.AddDate(0, 0, -10)},
		{"e2e-utilization-deduct", 1000, now.AddDate(0, 0, -70)},
	} {
		resp := doRequest(t, "POST", "/api/v1/budgets", map[string]any{
			"name": b.name, "limit": b.limit,
			"period_start":    b.anchor.Format(time.RFC3339),
			"period_duration": "P1M", "renewal_type": "drain",
		})
		requireStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
	}
	policyFor(t, "e2e-utilization-healthy", nil)
	policyFor(t, "e2e-utilization-over", nil)
	policyFor(t, "e2e-utilization-deduct", map[string]any{"deduct_overage": true})

	// All three budgets have tenant-wide policies, so both events charge
	// all of them — the overlapping-budget semantics. The back-dated
	// third event (20 days ago) lands before the healthy and over
	// anchors, so it never touches those two.
	ingest("evt-util-1", now.Add(-24*time.Hour), 200) // 400 BU
	ingest("evt-util-2", now.Add(-24*time.Hour), 100) // 200 BU

	// --- Healthy: limit 1000, spent 600 over a period that started 10
	// days ago. First period: opening = limit; utilization 0.6; burn
	// ~60 BU/day; a projection exists.
	u := utilizationOf(t, budgetIDFor(t, "e2e-utilization-healthy"))
	if got := int64(u["opening"].(float64)); got != 1000 {
		t.Errorf("healthy opening = %d, want 1000", got)
	}
	if got := int64(u["spent"].(float64)); got != 600 {
		t.Errorf("healthy spent = %d, want 600", got)
	}
	if got := int64(u["remaining"].(float64)); got != 400 {
		t.Errorf("healthy remaining = %d, want 400", got)
	}
	if got := u["utilization"].(float64); got < 0.59 || got > 0.61 {
		t.Errorf("healthy utilization = %v, want ~0.6", got)
	}
	if rate := u["burn_rate"]; rate == nil {
		t.Error("healthy burn rate missing")
	} else if r := rate.(float64); r < 59 || r > 61 {
		t.Errorf("healthy burn rate = %v, want ~60", r)
	}
	if u["projected_exhaustion"] == nil {
		t.Error("healthy projection missing")
	}
	if got := int64(u["prev_spent"].(float64)); got != 0 {
		t.Errorf("first period prev_spent = %d, want 0", got)
	}

	// --- Over budget: limit 100, spent 600 → overage 500, utilization 6.
	u = utilizationOf(t, budgetIDFor(t, "e2e-utilization-over"))
	if got := int64(u["overage"].(float64)); got != 500 {
		t.Errorf("over overage = %d, want 500", got)
	}
	if got := int64(u["remaining"].(float64)); got != -500 {
		t.Errorf("over remaining = %d, want -500", got)
	}
	if got := u["utilization"].(float64); got < 5.9 || got > 6.1 {
		t.Errorf("over utilization = %v, want ~6", got)
	}
	if u["projected_exhaustion"] != nil {
		t.Error("over budget must not project exhaustion")
	}

	// --- Carried debt: the deduct budget's previous period overspends
	// (2000 BU against a 1000 limit), and deduct_overage subtracts the
	// 1000 overage from the current opening.
	ingest("evt-util-3", now.AddDate(0, 0, -20), 1000) // 2000 BU, previous period
	u = utilizationOf(t, budgetIDFor(t, "e2e-utilization-deduct"))
	if got := int64(u["prev_spent"].(float64)); got != 2000 {
		t.Errorf("deduct prev_spent = %d, want 2000", got)
	}
	if got := int64(u["prev_overage"].(float64)); got != 1000 {
		t.Errorf("deduct prev_overage = %d, want 1000", got)
	}
	if got := int64(u["carried_debt"].(float64)); got != 1000 {
		t.Errorf("deduct carried_debt = %d, want 1000", got)
	}
	if got := int64(u["opening"].(float64)); got != 0 {
		t.Errorf("deduct opening = %d, want 0 (limit - debt)", got)
	}
	if u["utilization"] != nil {
		t.Errorf("deduct utilization should be null for zero opening, got %v", u["utilization"])
	}

	// --- Unknown budget: 404.
	resp = doRequest(t, "GET", "/api/v1/budgets/00000000-0000-0000-0000-000000000000/utilization", nil)
	requireStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
}

// Ingest is machine-to-machine (Praxis emits, possibly via an OTEL
// Collector that forwards no management headers), so the events route
// sits outside the tenant-scoped group: an event carries its tenant in
// the payload and needs no X-Tenant header.
func TestEventsIngest_NoTenantHeader(t *testing.T) {
	cleanup()

	rate := map[string]any{
		"name":  "e2e-no-header-rate",
		"items": []map[string]any{{"resource": map[string]string{}, "costs": map[string]int64{"input_tokens": 1}}},
	}
	resp := doRequest(t, "POST", "/api/v1/rates", rate)
	requireStatus(t, resp, http.StatusCreated)
	var rateCreated map[string]any
	json.Unmarshal(readBody(t, resp), &rateCreated)
	rateID := rateCreated["metadata"].(map[string]any)["id"].(string)

	resp = doRequest(t, "POST", "/api/v1/budgets", map[string]any{
		"name": "e2e-no-header-budget", "limit": 1000,
		"period_start":    time.Now().UTC().AddDate(0, 0, -10).Format(time.RFC3339),
		"period_duration": "P1M", "renewal_type": "drain",
	})
	requireStatus(t, resp, http.StatusCreated)
	var budgetCreated map[string]any
	json.Unmarshal(readBody(t, resp), &budgetCreated)
	budgetID := budgetCreated["metadata"].(map[string]any)["id"].(string)

	resp = doRequest(t, "POST", "/api/v1/budget_policies", map[string]any{
		"budget_ref": budgetID,
		"rate_ref":   rateID,
		"subjects":   []map[string]string{{"kind": "tenant", "name": tenant}},
	})
	requireStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// No X-Tenant header on the ingest call — the payload's tenant stands
	// alone.
	body, err := json.Marshal(map[string]any{
		"specversion": "1.0",
		"id":          "evt-no-header-1",
		"source":      "praxis/praxis-pod-e2e-0",
		"type":        "io.opendatahub.aigateway.usage.v1",
		"time":        time.Now().UTC().Format(time.RFC3339),
		"data": map[string]any{
			"request_id": "evt-no-header-1",
			"identity":   map[string]any{"user": "alice", "tenant": tenant},
			"resource":   map[string]string{"model": "e2e-no-header-model"},
			"usage":      map[string]int64{"input_tokens": 42},
		},
	})
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL()+"/api/v1/events", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	raw, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post event without tenant header: %v", err)
	}
	defer raw.Body.Close()
	if raw.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 ingesting without X-Tenant, got %d", raw.StatusCode)
	}

	// The event landed under the payload tenant: visible through the
	// tenant-scoped usage query (which does send the header).
	resp = doRequest(t, "GET", "/api/v1/usage?range=24h&group_by=model", nil)
	requireStatus(t, resp, http.StatusOK)
	var result map[string]any
	json.Unmarshal(readBody(t, resp), &result)
	found := false
	for _, row := range result["data"].([]any) {
		dims := row.(map[string]any)["dimensions"].(map[string]any)
		if dims["model"] == "e2e-no-header-model" {
			found = true
		}
	}
	if !found {
		t.Fatalf("event ingested without X-Tenant not visible under its payload tenant: %v", result["data"])
	}
}

// Event attributes are query-only dimensions: they never influence
// admission or charging, but the usage query can group by them
// (group_by=attr:<name>) and filter on them (attribute=<name>==<value>,
// repeatable). Same-key repeats are a disjunction — an event carries one
// value per attribute — and different keys conjoin.
func TestUsageAttributes(t *testing.T) {
	cleanup()

	rate := map[string]any{
		"name":  "e2e-attributes-rate",
		"items": []map[string]any{{"resource": map[string]string{}, "costs": map[string]int64{"input_tokens": 2}}},
	}
	resp := doRequest(t, "POST", "/api/v1/rates", rate)
	requireStatus(t, resp, http.StatusCreated)
	var rateCreated map[string]any
	json.Unmarshal(readBody(t, resp), &rateCreated)
	rateID := rateCreated["metadata"].(map[string]any)["id"].(string)

	resp = doRequest(t, "POST", "/api/v1/budgets", map[string]any{
		"name": "e2e-attributes-budget", "limit": 100000,
		"period_start":    time.Now().UTC().AddDate(0, 0, -10).Format(time.RFC3339),
		"period_duration": "P1M", "renewal_type": "drain",
	})
	requireStatus(t, resp, http.StatusCreated)
	var budgetCreated map[string]any
	json.Unmarshal(readBody(t, resp), &budgetCreated)
	budgetID := budgetCreated["metadata"].(map[string]any)["id"].(string)

	resp = doRequest(t, "POST", "/api/v1/budget_policies", map[string]any{
		"budget_ref": budgetID,
		"rate_ref":   rateID,
		"subjects":   []map[string]string{{"kind": "tenant", "name": tenant}},
	})
	requireStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// Three events: two subscriptions plus one event with no attributes
	// at all (groups under ""). Charging is uniform — 100 input tokens at
	// 2 BU each — so any difference in the numbers below is the attribute
	// dimension, not pricing.
	ingest := func(id, user string, attributes map[string]string) {
		data := map[string]any{
			"request_id": id,
			"identity":   map[string]any{"user": user, "tenant": tenant},
			"resource":   map[string]string{"model": "e2e-attributes-model"},
			"usage":      map[string]int64{"input_tokens": 100},
		}
		if attributes != nil {
			data["attributes"] = attributes
		}
		event := map[string]any{
			"specversion": "1.0",
			"id":          id,
			"source":      "praxis/praxis-pod-e2e-0",
			"type":        "io.opendatahub.aigateway.usage.v1",
			"time":        time.Now().UTC().Format(time.RFC3339),
			"data":        data,
		}
		resp := doRequest(t, "POST", "/api/v1/events", event)
		requireStatus(t, resp, http.StatusNoContent)
		resp.Body.Close()
	}
	ingest("evt-attr-1", "alice", map[string]string{"subscription": "gold", "region": "eu"})
	ingest("evt-attr-2", "bob", map[string]string{"subscription": "silver", "region": "eu"})
	ingest("evt-attr-3", "carol", nil)

	groups := func(t *testing.T, query string) map[string]int64 {
		resp := doRequest(t, "GET", "/api/v1/usage?range=24h&"+query, nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)
		out := make(map[string]int64)
		for _, row := range result["data"].([]any) {
			bucket := row.(map[string]any)
			dims := bucket["dimensions"].(map[string]any)
			key := ""
			for _, v := range dims {
				if s, ok := v.(string); ok {
					key = s
				}
			}
			out[key] += int64(bucket["requests"].(float64))
		}
		return out
	}

	// --- group_by=attr:subscription: gold, silver, and the empty group
	// for the attribute-less event.
	got := groups(t, "group_by=attr:subscription")
	want := map[string]int64{"gold": 1, "silver": 1, "": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("group_by=attr:subscription: got %v, want %v", got, want)
	}

	// --- Single-key filter.
	got = groups(t, "group_by=attr:subscription&attribute=subscription==gold")
	if !reflect.DeepEqual(got, map[string]int64{"gold": 1}) {
		t.Fatalf("attribute=subscription==gold: got %v", got)
	}

	// --- Same key repeated: disjunction (IN) — gold OR silver, the
	// attribute-less event excluded.
	got = groups(t, "group_by=attr:subscription&attribute=subscription==gold&attribute=subscription==silver")
	if !reflect.DeepEqual(got, map[string]int64{"gold": 1, "silver": 1}) {
		t.Fatalf("same-key attribute repeats: got %v", got)
	}

	// --- Different keys: conjunction — subscription=gold AND region=eu.
	got = groups(t, "group_by=attr:subscription&attribute=subscription==gold&attribute=region==eu")
	if !reflect.DeepEqual(got, map[string]int64{"gold": 1}) {
		t.Fatalf("cross-key attributes: got %v", got)
	}

	// --- Conjunction that matches nothing: gold AND silver on one event
	// is impossible — one value per key — so this is empty, not an error.
	got = groups(t, "group_by=attr:subscription&attribute=subscription==gold&attribute=region==us")
	if len(got) != 0 {
		t.Fatalf("impossible conjunction: got %v, want empty", got)
	}

	// --- /usage/me: attribute dims allowed (identity dims are not), and
	// the filter applies within the caller's own scope.
	resp = doRequestWithHeaders(t, "GET", "/api/v1/my/usage?range=24h&group_by=attr:subscription&attribute=subscription==gold", nil,
		map[string]string{"X-MaaS-Username": "alice"})
	requireStatus(t, resp, http.StatusOK)
	var meResult map[string]any
	json.Unmarshal(readBody(t, resp), &meResult)
	meData := meResult["data"].([]any)
	if len(meData) != 1 || meData[0].(map[string]any)["dimensions"].(map[string]any)["attr:subscription"] != "gold" {
		t.Fatalf("/my/usage attribute group: %v", meData)
	}

	// --- Malformed filter: rejected, not ignored.
	resp = doRequest(t, "GET", "/api/v1/usage?range=24h&attribute=subscription", nil)
	requireStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
	resp = doRequest(t, "GET", "/api/v1/usage?range=24h&attribute=bad key==gold", nil)
	requireStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
}

// The utilization collections: /utilization projects every budget in the
// tenant (admin), /my/utilization projects the budgets governing the
// caller (self-scoped, no admin role) — with the caller's own spend
// within each budget alongside the budget's total.
func TestUtilizationCollections(t *testing.T) {
	cleanup()

	rate := map[string]any{
		"name":  "e2e-utilization-collections-rate",
		"items": []map[string]any{{"resource": map[string]string{}, "costs": map[string]int64{"input_tokens": 2}}},
	}
	resp := doRequest(t, "POST", "/api/v1/rates", rate)
	requireStatus(t, resp, http.StatusCreated)
	var rateCreated map[string]any
	json.Unmarshal(readBody(t, resp), &rateCreated)
	rateID := rateCreated["metadata"].(map[string]any)["id"].(string)

	budgetIDFor := func(t *testing.T, name, subjectKind, subjectName string, limit int64) string {
		resp := doRequest(t, "POST", "/api/v1/budgets", map[string]any{
			"name": name, "limit": limit,
			"period_start":    time.Now().UTC().AddDate(0, 0, -10).Format(time.RFC3339),
			"period_duration": "P1M", "renewal_type": "drain",
		})
		requireStatus(t, resp, http.StatusCreated)
		var created map[string]any
		json.Unmarshal(readBody(t, resp), &created)
		id := created["metadata"].(map[string]any)["id"].(string)

		resp = doRequest(t, "POST", "/api/v1/budget_policies", map[string]any{
			"budget_ref": id,
			"rate_ref":   rateID,
			"subjects":   []map[string]string{{"kind": subjectKind, "name": subjectName}},
		})
		requireStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
		return id
	}
	budgetIDFor(t, "e2e-uc-alice", "user", "alice", 1000)
	budgetIDFor(t, "e2e-uc-tenant", "tenant", tenant, 5000)
	budgetIDFor(t, "e2e-uc-bob", "user", "bob", 500)
	budgetIDFor(t, "e2e-uc-group", "group", "ml-team", 800)
	budgetIDFor(t, "e2e-uc-org", "organization", "research", 2000)

	ingest := func(id, user string, tokens int64, groups ...string) {
		identity := map[string]any{"user": user, "tenant": tenant}
		if len(groups) > 0 {
			identity["groups"] = groups
			identity["organization"] = "research"
		}
		event := map[string]any{
			"specversion": "1.0",
			"id":          id,
			"source":      "praxis/praxis-pod-e2e-0",
			"type":        "io.opendatahub.aigateway.usage.v1",
			"time":        time.Now().UTC().Format(time.RFC3339),
			"data": map[string]any{
				"request_id": id,
				"identity":   identity,
				"resource":   map[string]string{"model": "e2e-uc-model"},
				"usage":      map[string]int64{"input_tokens": tokens},
			},
		}
		resp := doRequest(t, "POST", "/api/v1/events", event)
		requireStatus(t, resp, http.StatusNoContent)
		resp.Body.Close()
	}
	ingest("evt-uc-1", "alice", 100, "ml-team") // 200 BU, group member
	ingest("evt-uc-2", "bob", 50)               // 100 BU, no groups

	utilizationOf := func(body []byte) map[string]map[string]any {
		var result map[string]any
		json.Unmarshal(body, &result)
		out := make(map[string]map[string]any)
		for _, item := range result["items"].([]any) {
			u := item.(map[string]any)
			out[u["budget_name"].(string)] = u
		}
		return out
	}

	// --- Admin: every budget in the tenant, projected.
	resp = doRequest(t, "GET", "/api/v1/utilization", nil)
	requireStatus(t, resp, http.StatusOK)
	admin := utilizationOf(readBody(t, resp))
	if len(admin) != 5 {
		t.Fatalf("admin utilization: expected 5 budgets, got %d (%v)", len(admin), admin)
	}
	if got := admin["e2e-uc-alice"]["spent"].(float64); got != 200 {
		t.Fatalf("alice budget spent: got %v, want 200", got)
	}
	if got := admin["e2e-uc-tenant"]["spent"].(float64); got != 300 {
		t.Fatalf("tenant budget spent (alice+bob): got %v, want 300", got)
	}
	if got := admin["e2e-uc-group"]["spent"].(float64); got != 200 {
		t.Fatalf("group budget spent (alice's event carried the group): got %v, want 200", got)
	}
	if got := admin["e2e-uc-org"]["spent"].(float64); got != 200 {
		t.Fatalf("org budget spent (alice's event carried the organization): got %v, want 200", got)
	}
	if _, has := admin["e2e-uc-alice"]["my_spent"]; has {
		t.Fatalf("admin utilization must not carry my_spent (whose would it be?): %v", admin["e2e-uc-alice"])
	}

	// --- Self-scoped without forwarded groups: alice sees her budget and
	// the tenant budget — not bob's, not the group's — with her own spend
	// alongside each total.
	resp = doRequestWithHeaders(t, "GET", "/api/v1/my/utilization", nil,
		map[string]string{"X-MaaS-Username": "alice"})
	requireStatus(t, resp, http.StatusOK)
	mine := utilizationOf(readBody(t, resp))
	if len(mine) != 2 {
		t.Fatalf("alice utilization without groups: expected 2 budgets (personal + tenant), got %d (%v)", len(mine), mine)
	}
	if _, has := mine["e2e-uc-bob"]; has {
		t.Fatalf("alice must not see bob's budget: %v", mine)
	}
	if _, has := mine["e2e-uc-group"]; has {
		t.Fatalf("alice without forwarded groups must not see the group budget: %v", mine)
	}
	if got := mine["e2e-uc-alice"]["my_spent"].(float64); got != 200 {
		t.Fatalf("alice my_spent on personal budget: got %v, want 200", got)
	}
	if got := mine["e2e-uc-tenant"]["my_spent"].(float64); got != 200 {
		t.Fatalf("alice my_spent on tenant budget: got %v, want 200", got)
	}
	if got := mine["e2e-uc-tenant"]["spent"].(float64); got != 300 {
		t.Fatalf("tenant budget total from alice's view: got %v, want 300 (everyone's)", got)
	}

	// --- Self-scoped with forwarded groups: the group budget joins the
	// view — alice's event charged it, so spent and my_spent are hers.
	resp = doRequestWithHeaders(t, "GET", "/api/v1/my/utilization", nil,
		map[string]string{"X-MaaS-Username": "alice", "X-MaaS-Group": "ml-team, platform-team"})
	requireStatus(t, resp, http.StatusOK)
	mine = utilizationOf(readBody(t, resp))
	if len(mine) != 3 {
		t.Fatalf("alice utilization with groups: expected 3 budgets (personal + tenant + group), got %d (%v)", len(mine), mine)
	}
	if _, has := mine["e2e-uc-org"]; has {
		t.Fatalf("alice without forwarded organization must not see the org budget: %v", mine)
	}
	if got := mine["e2e-uc-group"]["my_spent"].(float64); got != 200 {
		t.Fatalf("alice my_spent on group budget: got %v, want 200", got)
	}
	if got := mine["e2e-uc-group"]["spent"].(float64); got != 200 {
		t.Fatalf("group budget total: got %v, want 200", got)
	}

	// --- With the organization forwarded too: all four subject kinds
	// match — the full view admission governs by.
	resp = doRequestWithHeaders(t, "GET", "/api/v1/my/utilization", nil,
		map[string]string{"X-MaaS-Username": "alice", "X-MaaS-Group": "ml-team", "X-MaaS-Organization-ID": "research"})
	requireStatus(t, resp, http.StatusOK)
	mine = utilizationOf(readBody(t, resp))
	if len(mine) != 4 {
		t.Fatalf("alice utilization with groups+org: expected 4 budgets, got %d (%v)", len(mine), mine)
	}
	if got := mine["e2e-uc-org"]["my_spent"].(float64); got != 200 {
		t.Fatalf("alice my_spent on org budget: got %v, want 200", got)
	}

	// --- A user with no personal budget still sees the tenant budget,
	// with my_spent 0 (present, not omitted — 0 is an answer). Group
	// membership without matching spend: my_spent 0 on the group pot.
	resp = doRequestWithHeaders(t, "GET", "/api/v1/my/utilization", nil,
		map[string]string{"X-MaaS-Username": "carol", "X-MaaS-Group": "ml-team"})
	requireStatus(t, resp, http.StatusOK)
	carol := utilizationOf(readBody(t, resp))
	if len(carol) != 2 {
		t.Fatalf("carol utilization: expected 2 budgets (tenant + group), got %d (%v)", len(carol), carol)
	}
	if got, has := carol["e2e-uc-tenant"]["my_spent"].(float64); !has || got != 0 {
		t.Fatalf("carol my_spent on tenant budget: got %v has=%v, want 0 present", got, has)
	}
	if got, has := carol["e2e-uc-group"]["my_spent"].(float64); !has || got != 0 {
		t.Fatalf("carol my_spent on group budget: got %v has=%v, want 0 present", got, has)
	}

	// --- No forwarded identity: a self-scoped endpoint must fail, not
	// silently widen to the tenant.
	resp = doRequest(t, "GET", "/api/v1/my/utilization", nil)
	requireStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
	resp = doRequest(t, "GET", "/api/v1/my/usage?range=24h", nil)
	requireStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
}

// The per-dimension cost breakdown: bu_cost's composition, frozen at
// charge time and aggregated into the usage buckets — exact across rate
// changes, unlike recomputing usage × current rate client-side.
func TestUsageCostBreakdown(t *testing.T) {
	cleanup()

	rate := map[string]any{
		"name": "e2e-breakdown-rate",
		"items": []map[string]any{{"resource": map[string]string{"model": "e2e-bd-model"},
			"costs": map[string]int64{"input_tokens": 3, "output_tokens": 15}}},
	}
	resp := doRequest(t, "POST", "/api/v1/rates", rate)
	requireStatus(t, resp, http.StatusCreated)
	var rateCreated map[string]any
	json.Unmarshal(readBody(t, resp), &rateCreated)
	rateID := rateCreated["metadata"].(map[string]any)["id"].(string)

	resp = doRequest(t, "POST", "/api/v1/budgets", map[string]any{
		"name": "e2e-breakdown-budget", "limit": 100000,
		"period_start":    time.Now().UTC().AddDate(0, 0, -10).Format(time.RFC3339),
		"period_duration": "P1M", "renewal_type": "drain",
	})
	requireStatus(t, resp, http.StatusCreated)
	var budgetCreated map[string]any
	json.Unmarshal(readBody(t, resp), &budgetCreated)
	budgetID := budgetCreated["metadata"].(map[string]any)["id"].(string)

	resp = doRequest(t, "POST", "/api/v1/budget_policies", map[string]any{
		"budget_ref": budgetID,
		"rate_ref":   rateID,
		"subjects":   []map[string]string{{"kind": "tenant", "name": tenant}},
	})
	requireStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	ingest := func(id, model string, usage map[string]int64) {
		event := map[string]any{
			"specversion": "1.0",
			"id":          id,
			"source":      "praxis/praxis-pod-e2e-0",
			"type":        "io.opendatahub.aigateway.usage.v1",
			"time":        time.Now().UTC().Format(time.RFC3339),
			"data": map[string]any{
				"request_id": id,
				"identity":   map[string]any{"user": "alice", "tenant": tenant},
				"resource":   map[string]string{"model": model},
				"usage":      usage,
			},
		}
		resp := doRequest(t, "POST", "/api/v1/events", event)
		requireStatus(t, resp, http.StatusNoContent)
		resp.Body.Close()
	}
	// 100*3 + 20*15 = 600; then 50*3 = 150. Flat total 750, split
	// input 450 / output 300. An unmetered model contributes usage but
	// no cost and no breakdown.
	ingest("evt-bd-1", "e2e-bd-model", map[string]int64{"input_tokens": 100, "output_tokens": 20})
	ingest("evt-bd-2", "e2e-bd-model", map[string]int64{"input_tokens": 50})
	ingest("evt-bd-3", "e2e-bd-unmetered", map[string]int64{"input_tokens": 999})

	bucketFor := func(query, dimKey, dimValue string) map[string]any {
		resp := doRequest(t, "GET", "/api/v1/usage?range=24h&"+query, nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)
		for _, row := range result["data"].([]any) {
			bucket := row.(map[string]any)
			if bucket["dimensions"].(map[string]any)[dimKey] == dimValue {
				return bucket
			}
		}
		t.Fatalf("bucket %s=%s not found", dimKey, dimValue)
		return nil
	}

	// --- Flat: the model's bucket carries the composed spend.
	bucket := bucketFor("group_by=model", "model", "e2e-bd-model")
	if got := bucket["bu_cost"].(float64); got != 750 {
		t.Fatalf("bu_cost: got %v, want 750", got)
	}
	breakdown := bucket["bu_cost_breakdown"].(map[string]any)
	if got := breakdown["input_tokens"].(float64); got != 450 {
		t.Fatalf("breakdown input_tokens: got %v, want 450", got)
	}
	if got := breakdown["output_tokens"].(float64); got != 300 {
		t.Fatalf("breakdown output_tokens: got %v, want 300", got)
	}

	// --- The unmetered model: usage present, cost 0, no breakdown field.
	unmetered := bucketFor("group_by=model", "model", "e2e-bd-unmetered")
	if got := unmetered["bu_cost"].(float64); got != 0 {
		t.Fatalf("unmetered bu_cost: got %v, want 0", got)
	}
	if _, has := unmetered["bu_cost_breakdown"]; has {
		t.Fatalf("unmetered bucket must not carry a breakdown: %v", unmetered)
	}

	// --- group_by=budget: per-charge breakdowns aggregate per budget
	// group; the empty-budget (unmetered) group has none.
	budgetBucket := bucketFor("group_by=budget", "budget", budgetID)
	breakdown = budgetBucket["bu_cost_breakdown"].(map[string]any)
	if got := breakdown["input_tokens"].(float64); got != 450 {
		t.Fatalf("budget breakdown input_tokens: got %v, want 450", got)
	}
	if got := budgetBucket["bu_cost"].(float64); got != 750 {
		t.Fatalf("budget bu_cost: got %v, want 750", got)
	}
	for _, row := range func() []any {
		resp := doRequest(t, "GET", "/api/v1/usage?range=24h&group_by=budget", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)
		return result["data"].([]any)
	}() {
		b := row.(map[string]any)
		if b["dimensions"].(map[string]any)["budget"] == "" {
			if _, has := b["bu_cost_breakdown"]; has {
				t.Fatalf("unmetered budget group must not carry a breakdown: %v", b)
			}
		}
	}

	// --- /my/usage: the same bucket shape, caller-scoped.
	resp = doRequestWithHeaders(t, "GET", "/api/v1/my/usage?range=24h&group_by=model", nil,
		map[string]string{"X-MaaS-Username": "alice"})
	requireStatus(t, resp, http.StatusOK)
	var mine map[string]any
	json.Unmarshal(readBody(t, resp), &mine)
	for _, row := range mine["data"].([]any) {
		bucket := row.(map[string]any)
		if bucket["dimensions"].(map[string]any)["model"] == "e2e-bd-model" {
			bd := bucket["bu_cost_breakdown"].(map[string]any)
			if got := bd["input_tokens"].(float64); got != 450 {
				t.Fatalf("/my/usage breakdown input_tokens: got %v, want 450", got)
			}
		}
	}
}

// Overage rate application: when a budget is exhausted and its policy
// specifies an overage rate_ref, subsequent events are priced with the
// overage rate automatically. The rate_ref per charge row records which
// rate was used, and group_by=rate splits spend into normal vs overage.
func TestOverageRateApplication(t *testing.T) {
	cleanup()

	// Normal rate: input_tokens=2, output_tokens=10
	normalRate := map[string]any{
		"name": "e2e-overage-normal-rate",
		"items": []map[string]any{{
			"resource": map[string]string{},
			"costs":    map[string]int64{"input_tokens": 2, "output_tokens": 10},
		}},
	}
	resp := doRequest(t, "POST", "/api/v1/rates", normalRate)
	requireStatus(t, resp, http.StatusCreated)
	var normalCreated map[string]any
	json.Unmarshal(readBody(t, resp), &normalCreated)
	normalRateID := normalCreated["metadata"].(map[string]any)["id"].(string)

	// Overage rate: double the normal rate
	overageRate := map[string]any{
		"name": "e2e-overage-overage-rate",
		"items": []map[string]any{{
			"resource": map[string]string{},
			"costs":    map[string]int64{"input_tokens": 4, "output_tokens": 20},
		}},
	}
	resp = doRequest(t, "POST", "/api/v1/rates", overageRate)
	requireStatus(t, resp, http.StatusCreated)
	var overageCreated map[string]any
	json.Unmarshal(readBody(t, resp), &overageCreated)
	overageRateID := overageCreated["metadata"].(map[string]any)["id"].(string)

	// Budget with a small limit: 500 BU. First event will cost 400 BU
	// (100*2 + 20*10), leaving 100. Second event costs 400 again, pushing
	// to -300 — overage. Third event sees the negative balance and uses
	// the overage rate.
	resp = doRequest(t, "POST", "/api/v1/budgets", map[string]any{
		"name": "e2e-overage-budget", "limit": 500,
		"period_start":    time.Now().UTC().AddDate(0, 0, -10).Format(time.RFC3339),
		"period_duration": "P1M", "renewal_type": "drain",
	})
	requireStatus(t, resp, http.StatusCreated)
	var budgetCreated map[string]any
	json.Unmarshal(readBody(t, resp), &budgetCreated)
	budgetID := budgetCreated["metadata"].(map[string]any)["id"].(string)

	// Soft overage policy with the overage rate.
	resp = doRequest(t, "POST", "/api/v1/budget_policies", map[string]any{
		"budget_ref": budgetID,
		"rate_ref":   normalRateID,
		"subjects":   []map[string]string{{"kind": "tenant", "name": tenant}},
		"overage":    map[string]any{"rate_ref": overageRateID},
	})
	requireStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	ingest := func(id string, inputTokens, outputTokens int64) {
		event := map[string]any{
			"specversion": "1.0",
			"id":          id,
			"source":      "praxis/praxis-pod-e2e-0",
			"type":        "io.opendatahub.aigateway.usage.v1",
			"time":        time.Now().UTC().Format(time.RFC3339),
			"data": map[string]any{
				"request_id": id,
				"identity":   map[string]any{"user": "alice", "tenant": tenant},
				"resource":   map[string]string{"model": "e2e-overage-model"},
				"usage":      map[string]int64{"input_tokens": inputTokens, "output_tokens": outputTokens},
			},
		}
		resp := doRequest(t, "POST", "/api/v1/events", event)
		requireStatus(t, resp, http.StatusNoContent)
		resp.Body.Close()
	}

	// Event 1: 100*2 + 20*10 = 400 BU at normal rate. Balance: 500-400 = 100.
	ingest("evt-overage-1", 100, 20)
	// Event 2: 100*2 + 20*10 = 400 BU at normal rate. Balance: 100-400 = -300.
	// (the event that sees positive balance still uses normal rate)
	ingest("evt-overage-2", 100, 20)
	// Event 3: balance is -300 (<=0), overage rate kicks in.
	// 100*4 + 20*20 = 800 BU at overage rate.
	ingest("evt-overage-3", 100, 20)

	// --- group_by=rate: two groups, one per rate used.
	t.Run("group_by_rate", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=24h&group_by=rate", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		groups := map[string]map[string]any{}
		for _, row := range data {
			bucket := row.(map[string]any)
			rateRef := bucket["dimensions"].(map[string]any)["rate"].(string)
			groups[rateRef] = bucket
		}

		normalGroup, hasNormal := groups[normalRateID]
		overageGroup, hasOverage := groups[overageRateID]
		if !hasNormal || !hasOverage {
			t.Fatalf("expected groups for both normal (%s) and overage (%s) rates, got keys: %v",
				normalRateID, overageRateID, groups)
		}

		// Normal rate: 2 events, each 400 BU = 800 total.
		if got := int64(normalGroup["requests"].(float64)); got != 2 {
			t.Errorf("normal rate requests: got %d, want 2", got)
		}
		if got := int64(normalGroup["bu_cost"].(float64)); got != 800 {
			t.Errorf("normal rate bu_cost: got %d, want 800", got)
		}

		// Overage rate: 1 event, 800 BU (double the normal rate).
		if got := int64(overageGroup["requests"].(float64)); got != 1 {
			t.Errorf("overage rate requests: got %d, want 1", got)
		}
		if got := int64(overageGroup["bu_cost"].(float64)); got != 800 {
			t.Errorf("overage rate bu_cost: got %d, want 800", got)
		}

		// Breakdown on the overage group: input=400 (100*4), output=400 (20*20).
		bd := overageGroup["bu_cost_breakdown"].(map[string]any)
		if got := int64(bd["input_tokens"].(float64)); got != 400 {
			t.Errorf("overage breakdown input_tokens: got %d, want 400", got)
		}
		if got := int64(bd["output_tokens"].(float64)); got != 400 {
			t.Errorf("overage breakdown output_tokens: got %d, want 400", got)
		}

		t.Logf("normal rate %s: 2 requests, 800 BU; overage rate %s: 1 request, 800 BU",
			normalRateID, overageRateID)
	})

	// --- group_by=rate,budget: rates compose with the budget dimension.
	t.Run("group_by_rate_budget", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=24h&group_by=rate,budget", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		// All events charged the same budget, so we get 2 groups:
		// (normal rate, budget) and (overage rate, budget).
		if len(data) < 2 {
			t.Fatalf("expected at least 2 groups for rate×budget, got %d", len(data))
		}

		var totalCost int64
		for _, row := range data {
			bucket := row.(map[string]any)
			totalCost += int64(bucket["bu_cost"].(float64))
		}
		// 800 (normal) + 800 (overage) = 1600 total.
		if totalCost != 1600 {
			t.Errorf("rate×budget total bu_cost: got %d, want 1600", totalCost)
		}
	})

	// --- Flat query: total cost is 800 + 800 = 1600 BU.
	t.Run("flat_total", func(t *testing.T) {
		resp := doRequest(t, "GET", "/api/v1/usage?range=24h", nil)
		requireStatus(t, resp, http.StatusOK)
		var result map[string]any
		json.Unmarshal(readBody(t, resp), &result)

		data := result["data"].([]any)
		if len(data) != 1 {
			t.Fatalf("expected 1 flat row, got %d", len(data))
		}
		row := data[0].(map[string]any)
		if got := int64(row["requests"].(float64)); got != 3 {
			t.Errorf("flat requests: got %d, want 3", got)
		}
		if got := int64(row["bu_cost"].(float64)); got != 1600 {
			t.Errorf("flat bu_cost: got %d, want 1600", got)
		}
	})
}
