package syncer

import "portexa/internal/accounts"

// StreamOpsStatus returns a read-only snapshot of active persistent stream
// sessions and currently connected accounts without mutating stream state.
func (e *Engine) StreamOpsStatus() accounts.StreamOpsSnapshot {
	if e == nil || e.streams == nil {
		return accounts.StreamOpsSnapshot{}
	}
	return e.streams.opsStatus()
}

func (m *streamManager) opsStatus() accounts.StreamOpsSnapshot {
	m.mu.Lock()
	list := make([]*managedStream, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.mu.Unlock()

	connected := 0
	for _, s := range list {
		if s.isConnected() {
			connected++
		}
	}
	return accounts.StreamOpsSnapshot{
		ActiveSessionsCount:    len(list),
		ConnectedAccountsCount: connected,
	}
}
