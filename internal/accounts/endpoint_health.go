package accounts

import (
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"portexa/internal/storage"
)

const (
	EndpointHealthHealthy     = "healthy"
	EndpointHealthDegraded    = "degraded"
	EndpointHealthCircuitOpen = "circuit_open"
	EndpointHealthRetired     = "retired"
	EndpointHealthUntested    = "untested"

	defaultProbeCircuitThreshold = 3
)

// EndpointHealthSnapshot is a redacted runtime health summary for one endpoint.
type EndpointHealthSnapshot struct {
	CircuitState        string // "", "closed", "half_open", "open"
	LastLatencyMS       *int64
	ConsecutiveFailures int
	LastErrorCode       string
	LastError           string
	LastSuccessAtMS     *int64
	LastFailureAtMS     *int64
	CircuitOpenUntilMS  *int64
	ResetAtMS           int64
}

// EndpointHealthStore bridges runtime circuit/probe telemetry into accounts views
// without introducing a circular package dependency on syncer.
type EndpointHealthStore interface {
	EndpointHealthSnapshots() map[string]EndpointHealthSnapshot
	RecordEndpointProbe(endpointID string, ok bool, latency time.Duration, errCode, errSummary string, at time.Time)
	ResetEndpointHealth(endpointID string)
}

// EndpointView extends storage.Endpoint with runtime/historical health and binding counts.
type EndpointView struct {
	storage.Endpoint
	HealthStatus        string  `json:"health_status"`
	LastLatencyMS       *int64  `json:"last_latency_ms"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	LastErrorCode       *string `json:"last_error_code"`
	LastError           *string `json:"last_error"`
	LastSuccessAtMS     *int64  `json:"last_success_at_ms"`
	LastFailureAtMS     *int64  `json:"last_failure_at_ms"`
	CircuitOpenUntilMS  *int64  `json:"circuit_open_until_ms"`
	BoundAccountsCount  int     `json:"bound_accounts_count"`
}

// SanitizeEndpointErrorSummary maps a redacted error code to a safe Chinese summary.
// It never includes IP addresses, ports, account logins, or credentials.
func SanitizeEndpointErrorSummary(code string) string {
	switch strings.TrimSpace(strings.ToLower(code)) {
	case "":
		return ""
	case "dial_timeout":
		return "连接超时（端点无响应）"
	case "read_timeout":
		return "读取响应超时"
	case "write_timeout":
		return "发送请求超时"
	case "timeout":
		return "请求超时"
	case "conn_refused":
		return "连接被拒绝（端口未开放）"
	case "conn_reset":
		return "连接被对端重置"
	case "eof", "unexpected_eof":
		return "连接被对端提前关闭"
	case "connection":
		return "网络连接失败"
	case "status_rejected", "server_rejected", "auth_rejected":
		return "服务器拒绝请求"
	case "protocol_mismatch", "protocol_parse", "invalid_response", "truncated_frame", "decompression_failed":
		return "协议响应异常"
	case "frame_limit", "resource_limit":
		return "响应超出安全大小限制"
	case "unsupported_build", "unsupported_protocol":
		return "协议版本暂不支持"
	case "canceled":
		return "探测或采集已取消"
	default:
		return "端点连接异常"
	}
}

type localProbeEntry struct {
	lastLatencyMS       *int64
	consecutiveFailures int
	lastErrorCode       string
	lastError           string
	lastSuccessAtMS     *int64
	lastFailureAtMS     *int64
	resetAtMS           int64
}

type defaultEndpointHealthStore struct {
	mu      sync.RWMutex
	entries map[string]*localProbeEntry
}

func newDefaultEndpointHealthStore() *defaultEndpointHealthStore {
	return &defaultEndpointHealthStore{entries: make(map[string]*localProbeEntry)}
}

func (s *defaultEndpointHealthStore) EndpointHealthSnapshots() map[string]EndpointHealthSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]EndpointHealthSnapshot, len(s.entries))
	for id, e := range s.entries {
		snap := EndpointHealthSnapshot{
			CircuitState:        "closed",
			ConsecutiveFailures: e.consecutiveFailures,
			LastErrorCode:       e.lastErrorCode,
			LastError:           e.lastError,
			ResetAtMS:           e.resetAtMS,
		}
		if e.lastLatencyMS != nil {
			v := *e.lastLatencyMS
			snap.LastLatencyMS = &v
		}
		if e.lastSuccessAtMS != nil {
			v := *e.lastSuccessAtMS
			snap.LastSuccessAtMS = &v
		}
		if e.lastFailureAtMS != nil {
			v := *e.lastFailureAtMS
			snap.LastFailureAtMS = &v
		}
		out[id] = snap
	}
	return out
}

func (s *defaultEndpointHealthStore) RecordEndpointProbe(endpointID string, ok bool, latency time.Duration, errCode, errSummary string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[endpointID]
	if entry == nil {
		entry = &localProbeEntry{}
		s.entries[endpointID] = entry
	}
	ms := latency.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	atMS := at.UnixMilli()
	entry.lastLatencyMS = &ms
	if ok {
		entry.consecutiveFailures = 0
		entry.lastErrorCode = ""
		entry.lastError = ""
		entry.lastSuccessAtMS = &atMS
		return
	}
	entry.consecutiveFailures++
	if errCode == "" {
		errCode = "connection"
	}
	if errSummary == "" {
		errSummary = SanitizeEndpointErrorSummary(errCode)
	}
	entry.lastErrorCode = errCode
	entry.lastError = errSummary
	entry.lastFailureAtMS = &atMS
}

func (s *defaultEndpointHealthStore) ResetEndpointHealth(endpointID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[endpointID] = &localProbeEntry{resetAtMS: time.Now().UnixMilli()}
}

func boundEndpointAccountCounts(tx *gorm.DB) (map[string]int, error) {
	var list []storage.Account
	if err := tx.Select("id, pinned_endpoint_id, backup_endpoint_ids").
		Where("removed_at_ms IS NULL").Find(&list).Error; err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	for _, acc := range list {
		seen := make(map[string]struct{}, 3)
		if acc.PinnedEndpointID != "" {
			seen[acc.PinnedEndpointID] = struct{}{}
			counts[acc.PinnedEndpointID]++
		}
		for _, id := range backupIDs(acc) {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			counts[id]++
		}
	}
	return counts, nil
}

type dbEndpointRunStats struct {
	lastSuccessAtMS     *int64
	lastFailureAtMS     *int64
	lastLatencyMS       *int64
	consecutiveFailures int
	lastErrorCode       string
	latestAtMS          int64
}

func loadDBEndpointRunStats(tx *gorm.DB, endpointIDs []string, resetCutoff map[string]int64) (map[string]dbEndpointRunStats, error) {
	result := make(map[string]dbEndpointRunStats, len(endpointIDs))
	if len(endpointIDs) == 0 {
		return result, nil
	}

	type successRow struct {
		EndpointID      string `gorm:"column:endpoint_id"`
		LastSuccessAtMS *int64 `gorm:"column:last_success_at_ms"`
	}
	var successes []successRow
	if err := tx.Raw(`
		SELECT endpoint_id, MAX(COALESCE(finished_at_ms, started_at_ms)) AS last_success_at_ms
		FROM sync_runs
		WHERE endpoint_id IN ? AND state = 'succeeded'
		GROUP BY endpoint_id
	`, endpointIDs).Scan(&successes).Error; err != nil {
		return nil, err
	}
	for _, row := range successes {
		if row.LastSuccessAtMS == nil {
			continue
		}
		if cutoff := resetCutoff[row.EndpointID]; cutoff > 0 && *row.LastSuccessAtMS <= cutoff {
			continue
		}
		st := result[row.EndpointID]
		v := *row.LastSuccessAtMS
		st.lastSuccessAtMS = &v
		if v > st.latestAtMS {
			st.latestAtMS = v
		}
		result[row.EndpointID] = st
	}

	type recentRow struct {
		EndpointID   string  `gorm:"column:endpoint_id"`
		State        string  `gorm:"column:state"`
		StartedAtMS  *int64  `gorm:"column:started_at_ms"`
		FinishedAtMS *int64  `gorm:"column:finished_at_ms"`
		ErrorCode    *string `gorm:"column:error_code"`
	}
	var recent []recentRow
	if err := tx.Raw(`
		SELECT endpoint_id, state, started_at_ms, finished_at_ms, error_code
		FROM (
			SELECT endpoint_id, state, started_at_ms, finished_at_ms, error_code,
			       ROW_NUMBER() OVER (
			           PARTITION BY endpoint_id
			           ORDER BY COALESCE(finished_at_ms, started_at_ms, due_at_ms) DESC, id DESC
			       ) AS rn
			FROM sync_runs
			WHERE endpoint_id IN ? AND state IN ('succeeded', 'failed')
		)
		WHERE rn <= 20
		ORDER BY endpoint_id, rn ASC
	`, endpointIDs).Scan(&recent).Error; err != nil {
		return nil, err
	}

	sawSuccess := make(map[string]bool, len(endpointIDs))
	sawLatest := make(map[string]bool, len(endpointIDs))
	for _, row := range recent {
		ts := int64(0)
		if row.FinishedAtMS != nil {
			ts = *row.FinishedAtMS
		} else if row.StartedAtMS != nil {
			ts = *row.StartedAtMS
		}
		if cutoff := resetCutoff[row.EndpointID]; cutoff > 0 && ts <= cutoff {
			continue
		}
		st := result[row.EndpointID]
		if !sawLatest[row.EndpointID] {
			sawLatest[row.EndpointID] = true
			if ts > st.latestAtMS {
				st.latestAtMS = ts
			}
			if row.StartedAtMS != nil && row.FinishedAtMS != nil && *row.FinishedAtMS >= *row.StartedAtMS {
				lat := *row.FinishedAtMS - *row.StartedAtMS
				st.lastLatencyMS = &lat
			}
		}
		if row.State == "succeeded" {
			sawSuccess[row.EndpointID] = true
			if st.lastSuccessAtMS == nil && ts > 0 {
				v := ts
				st.lastSuccessAtMS = &v
			}
		} else if row.State == "failed" {
			if st.lastFailureAtMS == nil && ts > 0 {
				v := ts
				st.lastFailureAtMS = &v
			}
			if !sawSuccess[row.EndpointID] {
				st.consecutiveFailures++
				if st.lastErrorCode == "" && row.ErrorCode != nil {
					st.lastErrorCode = *row.ErrorCode
				}
			}
		}
		result[row.EndpointID] = st
	}
	return result, nil
}

func maxTimestampPtr(a, b *int64) *int64 {
	if a == nil && b == nil {
		return nil
	}
	if a == nil {
		v := *b
		return &v
	}
	if b == nil {
		v := *a
		return &v
	}
	if *b > *a {
		v := *b
		return &v
	}
	v := *a
	return &v
}

func buildEndpointViews(
	tx *gorm.DB,
	endpoints []storage.Endpoint,
	boundCounts map[string]int,
	runtimeSnapshots map[string]EndpointHealthSnapshot,
	nowMS int64,
) ([]EndpointView, error) {
	views := make([]EndpointView, 0, len(endpoints))
	if len(endpoints) == 0 {
		return views, nil
	}
	ids := make([]string, 0, len(endpoints))
	resetCutoff := make(map[string]int64)
	for _, ep := range endpoints {
		ids = append(ids, ep.ID)
		if rt, ok := runtimeSnapshots[ep.ID]; ok && rt.ResetAtMS > 0 {
			resetCutoff[ep.ID] = rt.ResetAtMS
		}
	}
	dbStats, err := loadDBEndpointRunStats(tx, ids, resetCutoff)
	if err != nil {
		return nil, err
	}

	for _, ep := range endpoints {
		view := EndpointView{
			Endpoint:           ep,
			HealthStatus:       EndpointHealthUntested,
			BoundAccountsCount: boundCounts[ep.ID],
		}
		db := dbStats[ep.ID]
		rt, hasRT := runtimeSnapshots[ep.ID]

		rtLatest := int64(0)
		if hasRT {
			if rt.LastSuccessAtMS != nil && *rt.LastSuccessAtMS > rtLatest {
				rtLatest = *rt.LastSuccessAtMS
			}
			if rt.LastFailureAtMS != nil && *rt.LastFailureAtMS > rtLatest {
				rtLatest = *rt.LastFailureAtMS
			}
		}

		view.LastSuccessAtMS = maxTimestampPtr(db.lastSuccessAtMS, rt.LastSuccessAtMS)
		view.LastFailureAtMS = maxTimestampPtr(db.lastFailureAtMS, rt.LastFailureAtMS)

		var errCode, errSummary string
		var circuitState string
		var circuitOpenUntilMS *int64

		useRT := hasRT && (rtLatest > 0 || rt.CircuitState == "open" || rt.CircuitState == "half_open") && rtLatest >= db.latestAtMS
		if useRT {
			if rt.LastLatencyMS != nil {
				v := *rt.LastLatencyMS
				view.LastLatencyMS = &v
			} else if db.lastLatencyMS != nil {
				v := *db.lastLatencyMS
				view.LastLatencyMS = &v
			}
			view.ConsecutiveFailures = rt.ConsecutiveFailures
			errCode = rt.LastErrorCode
			errSummary = rt.LastError
			circuitState = rt.CircuitState
			if rt.CircuitOpenUntilMS != nil && *rt.CircuitOpenUntilMS > nowMS {
				v := *rt.CircuitOpenUntilMS
				circuitOpenUntilMS = &v
			}
		} else if db.latestAtMS > 0 {
			if db.lastLatencyMS != nil {
				v := *db.lastLatencyMS
				view.LastLatencyMS = &v
			}
			view.ConsecutiveFailures = db.consecutiveFailures
			errCode = db.lastErrorCode
			errSummary = SanitizeEndpointErrorSummary(errCode)
			if hasRT && rt.CircuitOpenUntilMS != nil && *rt.CircuitOpenUntilMS > nowMS {
				if view.LastSuccessAtMS == nil || (view.LastFailureAtMS != nil && *view.LastFailureAtMS >= *view.LastSuccessAtMS) {
					v := *rt.CircuitOpenUntilMS
					circuitOpenUntilMS = &v
					circuitState = "open"
				}
			}
		}

		switch {
		case ep.State == "retired":
			view.HealthStatus = EndpointHealthRetired
			circuitOpenUntilMS = nil
		case circuitOpenUntilMS != nil && *circuitOpenUntilMS > nowMS:
			view.HealthStatus = EndpointHealthCircuitOpen
			view.CircuitOpenUntilMS = circuitOpenUntilMS
		case view.ConsecutiveFailures > 0 || circuitState == "half_open" ||
			(view.LastFailureAtMS != nil && (view.LastSuccessAtMS == nil || *view.LastFailureAtMS > *view.LastSuccessAtMS)):
			view.HealthStatus = EndpointHealthDegraded
		case view.LastSuccessAtMS != nil:
			view.HealthStatus = EndpointHealthHealthy
		default:
			view.HealthStatus = EndpointHealthUntested
		}

		if view.HealthStatus == EndpointHealthDegraded || view.HealthStatus == EndpointHealthCircuitOpen {
			if errCode != "" {
				c := errCode
				view.LastErrorCode = &c
			}
			if errSummary == "" && errCode != "" {
				errSummary = SanitizeEndpointErrorSummary(errCode)
			}
			if errSummary != "" {
				msg := errSummary
				view.LastError = &msg
			}
		} else {
			view.ConsecutiveFailures = 0
			view.LastErrorCode = nil
			view.LastError = nil
			view.CircuitOpenUntilMS = nil
		}

		views = append(views, view)
	}
	return views, nil
}
