package accounts

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gorm.io/gorm"
	"portexa/internal/storage"
)

// StreamOpsSnapshot carries read-only persistent stream counts from the syncer.
type StreamOpsSnapshot struct {
	ActiveSessionsCount    int
	ConnectedAccountsCount int
}

// StreamStatusProvider bridges live persistent stream telemetry into system
// status summaries without creating a circular dependency on internal/syncer.
type StreamStatusProvider interface {
	StreamOpsStatus() StreamOpsSnapshot
}

// SystemStatusOptions supplies local runtime locations and live providers for
// read-only operational inspection. None of these paths are ever exposed in the
// returned payload.
type SystemStatusOptions struct {
	DataDir      string
	DBPath       string
	BackupDir    string
	StreamStatus StreamStatusProvider
}

// SystemStorageStatus reports read-only database and backup directory metrics.
type SystemStorageStatus struct {
	SQLiteSizeBytes  int64  `json:"sqlite_size_bytes"`
	WALSizeBytes     int64  `json:"wal_size_bytes"`
	JournalMode      string `json:"journal_mode"`
	BackupCount      int    `json:"backup_count"`
	LatestBackupAtMS *int64 `json:"latest_backup_at_ms"`
}

// SystemStreamStatus reports read-only persistent stream and enabled account counts.
type SystemStreamStatus struct {
	ActiveSessionsCount    int `json:"active_sessions_count"`
	ConnectedAccountsCount int `json:"connected_accounts_count"`
	EnabledAccountsCount   int `json:"enabled_accounts_count"`
}

