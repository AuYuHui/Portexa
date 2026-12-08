package accounts

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"gorm.io/gorm"
	"portexa/internal/discovery"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/mt5"
)

const (
	defaultEndpointProbeDialTimeout = 3500 * time.Millisecond
	defaultEndpointProbeTimeout     = 4 * time.Second
)

// ErrLastEndpoint is returned when retiring an endpoint would leave an active
// account with zero usable approved endpoints.
var ErrLastEndpoint = errors.New("该接入点是活跃账户的最后一个可用采集点，请先为相关账户绑定其他已核验接入点或暂停采集后再停用")

// EndpointProbeTarget describes one registered server endpoint for read-only reachability probing.
// It deliberately contains no account login, password, or credential material.
type EndpointProbeTarget struct {
	EndpointID string
	ServerID   string
	Protocol   string
	ServerName string
	IPAddress  string
	Port       int
}

// EndpointProbeOutcome is the structured result returned by an EndpointProber.
type EndpointProbeOutcome struct {
	OK        bool
	LatencyMS int64
	ErrorCode string
	Error     string
}

// EndpointProber executes a zero-credential read-only connectivity probe against one endpoint.
type EndpointProber func(ctx context.Context, target EndpointProbeTarget) EndpointProbeOutcome

// EndpointProbeResult is the HTTP/API response returned by POST /api/endpoints/{id}/probe.
type EndpointProbeResult struct {
	EndpointID string       `json:"endpoint_id"`
	ServerID   string       `json:"server_id"`
	Protocol   string       `json:"protocol"`
	ServerName string       `json:"server_name"`
	OK         bool         `json:"ok"`
	LatencyMS  int64        `json:"latency_ms"`
	ErrorCode  *string      `json:"error_code"`
	Error      *string      `json:"error"`
	ProbedAtMS int64        `json:"probed_at_ms"`
	Endpoint   EndpointView `json:"endpoint"`
}

// DefaultEndpointProbe performs a zero-credential read-only TCP reachability probe.
// It never opens the credential vault and never sends any login or password packets.
func DefaultEndpointProbe(ctx context.Context, target EndpointProbeTarget) EndpointProbeOutcome {
	started := time.Now()
	addr := net.JoinHostPort(target.IPAddress, strconv.Itoa(target.Port))
	dialer := &net.Dialer{Timeout: defaultEndpointProbeDialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	elapsedMS := time.Since(started).Milliseconds()
	if elapsedMS < 0 {
		elapsedMS = 0
	}
	if err == nil {
		_ = conn.Close()
		return EndpointProbeOutcome{
			OK:        true,
			LatencyMS: elapsedMS,
		}
	}
	code := classifyProbeError(target.Protocol, ctx, err)
	return EndpointProbeOutcome{
		OK:        false,
		LatencyMS: elapsedMS,
		ErrorCode: code,
		Error:     SanitizeEndpointErrorSummary(code),
	}
}

func classifyProbeError(protocol string, ctx context.Context, err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return "canceled"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Timeout() {
			if opErr.Op == "dial" {
				return "dial_timeout"
			}
			return "timeout"
		}
		if errors.Is(opErr.Err, syscall.ECONNREFUSED) {
			return "conn_refused"
		}
		if errors.Is(opErr.Err, syscall.ECONNRESET) || errors.Is(opErr.Err, syscall.EPIPE) {
			return "conn_reset"
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "dial_timeout"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "dial_timeout"
	}
	if protocol == "mt5" {
		if cls := mt5.NetErrorClass(err); cls != mt5.NetErrNone && cls != mt5.NetErrOther {
			return string(cls)
		}
	} else {
		if cls := mt4.NetErrorClass(err); cls != mt4.NetErrNone && cls != mt4.NetErrOther {
			return string(cls)
		}
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "conn_refused"
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return "conn_reset"
	}
	return "connection"
}

func (s *Service) endpointViewByID(ctx context.Context, endpointID string) (EndpointView, error) {
	var view EndpointView
	err := s.Store.Read.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var endpoint storage.Endpoint
		if err := tx.First(&endpoint, "id = ?", endpointID).Error; err != nil {
			return err
		}
		boundCounts, err := boundEndpointAccountCounts(tx)
		if err != nil {
			return err
		}
		views, err := buildEndpointViews(tx, []storage.Endpoint{endpoint}, boundCounts, s.endpointHealthStore().EndpointHealthSnapshots(), s.Now().UnixMilli())
		if err != nil {
			return err
		}
		view = views[0]
		return nil
	})
	return view, err
}

