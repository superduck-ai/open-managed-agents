package observability

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

const trajectoryPageSize = 500
const trajectoryListSize = 50
const maxSearchBytes = 16 << 20

var streamNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

type OpenObserve struct {
	config config.OpenObserveConfig
	client *http.Client
}

type searchQuery struct {
	SQL       string `json:"sql"`
	StartTime int64  `json:"start_time"`
	EndTime   int64  `json:"end_time"`
	Size      int    `json:"size"`
}

func NewOpenObserve(cfg config.OpenObserveConfig, client *http.Client) *OpenObserve {
	if client == nil {
		client = &http.Client{Timeout: cfg.Query.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &OpenObserve{config: cfg, client: client}
}

func quote(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

func (b *OpenObserve) scopedQuery(scope Scope) (string, error) {
	return scopedTenantQuery(
		b.config.LogsStream,
		scope,
		"oma_organization_uuid",
		"oma_workspace_uuid",
		"oma_session_id",
		"oma_agent_id",
		"oma_agent_version",
		"dsh_session_id IS NOT NULL",
	)
}

func (b *OpenObserve) scopedSpanQuery(scope Scope) (string, error) {
	return scopedTenantQuery(
		b.config.SpansStream,
		scope,
		"service_oma_organization_uuid",
		"service_oma_workspace_uuid",
		"service_oma_session_id",
		"service_oma_agent_id",
		"service_oma_agent_version",
	)
}

func scopedTenantQuery(stream string, scope Scope, orgCol, wsCol, sessCol, agentCol, verCol string, extra ...string) (string, error) {
	if !streamNamePattern.MatchString(stream) || scope.OrganizationUUID == "" || scope.WorkspaceUUID == "" {
		return "", invalidStorageScope()
	}
	conditions := []string{orgCol + " = " + quote(scope.OrganizationUUID), wsCol + " = " + quote(scope.WorkspaceUUID)}
	conditions = append(conditions, extra...)
	if scope.SessionID != "" {
		conditions = append(conditions, sessCol+" = "+quote(scope.SessionID))
	}
	if scope.AgentID != "" {
		conditions = append(conditions, agentCol+" = "+quote(scope.AgentID))
	}
	if len(scope.AgentVersions) > 0 {
		versions := make([]string, 0, len(scope.AgentVersions))
		for _, version := range scope.AgentVersions {
			versions = append(versions, strconv.Itoa(version))
		}
		conditions = append(conditions, "CAST("+verCol+" AS BIGINT) IN ("+strings.Join(versions, ", ")+")")
	}
	return " FROM " + stream + " WHERE " + strings.Join(conditions, " AND "), nil
}

var emptySearch = []byte(`{"hits":[]}`)

var structuredFields = []string{
	"dsh_event_type",
	"dsh_turn",
	"dsh_step",
	"dsh_tool_call_id",
	"dsh_tool_name",
	"dsh_tool_is_error",
	"dsh_error_code",
	"dsh_turn_end_reason",
	"dsh_model_request_status",
	"oma_model_request_started_at",
	"oma_model_request_first_token_at",
	"gen_ai_request_model",
	"gen_ai_usage_input_tokens",
	"gen_ai_usage_output_tokens",
	"gen_ai_usage_cache_read_input_tokens",
	"gen_ai_usage_cache_creation_input_tokens",
	"gen_ai_usage_reasoning_output_tokens",
	"operation_name",
	"span_status",
	"reference_parent_span_id",
	"service_name",
	"service_oma_organization_uuid",
	"service_oma_workspace_uuid",
	"service_oma_session_id",
	"service_oma_code_session_id",
	"service_oma_agent_id",
	"service_oma_agent_version",
	"gen_ai_operation_name",
	"gen_ai_conversation_id",
	"gen_ai_provider_name",
	"gen_ai_tool_name",
	"gen_ai_tool_call_id",
	"gen_ai_agent_id",
	"gen_ai_agent_name",
	"gen_ai_system_instructions",
	"gen_ai_input_messages",
	"gen_ai_output_messages",
	"gen_ai_tool_call_arguments",
	"oma_turn",
	"oma_step",
	"oma_attempt",
	"oma_segment_id",
	"oma_thread_child",
	"oma_turn_segment_kind",
	"oma_session_turn_stop_reason",
	"oma_model_request_ttft_ms",
	"oma_model_request_status",
	"oma_model_request_reasoning",
	"oma_model_request_tool_calls",
	"oma_mcp_server_name",
	"oma_tool_raw_name",
	"oma_tool_evaluated_permission",
	"oma_tool_is_error",
	"oma_tool_result_content",
	"oma_system_instructions",
	"oma_request_tools",
	"oma_context_messages",
	"oma_input_text",
	"oma_output_text",
	"oma_compaction_ok",
	"error_type",
}

var unknownFieldPattern = regexp.MustCompile(`(?i)unknown field\s*['"]?([a-z0-9_]+)`)

func emptyStorage(body []byte) bool {
	var failure struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &failure) != nil {
		return false
	}
	switch failure.Code {
	case 20002:
		return true
	case 20004:
		match := unknownFieldPattern.FindStringSubmatch(failure.Message)
		return match != nil && slices.Contains(structuredFields, match[1])
	}
	return false
}

func (b *OpenObserve) searchRaw(ctx context.Context, window Window, sql string, size int) ([]byte, error) {
	return b.searchRawType(ctx, window, "logs", sql, size)
}

func (b *OpenObserve) searchSpanRaw(ctx context.Context, window Window, sql string, size int) ([]byte, error) {
	return b.searchRawType(ctx, window, "traces", sql, size)
}

func (b *OpenObserve) searchRawType(ctx context.Context, window Window, streamType, sql string, size int) ([]byte, error) {
	payload, err := json.Marshal(struct {
		Query searchQuery `json:"query"`
	}{Query: searchQuery{SQL: sql, StartTime: window.Start.UnixMicro(), EndTime: window.End.UnixMicro(), Size: size}})
	if err != nil {
		return nil, invalidResponse(err)
	}
	endpoint := strings.TrimRight(b.config.BaseURL, "/") + "/api/" + url.PathEscape(b.config.Organization) + "/_search?type=" + url.QueryEscape(streamType)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, unavailable(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.SetBasicAuth(b.config.Query.Username, b.config.Query.Password)
	response, err := b.client.Do(request)
	if err != nil {
		return nil, unavailable(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxSearchBytes+1))
	if err != nil {
		return nil, unavailable(err)
	}
	if len(body) > maxSearchBytes {
		return nil, invalidResponse(fmt.Errorf("search exceeds response limit"))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if emptyStorage(body) {
			return emptySearch, nil
		}
		return nil, unavailable(fmt.Errorf("search returned status %d", response.StatusCode))
	}
	return body, nil
}

func decodeSearch(body []byte, result any) error {
	if err := json.Unmarshal(body, result); err != nil {
		return invalidResponse(err)
	}
	return nil
}

func (b *OpenObserve) search(ctx context.Context, window Window, sql string, size int, result any) error {
	return b.searchType(ctx, window, "logs", sql, size, result)
}

func (b *OpenObserve) searchType(ctx context.Context, window Window, streamType, sql string, size int, result any) error {
	body, err := b.searchRawType(ctx, window, streamType, sql, size)
	if err != nil {
		return err
	}
	return decodeSearch(body, result)
}

var listOrders = map[string]string{
	SortRecent:   "last_event_at DESC, session_id ASC",
	SortDuration: "duration_ms DESC, last_event_at DESC, session_id ASC",
	SortErrors:   "error_turns DESC, last_event_at DESC, session_id ASC",
}

func (b *OpenObserve) List(ctx context.Context, scope Scope, window Window, query ListQuery) (ActivityList, error) {
	order, found := listOrders[query.Sort]
	if !found {
		return ActivityList{}, InvalidSort()
	}
	if b.config.SpansStream == "" {
		hits, err := b.listLogActivities(ctx, scope, window, order, trajectoryListSize+1, query.Offset)
		if err != nil {
			return ActivityList{}, err
		}
		return sliceActivityList(hits, query.Offset, 0), nil
	}
	fetchLimit := query.Offset + trajectoryListSize + 1
	var (
		logHits  []SessionActivity
		spanHits []SessionActivity
		logErr   error
		spanErr  error
		group    sync.WaitGroup
	)
	group.Go(func() {
		logHits, logErr = b.listLogActivities(ctx, scope, window, order, fetchLimit, 0)
	})
	group.Go(func() {
		spanHits, spanErr = b.listSpanActivities(ctx, scope, window, order, fetchLimit)
	})
	group.Wait()
	if logErr != nil {
		return ActivityList{}, logErr
	}
	if spanErr != nil {
		return ActivityList{}, spanErr
	}
	merged := mergeSessionActivities(logHits, spanHits, query.Sort)
	return sliceActivityList(merged, query.Offset, query.Offset), nil
}

func (b *OpenObserve) listLogActivities(ctx context.Context, scope Scope, window Window, order string, limit, offset int) ([]SessionActivity, error) {
	suffix, err := b.scopedQuery(scope)
	if err != nil {
		return nil, err
	}
	sql := "SELECT oma_session_id AS session_id, MIN(CAST(dsh_event_time AS BIGINT)) AS started_at, MAX(CAST(dsh_event_time AS BIGINT)) AS last_event_at, " +
		"MAX(CAST(dsh_event_time AS BIGINT)) - MIN(CAST(dsh_event_time AS BIGINT)) AS duration_ms, " +
		"COUNT(DISTINCT CASE WHEN dsh_event_type = 'turn/end' AND dsh_turn_end_reason = 'error' THEN concat(dsh_session_id, ':', CAST(dsh_event_seq AS VARCHAR)) END) AS error_turns" +
		suffix + " AND oma_session_id IS NOT NULL GROUP BY oma_session_id ORDER BY " + order + fmt.Sprintf(" LIMIT %d OFFSET %d", limit, offset)
	var result struct {
		Hits []SessionActivity `json:"hits"`
	}
	if err := b.search(ctx, window, sql, limit, &result); err != nil {
		return nil, err
	}
	return result.Hits, nil
}

func (b *OpenObserve) listSpanActivities(ctx context.Context, scope Scope, window Window, order string, limit int) ([]SessionActivity, error) {
	suffix, err := b.scopedSpanQuery(scope)
	if err != nil {
		return nil, err
	}
	sql := "SELECT service_oma_session_id AS session_id, MIN(CAST(start_time / 1000000 AS BIGINT)) AS started_at, MAX(CAST(end_time / 1000000 AS BIGINT)) AS last_event_at, " +
		"MAX(CAST(end_time / 1000000 AS BIGINT)) - MIN(CAST(start_time / 1000000 AS BIGINT)) AS duration_ms, " +
		"COUNT(DISTINCT CASE WHEN operation_name = 'oma.session.turn' AND oma_turn_segment_kind != 'pause' AND (oma_session_turn_stop_reason = 'error' OR span_status = 'ERROR') THEN span_id END) AS error_turns" +
		suffix + " AND service_oma_session_id != '' GROUP BY service_oma_session_id ORDER BY " + order + fmt.Sprintf(" LIMIT %d", limit)
	var result struct {
		Hits []SessionActivity `json:"hits"`
	}
	if err := b.searchType(ctx, window, "traces", sql, limit, &result); err != nil {
		return nil, err
	}
	return result.Hits, nil
}

func mergeSessionActivities(left, right []SessionActivity, sortKey string) []SessionActivity {
	byID := make(map[string]SessionActivity, len(left)+len(right))
	for _, list := range [][]SessionActivity{left, right} {
		for _, item := range list {
			if item.SessionID == "" {
				continue
			}
			existing, found := byID[item.SessionID]
			if !found {
				byID[item.SessionID] = item
				continue
			}
			if item.StartedAt > 0 && (existing.StartedAt == 0 || item.StartedAt < existing.StartedAt) {
				existing.StartedAt = item.StartedAt
			}
			if item.LastEventAt > existing.LastEventAt {
				existing.LastEventAt = item.LastEventAt
			}
			existing.ErrorTurns += item.ErrorTurns
			byID[item.SessionID] = existing
		}
	}
	merged := slices.Collect(maps.Values(byID))
	slices.SortFunc(merged, func(a, b SessionActivity) int {
		switch sortKey {
		case SortDuration:
			durA := max(0, a.LastEventAt-a.StartedAt)
			durB := max(0, b.LastEventAt-b.StartedAt)
			return cmp.Or(cmp.Compare(durB, durA), cmp.Compare(b.LastEventAt, a.LastEventAt), cmp.Compare(a.SessionID, b.SessionID))
		case SortErrors:
			return cmp.Or(cmp.Compare(b.ErrorTurns, a.ErrorTurns), cmp.Compare(b.LastEventAt, a.LastEventAt), cmp.Compare(a.SessionID, b.SessionID))
		default:
			return cmp.Or(cmp.Compare(b.LastEventAt, a.LastEventAt), cmp.Compare(a.SessionID, b.SessionID))
		}
	})
	return merged
}

func sliceActivityList(hits []SessionActivity, queryOffset, startIndex int) ActivityList {
	if startIndex >= len(hits) {
		return ActivityList{Items: []SessionActivity{}}
	}
	remaining := hits[startIndex:]
	hasMore := len(remaining) > trajectoryListSize
	if hasMore {
		remaining = remaining[:trajectoryListSize]
	}
	list := ActivityList{Items: remaining}
	if hasMore {
		next := queryOffset + len(remaining)
		list.NextOffset = &next
	}
	return list
}

type eventHit struct {
	Seq      int64    `json:"seq"`
	Headers  []string `json:"headers"`
	Contents []string `json:"contents"`
}

func (b *OpenObserve) Page(ctx context.Context, scope Scope, window Window, id string, after int64) (Page, error) {
	suffix, err := b.scopedQuery(scope)
	if err != nil {
		return Page{}, err
	}
	sql := "SELECT CAST(dsh_event_seq AS BIGINT) AS seq, ARRAY_AGG(DISTINCT dsh_header) AS headers, ARRAY_AGG(DISTINCT content) AS contents" + suffix + " AND dsh_session_id = " + quote(id) + fmt.Sprintf(" AND CAST(dsh_event_seq AS BIGINT) > %d", after) + " GROUP BY dsh_session_id, CAST(dsh_event_seq AS BIGINT) ORDER BY seq ASC" + fmt.Sprintf(" LIMIT %d", trajectoryPageSize+1)
	var result struct {
		Hits []eventHit `json:"hits"`
	}
	window.Start = time.UnixMicro(1)
	if err := b.search(ctx, window, sql, trajectoryPageSize+1, &result); err != nil {
		return Page{}, err
	}
	return nativePage(id, after, result.Hits)
}

func nativePage(id string, after int64, hits []eventHit) (Page, error) {
	page := Page{Events: []json.RawMessage{}, NextSeq: after, HasMore: len(hits) > trajectoryPageSize}
	if page.HasMore {
		hits = hits[:trajectoryPageSize]
	}
	for _, hit := range hits {
		headerJSON, err := replayValue(hit.Headers, defaultHeaderDelegationDepth)
		if err != nil {
			return Page{}, err
		}
		content, err := replayValue(hit.Contents, nil)
		if err != nil {
			return Page{}, err
		}
		var header nativeHeader
		var event nativeEvent
		if json.Unmarshal([]byte(headerJSON), &header) != nil || header.ID != id || header.Version != 4 || json.Unmarshal([]byte(content), &event) != nil || event.Seq == nil || *event.Seq != hit.Seq || event.Time <= 0 || event.Type == "" || !json.Valid(event.Data) {
			return Page{}, invalidResponse(fmt.Errorf("invalid native trajectory event"))
		}
		if hit.Seq != page.NextSeq+1 {
			return Page{}, historyGap(page.NextSeq+1, hit.Seq)
		}
		if page.Header == nil {
			page.Header = json.RawMessage(headerJSON)
		}
		page.Events = append(page.Events, json.RawMessage(content))
		page.NextSeq = hit.Seq
	}
	return page, nil
}

func defaultHeaderDelegationDepth(value any) {
	if header, ok := value.(map[string]any); ok {
		if _, found := header["delegationDepth"]; !found {
			header["delegationDepth"] = json.Number("0")
		}
	}
}

func replayValue(values []string, normalize func(any)) (string, error) {
	if len(values) == 0 {
		return "", invalidResponse(fmt.Errorf("missing native trajectory payload"))
	}
	if len(values) == 1 {
		return values[0], nil
	}
	var first any
	for index, raw := range values {
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return "", invalidResponse(err)
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return "", invalidResponse(fmt.Errorf("invalid native trajectory JSON"))
		}
		if normalize != nil {
			normalize(value)
		}
		if index == 0 {
			first = value
		} else if !reflect.DeepEqual(first, value) {
			return "", eventConflict()
		}
	}
	return values[0], nil
}
