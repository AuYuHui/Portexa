package httpapi

import (
	"net/http"

	"portexa/internal/accounts"
)

func (s *Server) systemStatus(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeJSON(w, 400, map[string]string{"error": "系统状态接口不接受查询参数"})
		return
	}
	streamStatus := s.config.StreamStatus
	if streamStatus == nil {
		if provider, ok := s.scheduler.(accounts.StreamStatusProvider); ok {
			streamStatus = provider
		}
	}
	status, err := s.accounts.SystemStatus(r.Context(), accounts.SystemStatusOptions{
		DataDir:      s.config.DataDir,
		DBPath:       s.config.DBPath,
		BackupDir:    s.config.BackupDir,
		StreamStatus: streamStatus,
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, status)
}