// ProbeEndpoint runs a read-only zero-credential reachability check on one endpoint
// and updates the runtime endpoint health tracker.
func (s *Service) ProbeEndpoint(ctx context.Context, endpointID string) (EndpointProbeResult, error) {
	return s.ProbeEndpointWith(ctx, endpointID, nil)
}

// ProbeEndpointWith runs a read-only zero-credential reachability check using
// the provided prober override (or Service.Prober / DefaultEndpointProbe when nil).
func (s *Service) ProbeEndpointWith(ctx context.Context, endpointID string, prober EndpointProber) (EndpointProbeResult, error) {
	var endpoint storage.Endpoint
	var server storage.Server
	err := s.Store.Read.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&endpoint, "id = ?", endpointID).Error; err != nil {
			return err
		}
		return tx.First(&server, "id = ?", endpoint.ServerID).Error
	})
	if err != nil {
		return EndpointProbeResult{}, err
	}
	if server.RetiredAtMS != nil {
		return EndpointProbeResult{}, ErrEndpoint
	}
	if !s.AllowTarget(endpoint.IPAddress) || endpoint.Port < 1 || endpoint.Port > 65535 {
		return EndpointProbeResult{}, ErrTarget
	}

	execProber := prober
	if execProber == nil {
		execProber = s.Prober
	}
	if execProber == nil {
		execProber = DefaultEndpointProbe
	}

	probeCtx, cancel := context.WithTimeout(ctx, defaultEndpointProbeTimeout)
	defer cancel()

	target := EndpointProbeTarget{
		EndpointID: endpoint.ID,
		ServerID:   server.ID,
		Protocol:   server.Protocol,
		ServerName: server.ServerName,
		IPAddress:  endpoint.IPAddress,
		Port:       endpoint.Port,
	}
	outcome := execProber(probeCtx, target)
	if outcome.LatencyMS < 0 {
		outcome.LatencyMS = 0
	}
	probedAt := s.Now()

	var errCodePtr, errMsgPtr *string
	if !outcome.OK {
		code := outcome.ErrorCode
		if code == "" {
			code = "connection"
		}
		msg := outcome.Error
		if msg == "" {
			msg = SanitizeEndpointErrorSummary(code)
		}
		errCodePtr = &code
		errMsgPtr = &msg
		s.endpointHealthStore().RecordEndpointProbe(endpoint.ID, false, time.Duration(outcome.LatencyMS)*time.Millisecond, code, msg, probedAt)
	} else {
		s.endpointHealthStore().RecordEndpointProbe(endpoint.ID, true, time.Duration(outcome.LatencyMS)*time.Millisecond, "", "", probedAt)
	}

	view, err := s.endpointViewByID(ctx, endpoint.ID)
	if err != nil {
		return EndpointProbeResult{}, err
	}
	return EndpointProbeResult{
		EndpointID: endpoint.ID,
		ServerID:   server.ID,
		Protocol:   server.Protocol,
		ServerName: server.ServerName,
		OK:         outcome.OK,
		LatencyMS:  outcome.LatencyMS,
		ErrorCode:  errCodePtr,
		Error:      errMsgPtr,
		ProbedAtMS: probedAt.UnixMilli(),
		Endpoint:   view,
	}, nil
}