// OpenCircuitSummary is a strictly redacted summary of a circuit-open endpoint.
// It intentionally omits IP addresses, hostnames, ports, paths, and credentials.
type OpenCircuitSummary struct {
	ServerID            string  `json:"server_id"`
	ServerName          string  `json:"server_name"`
	EndpointID          string  `json:"endpoint_id"`
	Protocol            string  `json:"protocol"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	CircuitOpenUntilMS  *int64  `json:"circuit_open_until_ms"`
	LastErrorCode       *string `json:"last_error_code"`
}

// SystemEndpointStatus aggregates circuit-open and degraded endpoint metrics.
type SystemEndpointStatus struct {
	OpenCircuitsCount      int                  `json:"open_circuits_count"`
	DegradedEndpointsCount int                  `json:"degraded_endpoints_count"`
	OpenCircuits           []OpenCircuitSummary `json:"open_circuits"`
}

// SystemStatus is the sanitized, read-only operational summary for Settings Tab 3.
type SystemStatus struct {
	Storage       SystemStorageStatus  `json:"storage"`
	Streams       SystemStreamStatus   `json:"streams"`
	Endpoints     SystemEndpointStatus `json:"endpoints"`
	CollectedAtMS int64                `json:"collected_at_ms"`
}

// SystemStatus collects a read-only operational summary across SQLite storage,
// backup files, persistent stream sessions, and endpoint health/circuit state.
func (s *Service) SystemStatus(ctx context.Context, opts SystemStatusOptions) (SystemStatus, error) {
	now := s.Now()
	nowMS := now.UnixMilli()

	dbPath := strings.TrimSpace(opts.DBPath)
	if dbPath == "" && strings.TrimSpace(opts.DataDir) != "" {
		dbPath = filepath.Join(opts.DataDir, "db", "portexa.sqlite")
	}
	backupDir := strings.TrimSpace(opts.BackupDir)
	if backupDir == "" && strings.TrimSpace(opts.DataDir) != "" {
		backupDir = filepath.Join(opts.DataDir, "backups")
	}

	storageStatus := SystemStorageStatus{
		SQLiteSizeBytes: readFileSize(dbPath),
		WALSizeBytes:    readWALSize(dbPath, s.Store),
	}
	storageStatus.BackupCount, storageStatus.LatestBackupAtMS = readBackupSummary(backupDir)

	streamSnap := StreamOpsSnapshot{}
	if opts.StreamStatus != nil {
		streamSnap = opts.StreamStatus.StreamOpsStatus()
	}

	runtimeSnapshots := s.endpointHealthStore().EndpointHealthSnapshots()
	var (
		journalMode       string
		enabledAccounts   int64
		openCircuits      = make([]OpenCircuitSummary, 0)
		degradedEndpoints int
	)

	err := s.Store.Read.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw("PRAGMA journal_mode").Scan(&journalMode).Error; err != nil {
			return err
		}
		if dbPath == "" && storageStatus.SQLiteSizeBytes == 0 {
			var pageCount, pageSize int64
			if err := tx.Raw("PRAGMA page_count").Scan(&pageCount).Error; err == nil {
				if err := tx.Raw("PRAGMA page_size").Scan(&pageSize).Error; err == nil && pageCount > 0 && pageSize > 0 {
					storageStatus.SQLiteSizeBytes = pageCount * pageSize
				}
			}
		}

		if err := tx.Model(&storage.Account{}).
			Where("removed_at_ms IS NULL AND sync_enabled = ?", true).
			Count(&enabledAccounts).Error; err != nil {
			return err
		}

		var servers []storage.Server
		if err := tx.Where("retired_at_ms IS NULL").Order("created_at_ms, id").Find(&servers).Error; err != nil {
			return err
		}
		if len(servers) == 0 {
			return nil
		}

		serverByID := make(map[string]storage.Server, len(servers))
		serverIDs := make([]string, 0, len(servers))
		for _, srv := range servers {
			serverByID[srv.ID] = srv
			serverIDs = append(serverIDs, srv.ID)
		}

		var rawEndpoints []storage.Endpoint
		if err := tx.Where("server_id IN ? AND state != 'retired'", serverIDs).
			Order("server_id, revision DESC").
			Find(&rawEndpoints).Error; err != nil {
			return err
		}

		views, err := buildEndpointViews(tx, rawEndpoints, nil, runtimeSnapshots, nowMS)
		if err != nil {
			return err
		}
		for _, ep := range views {
			switch ep.HealthStatus {
			case EndpointHealthCircuitOpen:
				srv := serverByID[ep.ServerID]
				openCircuits = append(openCircuits, OpenCircuitSummary{
					ServerID:            srv.ID,
					ServerName:          srv.ServerName,
					EndpointID:          ep.ID,
					Protocol:            srv.Protocol,
					ConsecutiveFailures: ep.ConsecutiveFailures,
					CircuitOpenUntilMS:  ep.CircuitOpenUntilMS,
					LastErrorCode:       sanitizeStatusErrorCode(ep.LastErrorCode),
				})
			case EndpointHealthDegraded:
				degradedEndpoints++
			}
		}
		return nil
	})
	if err != nil {
		return SystemStatus{}, err
	}

	sort.Slice(openCircuits, func(i, j int) bool {
		if openCircuits[i].ServerName != openCircuits[j].ServerName {
			return openCircuits[i].ServerName < openCircuits[j].ServerName
		}
		return openCircuits[i].EndpointID < openCircuits[j].EndpointID
	})

	storageStatus.JournalMode = strings.ToLower(strings.TrimSpace(journalMode))
	if storageStatus.JournalMode == "" {
		storageStatus.JournalMode = "unknown"
	}

	return SystemStatus{
		Storage: storageStatus,
		Streams: SystemStreamStatus{
			ActiveSessionsCount:    max(0, streamSnap.ActiveSessionsCount),
			ConnectedAccountsCount: max(0, streamSnap.ConnectedAccountsCount),
			EnabledAccountsCount:   int(enabledAccounts),
		},
		Endpoints: SystemEndpointStatus{
			OpenCircuitsCount:      len(openCircuits),
			DegradedEndpointsCount: degradedEndpoints,
			OpenCircuits:           openCircuits,
		},
		CollectedAtMS: nowMS,
	}, nil
}

func readFileSize(path string) int64 {
	if path == "" {
		return 0
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() < 0 {
		return 0
	}
	return info.Size()
}

func readWALSize(dbPath string, store *storage.Store) int64 {
	if dbPath != "" {
		return readFileSize(dbPath + "-wal")
	}
	if store == nil {
		return 0
	}
	size := store.Maintenance().WALBytes
	if size < 0 {
		return 0
	}
	return size
}

func readBackupSummary(backupDir string) (int, *int64) {
	if backupDir == "" {
		return 0, nil
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return 0, nil
	}
	count := 0
	var latestMS int64
	hasLatest := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".sqlite") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		count++
		modMS := info.ModTime().UnixMilli()
		if !hasLatest || modMS > latestMS {
			latestMS = modMS
			hasLatest = true
		}
	}
	if !hasLatest {
		return count, nil
	}
	v := latestMS
	return count, &v
}

func sanitizeStatusErrorCode(raw *string) *string {
	if raw == nil {
		return nil
	}
	code := strings.TrimSpace(strings.ToLower(*raw))
	if code == "" || len(code) > 64 {
		return nil
	}
	for _, r := range code {
		isAlpha := r >= 'a' && r <= 'z'
		isDigit := r >= '0' && r <= '9'
		if !isAlpha && !isDigit && r != '_' && r != '-' {
			fallback := "connection"
			return &fallback
		}
	}
	return &code
}