// RetireEndpoint retires a single endpoint while protecting active accounts from
// losing their last usable approved endpoint. Returns the refreshed EndpointView
// and IDs of active accounts whose in-flight connections should be canceled/switched.
func (s *Service) RetireEndpoint(ctx context.Context, endpointID string) (EndpointView, []string, error) {
	var affected []string
	err := s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		var endpoint storage.Endpoint
		if err := tx.First(&endpoint, "id = ?", endpointID).Error; err != nil {
			return err
		}
		if endpoint.State == "retired" {
			return nil
		}
		var endpoints []storage.Endpoint
		if err := tx.Where("server_id = ?", endpoint.ServerID).Find(&endpoints).Error; err != nil {
			return err
		}
		byID := make(map[string]storage.Endpoint, len(endpoints))
		for _, ep := range endpoints {
			byID[ep.ID] = ep
		}
		var accs []storage.Account
		if err := tx.Where("server_id = ? AND removed_at_ms IS NULL", endpoint.ServerID).Find(&accs).Error; err != nil {
			return err
		}
		var clearLastIDs []string
		for _, acc := range accs {
			bound := append([]string{acc.PinnedEndpointID}, backupIDs(acc)...)
			if !slices.Contains(bound, endpoint.ID) {
				continue
			}
			if acc.SyncEnabled {
				usableOthers := 0
				seen := make(map[string]struct{}, len(bound))
				for _, id := range bound {
					if id == endpoint.ID {
						continue
					}
					if _, dup := seen[id]; dup {
						continue
					}
					seen[id] = struct{}{}
					other, ok := byID[id]
					if ok && other.Approved() && s.AllowTarget(other.IPAddress) {
						usableOthers++
					}
				}
				if usableOthers == 0 {
					return ErrLastEndpoint
				}
				affected = append(affected, acc.ID)
			}
			if acc.LastCollectionEndpointID == endpoint.ID {
				clearLastIDs = append(clearLastIDs, acc.ID)
			}
		}
		if err := tx.Model(&storage.Endpoint{}).Where("id = ?", endpoint.ID).Update("state", "retired").Error; err != nil {
			return err
		}
		if len(clearLastIDs) > 0 {
			if err := tx.Model(&storage.Account{}).Where("id IN ?", clearLastIDs).Update("last_collection_endpoint_id", "").Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return EndpointView{}, nil, err
	}
	view, err := s.endpointViewByID(ctx, endpointID)
	return view, affected, err
}

// RestoreEndpoint restores a retired endpoint back to reviewed (when previously
// reviewed with valid evidence) or pending, and clears its failure/circuit state.
func (s *Service) RestoreEndpoint(ctx context.Context, endpointID string) (EndpointView, bool, error) {
	restored := false
	err := s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		var endpoint storage.Endpoint
		if err := tx.First(&endpoint, "id = ?", endpointID).Error; err != nil {
			return err
		}
		var server storage.Server
		if err := tx.First(&server, "id = ?", endpoint.ServerID).Error; err != nil {
			return err
		}
		if server.RetiredAtMS != nil {
			return ErrEndpoint
		}
		if !s.AllowTarget(endpoint.IPAddress) || endpoint.Port < 1 || endpoint.Port > 65535 {
			return ErrTarget
		}
		if endpoint.State != "retired" {
			return nil
		}
		var active []storage.Endpoint
		if err := tx.Where("server_id = ? AND state != 'retired' AND id != ?", endpoint.ServerID, endpoint.ID).Find(&active).Error; err != nil {
			return err
		}
		targetAddr := endpointAddress(endpoint)
		for _, other := range active {
			if endpointAddress(other) == targetAddr {
				return &InputError{"同一服务器已存在相同地址的启用接入点"}
			}
		}
		newState := "pending"
		if endpoint.EvidenceRef != nil && *endpoint.EvidenceRef != "" &&
			len(endpoint.EvidenceSHA256) == 32 && endpoint.ReviewedAtMS != nil {
			newState = "reviewed"
		}
		if newState == "pending" && endpoint.RiskAcceptedAtMS != nil {
			return ErrEndpoint
		}
		if err := tx.Model(&storage.Endpoint{}).Where("id = ?", endpoint.ID).Update("state", newState).Error; err != nil {
			return err
		}
		restored = true
		return nil
	})
	if err != nil {
		return EndpointView{}, false, err
	}
	if restored {
		s.endpointHealthStore().ResetEndpointHealth(endpointID)
	}
	view, err := s.endpointViewByID(ctx, endpointID)
	return view, restored && view.Approved(), err
}

// DirectoryEndpointProbeResult is the zero-credential connectivity result for
// one candidate endpoint returned by the server directory.
type DirectoryEndpointProbeResult struct {
	Index     int     `json:"index"`
	OK        bool    `json:"ok"`
	LatencyMS int64   `json:"latency_ms"`
	ErrorCode *string `json:"error_code"`
	Error     *string `json:"error"`
}

// DirectoryProbeResult is the HTTP/API response returned by POST /api/server-directory/probe.
type DirectoryProbeResult struct {
	CandidateID string                         `json:"candidate_id"`
	ProbedAtMS  int64                          `json:"probed_at_ms"`
	Results     []DirectoryEndpointProbeResult `json:"results"`
}

const maxDirectoryProbeConcurrency = 6

// ProbeDirectoryCandidate performs concurrent, zero-credential TCP reachability
// probes against all endpoints of a server-held directory candidate.
func (s *Service) ProbeDirectoryCandidate(ctx context.Context, candidate discovery.Candidate) (DirectoryProbeResult, error) {
	if len(candidate.Endpoints) == 0 {
		return DirectoryProbeResult{}, &InputError{"目录未返回可探测的候选接入点"}
	}
	prober := s.Prober
	if prober == nil {
		prober = DefaultEndpointProbe
	}
	protocol := candidate.Protocol
	if protocol == "" {
		protocol = "mt4"
	}
	results := make([]DirectoryEndpointProbeResult, len(candidate.Endpoints))
	sem := make(chan struct{}, min(maxDirectoryProbeConcurrency, len(candidate.Endpoints)))
	var wg sync.WaitGroup
	for idx, access := range candidate.Endpoints {
		idx, access := idx, access
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				code := "canceled"
				msg := SanitizeEndpointErrorSummary(code)
				results[idx] = DirectoryEndpointProbeResult{Index: idx, OK: false, ErrorCode: &code, Error: &msg}
				return
			}
			if !s.AllowTarget(access.IPAddress) || access.Port < 1 || access.Port > 65535 {
				code := "target_blocked"
				msg := ErrTarget.Error()
				results[idx] = DirectoryEndpointProbeResult{Index: idx, OK: false, ErrorCode: &code, Error: &msg}
				return
			}
			probeCtx, cancel := context.WithTimeout(ctx, defaultEndpointProbeTimeout)
			outcome := prober(probeCtx, EndpointProbeTarget{
				Protocol:   protocol,
				ServerName: candidate.ServerName,
				IPAddress:  access.IPAddress,
				Port:       access.Port,
			})
			cancel()
			latency := outcome.LatencyMS
			if latency < 0 {
				latency = 0
			}
			item := DirectoryEndpointProbeResult{
				Index:     idx,
				OK:        outcome.OK,
				LatencyMS: latency,
			}
			if !outcome.OK {
				code := outcome.ErrorCode
				if code == "" {
					code = "connection"
				}
				msg := outcome.Error
				if msg == "" {
					msg = SanitizeEndpointErrorSummary(code)
				}
				item.ErrorCode = &code
				item.Error = &msg
			}
			results[idx] = item
		}()
	}
	wg.Wait()
	return DirectoryProbeResult{
		CandidateID: candidate.ID,
		ProbedAtMS:  s.Now().UnixMilli(),
		Results:     results,
	}, nil
}
